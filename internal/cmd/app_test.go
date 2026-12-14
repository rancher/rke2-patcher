package cmd

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/rancher/rke2-patcher/internal/components"
	"github.com/rancher/rke2-patcher/internal/cve"
	"github.com/rancher/rke2-patcher/internal/kube"
	"github.com/rancher/rke2-patcher/internal/registry"
	cli "github.com/urfave/cli/v2"
)

func TestRunImageListCommandVerboseRequiresWithCVEs(t *testing.T) {
	app := BuildCLIApp()
	set := flag.NewFlagSet("image-list", flag.ContinueOnError)
	set.Bool("with-cves", false, "")
	set.Bool("verbose", false, "")

	if err := set.Parse([]string{"--verbose", "rke2-traefik"}); err != nil {
		t.Fatalf("failed to parse flags: %v", err)
	}

	ctx := cli.NewContext(app, set, nil)
	err := runImageListCommand(ctx)
	if err == nil {
		t.Fatalf("expected validation error, got nil")
	}

	if !strings.Contains(err.Error(), "--verbose requires --with-cves") {
		t.Fatalf("unexpected error: %v", err)
	}

	var exitErr cli.ExitCoder
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected cli exit error, got %T", err)
	}
	if exitErr.ExitCode() != 2 {
		t.Fatalf("unexpected exit code: %d", exitErr.ExitCode())
	}
}

func TestRenderCVESummaryIncludesSeverity(t *testing.T) {
	entry := cveListEntry{CVEs: []cve.Vulnerability{
		{ID: "CVE-1", Severity: "CRITICAL"},
		{ID: "CVE-2", Severity: "HIGH"},
		{ID: "CVE-3", Severity: "HIGH"},
	}}

	count, summary := renderCVESummary(entry, false)
	if count != "3" || summary != "CVE-1 (CRITICAL), CVE-2 (HIGH)..." {
		t.Fatalf("unexpected truncated summary: count=%q summary=%q", count, summary)
	}

	count, summary = renderCVESummary(entry, true)
	if count != "3" || summary != "CVE-1 (CRITICAL), CVE-2 (HIGH), CVE-3 (HIGH)" {
		t.Fatalf("unexpected verbose summary: count=%q summary=%q", count, summary)
	}
}

func TestComponentCommandsRequirePrimeCluster(t *testing.T) {
	originalChecker := primeEnabledChecker
	primeEnabledChecker = func(name, namespace string) (bool, error) {
		if name != "rke2-traefik" || namespace != "kube-system" {
			t.Fatalf("unexpected HelmChart identity: %s/%s", namespace, name)
		}
		return false, nil
	}
	t.Cleanup(func() { primeEnabledChecker = originalChecker })

	commands := []struct {
		name string
		run  func(*cli.Context) error
	}{
		{name: "image-cve", run: runImageCVECommand},
		{name: "image-list", run: runImageListCommand},
		{name: "image-patch", run: runImagePatchCommand},
		{name: "image-reconcile", run: runReconcileCommand},
	}

	for _, command := range commands {
		t.Run(command.name, func(t *testing.T) {
			app := BuildCLIApp()
			set := flag.NewFlagSet(command.name, flag.ContinueOnError)
			set.Bool("with-cves", false, "")
			set.Bool("verbose", false, "")
			set.Bool("dry-run", false, "")
			set.Bool("yes", false, "")
			if err := set.Parse([]string{"rke2-traefik"}); err != nil {
				t.Fatalf("failed to parse flags: %v", err)
			}

			err := command.run(cli.NewContext(app, set, nil))
			if err == nil || !strings.Contains(err.Error(), "only be used in prime RKE2 clusters") {
				t.Fatalf("expected non-Prime rejection, got %v", err)
			}
		})
	}
}

