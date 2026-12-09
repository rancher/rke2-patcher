package patcher

import (
	"strings"
	"testing"
)

const patcherComment = "# change made by rke2-patcher"

func TestRenderValuesContent_AddsPatcherCommentToImageAndRepositoryLines(t *testing.T) {
	valuesForIngress := renderValuesContent(mustComponent(t, "rke2-ingress-nginx"), "rancher/hardened-ingress-nginx", "v1.0.0")
	if !strings.Contains(valuesForIngress, "repository: rancher/hardened-ingress-nginx # change made by rke2-patcher") {
		t.Fatalf("expected ingress repository line to include patcher comment, got:\n%s", valuesForIngress)
	}
	if !strings.Contains(valuesForIngress, "primeTag: v1.0.0 # change made by rke2-patcher") {
		t.Fatalf("expected ingress tag line to include patcher comment, got:\n%s", valuesForIngress)
	}
}

func TestRenderValuesContent_AllGeneratedLinesHavePatcherComment(t *testing.T) {
	tests := []struct {
		name          string
		componentName string
		imageName     string
		imageTag      string
	}{
		{name: "default", componentName: "rke2-traefik", imageName: "rancher/hardened-traefik", imageTag: "v3.6.9"},
		{name: "ingress nginx", componentName: "rke2-ingress-nginx", imageName: "rancher/hardened-ingress-nginx", imageTag: "v1.0.0"},
		{name: "canal calico", componentName: "rke2-canal-calico", imageName: "rancher/hardened-calico", imageTag: "v1.0.0"},
		{name: "canal flannel", componentName: "rke2-canal-flannel", imageName: "rancher/hardened-flannel", imageTag: "v1.0.0"},
		{name: "plain flannel", componentName: "rke2-flannel", imageName: "rancher/hardened-flannel", imageTag: "v1.0.0"},
		{name: "coredns autoscaler", componentName: "rke2-coredns-cluster-autoscaler", imageName: "rancher/hardened-cluster-autoscaler", imageTag: "v1.10.3"},
		{name: "dns node cache", componentName: "rke2-dns-node-cache", imageName: "rancher/hardened-dns-node-cache", imageTag: "1.26.7-build20260310"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := renderValuesContent(mustComponent(t, tt.componentName), tt.imageName, tt.imageTag)
			for _, line := range strings.Split(values, "\n") {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					continue
				}
				if !strings.Contains(line, patcherComment) {
					t.Fatalf("expected every generated line to include patcher comment, missing on line %q\nfull values:\n%s", line, values)
				}
			}
		})
	}
}

func TestBuildHelmChartConfigWithDataDir_GeneratedContentParsesForPatchedComponents(t *testing.T) {
	tests := []struct {
		name          string
		componentName string
		imageName     string
		imageTag      string
	}{
		{name: "default", componentName: "rke2-traefik", imageName: "rancher/hardened-traefik", imageTag: "v3.6.9"},
		{name: "ingress nginx", componentName: "rke2-ingress-nginx", imageName: "rancher/hardened-ingress-nginx", imageTag: "v1.0.0"},
		{name: "canal calico", componentName: "rke2-canal-calico", imageName: "rancher/hardened-calico", imageTag: "v1.0.0"},
		{name: "canal flannel", componentName: "rke2-canal-flannel", imageName: "rancher/hardened-flannel", imageTag: "v1.0.0"},
		{name: "coredns autoscaler", componentName: "rke2-coredns-cluster-autoscaler", imageName: "rancher/hardened-cluster-autoscaler", imageTag: "v1.10.3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, valuesContent := BuildHelmChartConfig(mustComponent(t, tt.componentName), tt.imageName, tt.imageTag)

			if strings.TrimSpace(valuesContent) == "" {
				t.Fatal("expected non-empty valuesContent, got empty content")
			}
		})
	}
}

