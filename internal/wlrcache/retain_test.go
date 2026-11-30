package wlrcache_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

var (
	noCPU  = []corev1.ResourceName{corev1.ResourceCPU}
	noData = []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}
)

// percentile is the trace of a resource computed at value.
func percentile(value string) *sustainv1alpha1.ResourceTrace {
	return &sustainv1alpha1.ResourceTrace{
		Request: []sustainv1alpha1.TraceStage{{Stage: "percentile", Value: qty(value)}},
	}
}

// appAndSidecar is a computation of app at cpu, under cpuLimit, and memory,
// and of sidecar at 50m and 64Mi. An empty cpu or memory leaves app's
// resource out, as a pass without data for it or told to keep its request
// does.
func appAndSidecar(cpu, cpuLimit, memory string) (map[string]workload.ContainerRecommendation, map[string]sustainv1alpha1.ContainerTrace) {
	app, appTrace := workload.ContainerRecommendation{}, sustainv1alpha1.ContainerTrace{}
	if cpu != "" {
		app.CPURequest, app.CPULimit, appTrace.CPU = qty(cpu), qty(cpuLimit), percentile(cpu)
	}
	if memory != "" {
		app.MemoryRequest, appTrace.Memory = qty(memory), percentile(memory)
	}
	return map[string]workload.ContainerRecommendation{
		"app":     app,
		"sidecar": {CPURequest: qty("50m"), MemoryRequest: qty("64Mi")},
	}, map[string]sustainv1alpha1.ContainerTrace{
		"app":     appTrace,
		"sidecar": {CPU: percentile("50m"), Memory: percentile("64Mi")},
	}
}

// decided is a Computed decision of appAndSidecar.
func decided(cpu, cpuLimit, memory string) wlrcache.Decision {
	d := wlrcache.Decision{Outcome: sustainv1alpha1.OutcomeComputed}
	d.Recs, d.Traces = appAndSidecar(cpu, cpuLimit, memory)
	return d
}

// without is d, its pass having had no data for resources of container.
func without(d wlrcache.Decision, container string, resources []corev1.ResourceName) wlrcache.Decision {
	if d.WithoutData == nil {
		d.WithoutData = map[string][]corev1.ResourceName{}
	}
	d.WithoutData[container] = resources
	return d
}

// rendered is what containers and trace hold, one line per container: each
// resource's request, its limit if any, its trace's stages, and for a
// retained one how long after since it was first retained.
func rendered(prefix string, containers map[string]sustainv1alpha1.ContainerRecommendation, trace map[string]sustainv1alpha1.ContainerTrace, since time.Time) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(containers)) {
		c, tr := containers[name], trace[name]
		line := prefix + name
		for _, r := range []struct {
			name           string
			request, limit interface{ String() string }
			set, limited   bool
			trace          *sustainv1alpha1.ResourceTrace
		}{
			{"cpu", c.CPURequest, c.CPULimit, c.CPURequest != nil, c.CPULimit != nil, tr.CPU},
			{"memory", c.MemoryRequest, c.MemoryLimit, c.MemoryRequest != nil, c.MemoryLimit != nil, tr.Memory},
		} {
			if !r.set {
				continue
			}
			line += fmt.Sprintf(" %s=%s", r.name, r.request)
			if r.limited {
				line += "/" + r.limit.String()
			}
			if r.trace != nil {
				var stages []string
				for _, st := range r.trace.Request {
					stages = append(stages, st.Stage)
				}
				line += "[" + strings.Join(stages, ",") + "]"
			}
			if at, ok := wlrcache.RetainedSince(r.trace); ok {
				line += "@" + at.Sub(since).String()
			}
		}
		out = append(out, line)
	}
	return out
}

