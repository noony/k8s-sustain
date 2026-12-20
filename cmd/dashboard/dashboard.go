// Package dashboard registers the "dashboard" subcommand, an HTTP server for
// the k8s-sustain web UI.
package dashboard

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/noony/k8s-sustain/cmd/controller"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/config"
	"github.com/noony/k8s-sustain/internal/dashboard"
	"github.com/noony/k8s-sustain/internal/governance"
	"github.com/noony/k8s-sustain/internal/httpx"
	k8sclient "github.com/noony/k8s-sustain/internal/k8s"
	"github.com/noony/k8s-sustain/internal/limitrange"
	"github.com/noony/k8s-sustain/internal/logging"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/version"
)

func init() {
	config.BindDashboardFlags(dashCmd)
	controller.RootCmd().AddCommand(dashCmd)
}

var dashCmd = &cobra.Command{
	Use:   "dashboard",
	Short: "Start the k8s-sustain web dashboard",
	Long: `Starts an HTTP server that serves the k8s-sustain dashboard UI.

The dashboard provides:
  - Policy overview and exploration
  - Per-workload CPU and memory usage graphs
  - Policy simulator for testing parameter changes against historical data`,
	Args: cobra.NoArgs,
	RunE: runDashboard,
}

func runDashboard(_ *cobra.Command, _ []string) error {
	cfg, err := config.LoadDashboardConfig()
	if err != nil {
		return err
	}
	log := logging.Setup(cfg.LogLevel, "dashboard")

	promClient, err := promclient.New(cfg.Prometheus.Address,
		promclient.WithTransportConfig(cfg.Prometheus.Transport))
	if err != nil {
		return fmt.Errorf("creating prometheus client: %w", err)
	}

	if err := promClient.Ping(context.Background()); err != nil {
		log.Error(err, "Prometheus is not reachable at startup — metrics queries will fail until it becomes available", "address", cfg.Prometheus.Address)
	} else {
		log.Info("Prometheus connectivity verified", "address", cfg.Prometheus.Address)
	}

	k8sClient, err := k8sclient.New(config.Scheme())
	if err != nil {
		return fmt.Errorf("creating kubernetes client: %w", err)
	}

	clk := clock.RealClock{}
	srv := &dashboard.Server{
		K8sClient:  k8sClient,
		PromClient: promClient,
		Health:     dashboard.NewPrometheusHealthSignals(promClient),
		// The dashboard has no shard-budget flag of its own; the controller's
		// default keeps a batch simulate within Prometheus's sample limit.
		Inputs:      recommender.NewPromInputs(promClient, config.DefaultQueryShardMaxSamples),
		Capacity:    capacity.NewReader(k8sClient, clk),
		Bounds:      limitrange.NewReader(k8sClient),
		Clock:       clk,
		Logger:      log,
		CORSOrigins: cfg.CORSAllowedOrigins,
		Policies:    governance.NewPolicyLister(cfg.ExcludedNamespaces),
	}

	httpSrv, err := srv.NewHTTPServer(cfg.BindAddress)
	if err != nil {
		return err
	}
	log.Info("Starting dashboard server", "version", version.Version, "addr", cfg.BindAddress)

	// The subcommand owns the process's only signal source: SetupSignalHandler
	// may be called once per process, and httpx deliberately registers none.
	return httpx.ListenAndServeWithShutdown(
		ctrl.SetupSignalHandler(), httpSrv, log, "dashboard", 10*time.Second, httpSrv.ListenAndServe)
}
