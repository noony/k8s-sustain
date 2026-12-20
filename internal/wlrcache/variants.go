package wlrcache

import (
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/workload"
)

// Variants is what one pass decided for the variants of an identity, the
// Recommendations a DaemonSet holds per node size beside the one over all
// nodes (docs/adr/0016).
type Variants struct {
	// PerNodeSize is false for an identity that holds no variant, whose
	// stored ones are removed: any identity that is not a DaemonSet, and a
	// DaemonSet whose Policy sizes it over all nodes.
	PerNodeSize bool
	// BySize holds what the pass computed for each node size the identity
	// has data for: a size it has no inputs for, or whose inputs justify no
	// request, is absent.
	BySize map[string]Variant
	// Present lists the node sizes the cluster has a node of now. Empty when
	// the nodes could not be read: no variant is then created or seen.
	Present []string
}

// Variant is what one pass computed for one node size.
type Variant struct {
	// Since is when the identity began to have data for the size. It is
	// stored for a variant that holds no such time, a new one or one whose
	// data had stopped, and does not move while the data lasts.
	Since time.Time
	// Recs is the variant's Recommendation and Traces how it was derived.
	// Nil for a size that is not trusted yet, or has nothing to recommend
	// from: the variant keeps the values it holds, none for a new one.
	Recs   map[string]workload.ContainerRecommendation
	Traces map[string]sustainv1alpha1.ContainerTrace
	// WithoutData is Decision.WithoutData for the variant: each resource
	// keeps what the stored variant holds for it.
	WithoutData map[string][]corev1.ResourceName
}

// recordVariants is the variants known holds once d is recorded at now.
//
// A decision that carries none leaves them as they are, and one for an
// identity not sized per node size removes them. Otherwise each stored
// variant is kept and each computed one updated: its values only by a
// Computed decision, which is what attributes them to the Policy the object
// names (ADR 0003), so a variant the adopting Policy did not compute loses
// the values the previous Policy left. A resource a variant had no data for
// keeps what that variant holds, as the value over all nodes does (merged).
//
// A Computed decision without data for a stored size ends what that variant
// was dated from: since is unset, so data that returns is first seen again
// and waits to be trusted, however long the size was trusted before. If the
// cluster has a node of the size, the variant loses its values too and its
// pods get the value over all nodes: with nodes and no data the per-size
// rules have stopped recording, and nothing would ever correct a kept value.
// Without a node the absence of data is expected, and the values are kept for
// the node that comes back. Unlike a single resource without data, which is
// retained, a whole variant has the value over all nodes to fall back on.
//
// A variant is created only for a size the cluster has a node of, and one
// whose size has had no node for the retention window is dropped, whether or
// not its inputs still hold samples: created from those samples alone, it
// would come back for another window. lastSeen moves only once it is
// RefreshInterval old, so a stable variant costs no write of its own.
func recordVariants(known *sustainv1alpha1.WorkloadRecommendation, d Decision, now time.Time, l Lifetimes) map[string]sustainv1alpha1.RecommendationVariant {
	stored := known.Status.Variants
	if d.Variants == nil {
		return stored
	}
	if !d.Variants.PerNodeSize {
		return nil
	}
	computed := d.Outcome == sustainv1alpha1.OutcomeComputed
	adopted := computed && known.Status.ComputedBy != known.Spec.Policy
	stamp := metav1.NewTime(now).Rfc3339Copy()

	out := make(map[string]sustainv1alpha1.RecommendationVariant, len(stored)+len(d.Variants.BySize))
	for size, v := range stored {
		v = *v.DeepCopy()
		present := slices.Contains(d.Variants.Present, size)
		switch {
		case present && now.Sub(v.LastSeen.Time) >= RefreshInterval:
			v.LastSeen = stamp
		case !present && now.Sub(v.LastSeen.Time) >= l.Retention:
			continue
		}
		if adopted {
			v.Containers, v.Trace = nil, nil
		}
		if _, hasData := d.Variants.BySize[size]; computed && !hasData {
			v.Since = metav1.Time{}
			if present {
				v.Containers, v.Trace = nil, nil
			}
		}
		out[size] = v
	}
	for size, v := range d.Variants.BySize {
		entry, held := out[size]
		if !held {
			if !slices.Contains(d.Variants.Present, size) {
				continue
			}
			entry = sustainv1alpha1.RecommendationVariant{LastSeen: stamp}
		}
		if entry.Since.IsZero() {
			entry.Since = metav1.NewTime(v.Since).Rfc3339Copy()
		}
		if computed && v.Recs != nil {
			heldContainers, heldTrace := entry.Containers, entry.Trace
			if !retains(known, now) {
				heldContainers, heldTrace = nil, nil
			}
			entry.Containers, entry.Trace = merged(heldContainers, heldTrace,
				computation{recs: v.Recs, traces: v.Traces, withoutData: v.WithoutData}, now)
		}
		out[size] = entry
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func containersOf(recs map[string]workload.ContainerRecommendation) map[string]sustainv1alpha1.ContainerRecommendation {
	out := make(map[string]sustainv1alpha1.ContainerRecommendation, len(recs))
	for name, rec := range recs {
		out[name] = sustainv1alpha1.ContainerRecommendation(rec)
	}
	return out
}

// variantsEquivalent compares two sets of variants as statusEquivalent
// compares two statuses: the sizes, when each was first seen and its
// containers, ignoring lastSeen and the traces.
func variantsEquivalent(a, b map[string]sustainv1alpha1.RecommendationVariant) bool {
	if len(a) != len(b) {
		return false
	}
	for size, av := range a {
		bv, ok := b[size]
		if !ok || !av.Since.Equal(&bv.Since) || !containersEqual(av.Containers, bv.Containers) {
			return false
		}
	}
	return true
}

// variantsSeenAlike reports whether a and b, which hold the same sizes, hold
// the same lastSeen for each.
func variantsSeenAlike(a, b map[string]sustainv1alpha1.RecommendationVariant) bool {
	for size, av := range a {
		if bv := b[size]; !av.LastSeen.Equal(&bv.LastSeen) {
			return false
		}
	}
	return true
}
