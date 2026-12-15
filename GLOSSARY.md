# Glossary

Terms used across this repo's code, docs, and discussions, grouped by area. Each entry points
at where the concept actually lives, so it stays checkable against the code rather than this
file's memory of it.

## Core concepts

- **Component**: one of the RKE2-packaged workloads `rke2-patcher` can patch (`rke2-traefik`,
  `rke2-coredns`, `rke2-canal-calico`, etc.). The full list, each one's image repository,
  `HelmChartConfig` name, and workload (kind/namespace/name) live in the registry in
  `internal/components/components.go`.
- **Prime cluster**: an RKE2 cluster running with `prime: true`. `rke2-patcher` only works
  there; every command checks the component's `HelmChart` for `global.prime.enabled`.
- **Bundled / baseline tag**: the image tag RKE2 ships for a component in the current release,
  read live from the chart RKE2 embeds in the `HelmChart` (`spec.chartContent`). This is never
  stored - it always reflects whatever the cluster actually bundles right now.
- **Applied tag**: the tag a patch (CLI or controller) has actually written into the component's
  `HelmChartConfig`.
- **Patch window**: the 45-day limit (from the RKE2 release date) within which a tag can be
  applied via `image-patch` or an `ImagePatch`. `rke2-ingress-nginx` is exempt. Enforced in
  `internal/policy`.
- **HelmChart** / **HelmChartConfig**: Kubernetes custom resources from `helm-controller`
  (`helm.cattle.io/v1`). RKE2 creates and manages the `HelmChart` for each packaged component
  (embedding its chart and default values); `rke2-patcher` only ever writes to the
  **HelmChartConfig**, which overlays specific values on top (here, just the image
  repository/tag) without touching anything else on the object.
- **Airgap**: running `rke2-patcher` against a mirrored internal registry with no direct
  internet access. See the README's "Airgap support" section.

## Design principles

Cross-cutting invariants that hold everywhere in this codebase, as opposed to one-off decisions
made at a point in time (those belong in `docs/adr/` instead).

- **Desired state wins; nothing is cached as truth.** The controller never trusts anything it
  previously wrote. The bundled tag, ownership, and applied values are all re-derived live from
  the cluster on every reconcile (see "No stored state" below). If a change is tempted to add a
  field that remembers "what we last did," check whether re-deriving it from the live
  `HelmChart`/`HelmChartConfig` is possible instead.
- **Guardrails live in one place.** Tag ordering, patch-window, baseline, and rollback-protection
  checks belong in `internal/policy` and are called from there by both CLI and controller - never
  re-implemented inline at a call site. When a validation rule changes, it should change in
  exactly one function.
- **A patch only owns what it wrote.** Both modes overlay specific values (image
  repository/tag) on a `HelmChartConfig` and leave everything else on the object untouched - even
  when the object is shared across components (e.g. `rke2-coredns` serves both
  `rke2-dns-node-cache` and `rke2-coredns-cluster-autoscaler`, each tracked by its own
  `patcher.rke2.cattle.io/<component>` annotation key). Losing ownership (the annotation is
  removed) means refusing to touch the object, never reclaiming it.
- **Exactly one mode drives a cluster, and it's enforced, not just documented.** CLI and
  controller actively refuse to run when the other has active patches (`CLIPatchesExist` /
  `StalePatchesExist` checks, `refuseInControllerMode`), rather than relying on operators to
  avoid mixing them.

## Two modes

`rke2-patcher` runs as exactly one of these on a given cluster - never both at once.

- **CLI mode** (`binary`): the `rke2-patcher` binary run directly (locally, or via
  `kubectl exec` into a pod), driven by one-shot commands.
- **Controller mode**: `rke2-patcher controller`, a Kubernetes controller that continuously
  reconciles `ImagePatch` objects. Installed via the chart in `charts/rke2-patcher`.
- **Exclusive modes**: the CLI refuses to run (`image-patch`) while any `ImagePatch` exists;
  the controller refuses to reconcile while the CLI's state ConfigMap has entries. Guard logic:
  `internal/cmd/state.go` (`refuseInControllerMode`) and the `CLIPatchesExist` /
  `StalePatchesExist` checks in `internal/controller/imagepatch_controller.go`.

## CLI mode

- **`image-cve`**: shows CVEs for a component's currently running image (via Trivy).
- **`image-list`**: lists available tags for a component, optionally with CVE data.
- **`image-patch`**: patches a component to a new tag, enforcing all guardrails (patch window,
  rollback protection, same minor line, registry tag existence).
- **`image-reconcile`**: reverts or re-validates CLI-made patches after an RKE2 upgrade. Also
  the one command that still works in controller mode, since it only ever touches CLI state,
  never `ImagePatch` objects - this is how a cluster migrates *into* controller mode.
