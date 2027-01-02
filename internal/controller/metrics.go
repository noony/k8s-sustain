package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	reconcileTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_reconcile_total",
		Help: "Total number of policy reconciliations by result.",
	}, []string{"policy", "result"})

	reconcileDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "k8s_sustain_reconcile_duration_seconds",
		Help:    "Duration of a policy reconciliation in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"policy"})

	recommendedCPUCores = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_recommended_cpu_cores",
		Help: "Current CPU recommendation in cores for a workload's container, by policy. node_size is empty for the value over all nodes, and names the node size a DaemonSet's pods get this value on otherwise.",
	}, []string{"namespace", "owner_kind", "owner_name", "container", "container_kind", "policy", "node_size"})

	recommendedMemoryBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_recommended_memory_bytes",
		Help: "Current memory recommendation in bytes for a workload's container, by policy. node_size is empty for the value over all nodes, and names the node size a DaemonSet's pods get this value on otherwise.",
	}, []string{"namespace", "owner_kind", "owner_name", "container", "container_kind", "policy", "node_size"})

	templateCPUCores = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_workload_template_cpu_cores",
		Help: "CPU request from the workload's pod-template spec (the 'original' value) in cores. Stable across webhook injection so savings rules can compare against it.",
	}, []string{"namespace", "owner_kind", "owner_name", "container", "container_kind", "policy"})

	templateMemoryBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_workload_template_memory_bytes",
		Help: "Memory request from the workload's pod-template spec (the 'original' value) in bytes.",
	}, []string{"namespace", "owner_kind", "owner_name", "container", "container_kind", "policy"})

	workloadPods = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_workload_pods",
		Help: "Live pods of the workload identity that the last reconcile evaluated, summed over its members.",
	}, []string{"namespace", "owner_kind", "owner_name"})

	workloadStalePods = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_workload_stale_pods",
		Help: "Live pods of the workload identity whose resources the controller would still change (outside the downsize threshold) after the last reconcile, summed over its members.",
	}, []string{"namespace", "owner_kind", "owner_name"})

	workloadWithheldPods = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_workload_withheld_pods",
		Help: "Live pods of the workload identity with a change the last reconcile chose not to make, by reason (last-ready, quota, maintenance), summed over its members; absent for a reason that withholds nothing.",
	}, []string{"namespace", "owner_kind", "owner_name", "reason"})

	workloadRetryState = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_workload_retry_state",
		Help: "1 while any member of the workload identity is Blocked (its last apply failed, transiently or permanently), with the failed step of the first such member as reason; absent otherwise.",
	}, []string{"namespace", "owner_kind", "owner_name", "reason"})

	workloadRetryAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_workload_retry_attempts",
		Help: "Total failed apply attempts across the workload identity's members, transient or permanent.",
	}, []string{"namespace", "owner_kind", "owner_name"})

	policyWorkloadCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_policy_workload_count",
		Help: "Number of live workload identities a policy governs; a Conflicted identity counts for no policy.",
	}, []string{"policy"})

	policyBlockedCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_policy_blocked_count",
		Help: "Number of a policy's live workload identities with a Blocked member.",
	}, []string{"policy"})

	autoscalerPresent = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "k8s_sustain_autoscaler_present",
			Help: "Set to 1 when an autoscaler (HPA or KEDA ScaledObject) shapes the workload identity's recommendation, with the autoscaler kind as a label.",
		},
		[]string{"namespace", "owner_kind", "owner_name", "kind"},
	)

	autoscalerTargetConfigured = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "k8s_sustain_autoscaler_target_configured",
			Help: "Configured averageUtilization (%) of the autoscaler shaping the workload identity's recommendation, per resource trigger.",
		},
		[]string{"namespace", "owner_kind", "owner_name", "kind", "resource"},
	)

	recommendationSkipped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_recommendation_skipped_total",
		Help: "Recommendations skipped without emitting, by reason (e.g. workload_too_young).",
	}, []string{"namespace", "owner_kind", "owner_name", "reason"})

	oomFloorApplied = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_oom_floor_applied_total",
		Help: "Memory recommendations whose final request the recent-OOM floor determined: it beat the percentile and no min/max clamp replaced it.",
	}, []string{"namespace", "owner_kind", "owner_name", "container"})

	oomObservedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_oom_observed_total",
		Help: "Total OOM kills observed by the active Pod watcher.",
	}, []string{"namespace", "owner_kind", "owner_name", "container"})

	oomReactionLatencySeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "k8s_sustain_oom_reaction_latency_seconds",
		Help:    "Seconds between an OOM kill (live record TerminatedAt) and the floor-driven memory recommendation that responds to it.",
		Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 1200},
	}, []string{"namespace", "owner_kind", "owner_name"})

	oomCacheEntries = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "k8s_sustain_oom_cache_entries",
		Help: "Current number of distinct workload+container entries in the OOM watch cache.",
	})

	recycleSuppressedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_recycle_suppressed_total",
		Help: "Changes a policy's thresholds withheld from a pod, by resource and direction: a decrease below downsizeThreshold, or a request increase below upsizeThreshold that the pod was neither resized nor evicted for. Counted once per resource per pod processed per reconcile.",
	}, []string{"namespace", "owner_kind", "owner_name", "resource", "direction"})

	// policyBatchRequested and policyBatchResolved are a coverage pair, kept
	// separate from policyBatchFailuresTotal below: an identity can resolve
	// with zero samples because it is legitimately new, which is not the same
	// thing as a Prometheus fetch failure.
	policyBatchRequested = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_policy_batch_requested_count",
		Help: "Number of workload identities requested in a policy's batched Prometheus fetch this reconcile cycle.",
	}, []string{"policy"})

	policyBatchResolved = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k8s_sustain_policy_batch_resolved_count",
		Help: "Number of requested workload identities that resolved with at least one CPU or memory sample this reconcile cycle. A workload can legitimately resolve to zero samples (too young, quiet container) without that being a failure -- see k8s_sustain_policy_batch_failures_total for the Prometheus-health signal, which is a distinct metric on purpose.",
	}, []string{"policy"})

	// policyBatchFailuresTotal is the "Prometheus is unwell" signal: it only
	// grows for an identity whose inputs could not be read even when queried
	// on its own. Never derive it from requested/resolved -- a low resolved
	// count says nothing about failures.
	policyBatchFailuresTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_policy_batch_failures_total",
		Help: "Cumulative count of workload identities whose batched Prometheus fetch failed even when retried on their own, per policy. Distinct from batch_requested/batch_resolved: a workload resolving with zero samples because it has no history yet is never counted here.",
	}, []string{"policy"})

	wlrRefreshTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "k8s_sustain_wlr_refresh_total",
			Help: "WorkloadRecommendation refresh outcomes for DEPARTED identities only -- those with a " +
				"WorkloadRecommendation but no live workload object in the current listing -- by namespace, " +
				"owner kind and outcome (computed, nodata, retained-empty, no-snapshot, error). A live " +
				"workload never increments this; see k8s_sustain_policy_batch_* for that population.",
		},
		[]string{"namespace", "owner_kind", "outcome"},
	)

	surgeTriggersTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_surge_triggers_total",
		Help: "Policy passes the surge watcher started ahead of the reconcile interval, by the resource a container rose on or was capped on. A pass started for both resources counts once under each.",
	}, []string{"resource"})

	surgeWatchFailuresTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "k8s_sustain_surge_watch_failures_total",
		Help: "Ticks of the surge watcher that could not read Prometheus. The watcher asks again a minute later, and the regular passes run meanwhile.",
	})

	groupAutoscalerMismatchTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "k8s_sustain_group_autoscaler_mismatch_total",
		Help: "Owner-name groups whose members disagree on autoscaler presence or kind, counted once per " +
			"reconcile per identity. The group's shared recommendation is still shaped by the autoscaler of its " +
			"first member, in name order, that has one -- this counter exists to surface the resulting " +
			"misconfiguration, e.g. an un-autoscaled member silently inheriting an HPA-coordinated value it " +
			"was never meant to get.",
	}, []string{"namespace", "owner_kind", "owner_name"})
)

