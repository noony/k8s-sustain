package recommender

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/workload"
)

// surge is a base signal: the highest level one resource's busiest replica
// held over the Policy's surgeHold, so a rise that stays reaches the request
// at once where the usage percentile takes 5% of its window to move, and
// stays in it for the hold (docs/adr/0020). What "held" means is the rule's:
// the signal only takes its max.
//
// It contributes nothing for a resource the identity's autoscaler targets on
// averageUtilization, whether or not the Policy coordinates with it: the
// autoscaler answers that rise with replicas, and a higher request lowers the
// utilization it scales on. That holds while the autoscaler is at its
// maximum too: a contribution made only then would lower the utilization,
// scale the workload in and end itself, in a loop.
type surge struct {
	resource resourceKind
	// rule holds, per identity and container, the level the busiest replica
	// holds at each minute: for CPU what its started pods were at or above
	// for 9 of the last 11 minutes, for memory its working set, a level
	// already.
	rule string
	// sizeRule is rule's per-size form.
	sizeRule string
	// scraped is the cAdvisor metric rule computes from.
	scraped string
	// running holds, per identity and container, the highest request of the
	// resource among the identity's pods: what the surge watcher holds the
	// level against.
	running string
}

const (
	stageSurge = "surge"

	// factHold is the hold the surge was read over: the Policy's surgeHold,
	// or the resource's window when that is shorter.
	factHold = "hold"

	defaultSurgeHold = "24h"

	// conditionSurge names the surge watcher's condition on a level above
	// the request the pods run with.
	conditionSurge = "surge"

	// surgeStep is how far a level must be above another to be a new one:
	// above the request the pods run with for the surge watcher to start a
	// pass, and above the level a pass already saw for it to start another.
	// Under it, headroom absorbs the rise and the regular pass follows it.
	surgeStep = 1.2
)

var (
	cpuSurge = surge{
		resource: cpuResource,
		rule:     promclient.MetricWorkloadHeldPodCPUCores,
		sizeRule: promclient.MetricWorkloadHeldPodCPUByNodeSizeCores,
		scraped:  "container_cpu_usage_seconds_total",
		running:  promclient.MetricContainerCPURequestsByWorkloadCores,
	}
	memorySurge = surge{
		resource: memoryResource,
		rule:     promclient.MetricWorkloadMaxPodMemoryBytes,
		sizeRule: promclient.MetricWorkloadMaxPodMemoryByNodeSizeBytes,
		scraped:  "container_memory_working_set_bytes",
		running:  promclient.MetricContainerMemoryRequestsByWorkloadBytes,
	}
)

// WithCPUSurge sets the highest CPU level each container held over the hold,
// in cores.
func WithCPUSurge(cores promclient.ContainerValues) InputsOption {
	return setting(cpuSurge, surgeValues(maps.Clone(cores)))
}

// WithMemorySurge sets the highest memory level each container held over the
// hold, in bytes.
func WithMemorySurge(bytes promclient.ContainerValues) InputsOption {
	return setting(memorySurge, surgeValues(maps.Clone(bytes)))
}

func (s surge) name() string { return string(s.resource) + "Surge" }

// required: computed without it, a read that failed would look like the end
// of a surge and lower every request it raised, for one pass.
func (s surge) required() bool { return true }

// hold is the range the signal reads rc's resource over, false when rc turns
// the signal off: surgeHold, 24h when unset, or the resource's window when
// that is shorter, since a request is never sized from further back than its
// window. A kept request has no surge.
func (s surge) hold(rc sustainv1alpha1.ResourceConfig) (string, bool) {
	if rc.Requests.KeepRequest {
		return "", false
	}
	hold := rc.Requests.SurgeHold
	if hold == "" {
		hold = defaultSurgeHold
	}
	d, err := model.ParseDuration(hold)
	if err != nil || d == 0 {
		return "", false
	}
	window := ResourceWindow(rc.Window)
	if w, err := model.ParseDuration(window); err == nil && w < d {
		return window, true
	}
	return hold, true
}

// samplesPerContainer is one sample per minute of the hold, the rule's
// evaluation interval, and none when the signal is off.
func (s surge) samplesPerContainer(cfg sustainv1alpha1.ResourcesConfigs) int {
	hold, on := s.hold(s.resource.config(cfg))
	if !on {
		return 0
	}
	return promclient.WindowMinutes(hold)
}

