package recommender

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// capped raises the limit of a container that was capped at it: one whose
// usage reached its limit, so that no usage signal reads what it needs
// (docs/adr/0021). What "capped" means is the rules': the signal reads the
// highest limit the container was capped at in the last 24h, and asks for
// limitBumpFactor times that.
//
// It holds a stage on each side of the chain, since a limit derived from the
// request cannot move alone. Where the Policy's limit strategy keeps the
// container's own limit, the stage is a limit adjuster: it raises the limit
// and leaves the request to usage. Where the limit follows the request, it is
// a request adjuster: it raises the request to what puts the derived limit on
// the target. It runs on one side or the other, never both, and on neither
// where the container has no limit to raise.
//
// On the request side it contributes nothing for a resource the identity's
// autoscaler targets on averageUtilization, for the reason the surge does
// not: a higher request lowers the utilization the autoscaler scales on.
type capped struct {
	resource resourceKind
	// rule holds, per identity and container, the highest limit the container
	// was capped at in the last 24h.
	rule string
	// sizeRule is rule's per-size form.
	sizeRule string
	// now holds, per pod and container, the limit a container is capped at
	// while it is: what rule keeps the 24h max of, and what the surge watcher
	// reads.
	now string
	// running holds, per identity and container, the highest limit of the
	// resource among the identity's pods: what the surge watcher holds the
	// target against.
	running string
	// cAdvisor and kubeStateMetrics are the raw series the rules compute
	// from.
	cAdvisor         []string
	kubeStateMetrics []string
}

const (
	stageCapped = "capped"

	// factCappedAtLimit is the highest limit the container was capped at in
	// the last 24h.
	factCappedAtLimit = "cappedAtLimit"
	// boundedByCeiling is the stage's factBounded: cappedCeiling held its
	// value under the target.
	boundedByCeiling = "ceiling"

	// cappedCeiling is the most the stage contributes, as a multiple of what
	// it starts from. A workload that uses whatever it is given, a busy loop
	// or a runtime sizing its heap to the limit, is capped at any limit:
	// without a ceiling each raise would call for the next.
	cappedCeiling = 2.0

	// cappedStep is how far a limit must be above another to be a new level
	// for the surge watcher: under a raise, so that each raise is one, and
	// above the millicore the guard adds when the usage of a container at
	// its limit reads just over it.
	cappedStep = 1 + (limitBumpFactor-1)/2

	// conditionCapped names the surge watcher's condition on a container
	// capped at the limit its pods run with.
	conditionCapped = "capped"
)

var limitMetrics = []string{"kube_pod_container_resource_limits", "kube_pod_init_container_resource_limits"}

var (
	cpuCapped = capped{
		resource:         cpuResource,
		rule:             promclient.MetricContainerCPUCappedLimit24hCores,
		sizeRule:         promclient.MetricContainerCPUCappedLimitByNodeSize24hCores,
		now:              promclient.MetricContainerCPUCappedLimitCores,
		running:          promclient.MetricContainerCPULimitsByWorkloadCores,
		cAdvisor:         []string{"container_cpu_usage_seconds_total"},
		kubeStateMetrics: limitMetrics,
	}
	memoryCapped = capped{
		resource: memoryResource,
		rule:     promclient.MetricContainerMemoryCappedLimit24hBytes,
		sizeRule: promclient.MetricContainerMemoryCappedLimitByNodeSize24hBytes,
		now:      promclient.MetricContainerMemoryCappedLimitBytes,
		running:  promclient.MetricContainerMemoryLimitsByWorkloadBytes,
		cAdvisor: []string{"container_memory_working_set_bytes", "container_spec_memory_limit_bytes"},
	}
)

// WithCPUCapped sets the highest CPU limit each container was capped at in
// the last 24h, in cores.
func WithCPUCapped(cores promclient.ContainerValues) InputsOption {
	return setting(cpuCapped, cappedValues(maps.Clone(cores)))
}

// WithMemoryCapped sets the highest memory limit each container was capped at
// in the last 24h, in bytes.
func WithMemoryCapped(bytes promclient.ContainerValues) InputsOption {
	return setting(memoryCapped, cappedValues(maps.Clone(bytes)))
}

func (c capped) name() string { return string(c.resource) + "Capped" }

// required: the stage only ever raises, so an identity whose capped limits
// cannot be read is computed without it rather than not at all.
func (c capped) required() bool { return false }

// on reports whether rc has the signal read: a kept request leaves the
// resource unsized, its limit included.
func (c capped) on(rc sustainv1alpha1.ResourceConfig) bool {
	return !rc.Requests.KeepRequest && rc.Limits.WhenCapped != sustainv1alpha1.WhenCappedIgnore
}

// samplesPerContainer: the rule is read as an instant vector, one sample per
// container whatever the Policy's windows, and none when the signal is off.
func (c capped) samplesPerContainer(cfg sustainv1alpha1.ResourcesConfigs) int {
	if !c.on(c.resource.config(cfg)) {
		return 0
	}
	return 1
}

func (c capped) query(cfg sustainv1alpha1.ResourcesConfigs, shard promclient.Shard, perNodeSize bool) string {
	if !c.on(c.resource.config(cfg)) {
		return ""
	}
	if perNodeSize {
		return shard.MetricsSelector(c.rule, c.sizeRule)
	}
	return shard.MetricsSelector(c.rule)
}

