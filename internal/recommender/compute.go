package recommender

import (
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/autoscaler"
	"github.com/noony/k8s-sustain/internal/limitrange"
	"github.com/noony/k8s-sustain/internal/workload"
)

// MinWorkloadAge gates the first recommendation on a workload's age. A
// percentile over a workload's first minutes rests on a handful of one-minute
// points, the first of which can read low, taken while its containers start:
// recommending from them triggers a recycle on the next reconcile for a
// number that does not describe the workload yet. 10 minutes leaves headroom
// past the longest window (5m) read by k8s_sustain:container_cpu_usage:rate1m.
//
// A signal can excuse an identity's age: a recent OOM kill does, so a
// crash-looping workload still receives a memory recommendation anchored on
// the kill.
const MinWorkloadAge = 10 * time.Minute

// tooYoung reports whether an identity first seen at since is younger than
// minAge at now, with no signal's values excusing it.
//
// since is when the identity was first seen: its earliest member's creation
// or its WorkloadRecommendation's, whichever is older (inventory.Identity).
// The WorkloadRecommendation matters for ephemeral identities: a standalone
// Job's object is always seconds old, so how long the identity has been known
// is the only usable age.
//
// Wall-clock age is a PROXY for sample stability, and the two come apart for
// duty-cycled workloads: a bare pod running ~35s every 2 minutes clears the
// 10-minute gate on ~3 minutes of runtime, with one CPU point per run, each
// read at a third to two thirds of the run's rate (measurements in
// hack/scenarios/recurring.yaml). Left as is deliberately — the alternative
// signal is a per-identity Prometheus subquery that cannot be sharded, which
// is exactly what was removed to cut query load. The mitigation is the
// configured window; see docs/guides/standalone-pods-and-grouping.md.
//
// The narrow hole: losing Prometheus data resets first observation while the
// WLR keeps its old age, so the gate can pass an identity whose samples are
// minutes old.
//
// A zero since disables the gate: there is nothing to date the identity by,
// and skipping would only mask the no-data outcome.
func tooYoung(since, now time.Time, minAge time.Duration, in *WorkloadInputs) bool {
	if since.IsZero() || now.Sub(since) >= minAge {
		return false
	}
	for _, v := range in.values {
		if v.excusesAge() {
			return false
		}
	}
	return true
}

// AgeForLog renders the age at now of something started at start, for the
// too-young skip logs. Returns "none" for the zero time — logging it directly
// would render as a meaningless epoch offset (object age) or a near-MaxInt64
// duration (identity age).
func AgeForLog(start, now time.Time) string {
	if start.IsZero() {
		return "none"
	}
	return now.Sub(start).String()
}

// Outcome says whether a Result is a Recommendation, and why not.
type Outcome int

const (
	// Recommended means Result.Recs is the identity's Recommendation.
	Recommended Outcome = iota
	// TooYoung means the identity is younger than the age its Request asks,
	// with no signal excusing it, so its samples are not trusted yet.
	TooYoung
	// NoData means no container had a sample or an OOM anchor to recommend
	// from.
	NoData
)

// Recorded is the status.outcome a WorkloadRecommendation records for o.
func (o Outcome) Recorded() sustainv1alpha1.RecommendationOutcome {
	switch o {
	case TooYoung:
		return sustainv1alpha1.OutcomeTooYoung
	case NoData:
		return sustainv1alpha1.OutcomeNoData
	}
	return sustainv1alpha1.OutcomeComputed
}

