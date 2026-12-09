package patcher

import (
	"fmt"
	"io"
	"strings"

	"dario.cat/mergo"
	helmcontrollerv1 "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	"github.com/rancher/rke2-patcher/internal/components"
	"gopkg.in/yaml.v3"
	syaml "sigs.k8s.io/yaml"
)

const (
	registryEnv = "RKE2_PATCHER_REGISTRY"

	defaultNamespace    = "kube-system"
	defaultRegistryHost = "registry.rancher.com"
)

// BuildHelmChartConfig generates the file path and content for a HelmChartConfig manifest.
//
// imageName is usually derived from the currently running pod rather than component.Repository
// directly, so a patch never clobbers an image that is already pulled through a mirror; see
// imageRepositoryWithoutRegistry for how the two are reconciled.
//
// The file name is derived from the target HelmChartConfig/chart name rather than the
// component name so multiple components that patch the same chart (for example
// `rke2-canal-flannel` and `rke2-canal-calico`) converge on the same manifest file and
// can be merged on subsequent patch runs.
func BuildHelmChartConfig(component components.Component, imageName string, imageTag string) (string, string) {
	repo := imageRepositoryWithoutRegistry(imageName, component.Repository)
	return buildHelmChartConfigForRepository(component, repo, imageTag)
}

// BuildHelmChartConfigWithRepository is like BuildHelmChartConfig, but writes repository
// verbatim instead of normalizing it through imageRepositoryWithoutRegistry. Use it when
// repository is already a repository value in its own right - e.g. recovered from an existing
// HelmChartConfig - rather than a live running-image string that may carry an extra
// registry-mirror host to strip; normalizing it again would misidentify a genuinely custom
// repository's own leading host segment as that kind of prefix and truncate it.
func BuildHelmChartConfigWithRepository(component components.Component, repository string, imageTag string) (string, string) {
	return buildHelmChartConfigForRepository(component, repository, imageTag)
}

func buildHelmChartConfigForRepository(component components.Component, repository string, imageTag string) (string, string) {
	valuesContent := renderValuesContent(component, repository, imageTag)
	content := renderHelmChartConfig(component.HelmChartConfigName, defaultNamespace, valuesContent)
	return content, valuesContent
}

func MergeHelmChartConfigWithContent(generatedContent string, existingContent string) (string, error) {
	generatedHcc, err := parseSingleHelmChartConfig(generatedContent)
	if err != nil {
		return "", fmt.Errorf("failed to parse generated HelmChartConfig: %w", err)
	}

	targetName := strings.TrimSpace(generatedHcc.Name)
	targetNamespace := strings.TrimSpace(generatedHcc.Namespace)
	if targetName == "" || targetNamespace == "" {
		return "", fmt.Errorf("generated HelmChartConfig is missing metadata.name or metadata.namespace")
	}

	mergedHcc := generatedHcc.DeepCopy()
	var mergedSpec helmcontrollerv1.HelmChartConfigSpec

	// If there's existing content, merge it
	if strings.TrimSpace(existingContent) != "" {
		existingHcc, err := parseSingleHelmChartConfig(existingContent)
		if err != nil {
			return "", fmt.Errorf("failed to parse existing HelmChartConfig: %w", err)
		}

		if strings.TrimSpace(existingHcc.Name) == targetName && strings.TrimSpace(existingHcc.Namespace) == targetNamespace {
			mergedSpec, err = mergeHelmChartConfigSpec(existingHcc.Spec, generatedHcc.Spec)
			if err != nil {
				return "", err
			}
			// Start from the existing object so metadata is preserved
			mergedHcc = existingHcc.DeepCopy()
			mergedHcc.Spec = mergedSpec
		}
	} else {
		// No existing, just normalize the generated spec through the standard merge path
		var err error
		mergedSpec, err = mergeHelmChartConfigSpec(helmcontrollerv1.HelmChartConfigSpec{}, generatedHcc.Spec)
		if err != nil {
			return "", err
		}
		mergedHcc.Spec = mergedSpec
	}

	if strings.TrimSpace(mergedHcc.APIVersion) == "" {
		mergedHcc.APIVersion = "helm.cattle.io/v1"
	}
	if strings.TrimSpace(mergedHcc.Kind) == "" {
		mergedHcc.Kind = "HelmChartConfig"
	}

	// Deindent valuesContent before marshaling to get stable block scalar format
	mergedHcc.Spec.ValuesContent = deindentValuesContent(mergedHcc.Spec.ValuesContent)

	// Render the merged HelmChartConfig from the typed object
	contentBytes, err := syaml.Marshal(mergedHcc)
	if err != nil {
		return "", fmt.Errorf("failed to render HelmChartConfig: %w", err)
	}

	return string(contentBytes), nil
}

