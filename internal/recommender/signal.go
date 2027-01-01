package recommender

import (
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/limitrange"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// A signal is an observed input that contributes one stage to a
// Recommendation, on the request side or the limit side. It owns everything
// about that input: the Policy settings it reads, the PromQL that reads it
// for a shard of identities and what that costs, how samples become its
// values, of a type of its own, whether an identity can be recommended
// without them, whether they excuse an identity's age, its stage and trace
// entry, and what it needs from Prometheus. PromInputs fetches every signal
// in signals and Compute runs their stages, so adding a signal is adding its
// module and listing it.
type signal interface {
	// name labels the signal in errors and logs.
	name() string
	// required is the failure policy: an identity whose values cannot be read
	// gets no inputs at all, rather than being computed without them.
	required() bool
	// samplesPerContainer is what one container costs a shard query under
	// cfg, counted against PromInputs' sample budget.
	samplesPerContainer(cfg sustainv1alpha1.ResourcesConfigs) int
	// query is the PromQL reading the signal for every identity in shard,
	// and empty when cfg turns the signal off: nothing is read then, and
	// every identity holds the signal's values from no samples.
	// With perNodeSize it reads the per-size rules contract names
	// NodeSizeRules as well, for a shard of identities sized per node size:
	// one more set of series per node size, each naming its size.
	query(cfg sustainv1alpha1.ResourcesConfigs, shard promclient.Shard, perNodeSize bool) string
	// historyQuery is the PromQL a history read runs besides query, for every
	// identity in shard over a range stepping by step, and empty when it runs
	// none: what a history dates that no instant of query can, from the
	// rules contract names HistoryRules. It costs a shard no more than query
	// does, so shards planned on query's cost hold it, and its samples reach
	// collect with query's, at the instant that ends their step.
	historyQuery(shard promclient.Shard, step time.Duration) string
	// contract is what query reads from Prometheus and what that rests on.
	contract() PromContract
	// collect is the signal's values from one identity's samples, empty
	// values from none: those of its pods on every node, or those of one
	// node size, never both. It reads a sample of every rule contract
	// declares, history and per-size rules included, named as its query
	// returns it.
	collect(samples []promclient.ShardSample) signalValues
	// slots are where the signal's stage runs: one slot, or one on each side
	// of the chain for a signal that shapes the request or the limit, as the
	// Policy's limit strategy lets it. The signal is fetched once either way.
	slots() []slot
	// contribute is the signal's value for the request of the container sc
	// sizes, before headroom, or for its limit, and false when it has none
	// for that container. A signal with a slot on each side tells them apart
	// by sc.request.
	contribute(sc stageContext) (contribution, bool)
	// stage is the signal's trace entry for the value it contributed to the
	// container sc sizes. determined says that value reached the final
	// request or limit: no other signal beat it and no operator bound or
	// guard replaced it.
	stage(sc stageContext, value float64, determined bool) sustainv1alpha1.TraceStage
}

// stageContext is what every stage of one container's resource sizes with,
// on the request side and the limit side alike.
type stageContext struct {
	inputs *WorkloadInputs
	// config is the Policy's configuration of the resource.
	config sustainv1alpha1.ResourceConfig
	// container is the container as the identity holds it, the union of its
	// members' containers rather than a live pod's, with the requests and
	// limits it declares, completed with its namespace's defaults.
	container corev1.Container
	// bound is what the namespace's LimitRanges ask of the resource.
	bound limitrange.Bound
	// limitUndefined says the container declares no limit of the resource
	// while the namespace's LimitRanges default different ones: the limit
	// container holds is the lowest of them, which no pod is sure to get.
	limitUndefined bool
	// now is the instant the Request computes as of.
	now time.Time
	// request is the final request on the limit side, and nil on the request
	// side, which computes it.
	request *resource.Quantity
	// autoscalerTarget is the averageUtilization, in percent, the identity's
	// autoscaler targets on the resource: zero when none scales on it.
	autoscalerTarget int32
	// start is the value an adjuster raises, in cores or bytes: on the request
	// side what the base signals set, before headroom, and on the limit side
	// the limit the Policy's limit strategy set. Nil where there is none to
	// raise, no base signal having contributed or the strategy having set no
	// limit, and while the base signals contribute.
	start *float64
}

// signals is every signal, in the order their stages run within a role.
var signals = []signal{cpuUsage, memoryUsage, cpuSurge, memorySurge, oomFloor{}, cpuCapped, memoryCapped}

// PromContract is what one signal needs from Prometheus. The chart must
// provide it: hack/signalcontract fails when a rule is missing, aggregates by
// other labels or evaluates at another interval, when it or a rule it computes
// through has no promtool fixture, when a history rule's or a pod rule's
// fixture shows it losing one of Labels, when a raw metric it rests on is
// dropped by the bundled scrape keep-lists, and when the bundled cAdvisor
// scrape merges the instances of a container in a metric read per instance.
type PromContract struct {
	Signal string
	// Rules are the recording rules the signal's query reads.
	Rules []string
	// Labels are what each of Rules aggregates by, exactly.
	Labels []string
	// Interval is the evaluation interval of Rules the signal's sample cost
	// assumes; zero when the cost does not depend on it.
	Interval time.Duration
	// NodeSizeRules are the per-size forms of Rules, which the signal's query
	// reads besides them for a DaemonSet sized per node size
	// (docs/adr/0016). Each aggregates by Labels and promclient.LabelNodeSize,
	// exactly, and is evaluated at Interval.
	NodeSizeRules []string
	// HistoryRules are the recording rules only the signal's history read
	// reads. That read sums each by Labels, so a history rule must keep every
	// one of them and may keep more; it is not held to one aggregation.
	HistoryRules []string
	// PodRules are the recording rules the query reads per pod and
	// aggregates by Labels itself. Like a history rule, each must keep every
	// one of Labels and may keep more; it is not held to one aggregation.
	PodRules []string
	// CAdvisor and KubeStateMetrics are the raw metrics Rules compute from,
	// through every rule they read in turn.
	CAdvisor         []string
	KubeStateMetrics []string
	// CAdvisorPerInstance are the CAdvisor metrics a rule reads per container
	// instance. A restarted container runs in a new cgroup, and the scrape
	// must keep a label telling its instances apart for the rule to tell the
	// instance a kill ended from the one replacing it.
	CAdvisorPerInstance []string
}

// PromContracts lists every signal's PromContract, in signals' order. The
// lists are copies: the signals' queries read the same ones.
func PromContracts() []PromContract {
	out := make([]PromContract, 0, len(signals))
	for _, s := range signals {
		c := s.contract()
		out = append(out, PromContract{
			Signal:              s.name(),
			Rules:               slices.Clone(c.Rules),
			Labels:              slices.Clone(c.Labels),
			Interval:            c.Interval,
			NodeSizeRules:       slices.Clone(c.NodeSizeRules),
			HistoryRules:        slices.Clone(c.HistoryRules),
			PodRules:            slices.Clone(c.PodRules),
			CAdvisor:            slices.Clone(c.CAdvisor),
			KubeStateMetrics:    slices.Clone(c.KubeStateMetrics),
			CAdvisorPerInstance: slices.Clone(c.CAdvisorPerInstance),
		})
	}
	return out
}

// shardLabels are the labels a shard query's samples are attributed by. A
// series missing one is dropped, and a rule keeping one more would hand a
// container several series.
var shardLabels = []string{"namespace", "owner_kind", "owner_name", "container"}

// podWorkloadMetrics are the kube-state-metrics series k8s_sustain:pod_workload
// maps a pod to its identity from. Every rule a signal reads joins it.
var podWorkloadMetrics = []string{"kube_pod_owner", "kube_job_owner", "kube_replicaset_owner", "kube_pod_annotations"}

// nodeSizeMetrics are the kube-state-metrics series k8s_sustain:pod_node_size
// maps a DaemonSet's pod to the size of its node from. Every per-size rule
// joins it. Without them the per-size rules record nothing and a DaemonSet
// has no variant.
var nodeSizeMetrics = []string{"kube_pod_info", "kube_node_status_capacity"}

// role orders the stages of a resource and says how their contributions
// combine: every base signal before every adjuster on the request side, then
// every limit adjuster on the limit side.
type role int

const (
	// base signals set a request from observed usage. The highest
	// contribution sets it, a tie going to the first in signals' order.
	base role = iota
	// adjusters raise the value the base signals set, never lower it.
	adjuster
	// limitAdjusters raise the limit the Policy's limit strategy set, never
	// lower it, remove it or add one to a container without.
	limitAdjuster
)

type slot struct {
	role     role
	resource resourceKind
}

func inSlot(sl slot) []signal {
	var out []signal
	for _, s := range signals {
		if slices.Contains(s.slots(), sl) {
			out = append(out, s)
		}
	}
	return out
}

// factDetermined says the stage's signal set the final request: no other
// signal's contribution beat it and no min/max clamp, before or after
// coordination, replaced it.
const factDetermined = "determined"

type contribution struct {
	value float64
	// anchors says the value justifies a request even with no usage behind
	// it. A limit adjuster's never does.
	anchors bool
	// yields says the value is what the container may need, not what it was
	// seen to use: it raises the request and stays out of the floor the node
	// fit and the rounding to integer CPU never lower it below
	// (docs/adr/0014), so a pod is still fitted to a node that holds what it
	// uses.
	yields bool
}

// observedContainers lists, sorted, every container any signal's values give
// something to recommend from: all an identity with no known containers has to
// recommend for.
func observedContainers(in *WorkloadInputs) []corev1.Container {
	names := make(map[string]struct{})
	for _, v := range in.values {
		for _, n := range v.observed() {
			names[n] = struct{}{}
		}
	}
	out := make([]corev1.Container, 0, len(names))
	for _, n := range slices.Sorted(maps.Keys(names)) {
		out = append(out, corev1.Container{Name: n})
	}
	return out
}
