package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CveScanPolicyName is the only metadata.name the controller reconciles. CveScanPolicy is a
// singleton, enforced the same way ImagePatch enforces metadata.name == spec.component: at the
// CRD level (below) and defensively in the controller.
const CveScanPolicyName = "default"

// CveScanPolicySpec configures scheduled per-component CVE scanning.
type CveScanPolicySpec struct {
	// Components to scan. Empty/omitted means every component rke2-patcher supports.
	// +kubebuilder:validation:items:Enum=rke2-traefik;rke2-ingress-nginx;rke2-coredns;rke2-dns-node-cache;rke2-metrics-server;rke2-flannel;rke2-canal-calico;rke2-canal-flannel;rke2-coredns-cluster-autoscaler;rke2-snapshot-controller
	// +optional
	Components []string `json:"components,omitempty"`

	// Schedule is how often to scan each component, as a standard 5-field cron expression
	// (minute hour day-of-month month day-of-week), evaluated in UTC. There is no minimum-
	// interval guardrail: an operator can schedule arbitrarily frequent scans.
	// +kubebuilder:default="0 0 * * *"
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// Suspend pauses scheduled scans without deleting the policy or its ComponentCveReports.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// CveScanPolicy configures scheduled CVE scanning of rke2-patcher's components, writing results
// to one ComponentCveReport per component. It is a singleton: the controller only reconciles the
// object named CveScanPolicyName and ignores any other.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=csp
// +kubebuilder:metadata:annotations="patcher.rke2.cattle.io/bundle-version=1"
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="Suspend",type=boolean,JSONPath=`.spec.suspend`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default'",message="metadata.name must be 'default'; CveScanPolicy is a singleton"
type CveScanPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec CveScanPolicySpec `json:"spec,omitempty"`
}

// CveScanPolicyList contains a list of CveScanPolicy.
// +kubebuilder:object:root=true
type CveScanPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CveScanPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&CveScanPolicy{}, &CveScanPolicyList{})
}
