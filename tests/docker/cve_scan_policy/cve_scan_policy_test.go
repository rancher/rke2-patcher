package main

// Basic end-to-end coverage for ADR 0001 (scheduled CVE scanning): a CveScanPolicy triggers a
// real scan of a running component's image shortly after creation, and the result lands on that
// component's ComponentCveReport. The unit tests in internal/controller exercise the reconcile
// logic against a fake client; this scenario is the one place that proves it against a real
// cluster and a real scan.

import (
	"flag"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
	"github.com/rancher/rke2-patcher/tests/docker"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const scannedComponent = "rke2-coredns"

var (
	ci          = flag.Bool("ci", false, "running on CI")
	rke2Version = flag.String("rke2Version", "v1.35.3+rke2r3", "rke2 version to install")
	patcherBin  = flag.String("patcherBin", "./bin/rke2-patcher", "path to rke2-patcher binary")

	tc *docker.TestConfig
)

func Test_DockerCveScanPolicy(t *testing.T) {
	RegisterFailHandler(Fail)
	flag.Parse()
	RunSpecs(t, "RKE2 Patcher Docker CveScanPolicy Suite")
}

var _ = Describe("CveScanPolicy scheduled scanning", Ordered, func() {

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
			}, "120s", "5s").Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(tc.CheckDefaultDeploymentsAndDaemonSets()).To(Succeed())
			}, "240s", "5s").Should(Succeed())
			Expect(tc.EnsureScannerNamespace()).To(Succeed())
		})
	})

	// ── Trigger ────────────────────────────────────────────────────────────
	Context("A CveScanPolicy scanning one component on a short schedule", func() {
		It("creates the policy", func() {
			// A CveScanPolicy schedules its first scan one Schedule interval after creation, the
			// same way a CronJob does, not immediately: "every minute" is the fastest way to get
			// a scan without waiting for a full day on the documented default ("0 0 * * *").
			Expect(tc.ApplyCveScanPolicy([]string{scannedComponent}, "* * * * *")).To(Succeed())
		})

		It("reports a successful scan on the component's ComponentCveReport", func() {
			Eventually(func(g Gomega) {
				report, err := tc.GetComponentCveReport(scannedComponent)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(report).NotTo(BeNil())

				ready := meta.FindStatusCondition(report.Status.Conditions, v1alpha1.ConditionReady)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "reason=%s message=%s", ready.Reason, ready.Message)
				g.Expect(ready.Reason).To(Equal("Scanned"))

				g.Expect(report.Status.ScannedImage).NotTo(BeEmpty())
				g.Expect(report.Status.ScannedTag).NotTo(BeEmpty())
				g.Expect(report.Status.LastScanTime.IsZero()).To(BeFalse())
			}, "4m", "5s").Should(Succeed())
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
		if out, err := tc.Server.RunKubectl("get cvescanpolicy,componentcvereport -o yaml"); err == nil {
			AddReportEntry("cve-scan-policy-resources", out)
		}
		AddReportEntry("controller-logs", tc.ControllerLogs(200))
	}

	if tc != nil && (*ci || !failed) {
		_ = tc.Cleanup()
	}
})
