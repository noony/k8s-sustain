package webhook

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/governance"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/quota"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

// reason says why an admission ends as it does. It is one of a closed set,
// stable and safe to log: a governance.Refusal, the RecommendationSourceTotal
// label of a verdict that injects nothing (missing, undecided, nodata,
// other-policy, stale), or one of the values below.
type reason string

const (
	reasonUndecodable              reason = "undecodable"
	reasonPanic                    reason = "panic"
	reasonGovernanceFailed         reason = "governance-failed"
	reasonRecommendationUnreadable reason = "recommendation-unreadable"
	// reasonNoContainerMatches: the Recommendation names none of the pod's
	// containers.
	reasonNoContainerMatches reason = "no-container-matches"
	reasonRecommendOnly      reason = "recommend-only"
	// reasonAtRecommendation: the pod already declares the resources the
	// Recommendation would set.
	reasonAtRecommendation reason = "at-recommendation"
	// reasonOverQuota: a ResourceQuota of the namespace has no room for the
	// pod with the Recommendation, and would have the apiserver refuse it.
	reasonOverQuota reason = "over-quota"
	reasonInjected  reason = "injected"
)

type admission struct {
	reason reason
	// identity, optIn and level are the governance decision, as far as it
	// got before it refused the pod.
	identity promclient.WorkloadIdentity
	optIn    string
	level    governance.Level
	// policy and mode are empty when no Policy governs the pod.
	policy string
	mode   sustainv1alpha1.UpdateMode
	// source is the RecommendationSourceTotal label of the
	// WorkloadRecommendation read and verdict wlrcache's name for what the
	// read found; both are empty when nothing was read.
	source  string
	verdict string
	// nodeSize is the node size whose variant the pod is served, empty when
	// it is served the Recommendation over all nodes.
	nodeSize string
	// held is the Recommendation the verdict injects, the pod's node size's
	// for a DaemonSet holding a variant of it, and recs the part of it that
	// names the pod's containers.
	held map[string]workload.ContainerRecommendation
	recs map[string]workload.ContainerRecommendation
	// writes are the containers the response sets resources on; only an
	// injected admission has any.
	writes []workload.ContainerWrite
	// stub is the request for a Recommendation admit runs, nil when there is
	// nothing to ask for.
	stub *stubRequest
	// quota names the ResourceQuota that left no room, for an over-quota
	// admission.
	quota string
	err   error
}

// decide works out what admitting pod does. It writes nothing but the owner
// caches its governance reads fill, from read-through fetches that may outlive
// it; the stub request, the one effect an admission can call for, is left in
// the admission it returns for admit to run. A pod is injected only when a
// Policy governs it and its identity's WorkloadRecommendation holds a
// Recommendation that Policy computed for it, fresh or retained. A DaemonSet's
// pod is injected the variant of its node's size, and the Recommendation over
// all nodes whenever that size is not known for certain or holds no variant
// (docs/adr/0016).
func (h *Handler) decide(ctx context.Context, pod *corev1.Pod) admission {
	govCtx, govCancel := context.WithTimeout(ctx, governanceTimeout)
	g, err := governance.Decide(govCtx, governance.Pod(pod), admissionReader{h})
	govCancel()
	if err != nil {
		return admission{reason: reasonGovernanceFailed, err: err}
	}
	a := admission{identity: g.Identity, optIn: g.OptIn, level: g.Level}
	if !g.Governed() {
		a.reason = reason(g.Refusal)
		return a
	}
	policy := g.Policy
	a.policy, a.mode = policy.Name, g.Mode

	// One deadline for the WorkloadRecommendation, the Node and the
	// ResourceQuotas: all are informer-cache reads.
	readCtx, readCancel := context.WithTimeout(ctx, recommendationReadTimeout)
	defer readCancel()
	known, err := h.storedRecommendation(readCtx, g.Identity)
	if err != nil {
		a.reason, a.source, a.err = reasonRecommendationUnreadable, RecSourceError, err
		return a
	}
	reading := wlrcache.Read(known, policy.Name, time.Now())
	a.source, a.verdict = recommendationSource(reading.Verdict), reading.Verdict.String()
	observed := wlrcache.BuildObservedResources(pod.Spec.Containers, pod.Spec.InitContainers)
	if wlrcache.ShouldRequest(known, policy.Name, observed) {
		a.stub = &stubRequest{known: known, identity: g.Identity, policy: policy.Name, observed: observed}
	}
	if !reading.Verdict.Injects() {
		a.reason = reason(a.source)
		return a
	}

	a.nodeSize = h.variantFor(readCtx, pod, policy, reading.Recommendation)
	a.held = reading.Recommendation.ForNodeSize(a.nodeSize)
	inj := workload.Inject(pod.Spec.Containers, pod.Spec.InitContainers, policy.Spec.RightSizing.ExcludeInitContainers, a.held)
	a.recs = inj.Recs
	switch {
	case len(inj.Recs) == 0:
		a.reason = reasonNoContainerMatches
	case policy.EffectiveRecommendOnly(h.RecommendOnly):
		a.reason = reasonRecommendOnly
	case len(inj.Writes) == 0:
		a.reason = reasonAtRecommendation
	default:
		if a.quota = h.quotaRefusing(readCtx, inj.On(pod)); a.quota != "" {
			a.reason = reasonOverQuota
			return a
		}
		a.reason, a.writes = reasonInjected, inj.Writes
	}
	return a
}

