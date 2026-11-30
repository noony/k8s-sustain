package wlrcache_test

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

const (
	small = "8c-32Gi"
	large = "64c-256Gi"
)

var agent = sustainv1alpha1.WorkloadReference{Kind: "DaemonSet", Namespace: "ns", Name: "agent"}

// agentRecommendation is the WorkloadRecommendation of DaemonSet agent,
// governed by and computed under Policy "p", holding a Recommendation over
// all nodes for "app".
func agentRecommendation(now time.Time) *sustainv1alpha1.WorkloadRecommendation {
	w := computed(time.Minute, now)
	w.Name = wlrcache.Name(agent.Kind, agent.Name)
	w.Spec.WorkloadRef = agent
	return w
}

// sized is a Computed decision of 250m over all nodes for a DaemonSet sized
// per node size, on a cluster holding a node of each of present, with the
// variants bySize.
func sized(present []string, bySize map[string]wlrcache.Variant) wlrcache.Decision {
	d := computedDecision("250m")
	d.Variants = &wlrcache.Variants{PerNodeSize: true, Present: present, BySize: bySize}
	return d
}

// variantAt is a trusted variant first seen at since, recommending cpu for
// "app".
func variantAt(since time.Time, cpu string) wlrcache.Variant {
	return wlrcache.Variant{
		Since: since,
		Recs:  map[string]workload.ContainerRecommendation{"app": {CPURequest: qty(cpu)}},
		Traces: map[string]sustainv1alpha1.ContainerTrace{"app": {CPU: &sustainv1alpha1.ResourceTrace{
			Request: []sustainv1alpha1.TraceStage{{Stage: "percentile", Value: qty(cpu)}},
		}}},
	}
}

func recordAgent(t *testing.T, c *cluster, d wlrcache.Decision, at time.Time) *sustainv1alpha1.WorkloadRecommendation {
	t.Helper()
	if _, err := wlrcache.Record(context.Background(), c, c.mustStored(t, agent), d, at, lifetimes); err != nil {
		t.Fatalf("Record: %v", err)
	}
	return c.mustStored(t, agent)
}

func variantCPU(t *testing.T, w *sustainv1alpha1.WorkloadRecommendation, size string) string {
	t.Helper()
	v, ok := w.Status.Variants[size]
	if !ok || v.Containers["app"].CPURequest == nil {
		t.Fatalf("no CPU request stored for the variant of %s: %+v", size, w.Status.Variants)
	}
	return v.Containers["app"].CPURequest.String()
}

func sizesOf(w *sustainv1alpha1.WorkloadRecommendation) []string {
	return slices.Sorted(maps.Keys(w.Status.Variants))
}

// A DaemonSet's variants are stored with its Recommendation over all nodes,
// which stays where it was: each with when its size was first seen, when the
// cluster last had a node of it, and its own containers and trace. A size not
// trusted yet is stored with its first-seen time and no values.
func TestRecordStoresAVariantPerNodeSize(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(now))
	firstSeen := now.Add(-time.Hour)

	got := recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(firstSeen, "100m"),
		large: {Since: now},
	}), now)

	if cpu := cpuOf(t, got, "app"); cpu != "250m" {
		t.Errorf("all-nodes cpu = %s, want 250m", cpu)
	}
	if cpu := variantCPU(t, got, small); cpu != "100m" {
		t.Errorf("small cpu = %s, want 100m", cpu)
	}
	s := got.Status.Variants[small]
	if !s.Since.Time.Equal(firstSeen) || !s.LastSeen.Time.Equal(now) {
		t.Errorf("small since = %v, lastSeen = %v, want %v and %v", s.Since, s.LastSeen, firstSeen, now)
	}
	if s.Trace["app"].CPU == nil {
		t.Errorf("small trace = %+v, want the variant's own", s.Trace)
	}
	l, ok := got.Status.Variants[large]
	if !ok || len(l.Containers) != 0 || !l.Since.Time.Equal(now) {
		t.Errorf("large = %+v (%v), want it stored first seen now, without values", l, ok)
	}
	if got.Status.Outcome != sustainv1alpha1.OutcomeComputed || got.Status.ServableUntil.IsZero() {
		t.Errorf("outcome = %q, servableUntil = %v, want them recorded for the object as ever", got.Status.Outcome, got.Status.ServableUntil)
	}
}