func init() {
	metrics.Registry.MustRegister(
		reconcileTotal,
		reconcileDuration,
		recommendedCPUCores,
		recommendedMemoryBytes,
		templateCPUCores,
		templateMemoryBytes,
		workloadPods,
		workloadStalePods,
		workloadWithheldPods,
		workloadRetryState,
		workloadRetryAttempts,
		policyWorkloadCount,
		policyBlockedCount,
		autoscalerPresent,
		autoscalerTargetConfigured,
		recommendationSkipped,
		oomFloorApplied,
		oomObservedTotal,
		oomReactionLatencySeconds,
		oomCacheEntries,
		recycleSuppressedTotal,
		policyBatchRequested,
		policyBatchResolved,
		policyBatchFailuresTotal,
		wlrRefreshTotal,
		groupAutoscalerMismatchTotal,
		surgeTriggersTotal,
		surgeWatchFailuresTotal,
	)
}

// SetOOMCacheEntries sets the current cache size gauge.
func SetOOMCacheEntries(n int) {
	oomCacheEntries.Set(float64(n))
}

// CountSurgeTrigger counts one pass the surge watcher started for a rise or
// a cap on resource.
func CountSurgeTrigger(resource string) {
	surgeTriggersTotal.WithLabelValues(resource).Inc()
}

// CountSurgeWatchFailure counts one tick of the surge watcher that could not
// read Prometheus.
func CountSurgeWatchFailure() {
	surgeWatchFailuresTotal.Inc()
}

// WorkloadRecommendation refresh outcomes for EmitWLRRefresh.
const (
	// WLRRefreshComputed: fresh values were written.
	WLRRefreshComputed = "computed"
	// WLRRefreshNoData: the identity has never produced a recommendation and
	// still has no usable samples. Not terminal — retried next cycle.
	WLRRefreshNoData = "nodata"
	// WLRRefreshRetainedEmpty: the identity HAS a recommendation but produced
	// nothing this cycle, so the previous values were deliberately left in
	// place. The value worth alerting on — a served recommendation has stopped
	// having live data behind it and nothing else in the object records that.
	WLRRefreshRetainedEmpty = "retained-empty"
	// WLRRefreshError: the computation failed (Prometheus unreachable, write
	// rejected). Distinct from nodata, which is a healthy Prometheus with
	// nothing to say.
	WLRRefreshError = "error"
	// WLRRefreshNoSnapshot: the identity's WLR carries no
	// status.observedResources, so there is no container list to compute
	// against. Distinct from nodata, which is Prometheus having nothing to say
	// — this one is k8s-sustain not knowing what to ask about. Transient on a
	// healthy cluster; sustained for the same identity means the snapshot write
	// is failing.
	WLRRefreshNoSnapshot = "no-snapshot"
)

// EmitWLRRefresh records the outcome of one WorkloadRecommendation refresh.
func EmitWLRRefresh(namespace, ownerKind, outcome string) {
	wlrRefreshTotal.WithLabelValues(namespace, ownerKind, outcome).Inc()
}
