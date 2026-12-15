package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
	"github.com/rancher/rke2-patcher/internal/components"
	"github.com/rancher/rke2-patcher/internal/cve"
	"github.com/rancher/rke2-patcher/internal/kube"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const scannedImage = "rancher/hardened-traefik"
const scannedTag = "v3.3.4-build20260801"

// fakeScanner is an in-memory prime/running-image/scanner stub, mirroring fakeCluster's role in
// imagepatch_controller_test.go but scoped to what the CVE scan reconciler needs.
type fakeScanner struct {
	prime           bool
	primeErr        error
	images          []string
	runningImgErr   error
	cves            cve.ResultCVEs
	scanErr         error
	scannedImageRef string
}

func (f *fakeScanner) ops() CveScanOperations {
	return CveScanOperations{
		PrimeEnabled: func(string) (bool, error) {
			if f.primeErr != nil {
				return false, f.primeErr
			}
			return f.prime, nil
		},
		RunningImages: func(components.Component) ([]kube.PodImageSummary, error) {
			if f.runningImgErr != nil {
				return nil, f.runningImgErr
			}
			summaries := make([]kube.PodImageSummary, 0, len(f.images))
			for _, image := range f.images {
				summaries = append(summaries, kube.PodImageSummary{Image: image, Count: 1})
			}
			return summaries, nil
		},
		ScanImage: func(image string) (cve.ResultCVEs, error) {
			f.scannedImageRef = image
			if f.scanErr != nil {
				return cve.ResultCVEs{}, f.scanErr
			}
			return f.cves, nil
		},
	}
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to build scheme: %v", err)
	}
	return scheme
}

func newReconciler(t *testing.T, scanner *fakeScanner, objects ...client.Object) (*CveScanReconciler, client.Client) {
	t.Helper()
	fakeClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.ComponentCveReport{}).
		Build()

	return &CveScanReconciler{
		Client: fakeClient,
		Ops:    scanner.ops(),
	}, fakeClient
}

func runReconcile(t *testing.T, r *CveScanReconciler) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: v1alpha1.CveScanPolicyName}})
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	return result
}

// runAttemptThenIdle runs the Reconcile that attempts a component (which always moves on after
// 1s, never sleeping a backoff on behalf of one component) and returns the next Reconcile's
// result, where nothing is eligible and the backoff shows up as the wait.
func runAttemptThenIdle(t *testing.T, r *CveScanReconciler) ctrl.Result {
	t.Helper()
	if attempt := runReconcile(t, r); attempt.RequeueAfter != time.Second {
		t.Fatalf("expected the attempt to move on after 1s, got %s", attempt.RequeueAfter)
	}
	return runReconcile(t, r)
}

func newPolicy(opts ...func(*v1alpha1.CveScanPolicy)) *v1alpha1.CveScanPolicy {
	policy := &v1alpha1.CveScanPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:              v1alpha1.CveScanPolicyName,
			CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		},
		Spec: v1alpha1.CveScanPolicySpec{
			Components: []string{"rke2-traefik"},
			Schedule:   "0 0 * * *",
		},
	}
	for _, opt := range opts {
		opt(policy)
	}
	return policy
}

// A component never scanned before is due only after one full Schedule interval from the
// policy's creation, not immediately - the CronJob-style first-scan behavior the ADR settled on.
func TestFirstScanWaitsForFullInterval(t *testing.T) {
	scanner := &fakeScanner{prime: true, images: []string{scannedImage + ":" + scannedTag}}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(time.Hour) }

	runReconcile(t, r)

	var report v1alpha1.ComponentCveReport
	err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report)
	if err == nil {
		t.Fatalf("expected no ComponentCveReport before the first full schedule interval, got %+v", report.Status)
	}
	if scanner.scannedImageRef != "" {
		t.Fatalf("expected no scan to have run, but image %q was scanned", scanner.scannedImageRef)
	}
}

func TestScansOnceIntervalElapsed(t *testing.T) {
	scanner := &fakeScanner{
		prime:  true,
		images: []string{scannedImage + ":" + scannedTag},
		cves:   cve.ResultCVEs{CVEs: []cve.Vulnerability{{ID: "CVE-2026-1", Severity: "CRITICAL"}, {ID: "CVE-2026-2", Severity: "HIGH"}}},
	}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	runReconcile(t, r)

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	if report.Status.ScannedImage != scannedImage || report.Status.ScannedTag != scannedTag {
		t.Fatalf("unexpected scanned image/tag: %+v", report.Status)
	}
	if report.Status.CriticalCount != 1 || report.Status.HighCount != 1 {
		t.Fatalf("unexpected severity counts: %+v", report.Status)
	}
	ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		t.Fatalf("expected Ready=True, got %+v", ready)
	}
}

