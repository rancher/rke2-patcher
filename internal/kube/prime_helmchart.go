package kube

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrHelmChartNotFound is returned by ChartPrimeEnabled when no HelmChart exists under the given
// name/namespace at all - distinct from a chart that exists with global.prime.enabled set to
// false. Callers that only check the returned bool cannot tell those two cases apart, which
// matters whenever the chart name comes from a Component whose chart may simply not be installed
// under that name on this cluster's topology (e.g. a Canal-specific component on a cluster using
// standalone Calico instead): that is not a Prime licensing problem, and should not be reported
// as one.
var ErrHelmChartNotFound = errors.New("helmchart not found")

// ChartPrimeEnabled reports whether the named HelmChart has global.prime.enabled set, checking
// every HelmChart object found under that name/namespace (there can be more than one with the
// same name across different source repos) and returning true if any of them has it enabled. Not
// named IsPrimeEnabled: a plain Is-predicate implies "yes, no, or something went wrong trying to
// find out", but this also has a third, expected outcome worth its own name - "that chart does not
// exist here" - which is why it is surfaced as ErrHelmChartNotFound (check with errors.Is) rather
// than folded into a false result; callers that care about that distinction should check for it
// before treating a false result as "chart found, Prime disabled".
func ChartPrimeEnabled(chartName string, namespace string) (bool, error) {
	charts, err := ListHelmChartsByIdentity(chartName, namespace)
	if err != nil {
		return false, err
	}
	if len(charts) == 0 {
		return false, ErrHelmChartNotFound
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