// A size's first-seen time never moves once stored, a variant that becomes
// trusted gets its values, and one the pass could compute nothing for keeps
// those it holds.
func TestRecordKeepsWhenASizeWasFirstSeenAndWhatItHolds(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(now))
	firstSeen := now.Add(-time.Minute)
	recordAgent(t, c, sized([]string{small}, map[string]wlrcache.Variant{small: {Since: firstSeen}}), now)

	trustedAt := now.Add(4 * time.Hour)
	got := recordAgent(t, c, sized([]string{small}, map[string]wlrcache.Variant{small: variantAt(trustedAt, "100m")}), trustedAt)

	if cpu := variantCPU(t, got, small); cpu != "100m" {
		t.Errorf("small cpu = %s, want 100m once trusted", cpu)
	}
	if since := got.Status.Variants[small].Since; !since.Time.Equal(firstSeen) {
		t.Errorf("since = %v, want the stored %v kept", since, firstSeen)
	}

	got = recordAgent(t, c, sized([]string{small}, map[string]wlrcache.Variant{small: {Since: firstSeen}}), trustedAt.Add(time.Minute))
	if cpu := variantCPU(t, got, small); cpu != "100m" {
		t.Errorf("small cpu = %s, want the 100m it held kept", cpu)
	}
}

// A size with no node left keeps its variant, recomputed while its inputs
// last, until the cluster has had no node of that size for the retention
// window; then it is dropped, and not created again from the samples its
// window still holds. Its lastSeen is the last time the size had a node.
func TestRecordRetainsAVariantWhoseSizeHasNoNodeLeft(t *testing.T) {
	start := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(start))
	both := map[string]wlrcache.Variant{small: variantAt(start, "100m"), large: variantAt(start, "2")}
	recordAgent(t, c, sized([]string{small, large}, both), start)

	gone := start.Add(time.Hour)
	recomputed := map[string]wlrcache.Variant{small: variantAt(start, "100m"), large: variantAt(start, "3")}
	got := recordAgent(t, c, sized([]string{small}, recomputed), gone)
	if cpu := variantCPU(t, got, large); cpu != "3" {
		t.Errorf("large cpu = %s, want the 3 its inputs still compute", cpu)
	}
	if seen := got.Status.Variants[large].LastSeen; !seen.Time.Equal(start) {
		t.Errorf("large lastSeen = %v, want %v, the last time the cluster had a node of that size", seen, start)
	}
	if seen := got.Status.Variants[small].LastSeen; !seen.Time.Equal(gone) {
		t.Errorf("small lastSeen = %v, want %v", seen, gone)
	}

	drained := map[string]wlrcache.Variant{small: variantAt(start, "100m")}
	got = recordAgent(t, c, sized([]string{small}, drained), start.Add(lifetimes.Retention-time.Second))
	if cpu := variantCPU(t, got, large); cpu != "3" {
		t.Errorf("large cpu = %s, want its last values kept within the retention window", cpu)
	}

	got = recordAgent(t, c, sized([]string{small}, recomputed), start.Add(lifetimes.Retention))
	if sizes := sizesOf(got); !slices.Equal(sizes, []string{small}) {
		t.Errorf("variants = %v, want large dropped once the size had no node for the retention window", sizes)
	}
	got = recordAgent(t, c, sized([]string{small}, recomputed), start.Add(lifetimes.Retention+time.Hour))
	if sizes := sizesOf(got); !slices.Equal(sizes, []string{small}) {
		t.Errorf("variants = %v, want large not created again without a node of its size", sizes)
	}

	got = recordAgent(t, c, sized([]string{small, large}, recomputed), start.Add(lifetimes.Retention+2*time.Hour))
	if sizes := sizesOf(got); !slices.Equal(sizes, []string{large, small}) {
		t.Errorf("variants = %v, want large back with a node of its size", sizes)
	}
}

