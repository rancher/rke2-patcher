package main

// ADR 0003: Helm never updates a chart's CRDs on `helm upgrade`, so the controller checks each
// managed CRD's patcher.rke2.cattle.io/bundle-version annotation at startup and refuses to run
// on a mismatch instead of silently running against a schema it wasn't built for. This scenario
// verifies that guard end to end: a mismatched annotation must make the controller fail to
// start (not just log a warning), and restoring it must let the controller recover.

import (
	"flag"
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rancher/rke2-patcher/tests/docker"
)

const (
	patcherNamespace        = "rke2-patcher"
	patcherDeployment       = "rke2-patcher"
	imagePatchCRDName       = "imagepatches.patcher.rke2.cattle.io"
	bundleVersionAnnotation = "patcher.rke2.cattle.io/bundle-version"
	expectedBundleVersion   = "1"
	mismatchedBundleVersion = "0"
	pollInterval            = "5s"
)

var (
	ci          = flag.Bool("ci", false, "running on CI")
	rke2Version = flag.String("rke2Version", "v1.35.3+rke2r3", "rke2 version to install")
	patcherBin  = flag.String("patcherBin", "./bin/rke2-patcher", "path to rke2-patcher binary")

	tc *docker.TestConfig
)

func Test_DockerCRDBundleVersion(t *testing.T) {
	RegisterFailHandler(Fail)
	flag.Parse()
	RunSpecs(t, "RKE2 Patcher Docker CRD Bundle Version Guard Suite")
}

// restartPatcherPod deletes the single running controller pod directly, rather than
// `rollout restart`: with one replica and the default RollingUpdate strategy, a rollout would
// surge a second pod and leave the already-Ready original running, masking exactly the
// startup failure this scenario needs to observe. Deleting the pod makes the Deployment
// recreate it in place, so the new container re-runs the startup CRD check with nothing else
// changed.
func restartPatcherPod() (string, error) {
	return tc.Server.RunKubectl(fmt.Sprintf("-n %s delete pod -l app=%s", patcherNamespace, patcherDeployment))
}

func annotateCRD(value string) (string, error) {
	return tc.Server.RunKubectl(fmt.Sprintf("annotate crd %s %s=%s --overwrite", imagePatchCRDName, bundleVersionAnnotation, value))
}

var _ = Describe("CRD bundle-version startup guard", Ordered, func() {

	// ── Setup ──────────────────────────────────────────────────────────────
	Context("Setup cluster", func() {
		It("deploys an RKE2 server with the controller", func() {
			var err error
			tc, err = docker.NewTestConfig(*rke2Version, *patcherBin)
			Expect(err).NotTo(HaveOccurred())
			tc.EnableController = true

			Expect(tc.ProvisionServer()).To(Succeed())
			Eventually(func() error {
				return tc.CheckNodesReady(1)
			}, "120s", pollInterval).Should(Succeed())
		})

		It("starts successfully with the bundle-version the chart installed", func() {
			out, err := tc.Server.RunKubectl(fmt.Sprintf("-n %s rollout status deployment/%s --timeout=60s", patcherNamespace, patcherDeployment))
			Expect(err).NotTo(HaveOccurred(), out)
			Expect(tc.ControllerLogs(100)).NotTo(ContainSubstring("CRD bundle-version check failed"))
		})
	})

	// ── Mismatch ───────────────────────────────────────────────────────────
	Context("The installed CRD carries a bundle-version the controller does not expect", func() {
		It("stamps a mismatched bundle-version on the ImagePatch CRD and restarts the controller", func() {
			out, err := annotateCRD(mismatchedBundleVersion)
			Expect(err).NotTo(HaveOccurred(), out)

			out, err = restartPatcherPod()
			Expect(err).NotTo(HaveOccurred(), out)
		})

		It("fails to become ready and logs the mismatch", func() {
			Eventually(func(g Gomega) {
				logs := tc.ControllerLogs(100)
				g.Expect(logs).To(ContainSubstring("CRD bundle-version check failed"))
				g.Expect(logs).To(ContainSubstring(fmt.Sprintf("found bundle-version %q", mismatchedBundleVersion)))
			}, "120s", pollInterval).Should(Succeed())

			Consistently(func(g Gomega) {
				out, err := tc.Server.RunKubectl(fmt.Sprintf("-n %s get deployment/%s -o jsonpath={.status.readyReplicas}", patcherNamespace, patcherDeployment))
				g.Expect(err).NotTo(HaveOccurred(), out)
				g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "controller should not report ready while the CRD bundle-version is mismatched")
			}, "20s", pollInterval).Should(Succeed())
		})
	})

	// ── Recovery ───────────────────────────────────────────────────────────
	Context("The CRD bundle-version is restored", func() {
		It("recovers once the correct annotation is reapplied", func() {
			out, err := annotateCRD(expectedBundleVersion)
			Expect(err).NotTo(HaveOccurred(), out)

			out, err = restartPatcherPod()
			Expect(err).NotTo(HaveOccurred(), out)

			out, err = tc.Server.RunKubectl(fmt.Sprintf("-n %s rollout status deployment/%s --timeout=180s", patcherNamespace, patcherDeployment))
			Expect(err).NotTo(HaveOccurred(), out)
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
		AddReportEntry("controller-logs", tc.ControllerLogs(200))
	}

	if tc != nil && (*ci || !failed) {
		_ = tc.Cleanup()
	}
})