// A non-prime cluster blocks the scan (NotPrime), consistent with every other command/controller
// path in this repo gating on global.prime.enabled.
func TestNonPrimeBlocksScan(t *testing.T) {
	scanner := &fakeScanner{prime: false, images: []string{scannedImage + ":" + scannedTag}}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	runReconcile(t, r)

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written even when blocked: %v", err)
	}
	ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "NotPrime" {
		t.Fatalf("expected Ready=False/NotPrime, got %+v", ready)
	}
	if scanner.scannedImageRef != "" {
		t.Fatalf("expected no scan to have run on a non-prime cluster")
	}
}

// NotPrime must not advance LastScanTime - doing so would strand the component until the next
// cron fire (possibly a full day away) once the cluster does become prime - but it also must not
// retry on rolloutRequeue's fast cadence, which would busy-loop a cluster that is never going to
// be prime. It gets its own, slower steadyRequeue cadence instead.
func TestNotPrimeDoesNotAdvanceScheduleAndUsesSteadyRequeue(t *testing.T) {
	scanner := &fakeScanner{prime: false, images: []string{scannedImage + ":" + scannedTag}}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	result := runAttemptThenIdle(t, r)

	if result.RequeueAfter != steadyRequeue {
		t.Fatalf("expected a %s requeue for a not-prime cluster, got %s", steadyRequeue, result.RequeueAfter)
	}

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	if !report.Status.LastScanTime.IsZero() {
		t.Fatalf("expected LastScanTime to stay unset while not prime, got %v", report.Status.LastScanTime)
	}
}

// A component whose workload is absent (e.g. ingress-nginx on a traefik cluster) is a durable
// state, not a flaky read: it must not advance LastScanTime and must not be polled every
// rolloutRequeue forever.
func TestAbsentWorkloadUsesSteadyRequeueAndDoesNotAdvanceLastScanTime(t *testing.T) {
	for name, runningImgErr := range map[string]error{
		"sentinel":      fmt.Errorf("%w for repository %q", kube.ErrNoRunningImage, scannedImage),
		"empty summary": nil,
	} {
		t.Run(name, func(t *testing.T) {
			scanner := &fakeScanner{prime: true, runningImgErr: runningImgErr}
			policy := newPolicy()
			r, c := newReconciler(t, scanner, policy)
			r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

			result := runAttemptThenIdle(t, r)
			if result.RequeueAfter != steadyRequeue {
				t.Fatalf("expected a %s requeue, got %s", steadyRequeue, result.RequeueAfter)
			}

			var report v1alpha1.ComponentCveReport
			if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
				t.Fatalf("expected a ComponentCveReport to be written: %v", err)
			}
			if !report.Status.LastScanTime.IsZero() {
				t.Fatalf("expected LastScanTime to stay unset, got %v", report.Status.LastScanTime)
			}
			ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
			if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "NoRunningPods" {
				t.Fatalf("expected Ready=False/NoRunningPods, got %+v", ready)
			}
		})
	}
}

// A component whose chart simply isn't installed on this topology (e.g. Canal on a standalone-Calico
// cluster) is not a Prime problem and must not be reported as NotPrime.
func TestChartNotFoundIsReportedDistinctFromNotPrime(t *testing.T) {
	scanner := &fakeScanner{primeErr: kube.ErrHelmChartNotFound}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	result := runAttemptThenIdle(t, r)
	if result.RequeueAfter != steadyRequeue {
		t.Fatalf("expected a %s requeue, got %s", steadyRequeue, result.RequeueAfter)
	}

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	if !report.Status.LastScanTime.IsZero() {
		t.Fatalf("expected LastScanTime to stay unset, got %v", report.Status.LastScanTime)
	}
	ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "ComponentChartNotFound" {
		t.Fatalf("expected Ready=False/ComponentChartNotFound, got %+v", ready)
	}
}