// A pass that computed the identity and has no data for a size the cluster
// still has nodes of takes that variant's values away: its pods get the
// Recommendation over all nodes, and the size stays listed, without values
// and without a first-seen time. A pass that could not compute the identity
// changes nothing.
func TestRecordDropsTheValuesOfAVariantWithoutDataWhoseSizeHasNodes(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(now))
	recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(now, "100m"), large: variantAt(now, "2"),
	}), now)

	for _, d := range []wlrcache.Decision{
		{Outcome: sustainv1alpha1.OutcomeFetchFailed},
		{Outcome: sustainv1alpha1.OutcomeNoData, Variants: &wlrcache.Variants{PerNodeSize: true, Present: []string{small, large}}},
	} {
		got := recordAgent(t, c, d, now.Add(time.Minute))
		if cpu := variantCPU(t, got, small); cpu != "100m" {
			t.Errorf("small cpu = %s after a %s pass, want the 100m kept", cpu, d.Outcome)
		}
		if since := got.Status.Variants[small].Since; !since.Time.Equal(now) {
			t.Errorf("small since = %v after a %s pass, want %v kept", since, d.Outcome, now)
		}
	}

	later := now.Add(2 * time.Minute)
	got := recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{large: variantAt(now, "2")}), later)

	s, listed := got.Status.Variants[small]
	if !listed || len(s.Containers) != 0 || len(s.Trace) != 0 || !s.Since.IsZero() {
		t.Errorf("small = %+v (listed %v), want it listed without values, trace or first-seen time", s, listed)
	}
	if cpu := variantCPU(t, got, large); cpu != "2" {
		t.Errorf("large cpu = %s, want its 2 kept", cpu)
	}
	served := wlrcache.Read(got, "p", later).Recommendation
	if cpu := servedCPU(served, small); cpu != "250m" {
		t.Errorf("a pod on a small node is served %q, want the 250m over all nodes", cpu)
	}
	if cpu := servedCPU(served, large); cpu != "2" {
		t.Errorf("a pod on a large node is served %q, want its variant's 2", cpu)
	}
}

// A size whose data returns after a pass that had none for it is first seen
// again then: the stored time is the returning pass's, not the one the size
// held before the gap, so the size waits to be trusted as a new one does. A
// size with no node left keeps its values through the gap, and those are what
// it holds until its returning data is trusted.
func TestRecordDatesAVariantFromWhenItsDataReturned(t *testing.T) {
	start := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(start))
	recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(start, "100m"), large: variantAt(start, "2"),
	}), start)

	gap := start.Add(time.Hour)
	got := recordAgent(t, c, sized([]string{small}, nil), gap)
	if l := got.Status.Variants[large]; !l.Since.IsZero() || variantCPU(t, got, large) != "2" {
		t.Errorf("large = %+v, want its 2 kept while its size has no node, without a first-seen time", l)
	}

	back := start.Add(2 * time.Hour)
	got = recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: {Since: back}, large: {Since: back},
	}), back)
	for _, size := range []string{small, large} {
		if since := got.Status.Variants[size].Since; !since.Time.Equal(back) {
			t.Errorf("%s since = %v, want %v, when its data returned", size, since, back)
		}
	}
	if s := got.Status.Variants[small]; len(s.Containers) != 0 {
		t.Errorf("small = %+v, want no values until its returning data is trusted", s)
	}
	if cpu := variantCPU(t, got, large); cpu != "2" {
		t.Errorf("large cpu = %s, want the 2 it held kept until its returning data is trusted", cpu)
	}

	trusted := back.Add(4 * time.Hour)
	got = recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(back, "150m"), large: variantAt(back, "3"),
	}), trusted)
	if onSmall, onLarge := variantCPU(t, got, small), variantCPU(t, got, large); onSmall != "150m" || onLarge != "3" {
		t.Errorf("variants = %s and %s once trusted again, want 150m and 3", onSmall, onLarge)
	}
	if since := got.Status.Variants[small].Since; !since.Time.Equal(back) {
		t.Errorf("small since = %v, want %v kept", since, back)
	}
}

// A variant holding memory alone, as one a live OOM kill creates on a size
// without usage yet, is served with the CPU of the Recommendation over all
// nodes, and its own memory.
func TestReadCompletesAVariantPerResource(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	known := agentRecommendation(now)
	known.Status.Containers["app"] = sustainv1alpha1.ContainerRecommendation{
		CPURequest: qty("200m"), CPULimit: qty("400m"), MemoryRequest: qty("128Mi"),
	}
	seen := metav1.NewTime(now)
	known.Status.Variants = map[string]sustainv1alpha1.RecommendationVariant{
		small: {Since: seen, LastSeen: seen, Containers: map[string]sustainv1alpha1.ContainerRecommendation{
			"app": {MemoryRequest: qty("240Mi"), MemoryLimit: qty("240Mi")},
		}},
	}

	app := wlrcache.Read(known, "p", now).Recommendation.ForNodeSize(small)["app"]

	if app.CPURequest == nil || app.CPURequest.String() != "200m" || app.CPULimit == nil || app.CPULimit.String() != "400m" {
		t.Errorf("cpu = %v/%v, want the 200m/400m over all nodes", app.CPURequest, app.CPULimit)
	}
	if app.MemoryRequest == nil || app.MemoryRequest.String() != "240Mi" || app.MemoryLimit == nil || app.MemoryLimit.String() != "240Mi" {
		t.Errorf("memory = %v/%v, want the variant's 240Mi/240Mi", app.MemoryRequest, app.MemoryLimit)
	}
}

