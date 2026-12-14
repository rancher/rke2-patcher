// Package controller reconciles ImagePatch objects: it applies the requested tag through
// the component's HelmChartConfig, enforcing the same guardrails as the CLI.
//
// The controller keeps no state of its own. The bundled tag is read from the chart RKE2
// embeds in its HelmChart, and the values it manages are marked by an annotation on the
// HelmChartConfig (patcher.rke2.cattle.io/<component>: <RKE2 version>). The controller and
// the CLI are exclusive modes: ImagePatches are blocked while the CLI state holds patches.
package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
	"github.com/rancher/rke2-patcher/internal/clistate"
	"github.com/rancher/rke2-patcher/internal/components"
	"github.com/rancher/rke2-patcher/internal/kube"
	"github.com/rancher/rke2-patcher/internal/patcher"
	"github.com/rancher/rke2-patcher/internal/policy"
	"github.com/rancher/rke2-patcher/internal/registry"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	helmChartConfigNamespace = "kube-system"

	rolloutRequeue = 15 * time.Second
	steadyRequeue  = 10 * time.Minute

	// readyGracePeriod is how long Ready may be continuously False before a reconcile error is
	// reported as Error instead of the softer Reconciling. Kubernetes is a continuously
	// reconciling system; brief failures (an API hiccup, a pod mid-restart) are expected and
	// usually resolve within seconds, so surfacing every one as Error - which also logs a
	// reconciler error and increments the controller's error metric - would alarm anyone
	// watching for real, persistent problems.
	readyGracePeriod = 2 * time.Minute
)

// Operations are the cluster and registry interactions the reconciler needs. They are
// injectable so the reconcile logic can be tested without a cluster.
type Operations struct {
	ClusterVersion       func() (string, error)
	PrimeEnabled         func(chartName string) (bool, error)
	RunningImages        func(component components.Component) ([]kube.PodImageSummary, error)
	ClusterZeroDay       func() (time.Time, error)
	ListTags             func(repository string) ([]string, error)
	BundledChartValues   func(chartName string) (map[string]any, error)
	GetHelmChartConfig   clistate.HelmChartConfigGetter
	ApplyHelmChartConfig clistate.HelmChartConfigApplier
	// LoadCLIState returns the CLI mode state; it must be empty for the controller to act
	LoadCLIState func() (clistate.State, error)
}

// DefaultOperations talks to the real cluster and registry, like the CLI does
func DefaultOperations(stateNamespace string) Operations {
	return Operations{
		ClusterVersion: kube.ClusterVersion,
		PrimeEnabled: func(chartName string) (bool, error) {
			return kube.ChartPrimeEnabled(chartName, helmChartConfigNamespace)
		},
		RunningImages: func(component components.Component) ([]kube.PodImageSummary, error) {
			return kube.ListRunningImages(component.Workload, component.Repository)
		},
		ClusterZeroDay: kube.ClusterZeroDay,
		ListTags: func(repository string) ([]string, error) {
			tags, err := registry.ListTags(repository, 200)
			if err != nil {
				return nil, fmt.Errorf("failed to list tags: %w", err)
			}
			names := make([]string, 0, len(tags))
			for _, tag := range tags {
				names = append(names, tag.Name)
			}
			return policy.OrderTags(names), nil
		},
		BundledChartValues:   kube.BundledChartValues,
		GetHelmChartConfig:   kube.GetHelmChartConfigByIdentity,
		ApplyHelmChartConfig: kube.ApplyHelmChartConfig,
		LoadCLIState: func() (clistate.State, error) {
			s, _, err := clistate.ConfigMapStore{}.Load(stateNamespace)
			return s, err
		},
	}
}

// Reconciler reconciles ImagePatch objects
type Reconciler struct {
	client.Client
	Recorder events.EventRecorder
	Ops      Operations
}

// outcome summarizes one reconcile pass; it drives the Ready, Blocked and Stale conditions
type outcome struct {
	ready   bool
	blocked bool
	stale   bool
	reason  string
	message string
	requeue time.Duration
}

func blocked(reason string, message string, requeue time.Duration) outcome {
	return outcome{blocked: true, reason: reason, message: message, requeue: requeue}
}

// helmChartConfig is the current HelmChartConfig of a component's chart and what it says
// about the component
type helmChartConfig struct {
	content         string
	resourceVersion string
	exists          bool
	// managedOn is the RKE2 version the controller applied its values on; empty if the
	// values (if any) are not managed by the controller
	managedOn string
}