// Request is one identity's recommendation computation, the unit the
// controller and the dashboard's Simulations share. Only Assemble builds one,
// so every Request carries the instant it computes as of: a zero instant would
// make every dated identity Too young.
type Request struct {
	// containers is the set to recommend for, carrying each container's
	// current requests and limits (the limit stages read them), completed
	// with the defaults of bounds.
	containers []corev1.Container
	// bounds is what the namespace's LimitRanges ask of each container; empty
	// when it has none or they could not be read.
	bounds limitrange.Bounds
	// limitsUndefined holds, for each of containers, the resources whose
	// limit nothing defines; see defaulted.
	limitsUndefined [][]resourceKind
	resources       sustainv1alpha1.ResourcesConfigs
	coordination    sustainv1alpha1.AutoscalerCoordination
	autoInfo        autoscaler.Info
	inputs          *WorkloadInputs
	// since dates the identity for the age gate; see tooYoung. Zero disables
	// the gate.
	since time.Time
	// minAge is the age the gate asks of since: MinWorkloadAge, or what a
	// DaemonSet's variant waits for (variantMinAge).
	minAge time.Duration
	// now is the instant the computation runs as of: the age gate measures
	// since against it.
	now time.Time
	// fetch asks for the identity's inputs, sized by containers: what
	// ComputeRange reads the identity's history with.
	fetch InputsRequest
	// fit is what the node fit judges the containers against as one pod; nil
	// when the stage does not run.
	fit *podFit
	// integerCPU says the Policy keeps integer CPU; see keepIntegerCPU.
	integerCPU bool
}

func (r Request) Now() time.Time { return r.now }

func (r Request) Inputs() *WorkloadInputs { return r.inputs }

// Resources are the Policy's resources the Request computes with, every
// default explicit (WithDefaults).
func (r Request) Resources() sustainv1alpha1.ResourcesConfigs { return r.resources }

// Result is Compute's answer for one identity.
type Result struct {
	Outcome Outcome
	// Recs holds the computed requests and limits whatever the Outcome, so a
	// Simulation can show what a Too young identity would get. Only a
	// Recommended result is a Recommendation.
	Recs   map[string]workload.ContainerRecommendation
	Traces map[string]sustainv1alpha1.ContainerTrace
	// WithoutData names, per container the identity declares, the resources
	// no signal justified a request for, whether or not the container is in
	// Recs. A resource whose request the Policy keeps is never one: its
	// absence from Recs is the Policy's choice, not missing data.
	WithoutData map[string][]corev1.ResourceName
}

// Compute is the recommendation algorithm: the age gate, then each
// container's resources through their chain of stages. Every reader of a
// recommendation goes through here so the number the dashboard shows is the
// number the controller applies.
func Compute(req Request) Result {
	res := Result{
		Recs:   make(map[string]workload.ContainerRecommendation, len(req.containers)),
		Traces: make(map[string]sustainv1alpha1.ContainerTrace, len(req.containers)),
	}
	for _, cs := range sizeContainers(req) {
		if len(cs.withoutData) > 0 {
			if res.WithoutData == nil {
				res.WithoutData = make(map[string][]corev1.ResourceName, len(req.containers))
			}
			res.WithoutData[cs.container.Name] = cs.withoutData
		}
		rec, tr, ok := cs.recommendation()
		if !ok {
			continue
		}
		res.Recs[cs.container.Name] = rec
		res.Traces[cs.container.Name] = tr
	}

	switch {
	case tooYoung(req.since, req.now, req.minAge, req.inputs):
		res.Outcome = TooYoung
	case len(res.Recs) == 0:
		res.Outcome = NoData
	default:
		res.Outcome = Recommended
	}
	return res
}

// containerSizing is one container's sizing of each resource, with none for
// a resource no signal justified a request for or whose request the Policy
// keeps.
type containerSizing struct {
	container corev1.Container
	resources map[resourceKind]*sizing
	// justified says a signal justified a request for one resource at least.
	justified bool
	// withoutData lists the resources no signal justified a request for,
	// those whose request the Policy keeps left out.
	withoutData []corev1.ResourceName
}

