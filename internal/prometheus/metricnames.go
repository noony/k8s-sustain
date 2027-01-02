package prometheus

// LabelNodeSize is the label every per-size recording rule adds to the labels
// of the rule it is the per-size form of: the size of the nodes its pods run
// on, as k8s_sustain:node_size writes it.
const LabelNodeSize = "node_size"

// k8s_sustain_* names are emitted directly by the Go code; k8s_sustain:*
// recording rules are defined in charts/k8s-sustain/values.yaml under
// `prometheusRule.groups` — adding one means updating both places. A rule a
// recommendation signal reads is also in that signal's PromContract
// (internal/recommender), which hack/signalcontract checks against the chart.
const (
	MetricClusterCPUSavingsCores         = "k8s_sustain:cluster_cpu_savings_cores"
	MetricClusterCPUSavingsRatio         = "k8s_sustain:cluster_cpu_savings_ratio"
	MetricClusterMemorySavingsBytes      = "k8s_sustain:cluster_memory_savings_bytes"
	MetricClusterMemorySavingsRatio      = "k8s_sustain:cluster_memory_savings_ratio"
	MetricClusterCPUHeadroomBreakdown    = "k8s_sustain:cluster_cpu_headroom_breakdown"
	MetricClusterMemoryHeadroomBreakdown = "k8s_sustain:cluster_memory_headroom_breakdown"

	MetricPolicyCPUSavingsCores    = "k8s_sustain:policy_cpu_savings_cores"
	MetricPolicyMemorySavingsBytes = "k8s_sustain:policy_memory_savings_bytes"
	MetricPolicyWorkloadCount      = "k8s_sustain_policy_workload_count"
	MetricPolicyBlockedCount       = "k8s_sustain_policy_blocked_count"

	MetricWorkloadOOM24h              = "k8s_sustain:workload_oom_24h"
	MetricWorkloadPods                = "k8s_sustain_workload_pods"
	MetricWorkloadStalePods           = "k8s_sustain_workload_stale_pods"
	MetricWorkloadWithheldPods        = "k8s_sustain_workload_withheld_pods"
	MetricWorkloadRetryState          = "k8s_sustain_workload_retry_state"
	MetricWorkloadRetryAttempts       = "k8s_sustain_workload_retry_attempts"
	MetricWorkloadTemplateCPUCores    = "k8s_sustain_workload_template_cpu_cores"
	MetricWorkloadTemplateMemoryBytes = "k8s_sustain_workload_template_memory_bytes"
	MetricWorkloadCPUUsageCores       = "k8s_sustain:workload_cpu_usage:cores"
	MetricWorkloadMemoryUsageBytes    = "k8s_sustain:workload_memory_usage:bytes"

	MetricContainerCPUUsageByWorkloadRate1m  = "k8s_sustain:container_cpu_usage_by_workload:rate1m"
	MetricContainerMemoryByWorkloadBytes     = "k8s_sustain:container_memory_by_workload:bytes"
	MetricWorkloadMaxPodCPUCores             = "k8s_sustain:workload_max_pod_cpu:cores"
	MetricWorkloadMaxPodMemoryBytes          = "k8s_sustain:workload_max_pod_memory:bytes"
	MetricWorkloadHeldPodCPUCores            = "k8s_sustain:workload_held_pod_cpu:cores"
	MetricContainerPeakMemory24hBytes        = "k8s_sustain:container_peak_memory_24h:bytes"
	MetricContainerOOMLimit24hBytes          = "k8s_sustain:container_oom_limit_24h:bytes"
	MetricContainerOOMKills                  = "k8s_sustain:container_oom_kills"
	MetricContainerCPUCappedLimitCores       = "k8s_sustain:container_cpu_capped_limit:cores"
	MetricContainerMemoryCappedLimitBytes    = "k8s_sustain:container_memory_capped_limit:bytes"
	MetricContainerCPUCappedLimit24hCores    = "k8s_sustain:container_cpu_capped_limit_24h:cores"
	MetricContainerMemoryCappedLimit24hBytes = "k8s_sustain:container_memory_capped_limit_24h:bytes"
	MetricPodWorkload                        = "k8s_sustain:pod_workload"

	// The node-size rules and the per-size forms of the rules above, which
	// add LabelNodeSize to their labels (docs/adr/0016).
	MetricNodeSize                                     = "k8s_sustain:node_size"
	MetricWorkloadMaxPodCPUByNodeSizeCores             = "k8s_sustain:workload_max_pod_cpu_by_node_size:cores"
	MetricWorkloadMaxPodMemoryByNodeSizeBytes          = "k8s_sustain:workload_max_pod_memory_by_node_size:bytes"
	MetricWorkloadHeldPodCPUByNodeSizeCores            = "k8s_sustain:workload_held_pod_cpu_by_node_size:cores"
	MetricWorkloadOOMByNodeSize24h                     = "k8s_sustain:workload_oom_by_node_size_24h"
	MetricContainerPeakMemoryByNodeSize24hBytes        = "k8s_sustain:container_peak_memory_by_node_size_24h:bytes"
	MetricContainerOOMLimitByNodeSize24hBytes          = "k8s_sustain:container_oom_limit_by_node_size_24h:bytes"
	MetricContainerCPUCappedLimitByNodeSize24hCores    = "k8s_sustain:container_cpu_capped_limit_by_node_size_24h:cores"
	MetricContainerMemoryCappedLimitByNodeSize24hBytes = "k8s_sustain:container_memory_capped_limit_by_node_size_24h:bytes"

	MetricContainerCPURequestsByWorkloadCores    = "k8s_sustain:container_cpu_requests_by_workload:cores"
	MetricContainerMemoryRequestsByWorkloadBytes = "k8s_sustain:container_memory_requests_by_workload:bytes"
	MetricContainerCPULimitsByWorkloadCores      = "k8s_sustain:container_cpu_limits_by_workload:cores"
	MetricContainerMemoryLimitsByWorkloadBytes   = "k8s_sustain:container_memory_limits_by_workload:bytes"

	MetricAutoscalerPresent = "k8s_sustain_autoscaler_present"
)