// Going NotPrime after a previous successful scan must not wipe that scan's results: no new scan
// happened, so the last real observation should stay visible (just marked Ready=False/NotPrime),
// rather than being cleared to "0 findings" - which would look like a clean scan, not missing data.
func TestNotPrimePreservesPreviousScanResults(t *testing.T) {
	existing := &v1alpha1.ComponentCveReport{
		ObjectMeta: metav1.ObjectMeta{Name: "rke2-traefik"},
		Status: v1alpha1.ComponentCveReportStatus{
			Component:     "rke2-traefik",
			ScannedImage:  scannedImage,
			ScannedTag:    scannedTag,
			Findings:      []v1alpha1.Finding{{ID: "CVE-2026-0", Severity: "CRITICAL"}},
			CriticalCount: 1,
			LastScanTime:  metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		},
	}
	scanner := &fakeScanner{prime: false, images: []string{scannedImage + ":" + scannedTag}}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy, existing)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	runReconcile(t, r)

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	if report.Status.ScannedImage != scannedImage || report.Status.ScannedTag != scannedTag {
		t.Fatalf("expected the previous scan's image identity to be preserved, got %+v", report.Status)
	}
	if len(report.Status.Findings) != 1 || report.Status.CriticalCount != 1 {
		t.Fatalf("expected the previous scan's findings to be preserved, got %+v", report.Status)
	}
	if !report.Status.LastScanTime.Time.Equal(existing.Status.LastScanTime.Time) {
		t.Fatalf("expected LastScanTime to stay at the previous scan's time, got %v", report.Status.LastScanTime)
	}
	ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "NotPrime" {
		t.Fatalf("expected Ready=False/NotPrime, got %+v", ready)
	}
}

// A workload that is durably absent from this cluster (an optional default component that was
// never installed) surfaces the same RunningImagesUnavailable error as a momentary flaky read, and
// kube.ListRunningImages does not distinguish the two. LastScanTime must never advance for it, no
// matter how many times it is retried - advancing it would make its stale Findings (if any) look
// freshly observed. LastAttemptTime, in contrast, must advance every time: it is what lets
// nextDueComponent give other due components a fair turn instead of starving on this one forever
// (covered by TestPersistentFailureDoesNotStarveOtherDueComponents).
func TestRunningImagesUnavailableNeverAdvancesLastScanTime(t *testing.T) {
	scanner := &fakeScanner{prime: true, runningImgErr: errors.New("workload not found")}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	tick := 0
	r.Clock = func() time.Time {
		return policy.CreationTimestamp.Time.Add(25*time.Hour + time.Duration(tick)*(rolloutRequeue+time.Second))
	}

	var lastAttempt metav1.Time
	for i := 0; i < 5; i++ {
		tick = i
		if result := runReconcile(t, r); result.RequeueAfter != time.Second {
			t.Fatalf("attempt %d: expected to move on after 1s, got %s", i, result.RequeueAfter)
		}

		var report v1alpha1.ComponentCveReport
		if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
			t.Fatalf("attempt %d: expected a ComponentCveReport to be written: %v", i, err)
		}
		if !report.Status.LastScanTime.IsZero() {
			t.Fatalf("attempt %d: expected LastScanTime to never advance, got %v", i, report.Status.LastScanTime)
		}
		if !report.Status.LastAttemptTime.Time.After(lastAttempt.Time) {
			t.Fatalf("attempt %d: expected LastAttemptTime to advance each attempt, got %v (previous %v)", i, report.Status.LastAttemptTime, lastAttempt)
		}
		lastAttempt = report.Status.LastAttemptTime
	}
}

// A rollout in progress can have pods running two distinct images at once. Scanning only the
// majority image here would silently miss a real vulnerability on the other one while still
// reporting Ready=True, so this must be treated the same as any other not-yet-stable state: no
// scan, no schedule consumed, retry shortly.
func TestMultipleRunningImagesDoesNotScanAndRetries(t *testing.T) {
	scanner := &fakeScanner{prime: true, images: []string{scannedImage + ":" + scannedTag, scannedImage + ":v3.3.5-build20260901"}}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	result := runAttemptThenIdle(t, r)
	if result.RequeueAfter != rolloutRequeue {
		t.Fatalf("expected a %s retry, got %s", rolloutRequeue, result.RequeueAfter)
	}
	if scanner.scannedImageRef != "" {
		t.Fatalf("expected no image to be scanned while multiple images are running, got %q", scanner.scannedImageRef)
	}

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	if !report.Status.LastScanTime.IsZero() {
		t.Fatalf("expected LastScanTime to stay zero while multiple images are running, got %v", report.Status.LastScanTime)
	}
	ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "RolloutInProgress" {
		t.Fatalf("expected Ready=False/RolloutInProgress, got %+v", ready)
	}
}