func (capped) historyQuery(promclient.Shard, time.Duration) string { return "" }

// contract: the rule is read as an instant vector, so the cost does not
// depend on its evaluation interval.
func (c capped) contract() PromContract {
	return PromContract{
		Rules:            []string{c.rule},
		Labels:           shardLabels,
		NodeSizeRules:    []string{c.sizeRule},
		CAdvisor:         c.cAdvisor,
		KubeStateMetrics: slices.Concat(c.kubeStateMetrics, podWorkloadMetrics, nodeSizeMetrics),
	}
}

// cappedValues are a capped signal's values: the highest limit each container
// was capped at in the last 24h, in cores or bytes.
type cappedValues map[string]float64

// observed: a cap alone gives nothing to recommend from.
func (cappedValues) observed() []string { return nil }

func (cappedValues) excusesAge() bool { return false }

// collect keeps the highest limit of each container among the signal's own
// rules, the per-size rule's sample reading as the rule's.
func (c capped) collect(samples []promclient.ShardSample) signalValues {
	values := make(cappedValues)
	for _, smp := range samples {
		if (smp.Metric != c.rule && smp.Metric != c.sizeRule) || smp.Value <= 0 {
			continue
		}
		values[smp.Container] = max(values[smp.Container], smp.Value)
	}
	return values
}

func (c capped) slots() []slot {
	return []slot{{role: adjuster, resource: c.resource}, {role: limitAdjuster, resource: c.resource}}
}

// raise is what the stage contributes for the container sc sizes, on the
// side sc is on, and whether cappedCeiling held it; false when it contributes
// nothing there.
func (c capped) raise(sc stageContext) (value float64, held, ok bool) {
	at, was := valuesOf[cappedValues](sc.inputs, c)[sc.container.Name]
	if !was || sc.start == nil || !c.on(sc.config) {
		return 0, false, false
	}
	target := at * limitBumpFactor
	ratio, follows := sc.limitFollows(c.resource)
	if limitSide := sc.request != nil; limitSide {
		if follows {
			return 0, false, false
		}
	} else {
		if !follows || ratio <= 0 || sc.autoscalerTarget > 0 {
			return 0, false, false
		}
		target /= ratio
	}
	if most := cappedCeiling * *sc.start; target > most {
		return c.whole(most), true, true
	}
	return c.whole(target), false, true
}

// whole is v, less the hair float arithmetic leaves it above a whole number
// of millicores: 1.2 times a limit of 170m is 204.00000000000003m, which the
// chain would round up to 205m, and twice a limit could round to a millicore
// past the double. Memory is rounded from whole bytes, which hold no such
// error.
func (c capped) whole(v float64) float64 {
	if c.resource != cpuResource {
		return v
	}
	n := math.Round(v * milliCPU)
	if math.Abs(v*milliCPU-n) > 1e-6 {
		return v
	}
	if v = n / milliCPU; v*milliCPU > n {
		v = math.Nextafter(v, 0)
	}
	return v
}

// contribute never anchors: a cap with no usage behind it justifies no
// request. Its value yields to the node: it is what the container may need,
// and a pod no node holds would not run at all.
func (c capped) contribute(sc stageContext) (contribution, bool) {
	value, _, ok := c.raise(sc)
	return contribution{value: value, yields: true}, ok
}

// stage records the value at full precision on either side, as every signal
// does. Only the request side says whether it determined the request: on the
// limit side the stages after it are traced only when they replaced its
// value.
func (c capped) stage(sc stageContext, value float64, determined bool) sustainv1alpha1.TraceStage {
	at := valuesOf[cappedValues](sc.inputs, c)[sc.container.Name]
	facts := map[string]string{factCappedAtLimit: c.resource.quantity(at).String()}
	if _, held, _ := c.raise(sc); held {
		facts[factBounded] = boundedByCeiling
	}
	if sc.request == nil {
		facts[factDetermined] = strconv.FormatBool(determined)
	}
	return sustainv1alpha1.TraceStage{Stage: stageCapped, Value: c.resource.quantity(value), Facts: facts}
}

// atItsLimit is the condition the surge watcher starts a pass on: a
// container capped now whose target is above the limit its pods run with, so
// that a pass has a limit to raise. One whose pods already run with the
// target, the raise made and not yet applied, is left out.
//
// The capped rule is per pod, so the condition takes its max per identity
// and container itself. A filter keeps the left side's value, so the series
// left are valued at the limit the container is capped at. That is its level:
// a container is past the one a pass already saw only when it is capped at a
// limit more than cappedStep above it. One the ceiling holds, or whose Policy
// ignores caps, stays capped at the same limit and starts one pass, not one a
// minute.
func (c capped) atItsLimit() watched {
	return watched{
		name:     conditionCapped,
		resource: c.resource,
		expr: fmt.Sprintf("max by (%s) (%s) > %s / %s",
			strings.Join(shardLabels, ", "), c.now, c.running, promFloat(limitBumpFactor)),
		past: func(served, level float64) bool { return level > cappedStep*served },
		contract: PromContract{
			Signal:           c.name() + "Watch",
			Rules:            []string{c.running},
			PodRules:         []string{c.now},
			Labels:           shardLabels,
			Interval:         time.Minute,
			CAdvisor:         c.cAdvisor,
			KubeStateMetrics: slices.Concat(limitMetrics, podWorkloadMetrics),
		},
	}
}
