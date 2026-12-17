package patcher

import (
	"strings"
	"testing"

	"github.com/rancher/rke2-patcher/internal/components"
	"go.yaml.in/yaml/v3"
)

// Layouts copied from the charts bundled with RKE2 v1.35.3+rke2r3 (and nginx from a Prime cluster)
const (
	corednsChartValues = `
image:
  repository: rancher/hardened-coredns
  tag: "v1.14.2-build20260310"
autoscaler:
  image:
    repository: rancher/hardened-cluster-autoscaler
    tag: "v1.10.3-build20260206"
nodelocal:
  image:
    repository: rancher/hardened-dns-node-cache
    tag: "1.26.7-build20260310"
  initimage:
    repository: rancher/hardened-dns-node-cache
    tag: "1.26.7-build20260310"
`
	canalChartValues = `
flannel:
  image:
    repository: rancher/hardened-flannel
    tag: v0.28.2-build20260327
calico:
  cniImage:
    repository: rancher/hardened-calico
    tag: v3.31.4-build20260327
  nodeImage:
    repository: rancher/hardened-calico
    tag: v3.31.4-build20260327
  flexvolImage:
    repository: rancher/hardened-calico
    tag: v3.31.4-build20260327
  kubeControllerImage:
    repository: rancher/hardened-calico
    tag: v3.31.4-build20260327
`
	nginxChartValues = `
controller:
  image:
    repository: rancher/nginx-ingress-controller
    tag: "v1.14.5-hardened2"
    primeTag: "v1.14.5-prime3"
`
	snapshotChartValues = `
controller:
  image:
    repository: rancher/hardened-snapshot-controller
    tag: "v8.4.0-build20260205"
`
)

func chartValues(t *testing.T, raw string) map[string]any {
	t.Helper()
	values := map[string]any{}
	if err := yaml.Unmarshal([]byte(raw), &values); err != nil {
		t.Fatal(err)
	}
	return values
}

func mustComponent(t *testing.T, name string) components.Component {
	t.Helper()
	component, err := components.Resolve(name)
	if err != nil {
		t.Fatalf("failed to resolve component %q: %v", name, err)
	}
	return component
}

func TestBundledImageTag(t *testing.T) {
	cases := []struct {
		component, values, want string
	}{
		{"rke2-coredns", corednsChartValues, "v1.14.2-build20260310"},
		{"rke2-coredns-cluster-autoscaler", corednsChartValues, "v1.10.3-build20260206"},
		{"rke2-dns-node-cache", corednsChartValues, "1.26.7-build20260310"},
		{"rke2-canal-calico", canalChartValues, "v3.31.4-build20260327"},
		{"rke2-canal-flannel", canalChartValues, "v0.28.2-build20260327"},
		{"rke2-ingress-nginx", nginxChartValues, "v1.14.5-prime3"},
		{"rke2-snapshot-controller", snapshotChartValues, "v8.4.0-build20260205"},
	}
	for _, tc := range cases {
		got, err := BundledImageTag(mustComponent(t, tc.component), chartValues(t, tc.values))
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, err %v; want %q", tc.component, got, err, tc.want)
		}
	}
}

// BundledImageTag must refuse a chart value path whose repository belongs to a different
// image, instead of silently returning that other image's tag as if it were the component's
// own baseline.
func TestBundledImageTagRefusesPathOfAnotherImage(t *testing.T) {
	mismatched := components.Component{
		Name:                "rke2-dns-node-cache",
		Repository:          "rancher/hardened-dns-node-cache",
		HelmChartConfigName: "rke2-coredns",
		// Deliberately pointed at CoreDNS's own image path, not nodelocal.image.
		ImagePaths: []components.ImagePath{{Prefix: []string{"image"}}},
	}

	_, err := BundledImageTag(mismatched, chartValues(t, corednsChartValues))
	if err == nil || !strings.Contains(err.Error(), "rancher/hardened-coredns") {
		t.Fatalf("expected repository mismatch, got %v", err)
	}
}