func (h helmChartConfig) managed() bool { return h.managedOn != "" }

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var imgPatch v1alpha1.ImagePatch
	if err := r.Get(ctx, req.NamespacedName, &imgPatch); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	component, resolveErr := components.Resolve(imgPatch.Spec.Component)

	// Use a finalizer to avoid imagePatch being deleted and not HelmChartConfig being cleaned up
	if !imgPatch.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, &imgPatch, component, resolveErr)
	}
	if controllerutil.AddFinalizer(&imgPatch, v1alpha1.Finalizer) {
		if err := r.Update(ctx, &imgPatch); err != nil {
			return ctrl.Result{}, err
		}
	}

	previous := imgPatch.Status.DeepCopy()

	var result outcome
	var reconcileErr error
	if resolveErr != nil {
		// The CRD enum should make this unreachable
		result = blocked("UnsupportedComponent", resolveErr.Error(), 0)
	} else {
		result, reconcileErr = r.reconcilePatch(ctx, &imgPatch, component)
		if reconcileErr != nil {
			result, reconcileErr = r.reconcileErrorOutcome(ctx, previous, reconcileErr)
		}
	}

	if err := r.writeStatus(ctx, &imgPatch, previous, result); err != nil {
		if k8serrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}

	if reconcileErr != nil {
		return ctrl.Result{}, reconcileErr
	}

	return ctrl.Result{RequeueAfter: result.requeue}, nil
}

// runningImagesUnavailableError marks an error as coming from RunningImages, the one read this
// controller expects to flap briefly on its own as pods restart. It exists so
// reconcileErrorOutcome can give it a grace period without doing the same for every other
// reconcilePatch error (a bad RBAC setup, a registry outage, a failed write): those do not
// self-resolve the way "what's currently running" briefly not having an answer does, and
// delaying their Error status would hide a genuine, persistent problem instead of a flap.
type runningImagesUnavailableError struct{ err error }

func (e *runningImagesUnavailableError) Error() string { return e.err.Error() }
func (e *runningImagesUnavailableError) Unwrap() error { return e.err }

// reconcileErrorOutcome decides how to report a reconcilePatch error. Only a
// runningImagesUnavailableError is eligible for a grace period at all; every other error is
// reported as Error immediately, exactly as before this existed. For an eligible error, within
// readyGracePeriod of Ready first going False it reports Reconciling and requeues quickly
// instead of propagating the error: no Error condition, no reconciler-error log line, no
// error-metric increment. Past the grace period, the same failure is reported as the real Error
// it has become.
//
// previous is the status as of the start of this reconcile (before reconcilePatch ran), so its
// Ready condition's LastTransitionTime reflects how long it has been continuously False.
func (r *Reconciler) reconcileErrorOutcome(ctx context.Context, previous *v1alpha1.ImagePatchStatus, reconcileErr error) (outcome, error) {
	var transient *runningImagesUnavailableError
	if !errors.As(reconcileErr, &transient) {
		return outcome{reason: "Error", message: reconcileErr.Error()}, reconcileErr
	}

	withinGrace := true
	if previousReady := meta.FindStatusCondition(previous.Conditions, v1alpha1.ConditionReady); previousReady != nil && previousReady.Status == metav1.ConditionFalse {
		withinGrace = time.Since(previousReady.LastTransitionTime.Time) < readyGracePeriod
	}

	if withinGrace {
		logf.FromContext(ctx).Info("reconcile error within grace period, retrying quietly", "error", reconcileErr.Error())
		return outcome{reason: "Reconciling", message: reconcileErr.Error(), requeue: rolloutRequeue}, nil
	}

	return outcome{reason: "Error", message: reconcileErr.Error()}, reconcileErr
}

