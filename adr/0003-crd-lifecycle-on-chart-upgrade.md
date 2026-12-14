# ADR 0003: CRD lifecycle on chart upgrade

## Status

Accepted.

## Context

Flagged while designing `pest-control` (a Rancher UI extension combining `rancher-rke2-patcher`
and `rke2-vexscan`): its UC1 lets an operator upgrade an already-installed `rke2-patcher` chart to
a newer version with one click, the same way Rancher's own Apps page upgrades any chart. That
design deliberately stays a thin `helm upgrade` trigger with no chart-internals-aware logic of its
own - the same pattern `kubewarden-ui` already uses for its own chart upgrades.

That's only safe if the chart itself guarantees its CRDs stay in sync across versions. Today it
doesn't: `charts/rke2-patcher/crds/` is Helm's special-cased CRD directory, which Helm installs
once on `helm install` and **never touches again** on `helm upgrade` - a well-known Helm v3
limitation, not a bug specific to this chart. If a future chart version changes the
`ImagePatch`/`ComponentCveReport`/`CveScanPolicy` CRD schema (a new required field, a new enum
value, a new printer column), upgrading the chart today would leave the old CRD installed against
a newer controller binary that expects the new one. There's currently only one released chart
version (`0.2.0`), so this hasn't bitten anyone yet - it will the first time a CRD-changing version
ships.

`rke2-patcher` is a standalone chart with no plans to be bundled into RKE2 itself, and is installed
via plain `helm install`/`helm upgrade --install` (by `pest-control`, Fleet, or an operator
directly) - not through RKE2's own `helm.cattle.io/v1 HelmChart` controller, whose
`failurePolicy: retry` is what makes RKE2's own `rke2-traefik`/`rke2-traefik-crd` split
self-healing. That automatic-retry-until-dependencies-resolve property is not available here.

CRD schema evolution is expected to be rare: `rke2-patcher`'s functionality is deliberately scoped.

## Decision

Keep CRDs exactly where they are (`charts/rke2-patcher/crds/`, Helm's special-cased directory,
unchanged behavior: auto-installed once on `helm install`, never touched by `helm upgrade`). Make
a stale, un-reapplied CRD impossible to silently run against instead of trying to make it
impossible to happen:

This guard is meant to cover every CRD this chart ships - today `ImagePatch`, and (once the
follow-up below lands) `CveScanPolicy`/`ComponentCveReport` too - present and future: introducing
a new CRD without also adding its kubebuilder marker and its name to `controller.ManagedCRDNames`
is exactly the kind of easy-to-forget step this ADR exists to turn into a loud startup failure
instead of a silent gap.

- Every CRD in this chart carries a `patcher.rke2.cattle.io/bundle-version` annotation (a
  kubebuilder `+kubebuilder:metadata:annotations` marker on each type, e.g.
  `patcher.rke2.cattle.io/bundle-version=1`), one shared value for every CRD in the chart - the
  same pattern the Gateway API project uses for its own CRDs
  (`gateway.networking.k8s.io/bundle-version`). The value is an independent, hand-maintained
  counter, not the chart's `version` or the binary's own `appVersion`/git tag: those are only known
  at release-cut time, after the fact, while the annotation has to be a literal string baked in at
  `make generate` time, inside the PR that actually changes a CRD's schema.
- A matching Go constant (`v1alpha1.ExpectedBundleVersion`) is bumped by hand in the same PR. The
  annotation and the constant are not generated from one another - kept in sync by code review, the
  same way this project already accepts hand-synced duplication elsewhere (e.g. the VEX URL
  validation in `internal/vex` and `internal/cmd/config.go`) rather than building machinery to
  avoid a small, reviewable duplication.
- At startup, before the controller manager starts, it reads every CRD it depends on
  (`controller.ManagedCRDNames`) via the manager's uncached API reader and compares each one's
  annotation against the expected constant - exact string equality, failing on a mismatch in
  *either* direction (a newer CRD than expected fails too: there is no guarantee a newer schema is
  backward compatible). Any mismatch, including a missing annotation entirely, produces one clear
  error naming every affected CRD, and the controller command returns that error instead of
  starting the manager - the pod crash-loops with the reason visible in `kubectl logs`, and (since
  `helm upgrade --wait` blocks on rollout success) the `helm upgrade` itself fails instead of
  silently reporting success.
- RBAC for this is a read-only `get` on `apiextensions.k8s.io customresourcedefinitions`, scoped by
  `resourceNames` to exactly the CRDs this controller depends on - no write access, since the
  controller never applies CRDs itself.