- **Patch state** / **`rke2-patcher-state` ConfigMap**: where the CLI records what it has
  patched (component, the RKE2 version it was applied on, the tag). Constants:
  `kube.StateConfigMapName` = `rke2-patcher-state`,
  `kube.StateConfigMapDataKey` = `patch-limit-state.json`. Managed by `internal/clistate`.
- **Stale** (CLI sense): a CLI patch state entry recorded on a previous RKE2 version. Blocks new
  `image-patch` runs for *any* component until reconciled.

## Controller mode

- **`ImagePatch`**: the CRD (`patcher.rke2.cattle.io/v1alpha1`, cluster-scoped,
  `api/v1alpha1/imagepatch_types.go`). `metadata.name` must equal `spec.component`. One per
  component.
- **`spec.tag`**: the exact tag to apply. Setting it back to the bundled tag reverts the patch
  while keeping the `ImagePatch` object.
- **`upgradePolicy`**: `Manual` (default - keep the patch, mark the `ImagePatch` `Stale` after an
  RKE2 upgrade, wait for the user to delete it) or `AutoRevert` (revert automatically to the
  newly bundled image after an upgrade).
- **Ownership annotation**: `patcher.rke2.cattle.io/<component>: <RKE2 version>` on the
  `HelmChartConfig`, set by the controller. Marks which values it owns and re-applies/reverts;
  anything else on the object is left untouched. Constant: `v1alpha1.ManagedAnnotationPrefix`.
- **Reverted-generation annotation**: `patcher.rke2.cattle.io/reverted-generation` on the
  `ImagePatch`, set by `AutoRevert` to record which spec generation was already reverted, so
  GitOps re-applying the same unchanged manifest doesn't bring the patch back.
  Constant: `v1alpha1.RevertedGenerationAnnotation`.
- **Finalizer**: `patcher.rke2.cattle.io/revert` - ensures deleting an `ImagePatch` reverts its
  patch before the object is actually removed.
- **Drift correction**: the controller noticing that a `HelmChartConfig` it owns no longer has
  the values it should (edited or removed by hand) and writing them back. Emits a
  `DriftCorrected` event.
- **No stored state**: the defining design property of the controller - it never persists
  anything of its own. The bundled tag, ownership, and applied values are all re-derived live
  from the cluster on every reconcile.

### `ImagePatch` status conditions

All five live on every `ImagePatch` (`status.conditions`), recomputed each reconcile:

- **`Ready`**: the end result - `True` only when the component is actually running `spec.tag`
  (or, for a baseline `spec.tag`, running the bundled tag).
- **`Applied`**: whether the `HelmChartConfig` currently sets `spec.tag` (independent of whether
  it has rolled out to pods yet).
- **`RolledOut`**: whether the running pods actually match what's currently applied.
- **`Blocked`**: a validation guardrail refused to act (reasons include `NotPrime`,
  `StalePatchesExist`, `ConflictingOverride`, `CLIPatchesExist`, `OutsidePatchWindow`,
  `NotNewer`, `MinorVersionChange`, `TagNotFound`).
- **`Stale`**: the patch was made on a previous RKE2 version and (`upgradePolicy: Manual`) is
  waiting for the user to delete it.

### Reconcile-error handling (grace period)

Added to stop brief, expected churn (e.g. a pod mid-restart) from looking like a real failure:

- **`runningImagesUnavailableError`**: a sentinel wrapper, defined in
  `internal/controller/imagepatch_controller.go`, marking an error as having come specifically
  from the `RunningImages` read. *Only* errors of this type are eligible for grace - every other
  reconcile error (bad RBAC, a registry outage, a failed write) is still reported as `Error`
  immediately, on the first occurrence.
- **`readyGracePeriod`**: 2 minutes. How long `Ready` may be continuously `False` due to a
  `runningImagesUnavailableError` before it's escalated from the soft `Reconciling` reason to
  the real `Error` reason. Decided by comparing `time.Now()` against the `Ready` condition's own
  `LastTransitionTime` from the *previous* reconcile - no new state is stored for this.
- **`Reconciling`**: the soft `Ready=False` reason used within the grace period. Unlike `Error`,
  it does not return a hard error from `Reconcile`, so it doesn't log a reconciler-error line or
  increment the controller's reconcile-error metric either.

## Scheduled CVE scanning