// reconcilePatch drives the component towards spec.tag
func (r *Reconciler) reconcilePatch(ctx context.Context, imgPatch *v1alpha1.ImagePatch, component components.Component) (outcome, error) {
	enabled, err := r.Ops.PrimeEnabled(component.HelmChartConfigName)
	if errors.Is(err, kube.ErrHelmChartNotFound) {
		// Not a Prime licensing problem: the component is known, but its chart simply isn't
		// installed under this name on this cluster's topology (e.g. a Canal-specific component on
		// a cluster using standalone Calico instead). Reporting NotPrime here would be misleading.
		return blocked("ComponentChartNotFound", fmt.Sprintf("chart %q not found: %s is not installed on this cluster", component.HelmChartConfigName, component.Name), steadyRequeue), nil
	}
	if err != nil {
		return outcome{}, fmt.Errorf("failed to query HelmChart for prime check: %w", err)
	}
	if !enabled {
		return blocked("NotPrime", "rke2-patcher can only be used in prime RKE2 clusters (prime.enabled must be true)", steadyRequeue), nil
	}

	// The CLI and the controller are exclusive modes
	cliState, err := r.Ops.LoadCLIState()
	if err != nil {
		return outcome{}, err
	}
	if len(cliState.Entries) > 0 {
		names := make([]string, 0, len(cliState.Entries))
		for _, entry := range cliState.Entries {
			names = append(names, components.CLIName(entry.Component))
		}
		sort.Strings(names)
		return blocked("CLIPatchesExist", fmt.Sprintf("patches made with the rke2-patcher CLI exist (%s); revert them with 'rke2-patcher image-reconcile <component>' to use ImagePatch objects", strings.Join(names, ", ")), steadyRequeue), nil
	}

	clusterVersion, err := r.Ops.ClusterVersion()
	if err != nil {
		return outcome{}, fmt.Errorf("failed to resolve cluster version: %w", err)
	}

	chartValues, err := r.Ops.BundledChartValues(component.HelmChartConfigName)
	if err != nil {
		return outcome{}, fmt.Errorf("failed to read the bundled chart values: %w", err)
	}
	baseline, err := patcher.BundledImageTag(component, chartValues)
	if err != nil {
		return blocked("ChartLayoutMismatch", fmt.Sprintf("cannot patch %s safely: %v", component.Name, err), 0), nil
	}
	imgPatch.Status.BaselineTag = baseline

	current, err := r.getHelmChartConfig(component)
	if err != nil {
		return outcome{}, err
	}

	// AutoRevert reverted this spec after an upgrade: keep the bundled image until the spec
	// changes (or the annotation is removed)
	if reverted, found := imgPatch.Annotations[v1alpha1.RevertedGenerationAnnotation]; found {
		if reverted == strconv.FormatInt(imgPatch.Generation, 10) {
			// Finishes a revert interrupted after the marker was written
			if current.managed() {
				if err := r.revert(component, current); err != nil {
					return outcome{}, err
				}
			}
			return r.revertedOutcome(imgPatch, component, clusterVersion, baseline, "")
		}
		if err := r.setRevertedGeneration(ctx, imgPatch, ""); err != nil {
			return outcome{}, err
		}
	}

	// A patch applied on a previous RKE2 version
	if current.managed() && current.managedOn != clusterVersion {
		if imgPatch.Spec.UpgradePolicy != v1alpha1.UpgradePolicyAutoRevert {
			message := fmt.Sprintf("refusing to patch: active patch for component %q from RKE2 %s exists (the cluster now runs %s); delete this ImagePatch to revert it, or set upgradePolicy: AutoRevert", component.Name, current.managedOn, clusterVersion)
			imgPatch.Status.ClusterVersion = current.managedOn
			if !meta.IsStatusConditionTrue(imgPatch.Status.Conditions, v1alpha1.ConditionStale) {
				r.event(imgPatch, corev1.EventTypeWarning, "Stale", "DetectUpgrade", "%s", message)
			}
			return outcome{stale: true, reason: "RKE2Upgraded", message: message}, nil
		}

		appliedTag, found, err := patcher.AppliedImageTag(current.content, component)
		if err != nil {
			return outcome{}, err
		}
		if !found {
			appliedTag = imgPatch.Spec.Tag
		}

		// Mark first: if the revert fails, the next reconcile sees the marker and finishes it
		// instead of applying the old spec again
		if err := r.setRevertedGeneration(ctx, imgPatch, strconv.FormatInt(imgPatch.Generation, 10)); err != nil {
			return outcome{}, err
		}
		if err := r.revert(component, current); err != nil {
			return outcome{}, err
		}
		r.event(imgPatch, corev1.EventTypeNormal, "AutoReverted", "Revert", "reverted the patch to %s applied on %s after the upgrade to %s", appliedTag, current.managedOn, clusterVersion)
		return r.revertedOutcome(imgPatch, component, clusterVersion, baseline,
			fmt.Sprintf("patch to %s applied on %s was reverted after the upgrade to %s", appliedTag, current.managedOn, clusterVersion))
	}

	images, err := r.Ops.RunningImages(component)
	if err != nil {
		return outcome{}, &runningImagesUnavailableError{fmt.Errorf("running image unavailable: %w", err)}
	}
	imgPatch.Status.RunningImages = imageNames(images)

	// Asking for the bundled tag means "no patch"
	if imgPatch.Spec.Tag == baseline {
		if current.managed() {
			if err := r.revert(component, current); err != nil {
				return outcome{}, err
			}
			r.event(imgPatch, corev1.EventTypeNormal, "Reverted", "Revert", "reverted %s to the bundled tag %s", component.Name, baseline)
		}
		imgPatch.Status.AppliedTag = ""
		imgPatch.Status.ClusterVersion = ""
		r.setCondition(imgPatch, v1alpha1.ConditionApplied, metav1.ConditionFalse, "AtBaseline", "spec.tag is the bundled tag; no override is applied")
		return r.rolloutOutcomeFor(imgPatch, images, baseline, "AtBaseline", "component runs its bundled tag"), nil
	}

	generatedContent, generatedValues := patcher.BuildHelmChartConfig(component, imageName(component, images), imgPatch.Spec.Tag)

	present, conflicts, err := patcher.CompareGeneratedValues(current.content, generatedValues)
	if err != nil {
		return outcome{}, err
	}

	// Already applied: only re-check the rules that can change without a new spec, i.e. the
	// bundled tag moving past spec.tag
	if current.managed() && present {
		if err := policy.ValidateAgainstBaseline(component.Name, baseline, imgPatch.Spec.Tag); err != nil {
			if revertErr := r.revert(component, current); revertErr != nil {
				return outcome{}, revertErr
			}
			imgPatch.Status.AppliedTag = ""
			imgPatch.Status.ClusterVersion = ""
			r.setCondition(imgPatch, v1alpha1.ConditionApplied, metav1.ConditionFalse, "Reverted", err.Error())
			r.event(imgPatch, corev1.EventTypeWarning, "Reverted", "Revert", "reverted %s: %v", component.Name, err)
			return violationOutcome(err)
		}
		imgPatch.Status.AppliedTag = imgPatch.Spec.Tag
		imgPatch.Status.ClusterVersion = current.managedOn
		r.setCondition(imgPatch, v1alpha1.ConditionApplied, metav1.ConditionTrue, "Applied", fmt.Sprintf("HelmChartConfig %s/%s sets %s", helmChartConfigNamespace, component.HelmChartConfigName, imgPatch.Spec.Tag))
		return r.rolloutOutcome(imgPatch, images), nil
	}

	// Like the CLI, refuse new patches while any component still holds a patch from a
	// previous RKE2 version
	if stale, err := r.stalePatches(clusterVersion, component.Name); err != nil {
		return outcome{}, err
	} else if len(stale) > 0 {
		message := fmt.Sprintf("refusing to patch: active patch for component %q from RKE2 %s exists; delete its ImagePatch to revert it first", stale[0].component, stale[0].appliedOn)
		if len(stale) > 1 {
			others := make([]string, 0, len(stale)-1)
			for _, patch := range stale[1:] {
				others = append(others, patch.component)
			}
			message += fmt.Sprintf(" (also: %s)", strings.Join(others, ", "))
		}
		return blocked("StalePatchesExist", message, steadyRequeue), nil
	}

	// Like the CLI, no moving back below the previously applied tag. Compare against our own
	// record (status), not whatever is currently live in the HelmChartConfig: if the live
	// value drifted to something newer than spec.tag, that's drift to correct below, not a
	// rollback request, and must not be blocked here.
	if imgPatch.Status.AppliedTag != "" {
		if err := policy.ValidateNotOlderThanCurrent(imgPatch.Status.AppliedTag, imgPatch.Spec.Tag); err != nil {
			return violationOutcome(err)
		}
	}

	tags, err := r.Ops.ListTags(component.Repository)
	if err != nil {
		return outcome{}, err
	}
	if err := policy.ValidateExplicitTarget(component.Name, baseline, imgPatch.Spec.Tag, tags); err != nil {
		return violationOutcome(err)
	}
	if !policy.IsPatchWindowExempt(component.Name) {
		zeroDay, err := r.Ops.ClusterZeroDay()
		if err != nil {
			return outcome{}, err
		}
		if err := policy.ValidatePatchWindow(component.Name, imgPatch.Spec.Tag, zeroDay); err != nil {
			return violationOutcome(err)
		}
	}

	// Image values set by someone else: the CLI asks before overwriting them, the controller
	// cannot ask
	if !current.managed() && len(conflicts) > 0 {
		return blocked("ConflictingOverride", fmt.Sprintf("HelmChartConfig %s/%s already sets %s; remove these values to let the ImagePatch manage them", helmChartConfigNamespace, component.HelmChartConfigName, strings.Join(conflicts, ", ")), 0), nil
	}

	merged, err := patcher.MergeHelmChartConfigWithContent(generatedContent, current.content)
	if err != nil {
		return outcome{}, err
	}
	merged, err = patcher.SetHelmChartConfigAnnotation(merged, v1alpha1.ManagedAnnotation(component.Name), clusterVersion, false)
	if err != nil {
		return outcome{}, err
	}
	if err := r.Ops.ApplyHelmChartConfig(merged, current.resourceVersion); err != nil {
		if k8serrors.IsConflict(err) || k8serrors.IsAlreadyExists(err) {
			return outcome{reason: "Retrying", message: err.Error(), requeue: time.Second}, nil
		}
		return outcome{}, fmt.Errorf("failed to apply HelmChartConfig to cluster: %w", err)
	}

	switch {
	case current.managed() && imgPatch.Status.AppliedTag == imgPatch.Spec.Tag:
		r.event(imgPatch, corev1.EventTypeWarning, "DriftCorrected", "Patch", "HelmChartConfig %s/%s no longer set %s; re-applied it", helmChartConfigNamespace, component.HelmChartConfigName, imgPatch.Spec.Tag)
	default:
		from := baseline
		if current.managed() && imgPatch.Status.AppliedTag != "" {
			from = imgPatch.Status.AppliedTag
		}
		r.event(imgPatch, corev1.EventTypeNormal, "Patched", "Patch", "patched %s from %s to %s", component.Name, from, imgPatch.Spec.Tag)
		logf.FromContext(ctx).Info("patched component", "component", component.Name, "from", from, "to", imgPatch.Spec.Tag)
	}

	imgPatch.Status.AppliedTag = imgPatch.Spec.Tag
	imgPatch.Status.ClusterVersion = clusterVersion
	r.setCondition(imgPatch, v1alpha1.ConditionApplied, metav1.ConditionTrue, "Applied", fmt.Sprintf("HelmChartConfig %s/%s sets %s", helmChartConfigNamespace, component.HelmChartConfigName, imgPatch.Spec.Tag))

	return r.rolloutOutcome(imgPatch, images), nil
}

