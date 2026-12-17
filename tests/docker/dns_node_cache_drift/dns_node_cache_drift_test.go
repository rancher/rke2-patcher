package main

// Verifies two things for rke2-dns-node-cache, which shares its HelmChartConfig
// (kube-system/rke2-coredns) with rke2-coredns-cluster-autoscaler:
//
//  1. Patching it end-to-end actually rolls out a new image on the real node-local-dns
//     DaemonSet - the exact thing the historic missing/wrong chart-value-path bug broke
//     (the patch reported success while the pod kept running the old image).
//  2. The controller's two different responses to a HelmChartConfig manually edited after
//     the fact: it self-heals drift it still owns (DriftCorrected), but refuses to silently
//     overwrite values it no longer recognizes as its own once its managed annotation is
//     also removed (Blocked/ConflictingOverride) - exercised on two components sharing the
//     same HelmChartConfig object, to prove one component's drift handling doesn't bleed
//     into the other's.
//
// Needs the ImagePatch controller: run with EXEC_MODE=controller.

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
	"github.com/rancher/rke2-patcher/tests/docker"
	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	sharedHelmChartConfig = "rke2-coredns"

	dnsNodeCacheComponent  = "rke2-dns-node-cache"
	dnsNodeCacheDaemonSet  = "node-local-dns"
	dnsNodeCacheRepository = "rancher/hardened-dns-node-cache"

	autoscalerComponent  = "rke2-coredns-cluster-autoscaler"
	autoscalerDeployment = "rke2-coredns-rke2-coredns-autoscaler"
	autoscalerRepository = "rancher/hardened-cluster-autoscaler"

	reconcileTimeout = 5 * time.Minute
	driftTimeout     = 2 * time.Minute
	pollInterval     = "5s"
)

var (
	ci          = flag.Bool("ci", false, "running on CI")
	rke2Version = flag.String("rke2Version", "v1.35.3+rke2r3", "rke2 version to install")
	patcherBin  = flag.String("patcherBin", "./bin/rke2-patcher", "path to rke2-patcher binary")

	tc *docker.TestConfig
)

func Test_DockerDNSNodeCacheDrift(t *testing.T) {
	RegisterFailHandler(Fail)
	flag.Parse()
	RunSpecs(t, "RKE2 Patcher Docker DNS Node Cache Drift Suite")
}

// expectCondition checks a condition of the ImagePatch inside an Eventually
func expectCondition(g Gomega, name string, conditionType string, status metav1.ConditionStatus, reason string) *v1alpha1.ImagePatch {
	imgPatch, err := tc.GetImagePatch(name)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(imgPatch).NotTo(BeNil(), "ImagePatch %s not found", name)
	condition := meta.FindStatusCondition(imgPatch.Status.Conditions, conditionType)
	g.Expect(condition).NotTo(BeNil(), "condition %s missing: %+v", conditionType, imgPatch.Status.Conditions)
	g.Expect(condition.Status).To(Equal(status), "condition %s: %s/%s", conditionType, condition.Reason, condition.Message)
	if reason != "" {
		g.Expect(condition.Reason).To(Equal(reason), "condition %s: %s", conditionType, condition.Message)
	}
	return imgPatch
}