// A persistently failing component must not starve other due components: nextDueComponent must
// keep giving the healthy one a turn, picking the least-recently-attempted due component rather
// than always the first in sort order.
func TestPersistentFailureDoesNotStarveOtherDueComponents(t *testing.T) {
	const failingComponent = "rke2-coredns" // sorts before rke2-traefik
	const healthyComponent = "rke2-traefik"

	ops := CveScanOperations{
		PrimeEnabled: func(string) (bool, error) { return true, nil },
		ScanImage: func(image string) (cve.ResultCVEs, error) {
			return cve.ResultCVEs{}, nil
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithStatusSubresource(&v1alpha1.ComponentCveReport{}).
		Build()

	policy := newPolicy(func(p *v1alpha1.CveScanPolicy) {
		p.Spec.Components = []string{healthyComponent, failingComponent}
	})
	if err := fakeClient.Create(context.Background(), policy); err != nil {
		t.Fatalf("failed to create policy: %v", err)
	}

	// RunningImages fails only for the failing component, so it never advances LastScanTime and
	// stays due forever; the healthy component should still get scanned despite that.
	ops.RunningImages = func(component components.Component) ([]kube.PodImageSummary, error) {
		if component.Name == failingComponent {
			return nil, errors.New("workload not found")
		}
		return []kube.PodImageSummary{{Image: scannedImage + ":" + scannedTag, Count: 1}}, nil
	}

	r := &CveScanReconciler{Client: fakeClient, Ops: ops}
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	for i := 0; i < 5; i++ {
		runReconcile(t, r)

		var healthyReport v1alpha1.ComponentCveReport
		if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: healthyComponent}, &healthyReport); err == nil &&
			!healthyReport.Status.LastScanTime.IsZero() {
			return // the healthy component got its turn and was scanned - starvation did not happen
		}
	}
	t.Fatalf("expected %q to be scanned within a few reconciles despite %q persistently failing", healthyComponent, failingComponent)
}

// One absent component must not stall the scan loop: the policy is a singleton with a single
// worker, so sleeping the absent component's backoff inside Reconcile would delay every other due
// component by that long. The next Reconcile must scan the healthy one immediately, and the absent
// one must not be attempted again before its own backoff expires (no hot loop).
func TestAbsentComponentDoesNotStallOtherComponents(t *testing.T) {
	const absentComponent = "rke2-coredns" // sorts first, so it is attempted first
	const healthyComponent = "rke2-traefik"

	absentAttempts := 0
	ops := CveScanOperations{
		PrimeEnabled: func(string) (bool, error) { return true, nil },
		RunningImages: func(component components.Component) ([]kube.PodImageSummary, error) {
			if component.Name == absentComponent {
				absentAttempts++
				return nil, fmt.Errorf("%w for repository %q", kube.ErrNoRunningImage, component.Repository)
			}
			return []kube.PodImageSummary{{Image: scannedImage + ":" + scannedTag, Count: 1}}, nil
		},
		ScanImage: func(string) (cve.ResultCVEs, error) { return cve.ResultCVEs{}, nil },
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithStatusSubresource(&v1alpha1.ComponentCveReport{}).
		Build()
	policy := newPolicy(func(p *v1alpha1.CveScanPolicy) {
		p.Spec.Components = []string{healthyComponent, absentComponent}
	})
	if err := fakeClient.Create(context.Background(), policy); err != nil {
		t.Fatalf("failed to create policy: %v", err)
	}
	r := &CveScanReconciler{Client: fakeClient, Ops: ops}
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	// 1st Reconcile attempts the absent component and moves on after 1s, not after its backoff
	if result := runReconcile(t, r); result.RequeueAfter != time.Second {
		t.Fatalf("expected to move on after 1s, got %s", result.RequeueAfter)
	}
	// 2nd Reconcile scans the healthy component straight away
	if result := runReconcile(t, r); result.RequeueAfter != time.Second {
		t.Fatalf("expected to move on after 1s, got %s", result.RequeueAfter)
	}
	var healthy v1alpha1.ComponentCveReport
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: healthyComponent}, &healthy); err != nil || healthy.Status.LastScanTime.IsZero() {
		t.Fatalf("expected %q to be scanned right after the absent component, got err=%v report=%+v", healthyComponent, err, healthy.Status)
	}

	// Nothing is eligible now: the wait is the absent component's backoff, and it is not retried
	// before then however many times Reconcile runs.
	for i := 0; i < 20; i++ {
		if result := runReconcile(t, r); result.RequeueAfter != steadyRequeue {
			t.Fatalf("expected to wait the %s backoff, got %s", steadyRequeue, result.RequeueAfter)
		}
	}
	if absentAttempts != 1 {
		t.Fatalf("expected the absent component to be attempted once within its backoff, got %d", absentAttempts)
	}

	// Once the backoff has expired it is attempted again
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25*time.Hour + steadyRequeue + time.Second) }
	runReconcile(t, r)
	if absentAttempts != 2 {
		t.Fatalf("expected the absent component to be retried after its backoff, got %d attempts", absentAttempts)
	}
}