func TestRequirePrimeClusterAllowsEnabledChart(t *testing.T) {
	originalChecker := primeEnabledChecker
	primeEnabledChecker = func(_, _ string) (bool, error) {
		return true, nil
	}
	t.Cleanup(func() { primeEnabledChecker = originalChecker })

	component, err := components.Resolve("rke2-traefik")
	if err != nil {
		t.Fatalf("failed to resolve test component: %v", err)
	}
	if err := requirePrimeCluster(component); err != nil {
		t.Fatalf("expected Prime chart to pass, got %v", err)
	}
}

func TestRequirePrimeClusterDistinguishesChartNotFoundFromNotPrime(t *testing.T) {
	originalChecker := primeEnabledChecker
	primeEnabledChecker = func(_, _ string) (bool, error) {
		return false, kube.ErrHelmChartNotFound
	}
	t.Cleanup(func() { primeEnabledChecker = originalChecker })

	component, err := components.Resolve("rke2-traefik")
	if err != nil {
		t.Fatalf("failed to resolve test component: %v", err)
	}
	err = requirePrimeCluster(component)
	if err == nil || strings.Contains(err.Error(), "only be used in prime RKE2 clusters") {
		t.Fatalf("expected a chart-not-found error distinct from the NotPrime message, got %v", err)
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected the error to say the chart was not found, got %v", err)
	}
}

func TestRunImagePatchCommandRejectsExtraArguments(t *testing.T) {
	app := BuildCLIApp()
	set := flag.NewFlagSet("image-patch", flag.ContinueOnError)
	set.Bool("dry-run", false, "")

	if err := set.Parse([]string{"--dry-run", "rke2-traefik", "extra"}); err != nil {
		t.Fatalf("failed to parse flags: %v", err)
	}

	ctx := cli.NewContext(app, set, nil)
	err := runImagePatchCommand(ctx)
	if err == nil {
		t.Fatalf("expected validation error, got nil")
	}

	if !strings.Contains(err.Error(), "unexpected extra argument(s): extra") {
		t.Fatalf("unexpected error: %v", err)
	}

	var exitErr cli.ExitCoder
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected cli exit error, got %T", err)
	}
	if exitErr.ExitCode() != 2 {
		t.Fatalf("unexpected exit code: %d", exitErr.ExitCode())
	}
}

func TestParseComparableTag(t *testing.T) {
	t.Run("version build tag", func(t *testing.T) {
		tag, ok := parseComparableTag("v1.14.1-build20260206")
		if !ok {
			t.Fatalf("expected tag to be parseable")
		}

		if tag.Major != 1 || tag.Minor != 14 || tag.Patch != 1 || tag.Build != 20260206 {
			t.Fatalf("unexpected parsed tag: %#v", tag)
		}
	})

	t.Run("lts build tag", func(t *testing.T) {
		tag, ok := parseComparableTag("v1.12.0-lts1-build20250210")
		if !ok {
			t.Fatalf("expected lts tag to be parseable")
		}

		if tag.Flavor != "lts1" {
			t.Fatalf("unexpected flavor: %q", tag.Flavor)
		}
	})

	t.Run("hardened tag", func(t *testing.T) {
		tag, ok := parseComparableTag("v1.14.5-hardened1")
		if !ok {
			t.Fatalf("expected hardened tag to be parseable")
		}

		if tag.Major != 1 || tag.Minor != 14 || tag.Patch != 5 {
			t.Fatalf("unexpected version parts: %#v", tag)
		}
		if tag.Build != 0 {
			t.Fatalf("expected no build number, got %#v", tag)
		}
		if tag.Flavor != "hardened1" || tag.FlavorBase != "hardened" || tag.FlavorNumber != 1 {
			t.Fatalf("unexpected hardened flavor parse: %#v", tag)
		}
	})

	t.Run("prime tag", func(t *testing.T) {
		tag, ok := parseComparableTag("v1.14.5-prime3")
		if !ok {
			t.Fatalf("expected prime tag to be parseable")
		}

		if tag.Major != 1 || tag.Minor != 14 || tag.Patch != 5 {
			t.Fatalf("unexpected version parts: %#v", tag)
		}
		if tag.Build != 0 {
			t.Fatalf("expected no build number, got %#v", tag)
		}
		if tag.Flavor != "prime3" || tag.FlavorBase != "prime" || tag.FlavorNumber != 3 {
			t.Fatalf("unexpected prime flavor parse: %#v", tag)
		}
	})

	t.Run("plain semver tag", func(t *testing.T) {
		tag, ok := parseComparableTag("v1.40.7")
		if !ok {
			t.Fatalf("expected plain semver tag to be parseable")
		}

		if tag.Major != 1 || tag.Minor != 40 || tag.Patch != 7 || tag.Build != 0 {
			t.Fatalf("unexpected parsed tag: %#v", tag)
		}
	})

	t.Run("signature tag excluded", func(t *testing.T) {
		if _, ok := parseComparableTag("sha256-1234.sig"); ok {
			t.Fatalf("expected signature tag to be excluded")
		}
	})
}

