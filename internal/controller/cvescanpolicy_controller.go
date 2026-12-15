// cvescanpolicy_controller.go reconciles the singleton CveScanPolicy: on each tick it scans one
// due component's currently running image and writes the result to that component's
// ComponentCveReport. It keeps no state of its own beyond what's already on those objects -
// "due" is computed from each report's LastScanTime (or the policy's CreationTimestamp, for a
// component never scanned yet), the same way the policy's own CronJob-style schedule is driven
// by time comparisons rather than a stored "last run" field.
package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
	"github.com/rancher/rke2-patcher/internal/components"
	"github.com/rancher/rke2-patcher/internal/cve"
	"github.com/rancher/rke2-patcher/internal/kube"
	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CveScanOperations are the cluster and scanner interactions the reconciler needs. They are
// injectable so the reconcile logic can be tested without a cluster.
type CveScanOperations struct {
	PrimeEnabled  func(chartName string) (bool, error)
	RunningImages func(component components.Component) ([]kube.PodImageSummary, error)
	ScanImage     func(image string) (cve.ResultCVEs, error)
}

// DefaultCveScanOperations talks to the real cluster and scanner, like the CLI does
func DefaultCveScanOperations() CveScanOperations {
	return CveScanOperations{
		PrimeEnabled: func(chartName string) (bool, error) {
			return kube.ChartPrimeEnabled(chartName, helmChartConfigNamespace)
		},
		RunningImages: func(component components.Component) ([]kube.PodImageSummary, error) {
			return kube.ListRunningImages(component.Workload, component.Repository)
		},
		ScanImage: cve.ListCVEsForImage,
	}
}

// CveScanReconciler reconciles the singleton CveScanPolicy
type CveScanReconciler struct {
	client.Client
	Recorder events.EventRecorder
	Ops      CveScanOperations
	// Clock returns the current time; nil means time.Now. Injectable for tests.
	Clock func() time.Time
}

func (r *CveScanReconciler) now() time.Time {
	if r.Clock != nil {
		return r.Clock()
	}
	return time.Now()
}

// parseScheduleUTC parses a cron expression, always evaluating it in UTC - cron.ParseStandard
// otherwise defaults to the process's local timezone, which would make "0 0 * * *" fire at
// different wall-clock times depending on the controller pod's TZ, contradicting the UTC
// evaluation documented on CveScanPolicySpec.Schedule.
func parseScheduleUTC(spec string) (cron.Schedule, error) {
	return cron.ParseStandard("CRON_TZ=UTC " + spec)
}