// A stable DaemonSet costs no write of its own for its variants: lastSeen
// moves only once it is RefreshInterval old, and a trace moving alone is not
// written.
func TestRecordIsANoOpForUnchangedVariants(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(now))
	decision := func(percentile string) wlrcache.Decision {
		v := variantAt(now, "100m")
		v.Traces["app"].CPU.Request[0].Value = qty(percentile)
		return sized([]string{small}, map[string]wlrcache.Variant{small: v})
	}
	first := recordAgent(t, c, decision("99500u"), now)

	again := recordAgent(t, c, decision("99700u"), now.Add(wlrcache.RefreshInterval-time.Second))
	if again.ResourceVersion != first.ResourceVersion {
		t.Errorf("an unchanged variant bumped resourceVersion %s -> %s", first.ResourceVersion, again.ResourceVersion)
	}

	later := now.Add(wlrcache.RefreshInterval)
	refreshed := recordAgent(t, c, decision("99700u"), later)
	if seen := refreshed.Status.Variants[small].LastSeen; !seen.Time.Equal(later) {
		t.Errorf("lastSeen = %v, want it refreshed to %v", seen, later)
	}
}

// A decision that computed nothing for the identity leaves its variants as
// they are, and one for an identity that is not sized per node size removes
// them: a Policy turned to AllNodes holds the all-nodes Recommendation alone.
func TestRecordLeavesOrRemovesVariants(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	stored := sized([]string{small}, map[string]wlrcache.Variant{small: variantAt(now, "100m")})
	allNodes := computedDecision("250m")
	allNodes.Variants = &wlrcache.Variants{}
	cases := []struct {
		name string
		d    wlrcache.Decision
		want []string
	}{
		{"FetchFailed", wlrcache.Decision{Outcome: sustainv1alpha1.OutcomeFetchFailed}, []string{small}},
		{"Conflicted", wlrcache.Decision{Outcome: sustainv1alpha1.OutcomeConflicted}, []string{small}},
		{"sized over all nodes", allNodes, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, agentRecommendation(now))
			recordAgent(t, c, stored, now)

			got := recordAgent(t, c, tc.d, now.Add(time.Minute))

			if sizes := sizesOf(got); !slices.Equal(sizes, tc.want) {
				t.Errorf("variants = %v, want %v", sizes, tc.want)
			}
			if cpu := cpuOf(t, got, "app"); cpu != "250m" {
				t.Errorf("all-nodes cpu = %s, want 250m kept", cpu)
			}
		})
	}
}

// A variant's values are the computing Policy's, as the Recommendation's are:
// only a Computed decision writes them, and once another Policy adopts the
// object and computes, a variant it did not compute holds none of the
// previous Policy's.
func TestRecordAttributesVariantsToThePolicyThatComputedThem(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(now))
	recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(now, "100m"), large: variantAt(now, "2"),
	}), now)

	tooYoung := wlrcache.Decision{Outcome: sustainv1alpha1.OutcomeTooYoung, Variants: &wlrcache.Variants{
		PerNodeSize: true, Present: []string{small, large},
		BySize: map[string]wlrcache.Variant{small: variantAt(now, "900m")},
	}}
	got := recordAgent(t, c, tooYoung, now.Add(time.Minute))
	if cpu := variantCPU(t, got, small); cpu != "100m" {
		t.Errorf("small cpu = %s, want the 100m kept: the decision is not Computed", cpu)
	}

	adopted := c.mustStored(t, agent)
	adopted.Spec.Policy = "q"
	if err := c.store.Update(context.Background(), adopted); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	got = recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(now, "300m"), large: {Since: now},
	}), now.Add(2*time.Minute))
	if got.Status.ComputedBy != "q" {
		t.Fatalf("computedBy = %q, want q", got.Status.ComputedBy)
	}
	if cpu := variantCPU(t, got, small); cpu != "300m" {
		t.Errorf("small cpu = %s, want q's 300m", cpu)
	}
	if l := got.Status.Variants[large]; len(l.Containers) != 0 || len(l.Trace) != 0 || l.Since.IsZero() {
		t.Errorf("large = %+v, want p's values removed and its first-seen time kept", l)
	}
}