// revertedOutcome reports an ImagePatch whose spec was reverted after an RKE2 upgrade
// (upgradePolicy AutoRevert): the component runs the newly bundled image until the spec changes
func (r *Reconciler) revertedOutcome(imgPatch *v1alpha1.ImagePatch, component components.Component, clusterVersion string, baseline string, appliedMessage string) (outcome, error) {
	images, err := r.Ops.RunningImages(component)
	if err != nil {
		return outcome{}, &runningImagesUnavailableError{fmt.Errorf("running image unavailable: %w", err)}
	}
	imgPatch.Status.RunningImages = imageNames(images)
	imgPatch.Status.AppliedTag = ""
	imgPatch.Status.ClusterVersion = ""

	// Keep the message written at revert time, which names the versions involved
	applied := meta.FindStatusCondition(imgPatch.Status.Conditions, v1alpha1.ConditionApplied)
	if appliedMessage == "" && applied != nil && applied.Reason == "RevertedAfterUpgrade" {
		appliedMessage = applied.Message
	}
	if appliedMessage == "" {
		appliedMessage = "the patch was reverted after an RKE2 upgrade"
	}
	r.setCondition(imgPatch, v1alpha1.ConditionApplied, metav1.ConditionFalse, "RevertedAfterUpgrade", appliedMessage)
	r.setCondition(imgPatch, v1alpha1.ConditionRolledOut, metav1.ConditionFalse, "NotApplied", "")

	return outcome{
		reason:  "RevertedAfterUpgrade",
		message: fmt.Sprintf("component runs the tag bundled with %s (%s); set a new spec.tag to patch again", clusterVersion, baseline),
	}, nil
}

