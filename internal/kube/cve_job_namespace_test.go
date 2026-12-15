package kube

import (
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

func TestEnsureNamespaceForScanJobNonInteractiveFailsInsteadOfPrompting(t *testing.T) {
	NonInteractive = true
	t.Cleanup(func() { NonInteractive = false })

	err := ensureNamespaceForScanJob(fake.NewSimpleClientset(), "missing-ns")
	if err == nil || !strings.Contains(err.Error(), `scan namespace "missing-ns" does not exist`) {
		t.Fatalf("expected a clear non-interactive error, got %v", err)
	}
}
