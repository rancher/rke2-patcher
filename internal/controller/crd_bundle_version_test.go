package controller

import (
	"context"
	"strings"
	"testing"

	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newCRDTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to build scheme: %v", err)
	}
	return scheme
}

func crdWithAnnotation(name, version string) *apiextensionsv1.CustomResourceDefinition {
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if version != "" {
		crd.Annotations = map[string]string{v1alpha1.BundleVersionAnnotation: version}
	}
	return crd
}

func TestCheckCRDBundleVersionsAllMatch(t *testing.T) {
	reader := fake.NewClientBuilder().
		WithScheme(newCRDTestScheme(t)).
		WithObjects(crdWithAnnotation("imagepatches.patcher.rke2.cattle.io", v1alpha1.ExpectedBundleVersion)).
		Build()

	if err := CheckCRDBundleVersions(context.Background(), reader, []string{"imagepatches.patcher.rke2.cattle.io"}); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestCheckCRDBundleVersionsMissingAnnotation(t *testing.T) {
	reader := fake.NewClientBuilder().
		WithScheme(newCRDTestScheme(t)).
		WithObjects(crdWithAnnotation("imagepatches.patcher.rke2.cattle.io", "")).
		Build()

	err := CheckCRDBundleVersions(context.Background(), reader, []string{"imagepatches.patcher.rke2.cattle.io"})
	if err == nil {
		t.Fatal("expected an error for a CRD with no bundle-version annotation")
	}
	if !strings.Contains(err.Error(), "imagepatches.patcher.rke2.cattle.io") {
		t.Fatalf("expected the error to name the offending CRD, got: %v", err)
	}
}

// An older OR newer annotation value than expected must both fail: there is no guarantee a newer
// schema is backward compatible either, so this is not a ">=" comparison.
func TestCheckCRDBundleVersionsMismatchEitherDirection(t *testing.T) {
	for _, tt := range []struct {
		name  string
		found string
	}{
		{name: "older", found: "0"},
		{name: "newer", found: "2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := fake.NewClientBuilder().
				WithScheme(newCRDTestScheme(t)).
				WithObjects(crdWithAnnotation("imagepatches.patcher.rke2.cattle.io", tt.found)).
				Build()

			if err := CheckCRDBundleVersions(context.Background(), reader, []string{"imagepatches.patcher.rke2.cattle.io"}); err == nil {
				t.Fatalf("expected an error for bundle-version %q (expected %q)", tt.found, v1alpha1.ExpectedBundleVersion)
			}
		})
	}
}

func TestCheckCRDBundleVersionsMissingCRD(t *testing.T) {
	reader := fake.NewClientBuilder().WithScheme(newCRDTestScheme(t)).Build()

	err := CheckCRDBundleVersions(context.Background(), reader, []string{"imagepatches.patcher.rke2.cattle.io"})
	if err == nil {
		t.Fatal("expected an error when the CRD does not exist at all")
	}
}

func TestCheckCRDBundleVersionsReportsEveryMismatch(t *testing.T) {
	reader := fake.NewClientBuilder().
		WithScheme(newCRDTestScheme(t)).
		WithObjects(
			crdWithAnnotation("imagepatches.patcher.rke2.cattle.io", "0"),
			crdWithAnnotation("componentcvereports.patcher.rke2.cattle.io", "0"),
		).
		Build()

	err := CheckCRDBundleVersions(context.Background(), reader, []string{
		"imagepatches.patcher.rke2.cattle.io",
		"componentcvereports.patcher.rke2.cattle.io",
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, name := range []string{"imagepatches.patcher.rke2.cattle.io", "componentcvereports.patcher.rke2.cattle.io"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("expected the error to name %q, got: %v", name, err)
		}
	}
}