// sizeContainers runs req's containers through their chain, in steps over the
// whole pod: the request side of every container (requestSide), the choice of
// the node the pod is fitted to (on), which already counts what the rounding
// to integer CPU would ask of it, the node fit, which judges the requests
// together, the namespace's bounds on every request (boundRequest), the
// rounding to integer CPU, which judges them together again on that same node
// (keepIntegerCPU), then every container's limit side (limitChain), so each
// limit derives from the final request.
func sizeContainers(req Request) []containerSizing {
	out := make([]containerSizing, len(req.containers))
	for i, c := range req.containers {
		out[i] = containerSizing{container: c, resources: make(map[resourceKind]*sizing, len(resourceKinds))}
		for _, res := range resourceKinds {
			s, justified := requestSide(res, i, req)
			out[i].justified = out[i].justified || justified
			if !justified && !res.config(req.resources).Requests.KeepRequest {
				out[i].withoutData = append(out[i].withoutData, corev1.ResourceName(res))
			}
			if s != nil {
				out[i].resources[res] = s
			}
		}
	}
	fit := req.fit.on(req, out)
	for _, res := range resourceKinds {
		fitNodes(res, fit, out)
	}
	each := func(stage func(*sizing, resourceKind)) {
		for i := range out {
			for _, res := range resourceKinds {
				if s := out[i].resources[res]; s != nil {
					stage(s, res)
				}
			}
		}
	}
	each((*sizing).boundRequest)
	keepIntegerCPU(req, fit, out)
	each((*sizing).limitSide)
	return out
}

// recommendation is the container's CPU and memory as a Recommendation
// carries them. False when no signal justified a request for either
// resource: the container is skipped rather than recommended at the hard
// floor.
func (cs containerSizing) recommendation() (workload.ContainerRecommendation, sustainv1alpha1.ContainerTrace, bool) {
	if !cs.justified {
		return workload.ContainerRecommendation{}, sustainv1alpha1.ContainerTrace{}, false
	}

	var rec workload.ContainerRecommendation
	var tr sustainv1alpha1.ContainerTrace
	if cpu := cs.resources[cpuResource]; cpu != nil {
		rec.CPURequest = &cpu.request
		rec.CPULimit, rec.RemoveCPULimit = cpu.limit.recommendation()
		tr.CPU = &cpu.trace
	}
	if mem := cs.resources[memoryResource]; mem != nil {
		rec.MemoryRequest = &mem.request
		rec.MemoryLimit, rec.RemoveMemoryLimit = mem.limit.recommendation()
		tr.Memory = &mem.trace
	}
	return rec, tr, true
}

// sizing is one resource of one container on its way through the chain: its
// request, final once the node fit, the namespace's bounds and the rounding
// to integer CPU ran, then its limit and trace.
type sizing struct {
	request resource.Quantity
	limit   limit
	trace   sustainv1alpha1.ResourceTrace

	sc            stageContext
	contributions []contributed
	// winner is the contribution that set the request, -1 once an operator
	// bound, the node fit, a LimitRange or the rounding to integer CPU
	// replaced it.
	winner int
	// stages are the request side's stages after the signals', in order.
	stages []sustainv1alpha1.TraceStage
	// floor is what neither the node fit nor the rounding to integer CPU
	// lowers the request below: what the signals contributed, before
	// headroom, those that yield to the node left out, or minAllowed if
	// higher, and never more than the request itself (docs/adr/0014).
	floor resource.Quantity
}

type contributed struct {
	signal signal
	role   role
	contribution
}

// contributionsTo runs, in order, the signals of res in each of roles for the
// container sc sizes, keeping those with a value for it.
func contributionsTo(sc stageContext, res resourceKind, roles ...role) []contributed {
	var out []contributed
	for _, r := range roles {
		for _, s := range inSlot(slot{role: r, resource: res}) {
			if ct, ok := s.contribute(sc); ok {
				out = append(out, contributed{signal: s, role: r, contribution: ct})
			}
		}
	}
	return out
}

// stagesOf is the trace entry of each of cs, in order. Only cs[determined],
// if any, reached the final request or limit.
func stagesOf(cs []contributed, sc stageContext, determined int) []sustainv1alpha1.TraceStage {
	out := make([]sustainv1alpha1.TraceStage, 0, len(cs))
	for i, c := range cs {
		out = append(out, c.signal.stage(sc, c.value, i == determined))
	}
	return out
}

const (
	stageHeadroom = "headroom"
	stageClamp    = "clamp"
)