- Documentation (README, "Upgrading and uninstalling") instructs operators to check out the tag
  they're upgrading to and run `kubectl apply -f charts/rke2-patcher/crds/` (the whole directory,
  not individual pinned-file URLs, so it does not need updating as CRDs are added) before
  upgrading. The version guard above is what happens if they forget.

Every existing installed CRD today has no `bundle-version` annotation at all, so the very first
upgrade past this change will crash-loop for every existing installation until the documented
`kubectl apply -f charts/rke2-patcher/crds/` step is run once. This is intentional - see
"Consequences" - and the check deliberately does not special-case "missing annotation" as
acceptable: that would quietly reopen the exact hole this ADR closes for the next real staleness,
and is the kind of one-time exception that is easy to forget to remove later.

**Rollout to `CveScanPolicy`/`ComponentCveReport`:** those two CRDs (added by a separate,
concurrently-developed PR that branched before this ADR existed) are not yet covered - they ship
with no `bundle-version` annotation and are not in `controller.ManagedCRDNames`. Rather than
re-implementing a second copy of this mechanism on that branch (which would leave two diverging
copies to reconcile at merge time), the decision is to merge this ADR's implementation first, then
rebase that branch on top of it and extend the kubebuilder marker and `ManagedCRDNames` to both
CRDs as a small follow-up commit there. Until that follow-up lands, those two CRDs still have the
exact silent-staleness gap described in "Context".

### Alternatives considered

- **A Helm `pre-install,pre-upgrade` hook Job that applies the CRDs itself** (`kubectl apply -f`
  equivalent, via a new `rke2-patcher apply-crds` subcommand, CRD YAML embedded in the binary via
  `go:embed`, exposed as both the hook's command and a standalone CLI escape hatch for
  Fleet/GitOps users who disable hooks). This was the originally accepted decision, implemented and
  partially reviewed, before being revisited: it reimplements what Helm's own `templates/`
  reconciliation already does for every other resource, needs new CRD-write RBAC on the
  continuously-running controller's ServiceAccount (a wider, standing capability than this chart
  otherwise needs), and adds a new Job to the upgrade path (scheduling latency, another failure
  surface, slower upgrades). Rejected as overcomplicated for a chart whose CRDs are not expected to
  change often.
- **Splitting into two charts** (`rke2-patcher` + `rke2-patcher-crd`, CRDs in the `-crd` chart's
  `templates/` so Helm's normal reconciliation keeps them in sync), the pattern RKE2 itself uses for
  `rke2-traefik`/`rke2-traefik-crd`. Needs zero custom code, but RKE2's version of this pattern is
  self-healing only because of `helm.cattle.io/v1`'s `failurePolicy: retry`, which does not apply
  to a plain Helm-installed chart like this one. Without that, keeping two charts in sync becomes a
  discipline requirement spread across every installer of this chart (`pest-control`, Fleet
  bundles, the docker test harness, any operator's runbook) - the same class of "someone must
  remember an extra step" risk as the option below, just relocated to a second `helm upgrade` call.
- **CRDs applied purely manually, documented only** (this ADR's actual decision, minus the version
  guard). Rejected on its own because a missed manual step fails silently: the controller just runs
  against whatever CRD happens to be installed, with no indication anything is wrong until a
  consumer notices missing fields or a validation error deep in an unrelated workflow. The version
  guard is what makes this option safe to accept.

## Out of scope

- CRD schema compatibility/versioning policy itself (e.g. whether a breaking CRD change ever
  requires a CRD `served`/`storage` version bump with a conversion webhook) - a separate decision
  for whenever a breaking change is actually needed.
- Retroactively fixing already-installed `0.2.0` deployments beyond the one documented manual step
  below - there is no migration tooling, just the version guard making the gap loud instead of
  silent.

## Consequences

- Every existing `rke2-patcher` installation will fail to start its controller on the very next
  upgrade to a version carrying this change, until `kubectl apply -f charts/rke2-patcher/crds/` is
  run once - a one-time, guaranteed, loud migration cost for the existing install base, not a
  theoretical future risk.
- A CRD schema change still requires remembering to bump both the kubebuilder marker and
  `v1alpha1.ExpectedBundleVersion` by hand, and to document the `kubectl apply` step for that
  release - a small, reviewable cost expected to be rare given this project's scoped functionality.
- No new Job, no new write RBAC, no new CLI subcommand, no embedded CRD content in the binary -
  smaller surface area than the hook-Job alternative, at the cost of CRD sync on upgrade remaining
  a manual, documented step rather than an automatic one.
- `pest-control`'s UC1 upgrade flow needs no changes: a stale upgrade now fails loudly on its own
  (via the controller's own Ready/rollout status), rather than requiring `pest-control` to know
  anything about CRDs at all.
