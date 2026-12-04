package policy

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func reasonOf(err error) string {
	var violation *Violation
	if errors.As(err, &violation) {
		return violation.Reason
	}
	return ""
}

func TestValidateExplicitTarget(t *testing.T) {
	available := []string{"v3.4.0-build20260901", "v3.3.6-build20260912", "v3.3.4-build20260801", "v3.3.3-build20260701"}
	cases := []struct {
		target string
		reason string
	}{
		{target: "v3.3.6-build20260912", reason: ""},
		{target: "v3.3.9-build20260920", reason: ReasonTagNotFound},
		{target: "v3.3.3-build20260701", reason: ReasonNotNewer},
		{target: "v3.3.4-build20260801", reason: ReasonNotNewer},
		{target: "v3.4.0-build20260901", reason: ReasonMinorVersionChange},
	}
	for _, tc := range cases {
		err := ValidateExplicitTarget("rke2-traefik", "v3.3.4-build20260801", tc.target, available)
		if got := reasonOf(err); got != tc.reason {
			t.Errorf("target %s: reason %q (err %v), want %q", tc.target, got, err, tc.reason)
		}
	}
}

func TestIngressNginxCanMoveToNewerMinorButNotMajor(t *testing.T) {
	available := []string{"v1.13.9-build20261001", "v1.15.1-prime5", "v2.0.0-prime1"}
	if err := ValidateExplicitTarget("rke2-ingress-nginx", "v1.14.5-prime3", "v1.15.1-prime5", available); err != nil {
		t.Fatalf("ingress-nginx newer minor tag was refused: %v", err)
	}
	// A newer build date never outweighs a lower release line: this is caught by the
	// "not newer than baseline" check itself now, before the minor-line check even runs.
	if reason := reasonOf(ValidateExplicitTarget("rke2-ingress-nginx", "v1.14.5-prime3", "v1.13.9-build20261001", available)); reason != ReasonNotNewer {
		t.Fatalf("older minor version with newer build: reason %q, want %q", reason, ReasonNotNewer)
	}
	if reason := reasonOf(ValidateExplicitTarget("rke2-ingress-nginx", "v1.14.5-prime3", "v2.0.0-prime1", available)); reason != ReasonMinorVersionChange {
		t.Fatalf("major version change: reason %q, want %q", reason, ReasonMinorVersionChange)
	}
}

func TestValidatePatchWindow(t *testing.T) {
	zeroDay := time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)

	if err := ValidatePatchWindow("rke2-traefik", "v3.3.6-build20260929", zeroDay); err != nil {
		t.Fatalf("tag on the last day of the window refused: %v", err)
	}
	if reason := reasonOf(ValidatePatchWindow("rke2-traefik", "v3.3.6-build20260930", zeroDay)); reason != ReasonOutsidePatchWindow {
		t.Fatalf("tag after the window: reason %q", reason)
	}
	if err := ValidatePatchWindow("rke2-ingress-nginx", "v1.12.0-build20271231", zeroDay); err != nil {
		t.Fatalf("ingress-nginx must be exempt: %v", err)
	}
}

func TestOrderTagsNewestFirstAndFiltersSignatures(t *testing.T) {
	ordered := OrderTags([]string{"v1.0.0-build20260101", "sha256-abc.sig", "v1.0.1-build20260201", "latest", "v1.0.1-build20260201"})
	if len(ordered) != 2 || ordered[0] != "v1.0.1-build20260201" || ordered[1] != "v1.0.0-build20260101" {
		t.Fatalf("unexpected order: %v", ordered)
	}
}

// The controller reuses the CLI's wording so scenarios can assert the same message in both modes
func TestMinorVersionChangeUsesCLIWording(t *testing.T) {
	err := ValidateAgainstBaseline("rke2-traefik", "v8.4.0-build20260205", "v8.5.0-build20260410")
	if err == nil || !strings.Contains(err.Error(), "refusing to patch: moving to a newer minor release is not supported") {
		t.Fatalf("unexpected message: %v", err)
	}
}

// A tag's build number is only a tiebreaker within the same major.minor.patch line, never a
// substitute for it. Flavor-only tags (e.g. ingress-nginx's "-prime3", which carries no build
// date and so parses with Build 0) must not be outranked by a lower release line just because
// that lower line happens to carry a larger build number.
func TestValidateNotOlderThanCurrentRejectsLowerReleaseLineWithNewerBuild(t *testing.T) {
	err := ValidateNotOlderThanCurrent("v1.15.1-prime3", "v1.14.9-build20261001")
	if err == nil {
		t.Fatal("expected a lower minor line with a newer build date to be refused as older, got nil")
	}
	if reason := reasonOf(err); reason != ReasonNotNewer {
		t.Fatalf("reason = %q, want %q", reason, ReasonNotNewer)
	}
}

func TestOrderTagsRanksReleaseLineAboveBuildNumber(t *testing.T) {
	ordered := OrderTags([]string{"v1.14.9-build20261001", "v1.15.1-prime3"})
	if len(ordered) != 2 || ordered[0] != "v1.15.1-prime3" {
		t.Fatalf("expected v1.15.1-prime3 to sort as newest despite its lower build number, got %v", ordered)
	}
}