func (r *CveScanReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// The CRD's XValidation rule should make this unreachable
	if req.Name != v1alpha1.CveScanPolicyName {
		return ctrl.Result{}, nil
	}

	var policy v1alpha1.CveScanPolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if policy.Spec.Suspend {
		return ctrl.Result{RequeueAfter: steadyRequeue}, nil
	}

	schedule, err := parseScheduleUTC(policy.Spec.Schedule)
	if err != nil {
		r.event(&policy, corev1.EventTypeWarning, "InvalidSchedule", "Schedule", "failed to parse schedule %q: %v", policy.Spec.Schedule, err)
		return ctrl.Result{RequeueAfter: steadyRequeue}, nil
	}

	wanted := r.wantedComponents(&policy)

	if err := r.pruneOrphanReports(ctx, wanted); err != nil {
		return ctrl.Result{}, err
	}

	now := r.now()
	dueComponent, nextDue, err := r.nextDueComponent(ctx, wanted, schedule, &policy, now)
	if err != nil {
		return ctrl.Result{}, err
	}

	if dueComponent == "" {
		requeue := steadyRequeue
		if d := nextDue.Sub(now); d > 0 && d < requeue {
			requeue = d
		}
		return ctrl.Result{RequeueAfter: requeue}, nil
	}

	if err := r.scanComponent(ctx, dueComponent); err != nil {
		return ctrl.Result{}, err
	}

	// Move on to the next eligible component right away, whatever this attempt's outcome: a
	// component that did not scan (absent, not prime, a failed scan) is not retried by sleeping
	// here - that would stall every other due component behind it, since this is a singleton
	// policy with a single worker - but by retryBackoff keeping it out of nextDueComponent until
	// its own backoff expires. cve.ListCVEsForImage/kube.ScanImagesWithTrivyJob are synchronous and
	// can block for minutes, so bounding each Reconcile call to one scan keeps that blocking time
	// independent of fleet size. A small positive RequeueAfter (rather than Requeue: true) avoids
	// controller-runtime's rate-limited requeue path, so processing several due components in a row
	// doesn't accrue backoff.
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// wantedComponents resolves spec.components (every supported component, if empty) to a sorted
// list, skipping and warning about any name the CRD's enum validation should already reject -
// the same defense-in-depth the ImagePatch controller applies to an unresolvable spec.component.
func (r *CveScanReconciler) wantedComponents(policy *v1alpha1.CveScanPolicy) []string {
	names := policy.Spec.Components
	if len(names) == 0 {
		names = components.Supported()
	}

	wanted := make([]string, 0, len(names))
	for _, name := range names {
		if _, err := components.Resolve(name); err != nil {
			r.event(policy, corev1.EventTypeWarning, "UnsupportedComponent", "Validate", "skipping unsupported component %q: %v", name, err)
			continue
		}
		wanted = append(wanted, name)
	}
	sort.Strings(wanted)
	return wanted
}

// pruneOrphanReports deletes ComponentCveReports for components no longer in wanted. It does not
// touch reports for components still wanted, even if their scan is not due yet.
func (r *CveScanReconciler) pruneOrphanReports(ctx context.Context, wanted []string) error {
	wantedSet := make(map[string]struct{}, len(wanted))
	for _, name := range wanted {
		wantedSet[name] = struct{}{}
	}

	var reports v1alpha1.ComponentCveReportList
	if err := r.List(ctx, &reports); err != nil {
		return fmt.Errorf("failed to list ComponentCveReports: %w", err)
	}
	for i := range reports.Items {
		report := &reports.Items[i]
		if _, ok := wantedSet[report.Name]; ok {
			continue
		}
		if err := r.Delete(ctx, report); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete orphaned ComponentCveReport %q: %w", report.Name, err)
		}
	}
	return nil
}

// nextDueComponent returns the wanted component whose next scheduled scan time has arrived and
// which was least recently attempted, or "" and the earliest upcoming scan time across all wanted
// components if none is due yet. A component with no ComponentCveReport yet is scheduled from the
// policy's CreationTimestamp, not from now: like a CronJob, the first scan happens after one full
// Schedule interval, not immediately on creation.
//
// Picking the least-recently-attempted due component, rather than always the first in sort order,
// matters because a persistently failing component never advances LastScanTime and so stays due
// forever: always picking the first due component by name would let it monopolize every Reconcile
// tick and starve every other due component. LastAttemptTime (updated on every scanComponent call,
// success or failure) gives each due component a fair turn instead.
//
// A due component whose last attempt did not scan is skipped until its retryBackoff expires, and
// that expiry counts as its next wake-up time: it neither blocks the other due components (nothing
// sleeps on its behalf) nor gets retried in a tight loop.
func (r *CveScanReconciler) nextDueComponent(ctx context.Context, wanted []string, schedule cron.Schedule, policy *v1alpha1.CveScanPolicy, now time.Time) (string, time.Time, error) {
	var earliestNext time.Time
	var chosen string
	var chosenLastAttempt time.Time
	for _, name := range wanted {
		var report v1alpha1.ComponentCveReport
		err := r.Get(ctx, client.ObjectKey{Name: name}, &report)
		reference := policy.CreationTimestamp.Time
		var lastAttempt time.Time
		var retryAt time.Time
		switch {
		case err == nil:
			reference = report.Status.LastScanTime.Time
			lastAttempt = report.Status.LastAttemptTime.Time
			if backoff := retryBackoff(&report); backoff > 0 {
				retryAt = lastAttempt.Add(backoff)
			}
		case k8serrors.IsNotFound(err):
			// never scanned or attempted: reference/lastAttempt stay zero
		default:
			return "", time.Time{}, fmt.Errorf("failed to get ComponentCveReport %q: %w", name, err)
		}

		next := schedule.Next(reference)
		if !now.Before(next) && now.Before(retryAt) {
			if earliestNext.IsZero() || retryAt.Before(earliestNext) {
				earliestNext = retryAt
			}
			continue
		}
		if !now.Before(next) {
			if chosen == "" || lastAttempt.Before(chosenLastAttempt) {
				chosen = name
				chosenLastAttempt = lastAttempt
			}
			continue
		}
		if earliestNext.IsZero() || next.Before(earliestNext) {
			earliestNext = next
		}
	}
	if chosen != "" {
		return chosen, time.Time{}, nil
	}
	return "", earliestNext, nil
}