// HelmChartConfigIdentityFromContent extracts the metadata.name and metadata.namespace from a HelmChartConfig YAML
func HelmChartConfigIdentityFromContent(content string) (string, string, error) {
	hcc, err := parseSingleHelmChartConfig(content)
	if err != nil {
		return "", "", err
	}

	name := strings.TrimSpace(hcc.Name)
	namespace := strings.TrimSpace(hcc.Namespace)
	if name == "" || namespace == "" {
		return "", "", fmt.Errorf("HelmChartConfig content missing metadata.name or metadata.namespace")
	}

	return name, namespace, nil
}

// parseSingleHelmChartConfig parses a YAML into a proper HelmChartConfig object
func parseSingleHelmChartConfig(content string) (*helmcontrollerv1.HelmChartConfig, error) {
	decoder := yaml.NewDecoder(strings.NewReader(content))
	for {
		var obj map[string]any
		err := decoder.Decode(&obj)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(obj) == 0 {
			continue
		}

		raw, err := yaml.Marshal(obj)
		if err != nil {
			return nil, err
		}

		var hcc helmcontrollerv1.HelmChartConfig
		if err := syaml.Unmarshal(raw, &hcc); err != nil {
			return nil, err
		}

		if strings.EqualFold(strings.TrimSpace(hcc.Kind), "HelmChartConfig") {
			return &hcc, nil
		}
	}

	return nil, fmt.Errorf("no HelmChartConfig found")
}

// mergeHelmChartConfigSpec takes two HelmChartConfigSpec objects and merges them
func mergeHelmChartConfigSpec(existing helmcontrollerv1.HelmChartConfigSpec, generated helmcontrollerv1.HelmChartConfigSpec) (helmcontrollerv1.HelmChartConfigSpec, error) {
	merged := existing
	combinedValues, err := mergeValuesContent(existing.ValuesContent, generated.ValuesContent)
	if err != nil {
		return helmcontrollerv1.HelmChartConfigSpec{}, err
	}
	merged.ValuesContent = combinedValues

	generated.ValuesContent = ""
	if err := mergo.Merge(&merged, generated, mergo.WithOverride); err != nil {
		return helmcontrollerv1.HelmChartConfigSpec{}, fmt.Errorf("failed to merge HelmChartConfig spec: %w", err)
	}

	return merged, nil
}

// deepCopyValue copies YAML-decoded values. runtime.DeepCopyJSON cannot be used because it
// panics on the plain int values yaml.v3 produces (e.g. "replicas: 2").
func deepCopyValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		copied := make(map[string]any, len(typed))
		for key, item := range typed {
			copied[key] = deepCopyValue(item)
		}
		return copied
	case []any:
		copied := make([]any, len(typed))
		for index, item := range typed {
			copied[index] = deepCopyValue(item)
		}
		return copied
	default:
		return typed
	}
}

func mergeMapsWithOverride(base map[string]any, overlay map[string]any) (map[string]any, error) {
	result := map[string]any{}
	if base != nil {
		result = deepCopyValue(base).(map[string]any)
	}

	if overlay != nil {
		if err := mergo.Merge(&result, overlay, mergo.WithOverride); err != nil {
			return nil, fmt.Errorf("failed to merge overlay values: %w", err)
		}
	}

	return result, nil
}

// ensureProperIndentation indents the whole block by 4 spaces for block scalar display,
// unless it already is. Every line is shifted by the same amount so nesting is preserved:
// deciding per line would leave keys nested exactly 4 spaces deep (e.g. autoscaler.image.tag)
// behind and corrupt the structure. Comments are preserved.
func ensureProperIndentation(content string) string {
	trimmed := strings.Trim(content, "\n")
	if strings.TrimSpace(trimmed) == "" {
		return ""
	}
	if isProperlyIndented(trimmed) {
		return trimmed
	}
	lines := strings.Split(trimmed, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "" {
			lines[i] = "    " + line
		}
	}
	return strings.Join(lines, "\n")
}

// isProperlyIndented checks if all non-empty lines start with at least 4 spaces.
// This indicates the content is already formatted for use as a YAML block scalar value.
func isProperlyIndented(content string) bool {
	if strings.TrimSpace(content) == "" {
		return true // Empty is considered "properly indented"
	}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.HasPrefix(line, "    ") {
			return false
		}
	}
	return true
}

// normalizeValuesContent parses YAML content, re-marshals it, and adds proper indentation.
func normalizeValuesContent(content string) (string, error) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return "", nil
	}

	var values any
	if err := yaml.Unmarshal([]byte(trimmed), &values); err != nil {
		return "", fmt.Errorf("failed to parse valuesContent: %w", err)
	}

	b, err := yaml.Marshal(values)
	if err != nil {
		return "", err
	}

	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	for i, line := range lines {
		lines[i] = "    " + line
	}

	return strings.Join(lines, "\n"), nil
}

