package components

import (
	"fmt"
	"sort"
	"strings"
)

type Component struct {
	Name                string
	Repository          string
	HelmChartConfigName string
	Workload            WorkloadRef
	// ImagePaths are the chart value paths this component's image is patched at. Most
	// components have exactly one; rke2-canal-calico has four, all sharing one image.
	ImagePaths []ImagePath
}

type WorkloadRef struct {
	Kind      string
	Namespace string
	Name      string
}

// ImagePath is one chart value path a component's image is written to: a nested prefix
// (e.g. []string{"controller", "image"}) ending in a repository field and a tag field.
// The repository field is always named "repository"; TagField defaults to "tag" when empty
// (rke2-ingress-nginx is the only component using "primeTag" instead, today).
type ImagePath struct {
	Prefix   []string
	TagField string
}

var registry = map[string]Component{
	"rke2-traefik": {
		Repository:          "rancher/hardened-traefik",
		HelmChartConfigName: "rke2-traefik",
		Workload: WorkloadRef{
			Kind:      "daemonset",
			Namespace: "kube-system",
			Name:      "rke2-traefik",
		},
		ImagePaths: []ImagePath{{Prefix: []string{"image"}}},
	},
	"rke2-ingress-nginx": {
		Repository:          "rancher/nginx-ingress-controller",
		HelmChartConfigName: "rke2-ingress-nginx",
		Workload: WorkloadRef{
			Kind:      "daemonset",
			Namespace: "kube-system",
			Name:      "rke2-ingress-nginx-controller",
		},
		ImagePaths: []ImagePath{{Prefix: []string{"controller", "image"}, TagField: "primeTag"}},
	},
	"rke2-coredns": {
		Repository:          "rancher/hardened-coredns",
		HelmChartConfigName: "rke2-coredns",
		Workload: WorkloadRef{
			Kind:      "deployment",
			Namespace: "kube-system",
			Name:      "rke2-coredns-rke2-coredns",
		},
		ImagePaths: []ImagePath{{Prefix: []string{"image"}}},
	},
	"rke2-dns-node-cache": {
		Repository:          "rancher/hardened-dns-node-cache",
		HelmChartConfigName: "rke2-coredns",
		Workload: WorkloadRef{
			Kind:      "daemonset",
			Namespace: "kube-system",
			Name:      "node-local-dns",
		},
		// node-local-dns's chart has two image fields: "image" (the node-cache container) and
		// "initimage" (the wait-coredns init container) - both must move together, or rollout
		// detection (which scans init containers too) never sees a fully-patched pod.
		ImagePaths: []ImagePath{
			{Prefix: []string{"nodelocal", "image"}},
			{Prefix: []string{"nodelocal", "initimage"}},
		},
	},
	"rke2-metrics-server": {
		Repository:          "rancher/hardened-k8s-metrics-server",
		HelmChartConfigName: "rke2-metrics-server",
		Workload: WorkloadRef{
			Kind:      "deployment",
			Namespace: "kube-system",
			Name:      "rke2-metrics-server",
		},
		ImagePaths: []ImagePath{{Prefix: []string{"image"}}},
	},
	"rke2-flannel": {
		Repository:          "rancher/hardened-flannel",
		HelmChartConfigName: "rke2-flannel",
		Workload: WorkloadRef{
			Kind:      "daemonset",
			Namespace: "kube-system",
			Name:      "kube-flannel-ds",
		},
		ImagePaths: []ImagePath{{Prefix: []string{"flannel", "image"}}},
	},
	"rke2-canal-calico": {
		Repository:          "rancher/hardened-calico",
		HelmChartConfigName: "rke2-canal",
		Workload: WorkloadRef{
			Kind:      "daemonset",
			Namespace: "kube-system",
			Name:      "rke2-canal",
		},
		ImagePaths: []ImagePath{
			{Prefix: []string{"calico", "cniImage"}},
			{Prefix: []string{"calico", "nodeImage"}},
			{Prefix: []string{"calico", "flexvolImage"}},
			{Prefix: []string{"calico", "kubeControllerImage"}},
		},
	},
	"rke2-canal-flannel": {
		Repository:          "rancher/hardened-flannel",
		HelmChartConfigName: "rke2-canal",
		Workload: WorkloadRef{
			Kind:      "daemonset",
			Namespace: "kube-system",
			Name:      "rke2-canal",
		},
		ImagePaths: []ImagePath{{Prefix: []string{"flannel", "image"}}},
	},
	"rke2-coredns-cluster-autoscaler": {
		Repository:          "rancher/hardened-cluster-autoscaler",
		HelmChartConfigName: "rke2-coredns",
		Workload: WorkloadRef{
			Kind:      "deployment",
			Namespace: "kube-system",
			Name:      "rke2-coredns-rke2-coredns-autoscaler",
		},
		ImagePaths: []ImagePath{{Prefix: []string{"autoscaler", "image"}}},
	},
	"rke2-snapshot-controller": {
		Repository:          "rancher/hardened-snapshot-controller",
		HelmChartConfigName: "rke2-snapshot-controller",
		Workload: WorkloadRef{
			Kind:      "deployment",
			Namespace: "kube-system",
			Name:      "rke2-snapshot-controller",
		},
		ImagePaths: []ImagePath{{Prefix: []string{"controller", "image"}}},
	},
}

// Resolves the component struct of the chosen component
func Resolve(name string) (Component, error) {
	canonicalName, found := canonicalName(name)
	component, found := registry[canonicalName]
	if !found {
		return Component{}, fmt.Errorf("unsupported component %q", name)
	}

	component.Name = canonicalName

	return component, nil
}

func Supported() []string {
	items := make([]string, 0, len(registry))
	for name := range registry {
		items = append(items, name)
	}
	sort.Strings(items)

	return items
}

func CLIName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}

	if canonicalName, found := canonicalName(trimmed); found {
		return canonicalName
	}

	return trimmed
}

func SameComponent(a string, b string) bool {
	return strings.EqualFold(CLIName(a), CLIName(b))
}

func canonicalName(name string) (string, bool) {
	normalizedName := strings.ToLower(strings.TrimSpace(name))
	if normalizedName == "" {
		return "", false
	}

	if _, found := registry[normalizedName]; found {
		return normalizedName, true
	}

	return normalizedName, false
}