// quotaRefusing names the ResourceQuota with no room for the pod as injected,
// or "". Quotas that cannot be read hold nothing back (docs/adr/0023).
func (h *Handler) quotaRefusing(ctx context.Context, injected *corev1.Pod) string {
	room, err := quota.RoomIn(ctx, h.Client, injected.Namespace)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to read the namespace's ResourceQuotas; injecting without regard to them", "namespace", injected.Namespace)
		return ""
	}
	return room.ForNew(injected)
}

// logAdmission logs one admission: an error for a failed read, info for what
// an operator acts on (an injection, a recommend-only dry run, an invalid
// selector), debug for every other way a pod is admitted unmutated.
func (h *Handler) logAdmission(logger logr.Logger, pod *corev1.Pod, a admission) {
	logger = logger.WithValues("reason", a.reason)
	if a.optIn != "" {
		logger = logger.WithValues("policy", a.optIn, "optInLevel", a.level)
	}
	if a.identity.OwnerKind != "" {
		logger = logger.WithValues("ownerKind", a.identity.OwnerKind, "ownerName", a.identity.OwnerName)
	}
	if a.mode != "" {
		logger = logger.WithValues("mode", a.mode)
	}
	if a.verdict != "" {
		logger = logger.WithValues("verdict", a.verdict)
	}
	if a.nodeSize != "" {
		logger = logger.WithValues("nodeSize", a.nodeSize)
	}
	switch a.reason {
	case reasonPanic:
		// Logged with its stack where it was recovered.
	case reasonGovernanceFailed:
		logger.Error(a.err, "failed to decide which Policy governs the pod; allowing pod without injection")
	case reasonRecommendationUnreadable:
		logger.Error(a.err, "failed to read WorkloadRecommendation; allowing pod with template resources")
	case reason(governance.SelectorInvalid):
		logger.Info("policy has invalid labelSelector; allowing pod without injection (fail-open)")
	case reasonNoContainerMatches:
		logger.V(1).Info("no recommendations match pod containers, allowing without injection",
			"podContainers", len(pod.Spec.Containers), "podInitContainers", len(pod.Spec.InitContainers), "recommendations", len(a.held))
	case reasonRecommendOnly:
		source := "policy"
		if h.RecommendOnly {
			source = "flag"
		}
		logger.Info("recommend-only: would inject resources", "source", source, "containers", len(a.recs), "recommendations", a.recs)
	case reasonOverQuota:
		logger.Info("the namespace's quota has no room for the recommended resources; allowing pod with the resources it declares",
			"quota", a.quota, "recommendations", a.recs)
	case reasonInjected:
		logger.Info("injecting resources", "containers", len(a.writes))
		logger.V(1).Info("injection details", "recommendations", a.recs)
		for _, w := range a.writes {
			w.LogRaisedLimits(logger)
		}
	default:
		logger.V(1).Info("allowing pod without injection")
	}
}