func TestSelectTagsForCVEListing_OrderedAndFiltered(t *testing.T) {
	tags := []registry.Tag{
		{Name: "sha256-063f303c.att"},
		{Name: "sha256-063f303c.sig"},
		{Name: "v1.10.1-build20230406"},
		{Name: "v1.12.4-build20251015"},
		{Name: "v1.14.1-build20260203"},
		{Name: "v1.14.1-build20260206"},
		{Name: "v1.14.2-build20260309"},
	}

	ordered, previous := selectTagsForCVEListing(tags, "v1.14.1-build20260206")

	expectedOrdered := []string{
		"v1.14.2-build20260309",
		"v1.14.1-build20260206",
		"v1.14.1-build20260203",
	}

	if !reflect.DeepEqual(ordered, expectedOrdered) {
		t.Fatalf("unexpected ordered tags: %#v", ordered)
	}

	if previous != "v1.14.1-build20260203" {
		t.Fatalf("unexpected previous tag: %q", previous)
	}
}

func TestOrderedComparableTags(t *testing.T) {
	tags := []registry.Tag{
		{Name: "v1.14.1-build20260206"},
		{Name: "v1.14.2-build20260309"},
		{Name: "v1.14.1-build20260203"},
		{Name: "sha256-1234.att"},
	}

	ordered := orderedComparableTags(tags)
	expected := []string{
		"v1.14.2-build20260309",
		"v1.14.1-build20260206",
		"v1.14.1-build20260203",
	}

	if !reflect.DeepEqual(ordered, expected) {
		t.Fatalf("unexpected ordered tags: %#v", ordered)
	}
}

func TestOrderedComparableTags_HardenedSuffixes(t *testing.T) {
	tags := []registry.Tag{
		{Name: "v1.14.5-hardened1"},
		{Name: "v1.14.5-hardened10"},
		{Name: "v1.14.5-hardened2"},
		{Name: "v1.14.4-hardened3"},
	}

	ordered := orderedComparableTags(tags)
	expected := []string{
		"v1.14.5-hardened10",
		"v1.14.5-hardened2",
		"v1.14.5-hardened1",
		"v1.14.4-hardened3",
	}

	if !reflect.DeepEqual(ordered, expected) {
		t.Fatalf("unexpected ordered tags: %#v", ordered)
	}
}

func TestOrderedComparableTags_PrimeSuffixes(t *testing.T) {
	tags := []registry.Tag{
		{Name: "v1.14.5-prime1"},
		{Name: "v1.14.5-prime10"},
		{Name: "v1.14.5-prime3"},
		{Name: "v1.14.4-prime9"},
	}

	ordered := orderedComparableTags(tags)
	expected := []string{
		"v1.14.5-prime10",
		"v1.14.5-prime3",
		"v1.14.5-prime1",
		"v1.14.4-prime9",
	}

	if !reflect.DeepEqual(ordered, expected) {
		t.Fatalf("unexpected ordered tags: %#v", ordered)
	}
}

