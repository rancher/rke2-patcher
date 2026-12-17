package patcher

import (
	"fmt"
	"strings"

	"github.com/rancher/rke2-patcher/internal/components"
	"go.yaml.in/yaml/v3"
)

// ImageTagPaths returns the chart value paths the patcher writes the image tag to for a
// component (several for rke2-canal-calico), read directly from the component's own
// declaration so it can never disagree with what the patcher writes.
func ImageTagPaths(component components.Component) [][]string {
	paths := make([][]string, 0, len(component.ImagePaths))
	for _, imagePath := range component.ImagePaths {
		tagField := imagePath.TagField
		if tagField == "" {
			tagField = "tag"
		}
		paths = append(paths, append(append([]string(nil), imagePath.Prefix...), tagField))
	}
	return paths
}

// BundledImageTag reads the bundled image tag of a component from its chart's default
// values, at the same paths the patcher writes. It checks that the repository next to each
// tag is the component's repository, so a patcher path that points at another image of a
// shared chart is reported instead of silently returning the wrong baseline.
func BundledImageTag(component components.Component, chartValues map[string]any) (string, error) {
	paths := ImageTagPaths(component)

	// component.Repository is passed as both arguments: it is already the canonical
	// repository, so there is nothing to strip a prefix against other than itself.
	expectedRepository := imageRepositoryWithoutRegistry(component.Repository, component.Repository)
	bundledTag := ""
	for _, path := range paths {
		tag, found := lookupString(chartValues, path)
		if !found || tag == "" {
			return "", fmt.Errorf("chart %s has no default value at %s", component.HelmChartConfigName, strings.Join(path, "."))
		}

		repositoryPath := append(append([]string(nil), path[:len(path)-1]...), "repository")
		chartRepository, _ := lookupString(chartValues, repositoryPath)
		if imageRepositoryWithoutRegistry(chartRepository, component.Repository) != expectedRepository {
			return "", fmt.Errorf("chart %s sets %s to %q, not %q: the patcher would override another image", component.HelmChartConfigName, strings.Join(repositoryPath, "."), chartRepository, expectedRepository)
		}

		if bundledTag != "" && tag != bundledTag {
			return "", fmt.Errorf("chart %s bundles different tags for %s (%s and %s)", component.HelmChartConfigName, component.Name, bundledTag, tag)
		}
		bundledTag = tag
	}

	return bundledTag, nil
}

// appliedValues parses a HelmChartConfig's valuesContent and returns it alongside the chart
// value paths the patcher writes a component's image at. values is nil (with no error) when
// content is empty or the component has no declared image paths - there is nothing applied yet.
func appliedValues(content string, component components.Component) (map[string]any, [][]string, error) {
	if strings.TrimSpace(content) == "" {
		return nil, nil, nil
	}
	hcc, err := parseSingleHelmChartConfig(content)
	if err != nil {
		return nil, nil, err
	}
	values := map[string]any{}
	if err := yaml.Unmarshal([]byte(hcc.Spec.ValuesContent), &values); err != nil {
		return nil, nil, fmt.Errorf("failed to parse valuesContent: %w", err)
	}

	paths := ImageTagPaths(component)
	if len(paths) == 0 {
		return nil, nil, nil
	}
	return values, paths, nil
}

// AppliedImageTag reads the image tag a HelmChartConfig currently sets for a component, at
// the paths the patcher writes. It returns false if the values are not set.
func AppliedImageTag(content string, component components.Component) (string, bool, error) {
	values, paths, err := appliedValues(content, component)
	if err != nil || values == nil {
		return "", false, err
	}
	tag, found := lookupString(values, paths[0])
	return tag, found && tag != "", nil
}

// AppliedImageRepository reads the image repository a HelmChartConfig currently sets for a
// component, at the paths the patcher writes. It returns false if the values are not set. Used
// to preserve a custom/mirrored repository a previous patch already applied, for the rare case
// where the running pod - the usual source of the current repository - cannot be read.
func AppliedImageRepository(content string, component components.Component) (string, bool, error) {
	values, paths, err := appliedValues(content, component)
	if err != nil || values == nil {
		return "", false, err
	}
	repositoryPath := append(append([]string(nil), paths[0][:len(paths[0])-1]...), "repository")
	repo, found := lookupString(values, repositoryPath)
	return repo, found && repo != "", nil
}

func lookupString(values map[string]any, path []string) (string, bool) {
	var current any = values
	for _, key := range path {
		asMap, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		if current, ok = asMap[key]; !ok {
			return "", false
		}
	}
	if current == nil {
		return "", false
	}
	return strings.TrimSpace(fmt.Sprint(current)), true
}
