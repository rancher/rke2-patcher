package v1alpha1

// BundleVersionAnnotation is stamped on every CRD in this API group (see each type's
// +kubebuilder:metadata:annotations marker) and is the single source of truth the controller's
// startup CRD-version-guard compares the installed CRDs against - see ADR 0003. Helm never updates
// a chart's CRDs on `helm upgrade`, so this is what turns a stale, un-reapplied CRD into a loud
// startup failure instead of a controller silently running against a schema it was never built
// for.
const BundleVersionAnnotation = "patcher.rke2.cattle.io/bundle-version"

// ExpectedBundleVersion is what this controller build requires every managed CRD's
// BundleVersionAnnotation to equal. It is not generated from anything: bump it by hand, together
// with every type's kubebuilder marker, whenever a PR changes a CRD's schema. The two are kept in
// sync by review, not tooling - this project expects CRD schema changes to be rare.
const ExpectedBundleVersion = "1"