// setRevertedGeneration sets (or, with an empty value, removes) the reverted-generation
// annotation on the ImagePatch, keeping the status computed so far in this reconcile
func (r *Reconciler) setRevertedGeneration(ctx context.Context, imgPatch *v1alpha1.ImagePatch, value string) error {
	status := imgPatch.Status.DeepCopy()
	if value == "" {
		delete(imgPatch.Annotations, v1alpha1.RevertedGenerationAnnotation)
	} else {
		if imgPatch.Annotations == nil {
			imgPatch.Annotations = map[string]string{}
		}
		imgPatch.Annotations[v1alpha1.RevertedGenerationAnnotation] = value
	}
	if err := r.Update(ctx, imgPatch); err != nil {
		return fmt.Errorf("failed to update the ImagePatch annotations: %w", err)
	}
	imgPatch.Status = *status
	return nil
}

func (r *Reconciler) getHelmChartConfig(component components.Component) (helmChartConfig, error) {
	existing, err := r.Ops.GetHelmChartConfig(component.HelmChartConfigName, helmChartConfigNamespace)
	if err != nil {
		return helmChartConfig{}, err
	}
	if existing == nil {
		return helmChartConfig{}, nil
	}

	// Check whether rke2-patcher owns this HelmChartConfig
	managedOn, _, err := patcher.HelmChartConfigAnnotation(existing.Content, v1alpha1.ManagedAnnotation(component.Name))
	if err != nil {
		return helmChartConfig{}, err
	}
	return helmChartConfig{content: existing.Content, resourceVersion: existing.ResourceVersion, exists: true, managedOn: managedOn}, nil
}