// With the nodes unreadable no size is known present: no variant is created,
// and a stored one is neither seen nor dropped before the retention window.
func TestRecordCreatesNoVariantForASizeWithoutANode(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(now))

	got := recordAgent(t, c, sized(nil, map[string]wlrcache.Variant{small: variantAt(now, "100m")}), now)

	if len(got.Status.Variants) != 0 {
		t.Errorf("variants = %+v, want none created for a size the cluster shows no node of", got.Status.Variants)
	}
	stored := metav1.NewTime(now)
	recordAgent(t, c, sized([]string{small}, map[string]wlrcache.Variant{small: variantAt(now, "100m")}), now)
	got = recordAgent(t, c, sized(nil, map[string]wlrcache.Variant{small: variantAt(now, "200m")}), now.Add(time.Hour))
	if cpu := variantCPU(t, got, small); cpu != "200m" {
		t.Errorf("small cpu = %s, want it recomputed to 200m", cpu)
	}
	if seen := got.Status.Variants[small].LastSeen; !seen.Equal(&stored) {
		t.Errorf("lastSeen = %v, want the stored %v", seen, stored)
	}
}

// servedAgent is agentRecommendation holding the variants a pass stored under
// Policy "p": the small size's, trusted at 100m, and the large size's, first
// seen and not trusted yet.
func servedAgent(now time.Time) *sustainv1alpha1.WorkloadRecommendation {
	w := agentRecommendation(now)
	seen := metav1.NewTime(now.Add(-time.Hour))
	w.Status.Variants = map[string]sustainv1alpha1.RecommendationVariant{
		small: {Since: seen, LastSeen: seen, Containers: map[string]sustainv1alpha1.ContainerRecommendation{"app": {CPURequest: qty("100m")}}},
		large: {Since: seen, LastSeen: seen},
	}
	return w
}

func servedCPU(rec workload.Recommendation, size string) string {
	app, ok := rec.ForNodeSize(size)["app"]
	if !ok || app.CPURequest == nil {
		return ""
	}
	return app.CPURequest.String()
}

// A read serves a DaemonSet's variants with its Recommendation over all nodes
// and under the same rules: to pods of the Policy that computed them, before
// servableUntil. A pod gets its node size's variant once that size is
// trusted, and the Recommendation over all nodes for a size not trusted yet,
// one the object holds no variant of, or one that is not known. Whatever
// withholds the Recommendation over all nodes withholds every variant.
func TestReadServesAVariantOnlyWhereTheRecommendationIsServed(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		known  func() *sustainv1alpha1.WorkloadRecommendation
		policy string
		want   wlrcache.Verdict
		// wantSmall is what a pod on a small node is served, empty for
		// nothing.
		wantSmall string
	}{
		{"fresh", func() *sustainv1alpha1.WorkloadRecommendation { return servedAgent(now) }, "p", wlrcache.Fresh, "100m"},
		{"retained for a departed identity", func() *sustainv1alpha1.WorkloadRecommendation {
			w := servableFor(servedAgent(now), now, 48*time.Hour)
			w.Status.Departed = true
			return w
		}, "p", wlrcache.Retained, "100m"},
		{"past its servableUntil", func() *sustainv1alpha1.WorkloadRecommendation {
			return servableFor(servedAgent(now), now, -time.Minute)
		}, "p", wlrcache.Stale, ""},
		{"read for a pod of another Policy", func() *sustainv1alpha1.WorkloadRecommendation { return servedAgent(now) }, "q", wlrcache.Withheld, ""},
		{"adopted by the pod's Policy, computed by the previous one", func() *sustainv1alpha1.WorkloadRecommendation {
			w := servedAgent(now)
			w.Spec.Policy = "q"
			return w
		}, "q", wlrcache.Withheld, ""},
		{"variants left without a Recommendation over all nodes", func() *sustainv1alpha1.WorkloadRecommendation {
			w := servedAgent(now)
			w.Status.Containers = nil
			return w
		}, "p", wlrcache.NoData, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := wlrcache.Read(tc.known(), tc.policy, now)
			if got.Verdict != tc.want {
				t.Fatalf("verdict = %s, want %s", got.Verdict, tc.want)
			}
			if cpu := servedCPU(got.Recommendation, small); cpu != tc.wantSmall {
				t.Errorf("a pod on a small node is served %q, want %q", cpu, tc.wantSmall)
			}
			if tc.wantSmall == "" {
				if len(got.Recommendation.Variants) != 0 {
					t.Errorf("variants = %v on a verdict that injects nothing", got.Recommendation.Variants)
				}
				return
			}
			for what, size := range map[string]string{"a size not trusted yet": large, "a size without a variant": "16c-64Gi", "a size that is not known": ""} {
				if cpu := servedCPU(got.Recommendation, size); cpu != "200m" {
					t.Errorf("a pod on a node of %s is served %q, want the 200m over all nodes", what, cpu)
				}
			}
			if _, trusted := got.Recommendation.Variants[large]; trusted {
				t.Errorf("variants = %v, want the size not trusted yet left out", got.Recommendation.Variants)
			}
		})
	}
}

