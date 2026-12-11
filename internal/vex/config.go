package vex

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

const (
	// DefaultReportURL is the Rancher-published VEX report used when RKE2_PATCHER_VEX_URL is unset.
	DefaultReportURL = "https://github.com/rancher/vexhub/raw/refs/heads/main/reports/rancher.openvex.json.gz"

	// ReportURLEnv overrides DefaultReportURL, e.g. to point at an internal mirror reachable from
	// an airgapped cluster.
	ReportURLEnv = "RKE2_PATCHER_VEX_URL"
)

// Source returns the configured VEX report URL: RKE2_PATCHER_VEX_URL if set, otherwise
// DefaultReportURL. It validates the URL's shape - scheme must be http or https, host must be
// non-empty - so a malformed override is reported where it's actually used (including an
// unattended, scheduled scan), not only via a diagnostic command an operator has to remember to
// run.
func Source() (string, error) {
	raw := strings.TrimSpace(os.Getenv(ReportURLEnv))
	if raw == "" {
		return DefaultReportURL, nil
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s value %q: %w", ReportURLEnv, raw, err)
	}

	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("invalid %s value %q: scheme must be http or https", ReportURLEnv, raw)
	}
	if strings.TrimSpace(parsed.Hostname()) == "" {
		return "", fmt.Errorf("invalid %s value %q: missing host", ReportURLEnv, raw)
	}

	return raw, nil
}
