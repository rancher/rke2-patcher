package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ManagedCRDNames lists every CustomResourceDefinition this controller depends on having a
// matching schema for - the full plural.group name, the same convention clusterrole.yaml's RBAC
// resourceNames already use. Add the new name here, and the matching
// +kubebuilder:metadata:annotations marker on the new type, whenever a new CRD is introduced - see
// ADR 0003.
var ManagedCRDNames = []string{
	"imagepatches.patcher.rke2.cattle.io",
	"cvescanpolicies.patcher.rke2.cattle.io",
	"componentcvereports.patcher.rke2.cattle.io",
}

// CheckCRDBundleVersions verifies every CRD in names carries the
// v1alpha1.BundleVersionAnnotation this controller build expects. reader should be the manager's
// API reader (mgr.GetAPIReader()), not its cached client: this check runs before the manager
// starts, so the cache's informers are not synced (or running) yet. Helm never updates a chart's
// CRDs on `helm upgrade` (ADR 0003) - this is the only thing standing between an upgraded
// controller and a CRD schema it was never built against, so it fails loudly on a mismatch in
// either direction, not only an older value: there is no guarantee a newer schema is backward
// compatible either.
func CheckCRDBundleVersions(ctx context.Context, reader client.Reader, names []string) error {
	var problems []string
	for _, name := range names {
		var crd apiextensionsv1.CustomResourceDefinition
		if err := reader.Get(ctx, client.ObjectKey{Name: name}, &crd); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if got := crd.Annotations[v1alpha1.BundleVersionAnnotation]; got != v1alpha1.ExpectedBundleVersion {
			problems = append(problems, fmt.Sprintf("%s: found bundle-version %q, this controller requires %q - reapply this chart version's CRDs (README, \"Upgrading and uninstalling\")", name, got, v1alpha1.ExpectedBundleVersion))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("CRD bundle-version check failed:\n  %s", strings.Join(problems, "\n  "))
}
