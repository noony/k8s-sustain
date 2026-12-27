package controller

import (
	"context"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/config"
	"github.com/noony/k8s-sustain/internal/controller"
	"github.com/noony/k8s-sustain/internal/governance"
	k8sclient "github.com/noony/k8s-sustain/internal/k8s"
	"github.com/noony/k8s-sustain/internal/limitrange"
	"github.com/noony/k8s-sustain/internal/logging"
	"github.com/noony/k8s-sustain/internal/oomwatch"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/surgewatch"
	"github.com/noony/k8s-sustain/internal/version"
)

func init() {
	config.BindControllerFlags(startCmd)
	rootCmd.AddCommand(startCmd)
}

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the k8s-sustain controller",
	Args:  cobra.NoArgs,
	RunE:  runStart,
}

func runStart(_ *cobra.Command, _ []string) error {
	cfg, err := config.LoadControllerConfig()
	if err != nil {
		return err
	}
	log := logging.Setup(cfg.LogLevel, "setup")

	log.Info(
		"Starting k8s-sustain operator",
		"version", version.Version,
		"metricsAddr", cfg.MetricsBindAddress,
		"healthAddr", cfg.HealthProbeBindAddress,
		"leaderElect", cfg.LeaderElect,
		"leaderElectionID", cfg.LeaderElectionID,
		"prometheusAddr", cfg.Prometheus.Address,
		"reconcileInterval", cfg.ReconcileInterval,
		"workloadConcurrencyLimit", cfg.WorkloadConcurrencyLimit,
		"policyConcurrencyLimit", cfg.PolicyConcurrencyLimit,
		"prometheusMaxInflight", cfg.PrometheusMaxInflight,
		"recommendOnly", cfg.RecommendOnly,
		"recommendationRetention", cfg.RecommendationRetention,
		"queryShardMaxSamples", cfg.QueryShardMaxSamples,
		"surgeTrigger", cfg.SurgeTrigger,
	)

	promClient, err := promclient.New(cfg.Prometheus.Address,
		promclient.WithMaxInflight(cfg.PrometheusMaxInflight),
		promclient.WithTransportConfig(cfg.Prometheus.Transport))
	if err != nil {
		log.Error(err, "Unable to create Prometheus client")
		return err
	}

	restCfg := ctrl.GetConfigOrDie()
	inPlaceUpdates := detectInPlaceSupport(restCfg, log)
	log.Info("InPlacePodVerticalScaling support", "enabled", inPlaceUpdates)

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme: config.Scheme(),
		Cache:  k8sclient.ManagerCache(),
		Metrics: metricsserver.Options{
			BindAddress: cfg.MetricsBindAddress,
		},
		HealthProbeBindAddress: cfg.HealthProbeBindAddress,
		LeaderElection:         cfg.LeaderElect,
		LeaderElectionID:       cfg.LeaderElectionID,
	})
	if err != nil {
		log.Error(err, "Unable to create manager")
		return err
	}

	// The cache keeps a kill exactly as long as the OOM floor counts it as
	// recent: a shorter TTL would sweep kills the floor still needs.
	oomCache := oomwatch.NewCache(recommender.LiveOOMWindow)
	oomCache.SizeObserver = controller.SetOOMCacheEntries
	// Big enough to absorb a rolling-restart burst across a few hundred pods
	// before the Policy controller starts draining it: ObserveOOM waits for
	// room rather than drop a trigger, and the surge watcher drops one it
	// asks again a minute later.
	const triggerBuffer = 256
	triggerCh := make(chan event.GenericEvent, triggerBuffer)
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		oomCache.Run(ctx)
		return nil
	})); err != nil {
		log.Error(err, "Unable to start OOM cache sweeper")
		return err
	}

	// Zero means the default budget here, not NewPromInputs' one identity per
	// shard, which would multiply the query count by the identity count.
	shardMaxSamples := cfg.QueryShardMaxSamples
	if shardMaxSamples <= 0 {
		shardMaxSamples = config.DefaultQueryShardMaxSamples
	}

	clk := clock.RealClock{}
	reconciler := &controller.PolicyReconciler{
		Client:                    mgr.GetClient(),
		Scheme:                    mgr.GetScheme(),
		Inputs:                    recommender.WithLiveOOMs(recommender.NewPromInputs(promClient, shardMaxSamples), oomCache),
		Capacity:                  capacity.NewReader(mgr.GetClient(), clk),
		Bounds:                    limitrange.NewReader(mgr.GetClient()),
		Clock:                     clk,
		ReconcileInterval:         cfg.ReconcileInterval,
		InPlaceUpdates:            inPlaceUpdates,
		Policies:                  governance.NewPolicyLister(cfg.ExcludedNamespaces),
		RecommendOnly:             cfg.RecommendOnly,
		WorkloadConcurrencyLimit:  cfg.WorkloadConcurrencyLimit,
		PolicyConcurrencyLimit:    cfg.PolicyConcurrencyLimit,
		RecycleReplacementTimeout: cfg.RecycleReplacementTimeout,
		ResizeDeferredTimeout:     cfg.ResizeDeferredTimeout,
		RecommendationRetention:   cfg.RecommendationRetention,
		Triggers:                  triggerCh,
	}
	oomHandler := oomwatch.EventHandlerFunc(func(ctx context.Context, key oomwatch.Key, rec oomwatch.OOMRecord) {
		reconciler.ObserveOOM(ctx, rec.PolicyName, key.WorkloadIdentity, key.Container)
	})
	watcher := &oomwatch.Watcher{
		Client:   mgr.GetClient(),
		Sink:     oomCache,
		Handler:  oomHandler,
		Policies: governance.NewPolicyLister(cfg.ExcludedNamespaces),
		Window:   recommender.LiveOOMWindow,
	}
	if err := watcher.SetupWithManager(mgr); err != nil {
		log.Error(err, "Unable to create OOM watcher")
		return err
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		log.Error(err, "Unable to create Policy controller")
		return err
	}
	if reason := surgeTriggerOff(cfg, inPlaceUpdates); reason != "" {
		log.Info("Surge watcher not started", "reason", reason)
	} else if err := mgr.Add(&surgewatch.Watcher{
		Querier:   promClient,
		Reader:    mgr.GetClient(),
		Clock:     clk,
		Trigger:   reconciler.Trigger,
		Triggered: controller.CountSurgeTrigger,
		Failed:    controller.CountSurgeWatchFailure,
	}); err != nil {
		log.Error(err, "Unable to start surge watcher")
		return err
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "Unable to set up health check")
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "Unable to set up ready check")
		return err
	}

	log.Info("Starting controller")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "Problem running controller")
		return err
	}

	return nil
}

