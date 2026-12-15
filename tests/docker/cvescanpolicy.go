package docker

import (
	"encoding/json"
	"fmt"
	"strings"

	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
)

// ApplyCveScanPolicy creates or updates the singleton CveScanPolicy to scan exactly the given
// components on schedule.
func (config *TestConfig) ApplyCveScanPolicy(components []string, schedule string) error {
	b := " []"
	if len(components) > 0 {
		var sb strings.Builder
		for _, component := range components {
			sb.WriteString(fmt.Sprintf("\n  - %s", component))
		}
		b = sb.String()
	}

	manifest := fmt.Sprintf(`---
apiVersion: patcher.rke2.cattle.io/v1alpha1
kind: CveScanPolicy
metadata:
  name: %s
spec:
  components:%s
  schedule: %q
`, v1alpha1.CveScanPolicyName, b, schedule)
	return config.ApplyManifest(manifest)
}

// GetComponentCveReport returns the named ComponentCveReport, or nil if it does not exist
func (config *TestConfig) GetComponentCveReport(name string) (*v1alpha1.ComponentCveReport, error) {
	out, err := config.Server.RunKubectl(fmt.Sprintf("get componentcvereport %s --ignore-not-found -o json", name))
	if err != nil {
		return nil, fmt.Errorf("failed to get ComponentCveReport %s: %s: %w", name, out, err)
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}

	var report v1alpha1.ComponentCveReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		return nil, fmt.Errorf("failed to parse ComponentCveReport %s: %w: %s", name, err, out)
	}
	return &report, nil
}