func TestSelectTagsForCVEListing_HardenedTags(t *testing.T) {
	tags := []registry.Tag{
		{Name: "v1.14.4-hardened2"},
		{Name: "v1.14.5-hardened1"},
		{Name: "v1.14.5-hardened2"},
	}

	ordered, previous := selectTagsForCVEListing(tags, "v1.14.5-hardened1")
	expectedOrdered := []string{
		"v1.14.5-hardened2",
		"v1.14.5-hardened1",
		"v1.14.4-hardened2",
	}

	if !reflect.DeepEqual(ordered, expectedOrdered) {
		t.Fatalf("unexpected ordered tags: %#v", ordered)
	}

	if previous != "v1.14.4-hardened2" {
		t.Fatalf("unexpected previous tag: %q", previous)
	}
}

func TestResolvePatchTargetTag_AllowsHardenedUpgrade(t *testing.T) {
	repository := "rancher/nginx-ingress-controller"
	server := newTagsServer(t, repository, []string{
		"v1.14.5-hardened1",
		"v1.14.5-hardened2",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	targetTag, err := resolvePatchTargetTag("rke2-ingress-nginx", repository, "v1.14.5-hardened1", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if targetTag != "v1.14.5-hardened2" {
		t.Fatalf("unexpected target tag: %q", targetTag)
	}
}

func TestResolvePatchTargetTag_AllowsPrimeUpgrade(t *testing.T) {
	repository := "rancher/nginx-ingress-controller"
	server := newTagsServer(t, repository, []string{
		"v1.14.5-prime3",
		"v1.14.5-prime4",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	targetTag, err := resolvePatchTargetTag("rke2-ingress-nginx", repository, "v1.14.5-prime3", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if targetTag != "v1.14.5-prime4" {
		t.Fatalf("unexpected target tag: %q", targetTag)
	}
}

func TestResolvePatchTargetTag_RejectsNewerMinorUpgrade(t *testing.T) {
	repository := "rancher/hardened-traefik"
	server := newTagsServer(t, repository, []string{
		"v1.14.1-build20260206",
		"v1.15.0-build20260301",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	_, err := resolvePatchTargetTag("rke2-traefik", repository, "v1.14.1-build20260206", "")
	if err == nil {
		t.Fatalf("expected error, got nil")
	}

	if !strings.Contains(err.Error(), "moving to a newer minor release is not supported") {
		t.Fatalf("expected minor-upgrade guard error, got %q", err.Error())
	}
}

func TestResolvePatchTargetTag_AllowsSameMinorUpgrade(t *testing.T) {
	repository := "rancher/hardened-traefik"
	server := newTagsServer(t, repository, []string{
		"v1.14.1-build20260206",
		"v1.14.2-build20260309",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	targetTag, err := resolvePatchTargetTag("rke2-traefik", repository, "v1.14.1-build20260206", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if targetTag != "v1.14.2-build20260309" {
		t.Fatalf("unexpected target tag: %q", targetTag)
	}
}

func TestResolvePatchTargetTagForTargetSelectsRequestedTag(t *testing.T) {
	repository := "rancher/hardened-traefik"
	server := newTagsServer(t, repository, []string{
		"v1.14.1-build20260206",
		"v1.14.2-build20260207",
		"v1.14.3-build20260208",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	targetTag, err := resolvePatchTargetTagForTarget("rke2-traefik", repository, "v1.14.1-build20260206", "", "v1.14.3-build20260208")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if targetTag != "v1.14.3-build20260208" {
		t.Fatalf("unexpected target tag: %q", targetTag)
	}
}

func TestResolvePatchTargetTagForTargetRejectsUnsafeTargets(t *testing.T) {
	repository := "rancher/hardened-traefik"
	server := newTagsServer(t, repository, []string{
		"v1.13.9-build20260205",
		"v1.14.1-build20260206",
		"v1.14.2-build20260207",
		"v1.15.0-build20260208",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	testCases := []struct {
		name       string
		target     string
		errorMatch string
	}{
		{name: "unavailable", target: "v1.14.4-build20260209", errorMatch: "not found in latest observed tags"},
		{name: "older", target: "v1.13.9-build20260205", errorMatch: "is not newer than the bundled tag"},
		{name: "newer minor", target: "v1.15.0-build20260208", errorMatch: "moving to a newer minor release is not supported"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := resolvePatchTargetTagForTarget("rke2-traefik", repository, "v1.14.1-build20260206", "", testCase.target)
			if err == nil || !strings.Contains(err.Error(), testCase.errorMatch) {
				t.Fatalf("expected error containing %q, got %v", testCase.errorMatch, err)
			}
		})
	}
}

func TestResolvePatchTargetTagForTargetRejectsLowerReleaseLineWithNewerBuild(t *testing.T) {
	testCases := []struct {
		target     string
		errorMatch string
	}{
		// A newer build date never outweighs a lower release line: both cases are now caught
		// by the "not newer than the bundled tag" check itself, before any major/minor check runs.
		{target: "v1.13.9-build20260511", errorMatch: "is not newer than the bundled tag"},
		{target: "v0.14.9-build20260511", errorMatch: "is not newer than the bundled tag"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.target, func(t *testing.T) {
			repository := "rancher/hardened-traefik"
			current := "v1.14.1-build20260510"
			server := newTagsServer(t, repository, []string{current, testCase.target})
			t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

			got, err := resolvePatchTargetTagForTarget("rke2-traefik", repository, current, "", testCase.target)
			if got != "" || err == nil || !strings.Contains(err.Error(), testCase.errorMatch) {
				t.Fatalf("expected release-line rejection, got tag=%q error=%v", got, err)
			}
		})
	}
}

func TestResolvePatchTargetTag_AllowsIngressNginxMinorUpgrade(t *testing.T) {
	repository := "rancher/nginx-ingress-controller"
	server := newTagsServer(t, repository, []string{
		"v1.13.9-prime9",
		"v1.14.5-prime3",
		"v1.15.1-prime5",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	targetTag, err := resolvePatchTargetTag("rke2-ingress-nginx", repository, "v1.14.5-prime3", "")
	if err != nil {
		t.Fatalf("automatic target selection refused newer minor: %v", err)
	}
	if targetTag != "v1.15.1-prime5" {
		t.Fatalf("unexpected automatic target tag: %q", targetTag)
	}

	targetTag, err = resolvePatchTargetTagForTarget("rke2-ingress-nginx", repository, "v1.14.5-prime3", "", "v1.15.1-prime5")
	if err != nil {
		t.Fatalf("explicit newer minor target was refused: %v", err)
	}
	if targetTag != "v1.15.1-prime5" {
		t.Fatalf("unexpected explicit target tag: %q", targetTag)
	}

	if _, err := resolvePatchTargetTagForTarget("rke2-ingress-nginx", repository, "v1.14.5-prime3", "", "v1.13.9-prime9"); err == nil ||
		!strings.Contains(err.Error(), "is not newer than the bundled tag") {
		t.Fatalf("expected older minor target to be rejected, got %v", err)
	}
}

func TestResolvePatchTargetTag_RejectsIngressNginxLowerMinorWithNewerBuild(t *testing.T) {
	repository := "rancher/nginx-ingress-controller"
	current := "v1.15.1-prime3"
	lowerMinor := "v1.14.9-build20261001"
	server := newTagsServer(t, repository, []string{current, lowerMinor})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	// With no newer release line available, automatic selection finds nothing to move to.
	if got, err := resolvePatchTargetTag("rke2-ingress-nginx", repository, current, ""); err == nil ||
		!strings.Contains(err.Error(), "already the latest") {
		t.Fatalf("expected automatic lower-minor target to be rejected, got tag=%q error=%v", got, err)
	}

	// An explicit lower-minor target is now caught by the "not newer than baseline" check itself,
	// regardless of its newer build date.
	if got, err := resolvePatchTargetTagForTarget("rke2-ingress-nginx", repository, current, "", lowerMinor); err == nil ||
		!strings.Contains(err.Error(), "is not newer than the bundled tag") {
		t.Fatalf("expected explicit lower-minor target to be rejected, got tag=%q error=%v", got, err)
	}
}

// Right after an RKE2 upgrade, the running pod can briefly still show the old tag while the
// HelmChart's baseline has already moved. These tests pin that the resolver reasons only from
// declared state (baseline and lastApplied), never from a "current running tag" input.

func TestResolveCurrentImageForPatch_FallsBackWhenNoRunningPods(t *testing.T) {
	runningImage, currentImageName, currentImageTag := resolveCurrentImageForPatch(nil, errors.New("no running image found"), "rancher/hardened-coredns")
	if currentImageName != "rancher/hardened-coredns" {
		t.Fatalf("expected fallback to the component's own repository, got %q", currentImageName)
	}
	if runningImage == "" || currentImageTag == "" {
		t.Fatalf("expected non-empty placeholders for display, got runningImage=%q currentImageTag=%q", runningImage, currentImageTag)
	}
}

func TestResolveCurrentImageForPatch_UsesRunningPodWhenAvailable(t *testing.T) {
	runningImages := []kube.PodImageSummary{{Image: "rancher/hardened-coredns:v1.11.2-build20260201", Count: 3}}
	runningImage, currentImageName, currentImageTag := resolveCurrentImageForPatch(runningImages, nil, "rancher/hardened-coredns")
	if runningImage != "rancher/hardened-coredns:v1.11.2-build20260201" {
		t.Fatalf("unexpected runningImage: %q", runningImage)
	}
	if currentImageName != "rancher/hardened-coredns" || currentImageTag != "v1.11.2-build20260201" {
		t.Fatalf("unexpected split: name=%q tag=%q", currentImageName, currentImageTag)
	}
}

func TestResolvePatchTargetTag_NoLastApplied_FloorsOnBaseline(t *testing.T) {
	repository := "rancher/hardened-coredns"
	server := newTagsServer(t, repository, []string{
		"v1.11.1-build20260101",
		"v1.11.2-build20260201",
		"v1.11.3-build20260215",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	// No prior CLI patch recorded (lastApplied == ""): the next tag is picked above baseline,
	// regardless of whatever a pod might still be running.
	targetTag, err := resolvePatchTargetTag("rke2-coredns", repository, "v1.11.1-build20260101", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if targetTag != "v1.11.2-build20260201" {
		t.Fatalf("unexpected target tag: %q", targetTag)
	}
}

func TestResolvePatchTargetTag_LastAppliedTakesPrecedenceOverBaselineAsFloor(t *testing.T) {
	repository := "rancher/hardened-coredns"
	server := newTagsServer(t, repository, []string{
		"v1.11.1-build20260101",
		"v1.11.2-build20260201",
		"v1.11.3-build20260215",
		"v1.11.4-build20260301",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	// baseline is stale (e.g. read before an RKE2 downgrade/mismatch); a prior CLI patch
	// already moved the component further ahead. The floor must be lastApplied, not baseline.
	targetTag, err := resolvePatchTargetTag("rke2-coredns", repository, "v1.11.1-build20260101", "v1.11.3-build20260215")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if targetTag != "v1.11.4-build20260301" {
		t.Fatalf("expected the next tag above lastApplied, got %q", targetTag)
	}
}

func TestResolvePatchTargetTag_FloorsOnBaselineWhenItHasMovedPastLastApplied(t *testing.T) {
	repository := "rancher/hardened-coredns"
	server := newTagsServer(t, repository, []string{
		"v1.11.2-build20260201",
		"v1.11.3-build20260215",
		"v1.11.4-build20260301",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	// An RKE2 upgrade moved the baseline ahead of what the CLI last recorded applying on an
	// older RKE2 version. The floor must be baseline, not the stale lastApplied, or automatic
	// selection picks a target that ValidateAgainstBaseline then rejects as not newer.
	targetTag, err := resolvePatchTargetTag("rke2-coredns", repository, "v1.11.3-build20260215", "v1.11.2-build20260201")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if targetTag != "v1.11.4-build20260301" {
		t.Fatalf("expected the next tag above baseline, got %q", targetTag)
	}
}

func TestResolvePatchTargetTagForTarget_RefusesGoingBelowLastApplied(t *testing.T) {
	repository := "rancher/hardened-coredns"
	server := newTagsServer(t, repository, []string{
		"v1.11.1-build20260101",
		"v1.11.2-build20260201",
		"v1.11.3-build20260215",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	// v1.11.2 is newer than baseline (v1.11.1) but older than what was already applied
	// (v1.11.3): the rollback floor must catch this even though it would pass a
	// baseline-only check.
	_, err := resolvePatchTargetTagForTarget("rke2-coredns", repository, "v1.11.1-build20260101", "v1.11.3-build20260215", "v1.11.2-build20260201")
	if err == nil || !strings.Contains(err.Error(), "is older than current tag") {
		t.Fatalf("expected rollback-floor rejection, got %v", err)
	}
}

func TestResolvePatchTargetTagForTarget_AlreadyAppliedIsRefused(t *testing.T) {
	repository := "rancher/hardened-coredns"
	server := newTagsServer(t, repository, []string{
		"v1.11.1-build20260101",
		"v1.11.3-build20260215",
	})
	t.Setenv("RKE2_PATCHER_REGISTRY", server.URL)

	_, err := resolvePatchTargetTagForTarget("rke2-coredns", repository, "v1.11.1-build20260101", "v1.11.3-build20260215", "v1.11.3-build20260215")
	if err == nil || !strings.Contains(err.Error(), "already applied") {
		t.Fatalf("expected already-applied refusal, got %v", err)
	}
}

func newTagsServer(t *testing.T, repository string, tags []string) *httptest.Server {
	t.Helper()

	path := fmt.Sprintf("/v2/%s/tags/list", repository)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"tags":["%s"]}`, strings.Join(tags, `","`))
	})

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	return server
}

func useInMemoryPatchStateBackend(t *testing.T) {
	t.Helper()

	stored := patchState{Entries: map[string]patchEntry{}}
	originalLoad := loadPatchStateFromBackend
	originalSave := savePatchStateToBackend
	originalEnsureNamespace := ensureStateNamespace

	ensureStateNamespace = func(_ string) error {
		return nil
	}

	loadPatchStateFromBackend = func(_ string) (patchState, string, error) {
		copied := patchState{Entries: map[string]patchEntry{}}
		for key, entry := range stored.Entries {
			copied.Entries[key] = entry
		}
		return copied, "", nil
	}

	savePatchStateToBackend = func(_ string, state patchState, _ string) error {
		copied := patchState{Entries: map[string]patchEntry{}}
		for key, entry := range state.Entries {
			copied.Entries[key] = entry
		}
		stored = copied
		return nil
	}

	t.Cleanup(func() {
		loadPatchStateFromBackend = originalLoad
		savePatchStateToBackend = originalSave
		ensureStateNamespace = originalEnsureNamespace
	})
}

func TestEvaluatePatchEligibility_AllowsMultipleForwardPatchesPerComponentAndClusterVersion(t *testing.T) {
	useInMemoryPatchStateBackend(t)

	originalClusterVersionResolver := clusterVersionResolver
	clusterVersionResolver = func() (string, error) {
		return "v1.35.2+rke2r1", nil
	}
	t.Cleanup(func() {
		clusterVersionResolver = originalClusterVersionResolver
	})

	decision, err := generateStateWrite("rke2-traefik", "v3.6.7-build20260301", "v3.6.8-build20260302", "")
	if err != nil {
		t.Fatalf("unexpected error during first patch evaluation: %v", err)
	}

	if err := persistPatchDecision(decision); err != nil {
		t.Fatalf("unexpected persistence error: %v", err)
	}

	secondDecision, err := generateStateWrite("rke2-traefik", "v3.6.8-build20260302", "v3.6.9-build20260303", "")
	if err != nil {
		t.Fatalf("expected second forward patch to be allowed, got %v", err)
	}

	if err := persistPatchDecision(secondDecision); err != nil {
		t.Fatalf("unexpected second persistence error: %v", err)
	}

	state, _, err := loadPatchStateFromBackend(patchStateNamespace())
	if err != nil {
		t.Fatalf("unexpected state load error: %v", err)
	}

	entry, found := state.Entries["v1.35.2+rke2r1|rke2-traefik"]
	if !found {
		t.Fatalf("expected state entry for component")
	}

	if entry.BaselineTag != "v3.6.7-build20260301" {
		t.Fatalf("expected baseline tag to stay on first observed value, got %q", entry.BaselineTag)
	}

	if entry.PatchedToTag != "v3.6.9-build20260303" {
		t.Fatalf("expected patched-to tag to be updated, got %q", entry.PatchedToTag)
	}
}

func TestEvaluatePatchEligibility_RequiresReconcileAfterRKE2Upgrade(t *testing.T) {
	useInMemoryPatchStateBackend(t)

	clusterVersion := "v1.35.2+rke2r1"
	originalClusterVersionResolver := clusterVersionResolver
	clusterVersionResolver = func() (string, error) {
		return clusterVersion, nil
	}
	t.Cleanup(func() {
		clusterVersionResolver = originalClusterVersionResolver
	})

	firstDecision, err := generateStateWrite("rke2-traefik", "v3.6.7-build20260301", "v3.6.8-build20260302", "")
	if err != nil {
		t.Fatalf("unexpected first patch evaluation error: %v", err)
	}
	if err := persistPatchDecision(firstDecision); err != nil {
		t.Fatalf("unexpected first persistence error: %v", err)
	}

	clusterVersion = "v1.36.0+rke2r1"
	_, err = generateStateWrite("rke2-traefik", "v3.6.8-build20260302", "v3.6.9-build20260303", "")
	if err == nil {
		t.Fatalf("expected patch to be blocked until reconcile after cluster version change")
	}

	if !strings.Contains(err.Error(), "reconcile") {
		t.Fatalf("expected reconcile guidance after cluster version change, got %v", err)
	}
}

func TestLastAppliedTag_EmptyWhenNoEntryRecorded(t *testing.T) {
	useInMemoryPatchStateBackend(t)

	tag, err := lastAppliedTag("rke2-traefik", "v1.35.2+rke2r1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tag != "" {
		t.Fatalf("expected no last-applied tag, got %q", tag)
	}
}

func TestLastAppliedTag_ReturnsPatchedToTagForCurrentClusterVersion(t *testing.T) {
	useInMemoryPatchStateBackend(t)

	originalClusterVersionResolver := clusterVersionResolver
	clusterVersionResolver = func() (string, error) { return "v1.35.2+rke2r1", nil }
	t.Cleanup(func() { clusterVersionResolver = originalClusterVersionResolver })

	decision, err := generateStateWrite("rke2-traefik", "v3.6.7-build20260301", "v3.6.8-build20260302", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := persistPatchDecision(decision); err != nil {
		t.Fatalf("unexpected persistence error: %v", err)
	}

	tag, err := lastAppliedTag("rke2-traefik", "v1.35.2+rke2r1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tag != "v3.6.8-build20260302" {
		t.Fatalf("unexpected last-applied tag: %q", tag)
	}

	// A different cluster version has no entry of its own.
	tag, err = lastAppliedTag("rke2-traefik", "v1.36.0+rke2r1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tag != "" {
		t.Fatalf("expected no last-applied tag for a different cluster version, got %q", tag)
	}
}
