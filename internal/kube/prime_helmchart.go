package kube

import (
	"encoding/json"
	"fmt"
)

// IsPrimeEnabled reports whether the named HelmChart has global.prime.enabled set, checking
// every HelmChart object found under that name/namespace (there can be more than one with the
// same name across different source repos) and returning true if any of them has it enabled.
func IsPrimeEnabled(chartName string, namespace string) (bool, error) {
	charts, err := ListHelmChartsByIdentity(chartName, namespace)
	if err != nil {
		return false, err
	}
	for _, chart := range charts {
		if enabled, err := ExtractPrimeEnabledFromHelmChart(chart.Content); err == nil && enabled {
			return true, nil
		}
	}
	return false, nil
}

// Extracts the value of global.prime.enabled from HelmChart JSON content
func ExtractPrimeEnabledFromHelmChart(content string) (bool, error) {
	var obj map[string]interface{}
	if err := json.Unmarshal([]byte(content), &obj); err != nil {
		return false, fmt.Errorf("failed to parse HelmChart JSON: %w", err)
	}

	spec, ok := obj["spec"].(map[string]interface{})
	if !ok {
		return false, fmt.Errorf("no spec block found in HelmChart")
	}

	set, ok := spec["set"].(map[string]interface{})
	if !ok {
		return false, fmt.Errorf("no set block found in HelmChart")
	}

	val, ok := set["global.prime.enabled"]
	if !ok {
		return false, fmt.Errorf("global.prime.enabled not found in HelmChart")
	}

	switch v := val.(type) {
	case bool:
		return v, nil
	case string:
		return v == "true", nil
	default:
		return false, fmt.Errorf("global.prime.enabled has unexpected type in HelmChart")
	}
}
