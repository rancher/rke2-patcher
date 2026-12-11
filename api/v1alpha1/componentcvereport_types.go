package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Finding is one CVE found in a component's currently running image.
type Finding struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
}

// ComponentCveReportStatus is the last scan result for one component's currently running image.
// This is genuinely observed data (a scan result), not something "desired state wins, nothing is
// cached as truth" applies to the way it applies to ImagePatch's guardrail/ownership logic -
// there is no live source to re-derive a past scan result from, so persisting it is the point.
type ComponentCveReportStatus struct {
	// +optional
	Component string `json:"component,omitempty"`
	// +optional
	ScannedImage string `json:"scannedImage,omitempty"`
	// +optional
	ScannedTag string `json:"scannedTag,omitempty"`
	// +optional
	LastScanTime metav1.Time `json:"lastScanTime,omitempty"`
	// +optional
	Findings []Finding `json:"findings,omitempty"`
	// +optional
	CriticalCount int `json:"criticalCount,omitempty"`
	// +optional
	HighCount int `json:"highCount,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ComponentCveReport is the last CVE scan result for one component's currently running image,
// written only by the controller (never by a user) - one per component, metadata.name equal to
// the component name. It has no spec: there is nothing about it a user configures or that the
// controller reconciles towards, only something it observes and records.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=ccr
// +kubebuilder:printcolumn:name="Tag",type=string,JSONPath=`.status.scannedTag`
// +kubebuilder:printcolumn:name="Critical",type=integer,JSONPath=`.status.criticalCount`
// +kubebuilder:printcolumn:name="High",type=integer,JSONPath=`.status.highCount`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="LastScan",type=date,JSONPath=`.status.lastScanTime`
type ComponentCveReport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Status ComponentCveReportStatus `json:"status,omitempty"`
}

// ComponentCveReportList contains a list of ComponentCveReport.
// +kubebuilder:object:root=true
type ComponentCveReportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ComponentCveReport `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ComponentCveReport{}, &ComponentCveReportList{})
}