func TestBundledImageTagMissingPath(t *testing.T) {
	_, err := BundledImageTag(mustComponent(t, "rke2-traefik"), chartValues(t, "ports:\n  web: 80\n"))
	if err == nil || !strings.Contains(err.Error(), "no default value at image.tag") {
		t.Fatalf("expected missing path error, got %v", err)
	}
}

func TestHelmChartConfigAnnotations(t *testing.T) {
	generated, _ := BuildHelmChartConfig(mustComponent(t, "rke2-traefik"), "rancher/hardened-traefik", "v3.6.12-build20260409")
	merged, err := MergeHelmChartConfigWithContent(generated, existingWithIntegers)
	if err != nil {
		t.Fatal(err)
	}

	annotated, err := SetHelmChartConfigAnnotation(merged, "patcher.rke2.cattle.io/rke2-traefik", "v1.35.3+rke2r3", false)
	if err != nil {
		t.Fatal(err)
	}
	value, found, err := HelmChartConfigAnnotation(annotated, "patcher.rke2.cattle.io/rke2-traefik")
	if err != nil || !found || value != "v1.35.3+rke2r3" {
		t.Fatalf("annotation = %q found=%v err=%v", value, found, err)
	}
	if present, _, err := CompareGeneratedValues(annotated, mustValues(t, "v3.6.12-build20260409")); err != nil || !present {
		t.Fatalf("annotating changed the values (present=%v err=%v):\n%s", present, err, annotated)
	}

	removed, err := SetHelmChartConfigAnnotation(annotated, "patcher.rke2.cattle.io/rke2-traefik", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, _ := HelmChartConfigAnnotation(removed, "patcher.rke2.cattle.io/rke2-traefik"); found {
		t.Fatal("annotation not removed")
	}
	if !strings.Contains(removed, "replicas: 2") {
		t.Fatalf("removing the annotation lost values:\n%s", removed)
	}
}

func TestSnapshotControllerValuesMatchChart(t *testing.T) {
	paths := ImageTagPaths(mustComponent(t, "rke2-snapshot-controller"))
	if len(paths) != 1 || strings.Join(paths[0], ".") != "controller.image.tag" {
		t.Fatalf("paths = %v", paths)
	}
}

// Closes the exact failure shape behind the rke2-snapshot-controller and rke2-dns-node-cache
// gaps: every registered component must resolve to at least one image path, caught here at
// test time rather than the first time someone tries to patch a newly added component.
func TestEveryRegisteredComponentHasImagePaths(t *testing.T) {
	for _, name := range components.Supported() {
		component, err := components.Resolve(name)
		if err != nil {
			t.Fatalf("failed to resolve %q: %v", name, err)
		}
		paths := ImageTagPaths(component)
		if len(paths) == 0 {
			t.Errorf("component %q has no declared image paths", name)
		}
	}
}

func TestAppliedImageRepository_ReadsMirroredRepository(t *testing.T) {
	existingContent := `apiVersion: helm.cattle.io/v1
kind: HelmChartConfig
metadata:
  name: rke2-traefik
  namespace: kube-system
spec:
  valuesContent: |-
    image:
      repository: myregistry.example.com/myorg/renamed-traefik
      tag: v3.4.0
`
	repo, found, err := AppliedImageRepository(existingContent, mustComponent(t, "rke2-traefik"))
	if err != nil || !found || repo != "myregistry.example.com/myorg/renamed-traefik" {
		t.Fatalf("repo=%q found=%v err=%v", repo, found, err)
	}
}

func TestAppliedImageRepository_NoExistingContentIsNotFound(t *testing.T) {
	repo, found, err := AppliedImageRepository("", mustComponent(t, "rke2-traefik"))
	if err != nil || found || repo != "" {
		t.Fatalf("expected not found for empty content, got repo=%q found=%v err=%v", repo, found, err)
	}
}

func mustValues(t *testing.T, tag string) string {
	t.Helper()
	_, values := BuildHelmChartConfig(mustComponent(t, "rke2-traefik"), "rancher/hardened-traefik", tag)
	return values
}
