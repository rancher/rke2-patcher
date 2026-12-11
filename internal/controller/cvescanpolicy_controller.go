// cvescanpolicy_controller.go reconciles the singleton CveScanPolicy: on each tick it scans one
// due component's currently running image and writes the result to that component's
// ComponentCveReport. It keeps no state of its own beyond what's already on those objects -
// "due" is computed from each report's LastScanTime (or the policy's CreationTimestamp, for a
// component never scanned yet), the same way the policy's own CronJob-style schedule is driven
// by time comparisons rather than a stored "last run" field.
package controller

import (
	"context"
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
			return kube.IsPrimeEnabled(chartName, helmChartConfigNamespace)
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

	retryAfter, err := r.scanComponent(ctx, dueComponent)
	if err != nil {
		return ctrl.Result{}, err
	}
	if retryAfter > 0 {
		// A transient failure (a flaky read, a scan that errored) or a durable-but-not-yet-due
		// state (not prime) must not consume this component's scheduled slot - LastScanTime was
		// deliberately left untouched, so it stays due and gets retried on retryAfter's own
		// cadence, rather than silently waiting for the next cron fire (which could be a full day
		// away). The cadence itself varies: rolloutRequeue for a flaky read/scan, steadyRequeue for
		// a cluster that just isn't prime yet, so a never-prime cluster doesn't busy-loop forever.
		return ctrl.Result{RequeueAfter: retryAfter}, nil
	}

	// Pick up the next due component (if any) right away: cve.ListCVEsForImage/
	// kube.ScanImagesWithTrivyJob are synchronous and can block for minutes, so bounding each
	// Reconcile call to one scan keeps that blocking time independent of fleet size. A small
	// positive RequeueAfter (rather than Requeue: true) avoids controller-runtime's rate-limited
	// requeue path, so processing several due components in a row doesn't accrue backoff.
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

// nextDueComponent returns the first (sorted) wanted component whose next scheduled scan time
// has arrived, or "" and the earliest upcoming scan time across all wanted components if none is
// due yet. A component with no ComponentCveReport yet is scheduled from the policy's
// CreationTimestamp, not from now: like a CronJob, the first scan happens after one full
// Schedule interval, not immediately on creation.
func (r *CveScanReconciler) nextDueComponent(ctx context.Context, wanted []string, schedule cron.Schedule, policy *v1alpha1.CveScanPolicy, now time.Time) (string, time.Time, error) {
	var earliestNext time.Time
	for _, name := range wanted {
		var report v1alpha1.ComponentCveReport
		err := r.Get(ctx, client.ObjectKey{Name: name}, &report)
		reference := policy.CreationTimestamp.Time
		switch {
		case err == nil:
			reference = report.Status.LastScanTime.Time
		case k8serrors.IsNotFound(err):
			// never scanned: reference stays the policy's creation time
		default:
			return "", time.Time{}, fmt.Errorf("failed to get ComponentCveReport %q: %w", name, err)
		}

		next := schedule.Next(reference)
		if !now.Before(next) {
			return name, time.Time{}, nil
		}
		if earliestNext.IsZero() || next.Before(earliestNext) {
			earliestNext = next
		}
	}
	return "", earliestNext, nil
}

// scanComponent scans one component's currently running image and writes the result to its
// ComponentCveReport, creating it if this is the component's first scan. A positive returned
// duration means the attempt did not advance the schedule - LastScanTime was deliberately left
// unchanged - and the caller should retry on that cadence instead of waiting for the next cron
// fire, possibly a full day away:
//   - rolloutRequeue for a reason expected to be transient (a flaky read, a scan error), and for
//     RunningImagesUnavailable past readyGracePeriod, which no longer looks transient and falls
//     through to the durable path below instead.
//   - steadyRequeue for NotPrime, since advancing the schedule would strand the component once the
//     cluster does become prime, but retrying every rolloutRequeue would busy-loop a cluster that
//     is never going to be prime.
//
// A returned duration of zero means the schedule was satisfied one way or another (scanned,
// unsupported, no running pods, or RunningImagesUnavailable past its grace period) and the caller
// should move on to the next due component.
func (r *CveScanReconciler) scanComponent(ctx context.Context, name string) (time.Duration, error) {
	var report v1alpha1.ComponentCveReport
	if getErr := r.Get(ctx, client.ObjectKey{Name: name}, &report); getErr != nil {
		if !k8serrors.IsNotFound(getErr) {
			return 0, fmt.Errorf("failed to get ComponentCveReport %q: %w", name, getErr)
		}
		report = v1alpha1.ComponentCveReport{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if createErr := r.Create(ctx, &report); createErr != nil {
			return 0, fmt.Errorf("failed to create ComponentCveReport %q: %w", name, createErr)
		}
	}

	report.Status.Component = name

	component, resolveErr := components.Resolve(name)
	if resolveErr != nil {
		report.Status.LastScanTime = metav1.NewTime(r.now())
		setReady(&report, metav1.ConditionFalse, "UnsupportedComponent", resolveErr.Error())
		return 0, r.Status().Update(ctx, &report)
	}

	enabled, err := r.Ops.PrimeEnabled(component.HelmChartConfigName)
	if err != nil {
		return 0, fmt.Errorf("failed to query HelmChart for prime check: %w", err)
	}
	if !enabled {
		report.Status.ScannedImage = ""
		report.Status.ScannedTag = ""
		report.Status.Findings = nil
		report.Status.CriticalCount = 0
		report.Status.HighCount = 0
		setReady(&report, metav1.ConditionFalse, "NotPrime", "rke2-patcher can only scan components in prime RKE2 clusters (prime.enabled must be true)")
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return 0, statusErr
		}
		return steadyRequeue, nil
	}

	images, err := r.Ops.RunningImages(component)
	if err != nil {
		// A workload that is simply not installed in this cluster (an optional default component)
		// returns the same kind of error as a flaky API read, and kube.ListRunningImages does not
		// distinguish the two. Give it readyGracePeriod of rolloutRequeue retries, the same grace
		// ImagePatch gives this exact read, before concluding it is durably absent and falling back
		// to the normal schedule cadence instead of busy-looping on it forever.
		withinGrace := true
		if previousReady := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady); previousReady != nil &&
			previousReady.Status == metav1.ConditionFalse && previousReady.Reason == "RunningImagesUnavailable" {
			withinGrace = time.Since(previousReady.LastTransitionTime.Time) < readyGracePeriod
		}

		setReady(&report, metav1.ConditionFalse, "RunningImagesUnavailable", err.Error())
		if !withinGrace {
			report.Status.LastScanTime = metav1.NewTime(r.now())
		}
		if statusErr := r.Status().Update(ctx, &report); statusErr != nil {
			return 0, statusErr
		}
		if withinGrace {
			return rolloutRequeue, nil
		}
		return 0, nil
	}
	if len(images) == 0 {
		report.Status.LastScanTime = metav1.NewTime(r.now())
		setReady(&report, metav1.ConditionFalse, "NoRunningPods", fmt.Sprintf("no running pods found for %s", name))
		return 0, r.Status().Update(ctx, &report)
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
			return 0, statusErr
		}
		return rolloutRequeue, nil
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

	return 0, r.Status().Update(ctx, &report)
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
