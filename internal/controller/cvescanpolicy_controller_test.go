package controller

import (
	"context"
	"errors"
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

	result := runReconcile(t, r)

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

// backdateReadyCondition rewrites a ComponentCveReport's Ready condition's LastTransitionTime,
// simulating "this has been failing for a while" without actually waiting, mirroring the
// equivalent helper in imagepatch_controller_test.go.
func backdateReadyCondition(t *testing.T, c client.Client, name string, age time.Duration) {
	t.Helper()
	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &report); err != nil {
		t.Fatalf("failed to get ComponentCveReport %q: %v", name, err)
	}
	condition := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
	if condition == nil {
		t.Fatalf("ComponentCveReport %q has no Ready condition yet", name)
	}
	condition.LastTransitionTime = metav1.NewTime(time.Now().Add(-age))
	if err := c.Status().Update(context.Background(), &report); err != nil {
		t.Fatalf("backdate Ready condition: %v", err)
	}
}

// A workload that is durably absent from this cluster (an optional default component that was
// never installed) surfaces the same RunningImagesUnavailable error as a momentary flaky read.
// Within readyGracePeriod it must keep retrying on rolloutRequeue without advancing the schedule
// (covered by TestTransientFailuresDoNotAdvanceSchedule); past readyGracePeriod it must stop
// busy-looping and fall back to the normal schedule cadence instead of retrying forever.
func TestRunningImagesUnavailablePastGracePeriodAdvancesSchedule(t *testing.T) {
	scanner := &fakeScanner{prime: true, runningImgErr: errors.New("workload not found")}
	policy := newPolicy()
	r, c := newReconciler(t, scanner, policy)
	r.Clock = func() time.Time { return policy.CreationTimestamp.Time.Add(25 * time.Hour) }

	// First reconcile: within grace, keeps retrying fast without advancing the schedule.
	result := runReconcile(t, r)
	if result.RequeueAfter != rolloutRequeue {
		t.Fatalf("expected a %s retry within the grace period, got %s", rolloutRequeue, result.RequeueAfter)
	}

	backdateReadyCondition(t, c, "rke2-traefik", readyGracePeriod+time.Minute)

	result = runReconcile(t, r)
	if result.RequeueAfter != time.Second {
		t.Fatalf("expected the standard next-component cadence past the grace period, got %s", result.RequeueAfter)
	}

	var report v1alpha1.ComponentCveReport
	if err := c.Get(context.Background(), client.ObjectKey{Name: "rke2-traefik"}, &report); err != nil {
		t.Fatalf("expected a ComponentCveReport to be written: %v", err)
	}
	if report.Status.LastScanTime.IsZero() {
		t.Fatalf("expected LastScanTime to advance once the absence no longer looks transient")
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

			result := runReconcile(t, r)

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