// A scan failure must not leave the report's ScannedImage/ScannedTag pointing at the new,
// never-actually-scanned image while Findings and LastScanTime still describe a different,
// previous successful scan.
func TestScanFailureDoesNotOverwritePreviousImageIdentity(t *testing.T) {
	const previousImage = "rancher/hardened-traefik"
	const previousTag = "v3.3.3-build20260601"
	existing := &v1alpha1.ComponentCveReport{
		ObjectMeta: metav1.ObjectMeta{Name: "rke2-traefik"},
		Status: v1alpha1.ComponentCveReportStatus{
			Component:     "rke2-traefik",
			ScannedImage:  previousImage,
			ScannedTag:    previousTag,
			Findings:      []v1alpha1.Finding{{ID: "CVE-2026-0", Severity: "HIGH"}},
			CriticalCount: 0,
			HighCount:     1,
			LastScanTime:  metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		},
	}
	scanner := &fakeScanner{
		prime:   true,
		images:  []string{scannedImage + ":" + scannedTag},
		scanErr: errors.New("registry pull failed"),
	}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy, existing)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	runReconcile(t, r)

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	if report.Status.ScannedImage != previousImage || report.Status.ScannedTag != previousTag {
		t.Fatalf("expected the previous scan's image identity to be preserved on failure, got %+v", report.Status)
	}
	if len(report.Status.Findings) != 1 || report.Status.HighCount != 1 {
		t.Fatalf("expected the previous scan's findings to be preserved on failure, got %+v", report.Status)
	}
	ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "ScanFailed" {
		t.Fatalf("expected Ready=False/ScanFailed, got %+v", ready)
	}
}

// Suspend just skips scanning; it does not touch existing reports.
func TestSuspendSkipsScanning(t *testing.T) {
	scanner := &fakeScanner{prime: true, images: []string{scannedImage + ":" + scannedTag}}
	policy := newPolicy(func(p *v1alpha1.CveScanPolicy) { p.Spec.Suspend = true })
	r, _ := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	runReconcile(t, r)

	if scanner.scannedImageRef != "" {
		t.Fatalf("expected no scan to have run while suspended")
	}
}

// Removing a component from spec.components deletes its now-unmanaged ComponentCveReport, but
// deleting the policy itself must not cascade: reports are not owner-referenced to it.
func TestOrphanReportIsDeletedWhenComponentRemoved(t *testing.T) {
	scanner := &fakeScanner{prime: true, images: []string{scannedImage + ":" + scannedTag}}
	policy := newPolicy(func(p *v1alpha1.CveScanPolicy) { p.Spec.Components = []string{"rke2-coredns"} })
	existing := &v1alpha1.ComponentCveReport{ObjectMeta: metav1.ObjectMeta{Name: "rke2-traefik"}}
	r, c := newReconciler(t, scanner, policy, existing)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	runReconcile(t, r)

	var report v1alpha1.ComponentCveReport
	err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report)
	if err == nil {
		t.Fatalf("expected the orphaned ComponentCveReport to be deleted")
	}
}

// A singleton CveScanPolicy with any other name is ignored by the controller - the CRD's
// XValidation rule should make this unreachable in practice, but the reconciler defends anyway.
func TestIgnoresNonDefaultPolicyName(t *testing.T) {
	scanner := &fakeScanner{prime: true, images: []string{scannedImage + ":" + scannedTag}}
	r, _ := newReconciler(t, scanner)

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "not-default"}})
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if result.RequeueAfter != 0 || result.Requeue {
		t.Fatalf("expected a no-op result, got %+v", result)
	}
	if scanner.scannedImageRef != "" {
		t.Fatalf("expected no scan to have run")
	}
}

