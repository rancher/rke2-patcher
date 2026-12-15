package cmd

import (
	"context"
	"fmt"

	v1alpha1 "github.com/rancher/rke2-patcher/api/v1alpha1"
	"github.com/rancher/rke2-patcher/internal/clistate"
	"github.com/rancher/rke2-patcher/internal/controller"
	"github.com/rancher/rke2-patcher/internal/kube"
	cli "github.com/urfave/cli/v2"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// runControllerCommand runs the ImagePatch controller until it receives a termination signal
func runControllerCommand(ctx *cli.Context) error {
	ctrl.SetLogger(klog.NewKlogr())

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		return err
	}

	// No operator on stdin in the controller pod: scheduled scans must never prompt.
	kube.NonInteractive = true

	config, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("failed to load kubernetes config: %w", err)
	}

	namespace := clistate.Namespace()
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:                  scheme,
		Cache:                   controller.CacheOptions(namespace),
		LeaderElection:          ctx.Bool("leader-elect"),
		LeaderElectionID:        "rke2-patcher-controller",
		LeaderElectionNamespace: namespace,
		HealthProbeBindAddress:  ctx.String("health-probe-bind-address"),
		Metrics:                 metricsserver.Options{BindAddress: ctx.String("metrics-bind-address")},
	})
	if err != nil {
		return fmt.Errorf("failed to create controller manager: %w", err)
	}

	// Uses the manager's uncached API reader, not its cached client: this must work before
	// mgr.Start() has synced any informers. Helm never updates a chart's CRDs on `helm upgrade`
	// (ADR 0003), so this is what turns a stale, un-reapplied CRD into a loud startup failure
	// instead of the controller silently running against a schema it was never built for.
	if err := controller.CheckCRDBundleVersions(context.Background(), mgr.GetAPIReader(), controller.ManagedCRDNames); err != nil {
		return err
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}

	reconciler := &controller.Reconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("rke2-patcher"),
		Ops:      controller.DefaultOperations(namespace),
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to set up ImagePatch controller: %w", err)
	}

	cveScanReconciler := &controller.CveScanReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("rke2-patcher"),
		Ops:      controller.DefaultCveScanOperations(),
	}
	if err := cveScanReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to set up CveScanPolicy controller: %w", err)
	}

	return mgr.Start(ctrl.SetupSignalHandler())
}