- **`CveScanPolicy`**: cluster-scoped singleton CRD (`patcher.rke2.cattle.io/v1alpha1`,
  `api/v1alpha1/cvescanpolicy_types.go`) configuring scheduled scanning of components' currently
  running images. `metadata.name` must be `default` - enforced both by the CRD's
  `x-kubernetes-validations` rule and defensively by the controller. `spec.schedule` is a standard
  5-field cron expression (UTC), with no minimum-interval guardrail. `spec.suspend` pauses
  scheduled scans without touching existing `ComponentCveReport`s or deleting the policy.
- **`ComponentCveReport`**: cluster-scoped CRD, one per component (`metadata.name` = component
  name), written only by the controller - no `.spec`, since there's nothing a user configures or
  the controller reconciles towards here, only an observed scan result (`status.findings`,
  `status.criticalCount`/`highCount`, `status.lastScanTime`, a `Ready` condition). Unlike
  `ImagePatch`, this is genuinely persisted observed data - there is no live source to re-derive a
  past scan result from, so this is the one place the "nothing is cached as truth" principle above
  does not apply. `status.lastScanTime` only ever advances when a scan actually ran - never on
  `NotPrime`, a `RunningImages` read failure, or a scan failure - so `status.findings` can never
  look more freshly observed than they really are; those non-scan outcomes also leave
  `status.findings`/`scannedImage`/`scannedTag` untouched, only flipping the `Ready` condition, so a
  report never confuses "no new data" with "scanned, nothing found". `status.lastAttemptTime`, in
  contrast, advances on every attempt regardless of outcome, and exists purely to drive fair
  component selection (see below).
- **`CveScanReconciler`** (`internal/controller/cvescanpolicy_controller.go`): a second controller
  registered in the same manager/Deployment as the `ImagePatch` reconciler (no separate pod). It
  watches only `CveScanPolicy` and otherwise drives its own periodic ticks via
  `ctrl.Result.RequeueAfter` - there is no cron/ticker machinery outside the reconcile loop. Each
  `Reconcile` call scans **at most one** due component, then requeues immediately to pick up the
  next: `cve.ListCVEsForImage`/`kube.ScanImagesWithTrivyJob` are synchronous and can block for
  minutes, so this bounds each call's blocking time independently of fleet size. Scanning stays
  strictly sequential for v1 (no concurrent scans).
- **Due**: a component is due for a scan when `now` has passed the cron schedule's next fire time
  computed from its `ComponentCveReport.status.lastScanTime` - or, if it has never been scanned,
  from the `CveScanPolicy`'s own `creationTimestamp`. This is why the first scan of a newly
  created policy happens after one full `Schedule` interval, not immediately (`CronJob`-style),
  and why no "last run" timestamp is stored anywhere but on the report itself. When more than one
  component is due at once, `nextDueComponent` picks the **least recently attempted** one
  (`status.lastAttemptTime`), not the first by name: since a persistently failing component never
  advances `lastScanTime` and so stays due forever, always picking the same (e.g. alphabetically
  first) due component would let it starve every other due component indefinitely.
- Removing a component from `spec.components` deletes that component's `ComponentCveReport`
  (`pruneOrphanReports`); deleting the `CveScanPolicy` itself does **not** cascade-delete any
  report - they are not owner-referenced to it, so a fleet's scan history survives the policy's
  own lifecycle.

## Registry and scanning

- **`RKE2_PATCHER_REGISTRY`**: the registry `rke2-patcher` lists tags from and scans against
  (default `registry.rancher.com`). Used by both CLI and controller; for the controller it must
  be set persistently via the chart's `env` value, not passed ad hoc, since the long-running
  controller process reads it from its own environment.
- **`RKE2_PATCHER_REGISTRY_USERNAME` / `_PASSWORD` / `_CA_FILE`**: registry auth and a custom CA
  file for a private/mirrored registry. The CA file must already exist in the running
  process's filesystem - for the controller, that means mounting it via the chart's
  `volumes`/`volumeMounts` values (or baking it into the image), since nothing can inject a file
  into an already-running pod.
- **`system-default-registry`**: an RKE2 (not rke2-patcher) configuration option that prefixes
  images from packaged charts with a registry. A value with *just* a host is handled
  transparently by containerd's mirror config; a value with an extra path segment (e.g.
  `host:port/org`) gets baked directly into the chart-rendered image repository instead - see
  `imageRepositoryWithoutRegistry` in `internal/patcher/helmchartconfig.go` for how a patch
  recognizes and strips this.
- **`RKE2_PATCHER_SCANNER_MODE`**: `local` (use a local Trivy/Grype binary) vs. the default
  in-cluster scanner Job, for `image-cve`/`image-list --with-cves`.
- **VEX** / **OpenVEX**: the Rancher-published vulnerability-exploitability report
  (`rancher.openvex.json`) scans are filtered against, to suppress CVEs that don't actually
  apply to Rancher's hardened images.