// deindentValuesContent removes one top-level indentation layer (4 spaces).
// This allows syaml.Marshal to emit a stable block scalar format (|-) not |2-.
func deindentValuesContent(content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}

	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	allIndented := true
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.HasPrefix(line, "    ") {
			allIndented = false
			break
		}
	}

	if !allIndented {
		return content
	}

	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines[i] = strings.TrimPrefix(line, "    ")
	}

	return strings.Join(lines, "\n")
}

func mergeValuesContent(existing string, incoming string) (string, error) {
	existingTrimmed := strings.TrimSpace(existing)
	incomingTrimmed := strings.TrimSpace(incoming)

	if existingTrimmed == "" {
		// If incoming already has patcher comments, preserve them by adding indentation if needed.
		if strings.Contains(incoming, "# change made by rke2-patcher") {
			return ensureProperIndentation(incoming), nil
		}
		// If properly indented, preserve as-is. Otherwise normalize.
		if isProperlyIndented(incoming) {
			return incoming, nil
		}
		return normalizeValuesContent(incoming)
	}
	if incomingTrimmed == "" {
		// Same for existing: preserve patcher comments with proper indentation.
		if strings.Contains(existing, "# change made by rke2-patcher") {
			return ensureProperIndentation(existing), nil
		}
		// If properly indented, preserve as-is. Otherwise normalize.
		if isProperlyIndented(existing) {
			return existing, nil
		}
		return normalizeValuesContent(existing)
	}

	var existingValues any
	if err := yaml.Unmarshal([]byte(existing), &existingValues); err != nil {
		return "", fmt.Errorf("failed to parse existing valuesContent: %w", err)
	}

	var incomingValues any
	if err := yaml.Unmarshal([]byte(incoming), &incomingValues); err != nil {
		return "", fmt.Errorf("failed to parse generated valuesContent: %w", err)
	}

	mergedValues := deepCopyValue(incomingValues)
	existingMap, existingIsMap := existingValues.(map[string]any)
	incomingMap, incomingIsMap := incomingValues.(map[string]any)
	if existingIsMap && incomingIsMap {
		mergedMap, err := mergeMapsWithOverride(existingMap, incomingMap)
		if err != nil {
			return "", fmt.Errorf("failed to merge valuesContent maps: %w", err)
		}
		mergedValues = mergedMap
	}

	b, err := yaml.Marshal(mergedValues)
	if err != nil {
		return "", err
	}

	// Indent each line by 4 spaces to match the original style
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	for i, line := range lines {
		lines[i] = "    " + line
	}
	return strings.Join(lines, "\n"), nil
}

func SubtractPatcherValuesContent(existingFileContent, generatedValuesContent string) (string, error) {
	existingHcc, err := parseSingleHelmChartConfig(existingFileContent)
	if err != nil {
		return "", fmt.Errorf("failed to parse existing HelmChartConfig: %w", err)
	}

	existingValuesStr := strings.TrimSpace(existingHcc.Spec.ValuesContent)
	if existingValuesStr == "" {
		return existingFileContent, nil
	}

	trimmedGenerated := strings.TrimSpace(generatedValuesContent)
	if trimmedGenerated == "" {
		return existingFileContent, nil
	}

	var generatedValues map[string]any
	if err := yaml.Unmarshal([]byte(trimmedGenerated), &generatedValues); err != nil {
		return "", fmt.Errorf("failed to parse generated valuesContent: %w", err)
	}

	var existingValues map[string]any
	if err := yaml.Unmarshal([]byte(existingValuesStr), &existingValues); err != nil {
		return "", fmt.Errorf("failed to parse existing valuesContent: %w", err)
	}

	resultValues := deepSubtractMap(existingValues, generatedValues)

	updatedSpec := existingHcc.Spec
	if len(resultValues) == 0 {
		updatedSpec.ValuesContent = ""
	} else {
		b, err := yaml.Marshal(resultValues)
		if err != nil {
			return "", fmt.Errorf("failed to serialize updated valuesContent: %w", err)
		}
		// Indent each line by 4 spaces to match the original style
		lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		for i, line := range lines {
			lines[i] = "    " + line
		}
		updatedSpec.ValuesContent = strings.Join(lines, "\n")
	}

	existingHcc.Spec = updatedSpec

	// Deindent valuesContent before marshaling to get stable block scalar format
	existingHcc.Spec.ValuesContent = deindentValuesContent(existingHcc.Spec.ValuesContent)

	// Render the updated HelmChartConfig from the typed object
	contentBytes, err := syaml.Marshal(existingHcc)
	if err != nil {
		return "", fmt.Errorf("failed to render HelmChartConfig: %w", err)
	}

	return string(contentBytes), nil
}