// revert strips the component's patcher values and annotation from its HelmChartConfig.
// The keys depend only on the component, so the values are regenerated, not stored.
func (r *Reconciler) revert(component components.Component, current helmChartConfig) error {
	if !current.exists {
		return nil
	}

	// component.Repository is passed as both imageName and componentRepository: unlike the
	// patch path, there is no running pod image to strip a registry prefix from here, so the
	// canonical repository is the only sensible value for either argument.
	_, values := patcher.BuildHelmChartConfig(component, component.Repository, "revert")
	reverted, err := patcher.SubtractPatcherValuesContent(current.content, values)
	if err != nil {
		return fmt.Errorf("failed to strip patcher values: %w", err)
	}
	reverted, err = patcher.SetHelmChartConfigAnnotation(reverted, v1alpha1.ManagedAnnotation(component.Name), "", true)
	if err != nil {
		return err
	}
	if err := r.Ops.ApplyHelmChartConfig(reverted, current.resourceVersion); err != nil {
		return fmt.Errorf("failed to apply reverted HelmChartConfig: %w", err)
	}
	return nil
}

type stalePatch struct {
	component string
	appliedOn string
}

// stalePatches lists the other components whose managed values were applied on another RKE2 version
func (r *Reconciler) stalePatches(clusterVersion string, except string) ([]stalePatch, error) {
	var stale []stalePatch
	for _, name := range components.Supported() {
		if name == except {
			continue
		}
		component, err := components.Resolve(name)
		if err != nil {
			return nil, err
		}
		current, err := r.getHelmChartConfig(component)
		if err != nil {
			return nil, err
		}
		if current.managed() && current.managedOn != clusterVersion {
			stale = append(stale, stalePatch{component: name, appliedOn: current.managedOn})
		}
	}
	return stale, nil
}

// rolloutOutcome reports whether every pod of the component runs spec.tag
func (r *Reconciler) rolloutOutcome(imgPatch *v1alpha1.ImagePatch, images []kube.PodImageSummary) outcome {
	return r.rolloutOutcomeFor(imgPatch, images, imgPatch.Spec.Tag, "Patched", fmt.Sprintf("component runs %s", imgPatch.Spec.Tag))
}