// surgeTriggerOff is why the surge watcher is not started, empty when it is.
// It hurries a pass only where the answer to a rise is an in-place resize:
// under recommend-only a pass changes no pod, and without in-place resize it
// answers with an eviction, which the regular pass still makes and nothing
// hurries.
func surgeTriggerOff(cfg config.ControllerConfig, inPlaceUpdates bool) string {
	switch {
	case !cfg.SurgeTrigger:
		return "--surge-trigger=false"
	case cfg.RecommendOnly:
		return "--recommend-only"
	case !inPlaceUpdates:
		return "the cluster does not support in-place resize"
	}
	return ""
}

// detectInPlaceSupport reports whether the cluster is k8s >= 1.33, where
// InPlacePodVerticalScaling is beta-on-by-default and pods/resize is served.
// Earlier versions would silently reject the patch, so anything else (parse or
// discovery failure included) returns false.
func detectInPlaceSupport(cfg *rest.Config, log logr.Logger) bool {
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		log.Error(err, "Unable to create discovery client; in-place updates disabled")
		return false
	}
	sv, err := dc.ServerVersion()
	if err != nil {
		log.Error(err, "Unable to fetch server version; in-place updates disabled")
		return false
	}
	major, err1 := strconv.Atoi(sv.Major)
	minor, err2 := strconv.Atoi(strings.TrimRight(sv.Minor, "+"))
	if err1 != nil || err2 != nil {
		log.Info("Unable to parse server version; in-place updates disabled", "major", sv.Major, "minor", sv.Minor)
		return false
	}
	return major > 1 || (major == 1 && minor >= 33)
}