// system-default-registry can prefix a running image's repository with just a bare host
// (e.g. "registry.rancher.com") or with a host plus extra path segments (e.g.
// "suse-registry.local:5000/rancher-prime"). BuildHelmChartConfig must always write back the
// component's own canonical repository, never a registry prefix, however many segments it has
// or however it got there - including if a previous patch already baked one in by mistake.
func TestBuildHelmChartConfig_StripsRegistryPrefixFromRepository(t *testing.T) {
	const componentRepository = "rancher/hardened-traefik"
	component := mustComponent(t, "rke2-traefik")

	tests := []struct {
		name      string
		imageName string
	}{
		{name: "no prefix", imageName: componentRepository},
		{name: "bare host prefix", imageName: "registry.rancher.com/" + componentRepository},
		{name: "host and port prefix", imageName: "suse-registry.local:5000/" + componentRepository},
		{name: "host with an extra path segment", imageName: "suse-registry.local:5000/rancher-prime/" + componentRepository},
		{name: "already double-prefixed by a previous bug", imageName: "suse-registry.local:5000/rancher-prime/rancher-prime/" + componentRepository},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, valuesContent := BuildHelmChartConfig(component, tt.imageName, "v3.7.17-build20261110")

			want := "repository: " + componentRepository + " # change made by rke2-patcher"
			if !strings.Contains(valuesContent, want) {
				t.Fatalf("expected %q, got:\n%s", want, valuesContent)
			}
		})
	}
}

// When the running image's repository does not share the component's canonical suffix at all -
// a genuinely renamed/custom mirror - BuildHelmChartConfig falls back to stripping only a
// single leading host-looking segment, same as before this function knew about
// component.Repository.
func TestBuildHelmChartConfig_FallsBackToHostHeuristicForUnrelatedRepository(t *testing.T) {
	_, valuesContent := BuildHelmChartConfig(mustComponent(t, "rke2-traefik"), "myregistry.example.com/myorg/renamed-traefik", "v3.7.17-build20261110")

	want := "repository: myorg/renamed-traefik # change made by rke2-patcher"
	if !strings.Contains(valuesContent, want) {
		t.Fatalf("expected %q, got:\n%s", want, valuesContent)
	}
}

// A custom/mirrored repository recovered from an existing HelmChartConfig (not a live
// running-image string) must be written verbatim - BuildHelmChartConfig's host-stripping
// heuristic would otherwise mistake its own leading host segment for a mirror prefix to strip.
func TestBuildHelmChartConfigWithRepository_PreservesCustomRepositoryVerbatim(t *testing.T) {
	_, valuesContent := BuildHelmChartConfigWithRepository(mustComponent(t, "rke2-traefik"), "myregistry.example.com/myorg/renamed-traefik", "v3.7.17-build20261110")

	want := "repository: myregistry.example.com/myorg/renamed-traefik # change made by rke2-patcher"
	if !strings.Contains(valuesContent, want) {
		t.Fatalf("expected %q, got:\n%s", want, valuesContent)
	}
}

func TestRenderValuesContent_CanalCalicoPatchesFourCalicoImageKeys(t *testing.T) {
	values := renderValuesContent(mustComponent(t, "rke2-canal-calico"), "rancher/hardened-calico", "v3.31.4")

	if !strings.Contains(values, "cniImage:") || !strings.Contains(values, "nodeImage:") || !strings.Contains(values, "flexvolImage:") || !strings.Contains(values, "kubeControllerImage:") {
		t.Fatalf("expected canal-calico values to patch cni/node/flexvol/kubeController images, got:\n%s", values)
	}
}

func TestRenderValuesContent_CoreDNSClusterAutoscalerUsesAutoscalerImageKeys(t *testing.T) {
	values := renderValuesContent(mustComponent(t, "rke2-coredns-cluster-autoscaler"), "rancher/hardened-cluster-autoscaler", "v1.10.3")

	if !strings.Contains(values, "autoscaler:") || !strings.Contains(values, "image:") {
		t.Fatalf("expected coredns-cluster-autoscaler values to patch autoscaler.image keys, got:\n%s", values)
	}

	if !strings.Contains(values, "repository: rancher/hardened-cluster-autoscaler") || !strings.Contains(values, "tag: v1.10.3") {
		t.Fatalf("expected coredns-cluster-autoscaler values to include repository/tag override, got:\n%s", values)
	}
}

func TestRenderValuesContent_DnsNodeCacheUsesNodelocalImageKeys(t *testing.T) {
	values := renderValuesContent(mustComponent(t, "rke2-dns-node-cache"), "rancher/hardened-dns-node-cache", "1.26.7-build20260310")

	if !strings.Contains(values, "nodelocal:") || !strings.Contains(values, "image:") || !strings.Contains(values, "initimage:") {
		t.Fatalf("expected dns-node-cache values to patch both nodelocal.image and nodelocal.initimage keys, got:\n%s", values)
	}
	if strings.Count(values, "repository: rancher/hardened-dns-node-cache") != 2 || strings.Count(values, "tag: 1.26.7-build20260310") != 2 {
		t.Fatalf("expected dns-node-cache values to include repository/tag override at both image and initimage, got:\n%s", values)
	}
}