// A Computed record replaces what the object holds, except a resource its
// pass had no data for, which keeps its request, limit and trace, closed by
// the retained stage dated by the first pass that retained it. Each case
// records its passes a minute apart into an object holding, for Policy "p"
// and still servable, app at 200m of CPU under a 400m limit and 256Mi, and
// sidecar at 50m and 64Mi.
func TestRecordRetainsAResourceWithoutData(t *testing.T) {
	const sidecar = "sidecar cpu=50m[percentile] memory=64Mi[percentile]"
	cases := []struct {
		name   string
		stored func(*sustainv1alpha1.WorkloadRecommendation, time.Time)
		passes []wlrcache.Decision
		want   []string
	}{
		{
			name:   "CPU without data is retained and memory replaced",
			passes: []wlrcache.Decision{without(decided("", "", "128Mi"), "app", noCPU)},
			want:   []string{"app cpu=200m/400m[percentile,retained]@0s memory=128Mi[percentile]", sidecar},
		},
		{
			name:   "retained at the values it was computed at",
			passes: []wlrcache.Decision{without(decided("", "", "256Mi"), "app", noCPU)},
			want:   []string{"app cpu=200m/400m[percentile,retained]@0s memory=256Mi[percentile]", sidecar},
		},
		{
			name: "the next pass keeps since",
			passes: []wlrcache.Decision{
				without(decided("", "", "128Mi"), "app", noCPU),
				without(decided("", "", "96Mi"), "app", noCPU),
			},
			want: []string{"app cpu=200m/400m[percentile,retained]@0s memory=96Mi[percentile]", sidecar},
		},
		{
			name: "data back at the same value is computed",
			passes: []wlrcache.Decision{
				without(decided("", "", "256Mi"), "app", noCPU),
				decided("200m", "400m", "256Mi"),
			},
			want: []string{"app cpu=200m/400m[percentile] memory=256Mi[percentile]", sidecar},
		},
		{
			name:   "a request the Policy keeps is dropped",
			passes: []wlrcache.Decision{decided("", "", "128Mi")},
			want:   []string{"app memory=128Mi[percentile]", sidecar},
		},
		{
			name: "a container no longer declared is dropped",
			passes: []wlrcache.Decision{func() wlrcache.Decision {
				d := without(decided("", "", "128Mi"), "app", noCPU)
				delete(d.Recs, "sidecar")
				delete(d.Traces, "sidecar")
				return d
			}()},
			want: []string{"app cpu=200m/400m[percentile,retained]@0s memory=128Mi[percentile]"},
		},
		{
			name: "computed by another Policy, nothing is retained",
			stored: func(w *sustainv1alpha1.WorkloadRecommendation, _ time.Time) {
				w.Status.ComputedBy = "other"
			},
			passes: []wlrcache.Decision{without(decided("", "", "128Mi"), "app", noCPU)},
			want:   []string{"app memory=128Mi[percentile]", sidecar},
		},
		{
			name: "past servableUntil, nothing is retained",
			stored: func(w *sustainv1alpha1.WorkloadRecommendation, now time.Time) {
				servableFor(w, now, -time.Minute)
			},
			passes: []wlrcache.Decision{without(decided("", "", "128Mi"), "app", noCPU)},
			want:   []string{"app memory=128Mi[percentile]", sidecar},
		},
		{
			name: "a container without any data beside one with data is retained whole",
			passes: []wlrcache.Decision{func() wlrcache.Decision {
				d := without(decided("300m", "600m", "128Mi"), "sidecar", noData)
				delete(d.Recs, "sidecar")
				delete(d.Traces, "sidecar")
				return d
			}()},
			want: []string{
				"app cpu=300m/600m[percentile] memory=128Mi[percentile]",
				"sidecar cpu=50m[percentile,retained]@0s memory=64Mi[percentile,retained]@0s",
			},
		},
		{
			name: "a variant retains against its own values",
			stored: func(w *sustainv1alpha1.WorkloadRecommendation, now time.Time) {
				containers, trace := appAndSidecar("100m", "200m", "128Mi")
				stored := sustainv1alpha1.RecommendationVariant{
					Since: metav1.NewTime(now.Add(-24 * time.Hour)), LastSeen: metav1.NewTime(now),
					Containers: map[string]sustainv1alpha1.ContainerRecommendation{}, Trace: trace,
				}
				for name, c := range containers {
					stored.Containers[name] = sustainv1alpha1.ContainerRecommendation(c)
				}
				w.Status.Variants = map[string]sustainv1alpha1.RecommendationVariant{small: stored}
			},
			passes: []wlrcache.Decision{func() wlrcache.Decision {
				d := decided("250m", "500m", "256Mi")
				recs, traces := appAndSidecar("", "", "96Mi")
				d.Variants = &wlrcache.Variants{PerNodeSize: true, Present: []string{small}, BySize: map[string]wlrcache.Variant{
					small: {Recs: recs, Traces: traces, WithoutData: map[string][]corev1.ResourceName{"app": noCPU}},
				}}
				return d
			}()},
			want: []string{
				"app cpu=250m/500m[percentile] memory=256Mi[percentile]",
				sidecar,
				small + "/app cpu=100m/200m[percentile,retained]@0s memory=96Mi[percentile]",
				small + "/" + sidecar,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			known := computed(time.Minute, now)
			held, heldTrace := appAndSidecar("200m", "400m", "256Mi")
			known.Status.Trace = heldTrace
			for name, c := range held {
				known.Status.Containers[name] = sustainv1alpha1.ContainerRecommendation(c)
			}
			if tc.stored != nil {
				tc.stored(known, now)
			}
			c := newCluster(t, known)

			for i, d := range tc.passes {
				at := now.Add(time.Duration(i) * time.Minute)
				if _, err := wlrcache.Record(context.Background(), c, c.mustStored(t, web), d, at, lifetimes); err != nil {
					t.Fatalf("Record of pass %d: %v", i, err)
				}
			}

			got := c.mustStored(t, web)
			lines := rendered("", got.Status.Containers, got.Status.Trace, now)
			for _, size := range slices.Sorted(maps.Keys(got.Status.Variants)) {
				v := got.Status.Variants[size]
				lines = append(lines, rendered(size+"/", v.Containers, v.Trace, now)...)
			}
			if !slices.Equal(lines, tc.want) {
				t.Errorf("stored:\n  %s\nwant:\n  %s", strings.Join(lines, "\n  "), strings.Join(tc.want, "\n  "))
			}
			if got.Status.Outcome != sustainv1alpha1.OutcomeComputed {
				t.Errorf("outcome = %s, want Computed", got.Status.Outcome)
			}
		})
	}
}