func deepSubtractMap(base, toRemove map[string]any) map[string]any {
	result := map[string]any{}
	if base != nil {
		result = deepCopyValue(base).(map[string]any)
	}
	for key, removeValue := range toRemove {
		existingValue, found := result[key]
		if !found {
			continue
		}

		removeMap, removeIsMap := removeValue.(map[string]any)
		existingMap, existingIsMap := existingValue.(map[string]any)

		if removeIsMap && existingIsMap {
			subtracted := deepSubtractMap(existingMap, removeMap)
			if len(subtracted) == 0 {
				delete(result, key)
			} else {
				result[key] = subtracted
			}
		} else {
			delete(result, key)
		}
	}
	return result
}

// renderHelmChartConfig generates the content of a HelmChartConfig manifest for the given component, chart, and image details
func renderHelmChartConfig(chartName string, namespace string, valuesContent string) string {
	return fmt.Sprintf(`apiVersion: helm.cattle.io/v1
kind: HelmChartConfig
metadata:
  name: %s
  namespace: %s
spec:
  valuesContent: |-
%s
`, chartName, namespace, valuesContent)
}

// valueNode is a small, insertion-ordered tree used only to merge a component's declared
// ImagePaths (which can share prefixes, e.g. rke2-canal-calico's four images all nest under
// "calico") into one coherent block, preserving declaration order - a plain Go map would
// randomize sibling order on every render.
type valueNode struct {
	order    []string
	children map[string]*valueNode
	leaf     bool
	tagField string
}

func newValueNode() *valueNode {
	return &valueNode{children: map[string]*valueNode{}}
}

func (n *valueNode) child(key string) *valueNode {
	if existing, found := n.children[key]; found {
		return existing
	}
	child := newValueNode()
	n.children[key] = child
	n.order = append(n.order, key)
	return child
}

func buildValueTree(imagePaths []components.ImagePath) *valueNode {
	root := newValueNode()
	for _, imagePath := range imagePaths {
		node := root
		for _, segment := range imagePath.Prefix {
			node = node.child(segment)
		}
		node.leaf = true
		node.tagField = imagePath.TagField
		if node.tagField == "" {
			node.tagField = "tag"
		}
	}
	return root
}

// renderNode walks a valueNode depth-first, emitting one "<indent>key: # comment" line per
// level (4 spaces at the root, +2 per level, matching the block-scalar indentation the rest of
// this file expects) and, at each leaf, its repository/tag field lines.
func renderNode(node *valueNode, depth int, imageName string, imageTag string, lines *[]string) {
	indent := strings.Repeat(" ", 4+2*depth)
	for _, key := range node.order {
		child := node.children[key]
		*lines = append(*lines, indent+key+": # change made by rke2-patcher")
		if child.leaf {
			leafIndent := strings.Repeat(" ", 4+2*(depth+1))
			*lines = append(*lines, leafIndent+"repository: "+imageName+" # change made by rke2-patcher")
			*lines = append(*lines, leafIndent+child.tagField+": "+imageTag+" # change made by rke2-patcher")
			continue
		}
		renderNode(child, depth+1, imageName, imageTag, lines)
	}
}

// renderValuesContent generates the valuesContent block for the HelmChartConfig, driven
// entirely by the component's own declared ImagePaths.
func renderValuesContent(component components.Component, imageName string, imageTag string) string {
	root := buildValueTree(component.ImagePaths)
	var lines []string
	renderNode(root, 0, imageName, imageTag, &lines)
	return strings.Join(lines, "\n")
}

// imageRepositoryWithoutRegistry undoes whatever registry prefix a running image may carry,
// so a patch never bakes one into the HelmChartConfig (the chart, or system-default-registry's
// own mirroring, is what's responsible for adding it back at render/pull time).
//
// componentRepository, the component's known upstream path, is the authoritative source of
// truth for this: if imageName ends with it, everything before that suffix is the registry
// prefix, however many segments (host, host:port, host/org, ...) it has. This also makes the
// result self-healing if a prefix was already baked in by mistake on a previous patch.
//
// When imageName does not share that suffix at all - a genuinely renamed/custom mirror, for
// example - fall back to stripping only a single leading segment that looks like a registry
// host, which is all a plain "system-default-registry: host[:port]" ever requires.
func imageRepositoryWithoutRegistry(imageName string, componentRepository string) string {
	if componentRepository != "" {
		if imageName == componentRepository {
			return imageName
		}
		if strings.HasSuffix(imageName, "/"+componentRepository) {
			return componentRepository
		}
	}

	parts := strings.Split(imageName, "/")
	if len(parts) < 2 {
		return imageName
	}

	first := strings.ToLower(parts[0])
	hasRegistryPrefix := strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost"
	if !hasRegistryPrefix {
		return imageName
	}

	return strings.Join(parts[1:], "/")
}