// scanComponent scans one component's currently running image and writes the result to its
// ComponentCveReport, creating it if this is the component's first scan. LastAttemptTime is
// stamped on every call, success or failure, so nextDueComponent can give every due component a
// fair turn instead of always picking the same one. LastScanTime, by contrast, only ever advances
// when a scan actually ran (the final success path below) - never on NotPrime, a read failure, or
// a scan failure - so a report's Findings/image identity can never look more freshly observed than
// they really are.
//
// An attempt that did not scan (absent, not prime, a failed scan) leaves LastScanTime alone, so
// the component stays due, and records why in its Ready condition; retryBackoff turns that reason
// into how long nextDueComponent leaves it alone before the next attempt.
func (r *CveScanReconciler) scanComponent(ctx context.Context, name string) error {
	var report v1alpha1.ComponentCveReport
	if getErr := r.Get(ctx, client.ObjectKey{Name: name}, &report); getErr != nil {
		if !k8serrors.IsNotFound(getErr) {
			return fmt.Errorf("failed to get ComponentCveReport %q: %w", name, getErr)
		}
		report = v1alpha1.ComponentCveReport{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if createErr := r.Create(ctx, &report); createErr != nil {
			return fmt.Errorf("failed to create ComponentCveReport %q: %w", name, createErr)
		}
	}

	report.Status.Component = name
	report.Status.LastAttemptTime = metav1.NewTime(r.now())

	component, resolveErr := components.Resolve(name)
	if resolveErr != nil {
		report.Status.LastScanTime = metav1.NewTime(r.now())
		setReady(&report, metav1.ConditionFalse, "UnsupportedComponent", resolveErr.Error())
		return r.Status().Update(ctx, &report)
	}

	enabled, err := r.Ops.PrimeEnabled(component.HelmChartConfigName)
	if errors.Is(err, kube.ErrHelmChartNotFound) {
		// Not a Prime problem: the component's chart simply isn't installed on this cluster's
		// topology (e.g. a Canal component on a standalone-Calico cluster). Like NotPrime it is
		// durable, so retry on the steady cadence and keep any previous scan result.
		setReady(&report, metav1.ConditionFalse, "ComponentChartNotFound", fmt.Sprintf("chart %q not found: %s is not installed on this cluster", component.HelmChartConfigName, name))
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return statusErr
		}
		return nil
	}
	if err != nil {
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return statusErr
		}
		return fmt.Errorf("failed to query HelmChart for prime check: %w", err)
	}
	if !enabled {
		// Deliberately does not clear ScannedImage/Findings/counts: no scan happened, so the last
		// real observation should stay visible, just marked as not refreshed via the Ready
		// condition - clearing it would make "no data" indistinguishable from "scanned, no CVEs
		// found", hiding a real previous finding behind an unrelated prime-gating status.
		setReady(&report, metav1.ConditionFalse, "NotPrime", "rke2-patcher can only scan components in prime RKE2 clusters (prime.enabled must be true)")
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return statusErr
		}
		return nil
	}

	images, err := r.Ops.RunningImages(component)
	if err == nil && len(images) == 0 {
		err = kube.ErrNoRunningImage
	}
	if errors.Is(err, kube.ErrNoRunningImage) {
		// The workload is absent or has no running pod: a durable state for any component not
		// installed on this topology (the default policy scans every supported component, and no
		// cluster has them all), not a flaky read. LastScanTime is left alone - nothing was
		// scanned, so stale Findings must not look freshly observed - and it retries on the steady
		// cadence so it is picked up if the component is installed later, without polling the API
		// every rolloutRequeue forever.
		setReady(&report, metav1.ConditionFalse, "NoRunningPods", err.Error())
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return statusErr
		}
		return nil
	}
	if err != nil {
		// Any other read failure is treated as transient: failing-but-not-advancing, retried on
		// rolloutRequeue. nextDueComponent's fair, least-recently-attempted selection (not a grace
		// period) is what stops it from starving other due components.
		setReady(&report, metav1.ConditionFalse, "RunningImagesUnavailable", err.Error())
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return statusErr
		}
		return nil
	}
	if len(images) > 1 {
		// kube.ListRunningImages already dedupes by distinct image, so more than one entry here
		// means a rollout is actively splitting pods across two different images. Scanning only the
		// majority image (images[0]) would silently miss a real vulnerability on the other one while
		// still reporting Ready=True as if the component were fully, freshly scanned. Treat this the
		// same as any other not-yet-stable state: leave the report untouched and retry until the
		// rollout converges to a single image, rather than guessing.
		setReady(&report, metav1.ConditionFalse, "RolloutInProgress", fmt.Sprintf("%d distinct images currently running for %s, waiting for the rollout to converge before scanning", len(images), name))
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return statusErr
		}
		return nil
	}

	// Scan the exact reference the pod runs, digest or tag - kube.SplitImage deliberately returns
	// a bare "sha256:<digest>" for a digest-pinned image, which is only valid for display, not for
	// reconstructing a scannable reference (joining it back with ":" would produce
	// "repo:sha256:<digest>", not the "repo@sha256:<digest>" the scanner needs).
	image := images[0].Image

	result, err := r.Ops.ScanImage(image)
	if err != nil {
		setReady(&report, metav1.ConditionFalse, "ScanFailed", err.Error())
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return statusErr
		}
		return nil
	}

	// Only overwrite the report's image identity once a scan actually succeeds: updating
	// ScannedImage/ScannedTag ahead of the scan call (as the failure path above does not) would
	// leave a failed attempt's report pointing at a new image while Findings and LastScanTime
	// still described the previous, different, successful scan.
	imageRepo, tag := kube.SplitImage(image)
	report.Status.ScannedImage = imageRepo
	report.Status.ScannedTag = tag

	findings := make([]v1alpha1.Finding, 0, len(result.CVEs))
	critical, high := 0, 0
	for _, vulnerability := range result.CVEs {
		findings = append(findings, v1alpha1.Finding{ID: vulnerability.ID, Severity: vulnerability.Severity})
		switch vulnerability.Severity {
		case "CRITICAL":
			critical++
		case "HIGH":
			high++
		}
	}
	report.Status.Findings = findings
	report.Status.CriticalCount = critical
	report.Status.HighCount = high
	report.Status.LastScanTime = metav1.NewTime(r.now())
	setReady(&report, metav1.ConditionTrue, "Scanned", fmt.Sprintf("scanned %s", image))

	return r.Status().Update(ctx, &report)
}