// requestSide runs one container's resource through the request's stages
// that judge the container alone, in their fixed order: the base signals, the
// adjusters, which start from what the base signals set, headroom and the
// min/max clamp, then autoscaler coordination.
// justified is false when no signal justified a request; the sizing is nil
// then, and when the Policy keeps the request.
func requestSide(res resourceKind, i int, req Request) (_ *sizing, justified bool) {
	cfg := res.config(req.resources)
	sc := stageContext{
		inputs: req.inputs, config: cfg, container: req.containers[i], now: req.now,
		bound:            req.bounds.Of(corev1.ResourceName(res)),
		limitUndefined:   i < len(req.limitsUndefined) && slices.Contains(req.limitsUndefined[i], res),
		autoscalerTarget: req.autoInfo.ConfiguredTargets[string(res)],
	}
	contributions := contributionsTo(sc, res, base)
	if set, by := requestOf(contributions); by >= 0 {
		sc.start = &set
	}
	contributions = append(contributions, contributionsTo(sc, res, adjuster)...)
	value, winner := requestOf(contributions)
	justified = slices.ContainsFunc(contributions, func(ct contributed) bool { return ct.anchors })
	if !justified || cfg.Requests.KeepRequest {
		return nil, justified
	}

	headroom := res.withHeadroom(value, cfg.Requests.Headroom)
	clamped := clamp(headroom, cfg.Requests.MinAllowed, cfg.Requests.MaxAllowed)
	co := coordinate(clamped, res, sc, req.coordination, req.autoInfo)
	// Judged on the final request: a clamp on either side of coordination
	// means an operator bound, not the winning signal, set it.
	if bounded := clamped.Cmp(headroom) != 0 || (co != nil && co.value.Cmp(co.scaled) != 0); bounded {
		winner = -1
	}

	out := &sizing{request: clamped, sc: sc, contributions: contributions, winner: winner}
	out.stages = []sustainv1alpha1.TraceStage{quantityStage(stageHeadroom, headroom), quantityStage(stageClamp, clamped)}
	if co != nil {
		out.request = co.value
		out.stages = append(out.stages, co.stage())
	}
	out.floor = clamp(res.withHeadroom(heldOf(contributions), nil), cfg.Requests.MinAllowed, &out.request)
	return out, true
}

// heldOf is the highest of cs the request is never fitted below: the one that
// set the request, unless it yields to the node.
func heldOf(cs []contributed) float64 {
	var held float64
	for _, ct := range cs {
		if !ct.yields {
			held = max(held, ct.value)
		}
	}
	return held
}

// limitSide closes the request side's trace on the final request, then runs
// the limit's stages on it.
func (s *sizing) limitSide(res resourceKind) {
	s.trace.Request = append(stagesOf(s.contributions, s.sc, s.winner), s.stages...)
	s.sc.request = &s.request
	s.limit, s.trace.Limit = limitChain(res, s.sc)
}

// requestOf combines the request side's contributions, every base one before
// every adjuster's: the highest base contribution, a tie going to the first,
// then any adjuster's above it. winner is the one that set the value, -1 for
// none.
func requestOf(cs []contributed) (value float64, winner int) {
	winner = -1
	for i, ct := range cs {
		// A base contribution finding no winner yet is the first base one,
		// so it sets the value whatever its size.
		if ct.value > value || (ct.role == base && winner < 0) {
			value, winner = ct.value, i
		}
	}
	return value, winner
}

func quantityStage(name string, q resource.Quantity) sustainv1alpha1.TraceStage {
	v := q.DeepCopy()
	return sustainv1alpha1.TraceStage{Stage: name, Value: &v}
}

func stageNamed(stages []sustainv1alpha1.TraceStage, name string) (sustainv1alpha1.TraceStage, bool) {
	i := slices.IndexFunc(stages, func(s sustainv1alpha1.TraceStage) bool { return s.Stage == name })
	if i < 0 {
		return sustainv1alpha1.TraceStage{}, false
	}
	return stages[i], true
}