var _ = Describe("Manual HelmChartConfig edits on a shared chart", Ordered, func() {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("EXEC_MODE")), "controller") {
		BeforeAll(func() {
			Skip("this suite needs the ImagePatch controller: run it with EXEC_MODE=controller")
		})
	}

	var dnsNodeCacheAppliedTag, autoscalerAppliedTag string
	var dnsNodeCacheBaselineTag, autoscalerBaselineTag string

	// ── Step 1: install, verify rke2-dns-node-cache is running ──────────────
	Context("Setup cluster", func() {
		It("deploys an RKE2 server with rke2-dns-node-cache running", func() {
			var err error
			tc, err = docker.NewTestConfig(*rke2Version, *patcherBin)
			Expect(err).NotTo(HaveOccurred())

			Expect(tc.ProvisionServer()).To(Succeed())
			Eventually(func() error {
				return tc.CheckNodesReady(1)
			}, "120s", pollInterval).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(tc.CheckDefaultDeploymentsAndDaemonSets()).To(Succeed())
			}, "240s", pollInterval).Should(Succeed())

			// node-local-dns is the nodelocal-dnscache addon and is off by default;
			// enable it via the same rke2-coredns HelmChartConfig other suites use.
			Expect(tc.CreateTraefikCorednsHelmChartConfig()).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(tc.CheckNodeLocalDNS()).To(Succeed())
			}, "200s", pollInterval).Should(Succeed())

			Expect(tc.EnsureScannerNamespace()).To(Succeed())
		})
	})

	// ── Step 2: patch both components sharing the rke2-coredns HelmChartConfig ──
	Context("Patch rke2-dns-node-cache and rke2-coredns-cluster-autoscaler", func() {
		It("applies both ImagePatches and waits for them to reconcile", func() {
			_, err := tc.RunImagePatch(dnsNodeCacheComponent, false, "")
			Expect(err).NotTo(HaveOccurred())
			_, err = tc.RunImagePatch(autoscalerComponent, false, "")
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				expectCondition(g, dnsNodeCacheComponent, v1alpha1.ConditionReady, metav1.ConditionTrue, "Patched")
				expectCondition(g, autoscalerComponent, v1alpha1.ConditionReady, metav1.ConditionTrue, "Patched")
			}, reconcileTimeout, pollInterval).Should(Succeed())
		})

		It("verifies both new images are running", func() {
			Eventually(func(g Gomega) {
				dnsImgPatch, err := tc.GetImagePatch(dnsNodeCacheComponent)
				g.Expect(err).NotTo(HaveOccurred())
				dnsNodeCacheAppliedTag = dnsImgPatch.Status.AppliedTag
				g.Expect(dnsNodeCacheAppliedTag).NotTo(BeEmpty())
				dnsNodeCacheBaselineTag = dnsImgPatch.Status.BaselineTag
				g.Expect(dnsNodeCacheBaselineTag).NotTo(BeEmpty())

				tag, err := tc.GetRunningImageTag("kube-system", "daemonset", dnsNodeCacheDaemonSet, dnsNodeCacheRepository)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(tag).To(Equal(dnsNodeCacheAppliedTag), "node-local-dns did not pick up the patched image")

				autoscalerImgPatch, err := tc.GetImagePatch(autoscalerComponent)
				g.Expect(err).NotTo(HaveOccurred())
				autoscalerAppliedTag = autoscalerImgPatch.Status.AppliedTag
				g.Expect(autoscalerAppliedTag).NotTo(BeEmpty())
				autoscalerBaselineTag = autoscalerImgPatch.Status.BaselineTag
				g.Expect(autoscalerBaselineTag).NotTo(BeEmpty())

				tag, err = tc.GetRunningImageTag("kube-system", "deployment", autoscalerDeployment, autoscalerRepository)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(tag).To(Equal(autoscalerAppliedTag), "the autoscaler did not pick up the patched image")
			}, reconcileTimeout, pollInterval).Should(Succeed())
		})
	})

	// ── Step 3: a user manually edits the shared HelmChartConfig ─────────────
	Context("Manually edit the shared HelmChartConfig", func() {
		It("changes both components' image tags and removes rke2-dns-node-cache's managed annotation only", func() {
			hcc, err := tc.GetHelmChartConfigYAML("kube-system", sharedHelmChartConfig)
			Expect(err).NotTo(HaveOccurred())

			var parsed struct {
				Spec struct {
					ValuesContent string `yaml:"valuesContent"`
				} `yaml:"spec"`
			}
			Expect(yaml.Unmarshal([]byte(hcc), &parsed)).To(Succeed())

			// The "manual edit" moves each component back to its real, already-pulled baseline
			// tag - not a fabricated one. A nonexistent tag would cause an ImagePullBackOff,
			// which starves the controller of a running image to read and masks the
			// ConflictingOverride/DriftCorrected behavior this suite is actually testing.
			//
			// ReplaceAll: rke2-dns-node-cache's tag appears at both nodelocal.image.tag and
			// nodelocal.initimage.tag.
			newValuesContent := strings.ReplaceAll(parsed.Spec.ValuesContent, "tag: "+dnsNodeCacheAppliedTag, "tag: "+dnsNodeCacheBaselineTag)
			Expect(newValuesContent).NotTo(Equal(parsed.Spec.ValuesContent), "expected to find rke2-dns-node-cache's applied tag in the HelmChartConfig")
			newValuesContent = strings.ReplaceAll(newValuesContent, "tag: "+autoscalerAppliedTag, "tag: "+autoscalerBaselineTag)
			Expect(newValuesContent).To(ContainSubstring(autoscalerBaselineTag), "expected to find the autoscaler's applied tag in the HelmChartConfig")

			// Change the values and drop rke2-dns-node-cache's managed annotation in a single
			// JSON Patch request, so the controller cannot reconcile between the two - observing
			// one without the other would make the ConflictingOverride assertion race-dependent.
			annotationKey := v1alpha1.ManagedAnnotation(dnsNodeCacheComponent)
			annotationPointer := strings.NewReplacer("~", "~0", "/", "~1").Replace(annotationKey)
			patchOps := []map[string]string{
				{"op": "replace", "path": "/spec/valuesContent", "value": newValuesContent},
				{"op": "remove", "path": "/metadata/annotations/" + annotationPointer},
			}
			patchJSON, err := json.Marshal(patchOps)
			Expect(err).NotTo(HaveOccurred())

			b64 := base64.StdEncoding.EncodeToString(patchJSON)
			cmd := fmt.Sprintf(
				"echo %s | base64 -d > /tmp/dns-node-cache-drift-patch.json && "+
					"KUBECONFIG=/etc/rancher/rke2/rke2.yaml PATH=$PATH:/var/lib/rancher/rke2/bin kubectl "+
					"-n kube-system patch helmchartconfig %s --type=json --patch-file=/tmp/dns-node-cache-drift-patch.json",
				b64, sharedHelmChartConfig,
			)
			out, err := tc.Server.RunCmdOnNode(cmd)
			Expect(err).NotTo(HaveOccurred(), out)
		})
	})

	// ── Step 4: verify the divergent outcomes ────────────────────────────────
	Context("rke2-dns-node-cache lost ownership and gets blocked", func() {
		It("sets Blocked/ConflictingOverride instead of silently overwriting the manual edit", func() {
			Eventually(func(g Gomega) {
				expectCondition(g, dnsNodeCacheComponent, v1alpha1.ConditionBlocked, metav1.ConditionTrue, "ConflictingOverride")
			}, driftTimeout, pollInterval).Should(Succeed())
		})

		It("does not touch the running image while blocked", func() {
			Consistently(func(g Gomega) {
				tag, err := tc.GetRunningImageTag("kube-system", "daemonset", dnsNodeCacheDaemonSet, dnsNodeCacheRepository)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(tag).NotTo(Equal(dnsNodeCacheAppliedTag), "a Blocked component must not be silently re-corrected")
			}, "20s", pollInterval).Should(Succeed())
		})
	})

	Context("rke2-coredns-cluster-autoscaler kept ownership and self-heals", func() {
		It("re-applies its values and the image rolls back to the patched tag", func() {
			Eventually(func(g Gomega) {
				expectCondition(g, autoscalerComponent, v1alpha1.ConditionApplied, metav1.ConditionTrue, "Applied")

				tag, err := tc.GetRunningImageTag("kube-system", "deployment", autoscalerDeployment, autoscalerRepository)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(tag).To(Equal(autoscalerAppliedTag))
			}, driftTimeout, pollInterval).Should(Succeed())
		})

		It("records the drift correction as an event", func() {
			Expect(tc.ImagePatchEvents()).To(ContainSubstring("DriftCorrected"))
		})
	})
})

var failed bool

var _ = AfterEach(func() {
	failed = failed || CurrentSpecReport().Failed()
})

var _ = AfterSuite(func() {
	if tc != nil && failed {
		AddReportEntry("cluster-resources", tc.DumpResources())
		if out, err := tc.Server.RunKubectl("get helmchartconfig -A -o yaml"); err == nil {
			AddReportEntry("helmchartconfigs", out)
		}
		if events := tc.ImagePatchEvents(); events != "" {
			AddReportEntry("imagepatch-events", events)
		}
	}

	if tc != nil && (*ci || !failed) {
		_ = tc.Cleanup()
	}
})
