package clistate

import (
	"fmt"
	"testing"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// memoryStore fails the first `conflicts` saves to exercise the retry loop
type memoryStore struct {
	state     State
	version   int
	conflicts int
}

func (m *memoryStore) Load(string) (State, string, error) {
	copied := State{Entries: map[string]Entry{}}
	for key, entry := range m.state.Entries {
		copied.Entries[key] = entry
	}
	return copied, fmt.Sprint(m.version), nil
}

func (m *memoryStore) Save(_ string, state State, resourceVersion string) error {
	if m.conflicts > 0 {
		m.conflicts--
		m.version++
		return k8serrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, "rke2-patcher-state", fmt.Errorf("conflict"))
	}
	if resourceVersion != fmt.Sprint(m.version) {
		return fmt.Errorf("unexpected resourceVersion %s", resourceVersion)
	}
	m.version++
	m.state = state
	return nil
}

func TestPersistKeepsBaselineAndRetriesConflicts(t *testing.T) {
	store := &memoryStore{conflicts: 2, state: State{Entries: map[string]Entry{
		"v1|rke2-traefik": {Component: "rke2-traefik", ClusterVersion: "v1", BaselineTag: "v1.0.0", PatchedToTag: "v1.0.1"},
	}}}

	err := Persist(store, "ns", "v1|rke2-traefik", Entry{Component: "rke2-traefik", ClusterVersion: "v1", BaselineTag: "v1.0.1", PatchedToTag: "v1.0.2"})
	if err != nil {
		t.Fatalf("Persist: %v", err)
	}

	entry := store.state.Entries["v1|rke2-traefik"]
	if entry.BaselineTag != "v1.0.0" || entry.PatchedToTag != "v1.0.2" {
		t.Fatalf("unexpected entry: %+v", entry)
	}
}

func TestIsStale(t *testing.T) {
	if IsStale(Entry{ClusterVersion: "v1.35.2+rke2r1"}, "v1.35.2+rke2r1") {
		t.Fatal("expected an entry on the current version to not be stale")
	}
	if !IsStale(Entry{ClusterVersion: "v1.35.1+rke2r1"}, "v1.35.2+rke2r1") {
		t.Fatal("expected an entry on a different version to be stale")
	}
}

func TestStaleKeys(t *testing.T) {
	state := State{Entries: map[string]Entry{
		"v1.35.1+rke2r1|rke2-traefik": {ClusterVersion: "v1.35.1+rke2r1"},
		"v1.35.2+rke2r1|rke2-flannel": {ClusterVersion: "v1.35.2+rke2r1"},
		"v1.35.1+rke2r1|rke2-calico":  {ClusterVersion: "v1.35.1+rke2r1"},
	}}

	keys := StaleKeys(state, "v1.35.2+rke2r1")
	if len(keys) != 2 {
		t.Fatalf("expected 2 stale keys, got %d: %v", len(keys), keys)
	}
	for _, k := range keys {
		if state.Entries[k].ClusterVersion == "v1.35.2+rke2r1" {
			t.Fatalf("expected only non-current-version entries to be stale, got: %s", k)
		}
	}
}

func TestHelmChartConfigNameForSharedCharts(t *testing.T) {
	cases := map[string]string{
		"rke2-traefik":                    "rke2-traefik",
		"rke2-canal-flannel":              "rke2-canal",
		"rke2-canal-calico":               "rke2-canal",
		"rke2-dns-node-cache":             "rke2-coredns",
		"rke2-coredns-cluster-autoscaler": "rke2-coredns",
	}
	for component, want := range cases {
		if got := HelmChartConfigName(component); got != want {
			t.Errorf("HelmChartConfigName(%q) = %q, want %q", component, got, want)
		}
	}
}
