package vex

import "testing"

func TestSourceDefaultsWhenUnset(t *testing.T) {
	t.Setenv(ReportURLEnv, "")

	got, err := Source()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != DefaultReportURL {
		t.Fatalf("got %q, want %q", got, DefaultReportURL)
	}
}

func TestSourceUsesOverride(t *testing.T) {
	t.Setenv(ReportURLEnv, "https://mirror.internal/reports/rancher.openvex.json.gz")

	got, err := Source()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "https://mirror.internal/reports/rancher.openvex.json.gz" {
		t.Fatalf("unexpected effective URL: %q", got)
	}
}

func TestSourceRejectsInvalidValues(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value string
	}{
		{name: "missing scheme", value: "mirror.internal/report.json.gz"},
		{name: "unsupported scheme", value: "ftp://mirror.internal/report.json.gz"},
		{name: "missing host", value: "https:///report.json.gz"},
		{name: "empty host with port", value: "http://:8080/report.json.gz"},
		{name: "not a URL", value: "not a url"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(ReportURLEnv, tt.value)
			if _, err := Source(); err == nil {
				t.Fatalf("expected an error for %q, got nil", tt.value)
			}
		})
	}
}