// rolloutOutcomeFor reports whether every pod of the component runs wantTag, setting
// RolledOut accordingly. readyReason/readyMessage are only used once fully rolled out, so a
// caller is never Ready before the pods actually catch up - including reverting to the
// bundled tag, which is as much a rollout as applying a patch is.
func (r *Reconciler) rolloutOutcomeFor(imgPatch *v1alpha1.ImagePatch, images []kube.PodImageSummary, wantTag string, readyReason string, readyMessage string) outcome {
	rolledOut := len(images) > 0
	for _, image := range images {
		if _, tag := kube.SplitImage(image.Image); tag != wantTag {
			rolledOut = false
		}
	}

	if !rolledOut {
		r.setCondition(imgPatch, v1alpha1.ConditionRolledOut, metav1.ConditionFalse, "RolloutInProgress", fmt.Sprintf("running: %s", strings.Join(imageNames(images), ", ")))
		return outcome{reason: "RolloutInProgress", message: fmt.Sprintf("waiting for all pods to run %s", wantTag), requeue: rolloutRequeue}
	}

	r.setCondition(imgPatch, v1alpha1.ConditionRolledOut, metav1.ConditionTrue, "RolledOut", fmt.Sprintf("all pods run %s", wantTag))
	return outcome{ready: true, reason: readyReason, message: readyMessage, requeue: steadyRequeue}
}

// finalize reverts the component's values, but only if the controller manages them
func (r *Reconciler) finalize(ctx context.Context, imgPatch *v1alpha1.ImagePatch, component components.Component, resolveErr error) error {
	if !controllerutil.ContainsFinalizer(imgPatch, v1alpha1.Finalizer) {
		return nil
	}

	if resolveErr == nil {
		current, err := r.getHelmChartConfig(component)
		if err != nil {
			return err
		}
		if current.managed() {
			if err := r.revert(component, current); err != nil {
				return err
			}
			r.event(imgPatch, corev1.EventTypeNormal, "Reverted", "Revert", "reverted %s to its bundled image", component.Name)
		}
	}

	controllerutil.RemoveFinalizer(imgPatch, v1alpha1.Finalizer)
	return r.Update(ctx, imgPatch)
}

func (r *Reconciler) writeStatus(ctx context.Context, imgPatch *v1alpha1.ImagePatch, previous *v1alpha1.ImagePatchStatus, result outcome) error {
	blockedStatus, blockedReason, blockedMessage := metav1.ConditionFalse, "NotBlocked", ""
	if result.blocked {
		blockedStatus, blockedReason, blockedMessage = metav1.ConditionTrue, result.reason, result.message
	}
	r.setCondition(imgPatch, v1alpha1.ConditionBlocked, blockedStatus, blockedReason, blockedMessage)

	staleStatus, staleReason, staleMessage := metav1.ConditionFalse, "Current", ""
	if result.stale {
		staleStatus, staleReason, staleMessage = metav1.ConditionTrue, result.reason, result.message
	}
	r.setCondition(imgPatch, v1alpha1.ConditionStale, staleStatus, staleReason, staleMessage)

	readyStatus := metav1.ConditionFalse
	if result.ready {
		readyStatus = metav1.ConditionTrue
	}
	r.setCondition(imgPatch, v1alpha1.ConditionReady, readyStatus, result.reason, result.message)

	imgPatch.Status.ObservedGeneration = imgPatch.Generation

	if equality.Semantic.DeepEqual(*previous, imgPatch.Status) {
		return nil
	}
	return r.Status().Update(ctx, imgPatch)
}

func (r *Reconciler) setCondition(imgPatch *v1alpha1.ImagePatch, conditionType string, status metav1.ConditionStatus, reason string, message string) {
	meta.SetStatusCondition(&imgPatch.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: imgPatch.Generation,
	})
}

func (r *Reconciler) event(imgPatch *v1alpha1.ImagePatch, eventType string, reason string, action string, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(imgPatch, nil, eventType, reason, action, note, args...)
}

func violationOutcome(err error) (outcome, error) {
	var violation *policy.Violation
	if errors.As(err, &violation) {
		return blocked(violation.Reason, violation.Message, steadyRequeue), nil
	}
	return outcome{}, err
}

// imageName keeps the registry path of the running image, like the CLI does
func imageName(component components.Component, images []kube.PodImageSummary) string {
	if len(images) > 0 {
		name, _ := kube.SplitImage(images[0].Image)
		return name
	}
	return component.Repository
}

func imageNames(images []kube.PodImageSummary) []string {
	names := make([]string, 0, len(images))
	for _, image := range images {
		names = append(names, image.Image)
	}
	return names
}
