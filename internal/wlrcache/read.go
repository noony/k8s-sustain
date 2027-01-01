package wlrcache

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/workload"
)

// Verdict is what a stored WorkloadRecommendation means to a pod being
// admitted: whether the pod gets its Recommendation, and if not, why.
type Verdict int

const (
	// Absent: no object exists for the identity. The only verdict that asks
	// for one to be created.
	Absent Verdict = iota
	// Undecided: the object exists but no pass has decided anything for it
	// yet. It is already in the controller's work-list.
	Undecided
	// NoData: a pass recorded an outcome, but no Recommendation exists yet.
	NoData
	// Withheld: the object, or the Recommendation it holds, belongs to a
	// Policy other than the pod's.
	Withheld
	// Stale: the Recommendation is past the servableUntil its controller
	// stamped, or carries none.
	Stale
	// Fresh: the Recommendation is current and is injected.
	Fresh
	// Retained: the Recommendation is kept frozen for a Departed or
	// Conflicted identity and is injected.
	Retained
)

// Injects reports whether the pod gets the Recommendation.
func (v Verdict) Injects() bool { return v == Fresh || v == Retained }

func (v Verdict) String() string {
	switch v {
	case Absent:
		return "absent"
	case Undecided:
		return "undecided"
	case NoData:
		return "nodata"
	case Withheld:
		return "withheld"
	case Stale:
		return "stale"
	case Fresh:
		return "fresh"
	case Retained:
		return "retained"
	default:
		return "unknown"
	}
}

// Reading is the verdict on one stored WorkloadRecommendation.
type Reading struct {
	Verdict Verdict
	// Recommendation is what to inject, set only when the verdict injects:
	// the value over all nodes and, for a DaemonSet, its trusted variants,
	// which workload.Recommendation.ForNodeSize picks among for a pod.
	Recommendation workload.Recommendation
}

// Read decides what known, the identity's stored WorkloadRecommendation (nil
// when it has none), means at now to a pod opting into policy. A
// Recommendation is served only to pods of the Policy that computed it
// (ADR 0003): one the object holds from before another Policy adopted it is
// withheld until that Policy records its own, whatever it records meanwhile.
// It is served only before the servableUntil the controller stamped
// (ADR 0008): an absolute time, so a controller that stops writing stops
// injection. A DaemonSet's variants are served under the same two rules as
// its value over all nodes, never without it (docs/adr/0016).
func Read(known *sustainv1alpha1.WorkloadRecommendation, policy string, now time.Time) Reading {
	if known == nil {
		return Reading{Verdict: Absent}
	}
	if known.Spec.Policy != policy {
		return Reading{Verdict: Withheld}
	}
	// Checked before staleness: an object without a Recommendation has no
	// servableUntil.
	if len(known.Status.Containers) == 0 {
		if known.Status.Outcome == "" {
			return Reading{Verdict: Undecided}
		}
		return Reading{Verdict: NoData}
	}
	if known.Status.ComputedBy != policy {
		return Reading{Verdict: Withheld}
	}
	switch {
	case !now.Before(known.Status.ServableUntil.Time):
		return Reading{Verdict: Stale}
	case known.Status.Departed || known.Status.Outcome == sustainv1alpha1.OutcomeConflicted:
		return Reading{Verdict: Retained, Recommendation: recommendationOf(known.Status)}
	default:
		return Reading{Verdict: Fresh, Recommendation: recommendationOf(known.Status)}
	}
}

// Held is the Recommendation known holds that policy computed, however old,
// variants included: what the controller publishes for policy's members
// whatever this pass decided, and what it applies once a pass has recorded
// into known. The zero Recommendation when known holds none of policy's.
func Held(known *sustainv1alpha1.WorkloadRecommendation, policy string) workload.Recommendation {
	if known == nil || known.Status.ComputedBy != policy || len(known.Status.Containers) == 0 {
		return workload.Recommendation{}
	}
	return recommendationOf(known.Status)
}

// GoverningPolicy reads id's WorkloadRecommendation through r and returns the
// Policy governing the identity, the one whose pass recomputes its
// Recommendation: what a reader that holds an identity and no workload asks
// to find the pass to start. There is none (false) for an identity without an
// object, for an object no Policy has claimed, and for a Conflicted identity,
// which no Policy governs until its members agree.
func GoverningPolicy(ctx context.Context, r client.Reader, id promclient.WorkloadIdentity) (string, bool, error) {
	key := Key(id)
	var known sustainv1alpha1.WorkloadRecommendation
	if err := r.Get(ctx, key, &known); err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("reading WorkloadRecommendation %s: %w", key, err)
	}
	if known.Spec.Policy == "" || known.Status.Outcome == sustainv1alpha1.OutcomeConflicted {
		return "", false, nil
	}
	return known.Spec.Policy, true, nil
}

// recommendationOf is the Recommendation status holds. A variant without
// values is not trusted yet and is left out: its pods get the value over all
// nodes. The variants' values are computedBy's, as the value over all nodes
// is: Record clears those an adopting Policy did not compute.
func recommendationOf(status sustainv1alpha1.WorkloadRecommendationStatus) workload.Recommendation {
	out := workload.Recommendation{AllNodes: recsOf(status.Containers)}
	for size, v := range status.Variants {
		if !v.Trusted() {
			continue
		}
		if out.Variants == nil {
			out.Variants = make(map[string]map[string]workload.ContainerRecommendation, len(status.Variants))
		}
		out.Variants[size] = recsOf(v.Containers)
	}
	return out
}

func recsOf(containers map[string]sustainv1alpha1.ContainerRecommendation) map[string]workload.ContainerRecommendation {
	out := make(map[string]workload.ContainerRecommendation, len(containers))
	for name, c := range containers {
		out[name] = workload.ContainerRecommendation(c)
	}
	return out
}