// retryBackoff is how long after its last attempt a component is left alone, derived from the Ready
// reason that attempt recorded: steadyRequeue for a durable state (not prime, chart or workload
// absent on this topology), rolloutRequeue for a transient one (a flaky read, a failed scan, a
// rollout still splitting pods across two images), none after a scan or an unsupported component.
func retryBackoff(report *v1alpha1.ComponentCveReport) time.Duration {
	ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil || ready.Status == metav1.ConditionTrue {
		return 0
	}
	switch ready.Reason {
	case "NotPrime", "ComponentChartNotFound", "NoRunningPods":
		return steadyRequeue
	case "RunningImagesUnavailable", "ScanFailed", "RolloutInProgress":
		return rolloutRequeue
	}
	return 0
}

func setReady(report *v1alpha1.ComponentCveReport, status metav1.ConditionStatus, reason string, message string) {
	meta.SetStatusCondition(&report.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: report.Generation,
	})
}

func (r *CveScanReconciler) event(policy *v1alpha1.CveScanPolicy, eventType string, reason string, action string, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(policy, nil, eventType, reason, action, note, args...)
}

// SetupWithManager registers the reconciler and its one watch: spec changes to the singleton
// CveScanPolicy. There is no cron/ticker machinery outside the reconcile loop - the controller
// drives its own periodic ticks via ctrl.Result.RequeueAfter, the same idiom the ImagePatch
// controller already uses for rolloutRequeue/steadyRequeue.
func (r *CveScanReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.CveScanPolicy{}).
		Named("cvescanpolicy").
		Complete(r)
}
