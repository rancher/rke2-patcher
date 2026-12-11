# ADR 0002: Configurable VEX report source

## Status

Accepted.

## Context

`internal/vex/config.go` hardcodes the VEX report location:

```go
const ReportURL = "https://github.com/rancher/vexhub/raw/refs/heads/main/reports/rancher.openvex.json.gz"
```

Both scan paths depend on reaching that exact URL: `internal/cve/scanner.go` (local mode) and the
in-cluster scan Job's own download script (`internal/kube/cve_job.go`'s
`trivyVEXDownloadScriptLines`, which bakes `vex.ReportURL` into a `curl` call that runs *inside the
Trivy Job pod*, not the controller's own process).

ADR 0001's scheduled scanning (`CveScanPolicy`/`ComponentCveReport`) is meant to run unattended,
on a recurring schedule, inside a cluster that may have no internet access at all. Every other
externally-reachable piece of this repo's scanning path already has an airgap override -
`RKE2_PATCHER_REGISTRY` (and `RKE2_PATCHER_REGISTRY_CA_FILE` for a self-signed mirror) lets image
pulls and tag listing point at an internal mirror instead of the public internet. VEX is the one
remaining hardcoded external dependency; without an override, ADR 0001's scan would run and
produce findings but with the triage pass silently missing (or stuck on a stale cached file, which
`scanner.go`'s local-mode fallback already tolerates - the in-cluster Job path's failure behavior
on a failed download isn't itself examined here).

## Decision

Make the VEX source configurable, the same way the registry already is:

- **`RKE2_PATCHER_VEX_URL`** - overrides the VEX report source. Defaults to the existing hardcoded
  value when unset, so this is purely additive: no behavior change for any existing CLI or
  controller install. The value must still be a URL `curl` (inside the Job pod) or the local-mode
  Go HTTP client can fetch - an internal mirror reachable from inside the cluster's network, not a
  path on the controller's own filesystem. This mirrors why `RKE2_PATCHER_REGISTRY` already works
  for airgap: it's still a URL, just one resolvable only within the airgapped network, not
  literally public.
- `internal/vex` changes shape to support this: the current `ReportURL` constant becomes
  `DefaultReportURL` (same value), and a new `func Source() (string, error)` returns
  `RKE2_PATCHER_VEX_URL` if set (falling back to `DefaultReportURL` when unset or blank, matching
  every other env var in this repo), validating the URL's shape - scheme must be `http`/`https`,
  host must be non-empty - and erroring on a malformed override. Validation lives here, not only
  in an optional diagnostic command: `CveScanPolicy` (ADR 0001) runs scans unattended, so a bad
  value must surface where it's actually used, not just via a command an operator has to remember
  to run. This check is a small, independent implementation, not shared with the near-identical
  check `internal/cmd/config.go`'s `resolveRegistryConfig` already does for `RKE2_PATCHER_REGISTRY`
  - the two validate unrelated env vars, and duplicating ~8 lines beats introducing a cross-package
  abstraction for that.
- Both consumers switch to `vex.Source()` and propagate its error: `internal/cve/scanner.go`
  (local mode's own HTTP fetch, 2 call sites) and `internal/kube/cve_job.go` (the generated Job
  script). The latter's `trivyVEXDownloadScriptLines`, currently a package-level `var` computed
  once from `vex.ReportURL` at package-init time, becomes a function computed at Job-build time
  instead - purely for consistency with how this file already reads its other configurable values
  (namespace, scanner image, job timeout) fresh per call, not a behavior change.
- `tests/docker/testutils.go`'s `DownloadVEXFile` test helper, which fetches the real VEX report to
  stage into a test node's cache, keeps using `vex.DefaultReportURL` explicitly rather than
  `vex.Source()`: it's fetching a known-good fixture for test setup, not exercising the override
  path, and making it override-sensitive would make test setup depend on incidental environment
  state.
- `rke2-patcher config` (`internal/cmd/config.go`) gets a new entry for `RKE2_PATCHER_VEX_URL`,
  calling `vex.Source()` for its effective value - consistent with how this command already aims
  to be the one place every behavior-changing env var is diagnosable. A malformed override fails
  the command the same way an invalid `RKE2_PATCHER_REGISTRY` already does today.

## Out of scope / follow-up

- **Stale local-mode cache across a source change.** The local-mode VEX file is cached at one
  fixed path for up to 24h regardless of which URL it came from; changing `RKE2_PATCHER_VEX_URL`
  within that window could silently keep serving the previous source's cached file. Left
  unaddressed: a narrow, rare operational sequence that self-heals within a day, and keying the
  cache by URL adds real complexity for that.
- **TLS trust for a self-signed internal VEX mirror.** `RKE2_PATCHER_REGISTRY_CA_FILE` solves the
  equivalent problem for registry access, but that CA file is read by the controller/CLI process
  itself, not by the Trivy Job pod - trusting a custom CA for the in-cluster `curl` call would need
  the CA mounted into the Job pod (a ConfigMap/Secret volume), which is a separate, real piece of
  work this ADR doesn't attempt. An internal mirror served over plain HTTP, or with a
  publicly-trusted certificate, needs nothing further; a self-signed one does. Worth its own ADR
  if/when it's actually needed, rather than guessing at the right mechanism now.
- Local mode's existing retry/stale-fallback behavior (`vexDownloadAttempts`,
  `vexMaxFileAge`) and the in-cluster Job's own failure handling on a bad download are both
  unchanged by this ADR - only the source URL becomes configurable, not what happens when fetching
  it fails.