// query reads the per-size rule over the same hold as the rule: the two
// never share a series, a per-size one naming its size, so `or` keeps them
// all.
func (s surge) query(cfg sustainv1alpha1.ResourcesConfigs, shard promclient.Shard, perNodeSize bool) string {
	hold, on := s.hold(s.resource.config(cfg))
	if !on {
		return ""
	}
	q := promclient.MaxOverTime(s.rule, shard.Selector(), hold)
	if !perNodeSize {
		return q
	}
	return q + " or " + promclient.MaxOverTime(s.sizeRule, shard.Selector(), hold)
}

func (surge) historyQuery(promclient.Shard, time.Duration) string { return "" }

// contract: the rule is read as a plain range vector, so its evaluation
// interval is what samplesPerContainer counts. The per-size rule is read the
// same way.
func (s surge) contract() PromContract {
	return PromContract{
		Rules:            []string{s.rule},
		Labels:           shardLabels,
		Interval:         time.Minute,
		NodeSizeRules:    []string{s.sizeRule},
		CAdvisor:         []string{s.scraped},
		KubeStateMetrics: slices.Concat(podWorkloadMetrics, nodeSizeMetrics),
	}
}

// surgeValues are a surge signal's values: the highest level each container
// held over the hold, in cores or bytes.
type surgeValues map[string]float64

// observed: a surge alone gives nothing to recommend from.
func (surgeValues) observed() []string { return nil }

func (surgeValues) excusesAge() bool { return false }

// collect keeps the last sample of each container, safe for the reason
// usage's is: the contract holds the rule to one series per container.
func (s surge) collect(samples []promclient.ShardSample) signalValues {
	values := make(surgeValues, len(samples))
	for _, smp := range samples {
		values[smp.Container] = smp.Value
	}
	return values
}

func (s surge) slots() []slot { return []slot{{role: base, resource: s.resource}} }

// contribute never anchors: a level held with no usage percentile behind it
// justifies no request.
func (s surge) contribute(sc stageContext) (contribution, bool) {
	if _, on := s.hold(sc.config); !on || sc.autoscalerTarget > 0 {
		return contribution{}, false
	}
	v, ok := valuesOf[surgeValues](sc.inputs, s)[sc.container.Name]
	return contribution{value: v}, ok
}

// stage records the level at full precision, as the percentile's is.
func (s surge) stage(sc stageContext, value float64, determined bool) sustainv1alpha1.TraceStage {
	hold, _ := s.hold(sc.config)
	return sustainv1alpha1.TraceStage{
		Stage: stageSurge,
		Value: s.resource.quantity(value),
		Facts: map[string]string{factHold: hold, factDetermined: strconv.FormatBool(determined)},
	}
}

// requestMetrics are the kube-state-metrics series the rules of the requests
// pods run with compute from.
var requestMetrics = []string{"kube_pod_container_resource_requests", "kube_pod_init_container_resource_requests"}

// aboveRequest is the condition the surge watcher starts a pass on: a
// container whose level, as the signal reads it at this instant, is above the
// request its pods run with by more than surgeStep and by more than the
// least increase a Policy acts on by default. The second bound keeps a
// container requesting 10m from starting a pass at 12m; it is the default
// and not the Policy's own, since the watcher reads no Policy. A container
// whose pods run without a request of the resource has no series to be
// above.
//
// A filter keeps the left side's value, so the series left are valued at the
// level. A level already seen is one a pass was started for: the next one is
// surgeStep above it.
func (s surge) aboveRequest() watched {
	floor := s.resource.value(workload.DefaultThresholdFloor(corev1.ResourceName(s.resource)))
	return watched{
		name:     conditionSurge,
		resource: s.resource,
		expr: fmt.Sprintf("(%[1]s > %[3]s * %[2]s) > %[2]s + %[4]s",
			s.rule, s.running, promFloat(surgeStep), promFloat(floor)),
		past: func(served, level float64) bool { return level > surgeStep*served },
		contract: PromContract{
			Signal:           s.name() + "Watch",
			Rules:            []string{s.rule, s.running},
			Labels:           shardLabels,
			Interval:         time.Minute,
			CAdvisor:         []string{s.scraped},
			KubeStateMetrics: slices.Concat(podWorkloadMetrics, requestMetrics),
		},
	}
}

func promFloat(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