// An identity that is not a DaemonSet sized per node size reads as it always
// did: its Recommendation, and no variant.
func TestReadOfAnIdentityWithoutVariantsHoldsNone(t *testing.T) {
	now := time.Now()
	got := wlrcache.Read(computed(time.Minute, now), "p", now)
	if got.Verdict != wlrcache.Fresh || got.Recommendation.Variants != nil || servedCPU(got.Recommendation, small) != "200m" {
		t.Errorf("reading = %s %+v, want the fresh Recommendation and no variant", got.Verdict, got.Recommendation)
	}
}

// What a Policy holds of a DaemonSet includes the variants it computed, and
// nothing of another Policy's.
func TestHeldIncludesTheTrustedVariants(t *testing.T) {
	now := time.Now()
	held := wlrcache.Held(servedAgent(now), "p")
	if servedCPU(held, small) != "100m" || servedCPU(held, large) != "200m" || len(held.Variants) != 1 {
		t.Errorf("held = %+v, want the small variant at 100m beside 200m over all nodes", held)
	}
	if other := wlrcache.Held(servedAgent(now), "q"); other.AllNodes != nil || other.Variants != nil {
		t.Errorf("held for another Policy = %+v, want nothing", other)
	}
}

// Record returns the object as it stored it, so the caller applies exactly
// what the webhook serves from then on: a variant this decision computed, and
// one it only kept from an earlier decision. An unchanged decision, which
// writes nothing, returns the object it was given.
func TestRecordReturnsWhatItStored(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	c := newCluster(t, agentRecommendation(now))
	recordAgent(t, c, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(now.Add(-time.Hour), "100m"),
		large: variantAt(now.Add(-time.Hour), "2"),
	}), now)

	known := c.mustStored(t, agent)
	later := now.Add(time.Minute)
	stored, err := wlrcache.Record(context.Background(), c, known, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(now.Add(-time.Hour), "150m"),
		large: {Since: now.Add(-time.Hour)},
	}), later, lifetimes)
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	if after := c.mustStored(t, agent); !equality.Semantic.DeepEqual(stored.Status, after.Status) {
		t.Errorf("returned status = %+v, stored %+v", stored.Status, after.Status)
	}
	held := wlrcache.Held(stored, "p")
	if servedCPU(held, small) != "150m" || servedCPU(held, large) != "2" || servedCPU(held, "") != "250m" {
		t.Errorf("held once recorded = %+v, want the small variant just computed, the large one kept and 250m over all nodes", held)
	}

	same, err := wlrcache.Record(context.Background(), c, stored, sized([]string{small, large}, map[string]wlrcache.Variant{
		small: variantAt(now.Add(-time.Hour), "150m"),
		large: {Since: now.Add(-time.Hour)},
	}), later, lifetimes)
	if err != nil || same != stored {
		t.Errorf("unchanged Record = %p, %v; want the object it was given, %p", same, err, stored)
	}

	if failed, err := wlrcache.Record(context.Background(), c, nil, computedDecision("250m"), later, lifetimes); err == nil || failed != nil {
		t.Errorf("Record into no object = %v, %v; want an error and no object", failed, err)
	}
}