func TestInvalidScheduleIsNotFatal(t *testing.T) {
	scanner := &fakeScanner{prime: true, images: []string{scannedImage + ":" + scannedTag}}
	policy := newPolicy(func(p *v1alpha1.CveScanPolicy) { p.Spec.Schedule = "not a cron expression" })
	r, _ := newReconciler(t, scanner, policy)

	result := runReconcile(t, r)
	if result.RequeueAfter <= 0 {
		t.Fatalf("expected a requeue after an invalid schedule, got %+v", result)
	}
	if scanner.scannedImageRef != "" {
		t.Fatalf("expected no scan to have run with an invalid schedule")
	}
}

func TestRunningImagesUnavailableDoesNotFailReconcile(t *testing.T) {
	scanner := &fakeScanner{prime: true, runningImgErr: errors.New("transient read error")}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	runReconcile(t, r)

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "RunningImagesUnavailable" {
		t.Fatalf("expected Ready=False/RunningImagesUnavailable, got %+v", ready)
	}
}

// Transient failures (a flaky RunningImages read, a failed scan) must not advance LastScanTime:
// doing so would strand the component until the next cron fire - possibly a full day away - over
// what might be a momentary blip. Reconcile must also retry soon rather than wait that long.
func TestTransientFailuresDoNotAdvanceSchedule(t *testing.T) {
	for _, tt := range []struct {
		name    string
		scanner *fakeScanner
	}{
		{name: "running images unavailable", scanner: &fakeScanner{prime: true, runningImgErr: errors.New("transient read error")}},
		{name: "scan failed", scanner: &fakeScanner{prime: true, images: []string{scannedImage + ":" + scannedTag}, scanErr: errors.New("registry pull failed")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := newPolicy()
			r, c := newReconciler(t, tt.scanner, policy)
			r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

			result := runAttemptThenIdle(t, r)

			if result.RequeueAfter != rolloutRequeue {
				t.Fatalf("expected a %s retry after a transient failure, got requeue after %s", rolloutRequeue, result.RequeueAfter)
			}

			var report v1alpha1.ComponentCveReport
			if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
				t.Fatalf("expected a ComponentCveReport to be written: %v", err)
			}
			if !report.Status.LastScanTime.IsZero() {
				t.Fatalf("expected LastScanTime to stay unset after a transient failure, got %v", report.Status.LastScanTime)
			}
		})
	}
}

// A digest-pinned running image must be scanned using its exact reference. kube.SplitImage
// returns a bare "sha256:<digest>" for display purposes; reconstructing "repo:sha256:<digest>"
// from that (joining with ":" instead of "@") is not a valid, scannable image reference.
func TestScanUsesDigestPinnedImageReferenceVerbatim(t *testing.T) {
	const digestImage = scannedImage + "@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	scanner := &fakeScanner{prime: true, images: []string{digestImage}}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	runReconcile(t, r)

	if scanner.scannedImageRef != digestImage {
		t.Fatalf("expected the scanner to receive the original digest reference %q, got %q", digestImage, scanner.scannedImageRef)
	}

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	if report.Status.ScannedImage != scannedImage {
		t.Fatalf("unexpected scanned image: %q", report.Status.ScannedImage)
	}
	if report.Status.ScannedTag != "sha256:1111111111111111111111111111111111111111111111111111111111111111" {
		t.Fatalf("unexpected scanned tag/digest: %q", report.Status.ScannedTag)
	}
}

// Schedule evaluation must be anchored to UTC regardless of the controller pod's local timezone -
// cron.ParseStandard defaults to time.Local, which would otherwise make "0 12 * * *" fire at a
// different wall-clock time depending on where the pod happens to run.
func TestParseScheduleUTCIgnoresPodLocalTimezone(t *testing.T) {
	originalLocal := time.Local
	t.Cleanup(func() { time.Local = originalLocal })

	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("IANA tzdata not available in this environment: %v", err)
	}
	time.Local = loc

	schedule, err := parseScheduleUTC("0 12 * * *")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	next := schedule.Next(from).UTC()
	if next.Hour() != 12 || next.Minute() != 0 {
		t.Fatalf("expected the next fire at 12:00 UTC regardless of the pod's local timezone, got %v", next)
	}
}
