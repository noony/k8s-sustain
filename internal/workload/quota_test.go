package workload

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// cpuQuota allows hard of CPU requests in the members' namespace, used being
// taken.
func cpuQuota(hard, used string) *corev1.ResourceQuota {
	limits := corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse(hard)}
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "compute"},
		Spec:       corev1.ResourceQuotaSpec{Hard: limits},
		Status:     corev1.ResourceQuotaStatus{Hard: limits, Used: corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse(used)}},
	}
}

func declaringCPU(m Member, cpu string) Member {
	m.Containers = []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
	}}}
	return m
}

// A change the namespace's quotas have no room for is left undone by name,
// and the pass is done, not failed. applyRecs asks 200m.
func TestApply_ChangesTheQuotaHasNoRoomFor(t *testing.T) {
	for _, tc := range []struct {
		name         string
		inPlace      bool
		declared     string
		running      string
		quota        *corev1.ResourceQuota
		wantResized  []string
		wantEvicted  []string
		wantWithheld []string
	}{
		{name: "an in-place increase without room", inPlace: true, declared: "50m", running: "50m", quota: cpuQuota("400m", "300m"), wantWithheld: []string{"a", "b"}},
		{name: "an in-place increase with room", inPlace: true, declared: "50m", running: "50m", quota: cpuQuota("1", "300m"), wantResized: []string{"a", "b"}},
		{name: "an in-place decrease over the quota", inPlace: true, declared: "1", running: "1", quota: cpuQuota("1", "2"), wantResized: []string{"a", "b"}},
		{name: "an eviction whose replacement has no room", declared: "50m", running: "50m", quota: cpuQuota("400m", "300m"), wantWithheld: []string{"a", "b"}},
		{name: "an eviction whose replacement has room", declared: "50m", running: "50m", quota: cpuQuota("1", "300m"), wantEvicted: []string{"a", "b"}},
		// 300m used, 250m of room: a replacement created beside the pod it
		// replaces fits as declared and not as recommended.
		{name: "room only once the evicted pod is gone", declared: "100m", running: "100m", quota: cpuQuota("450m", "300m"), wantWithheld: []string{"a", "b"}},
		// Refused while the evicted pod is charged, whatever it declares, so it
		// comes up once the pod is gone.
		{name: "a decrease at the quota", declared: "500m", running: "500m", quota: cpuQuota("1", "1"), wantEvicted: []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, rs, pod := webDeployment(2)
			var acts podActions
			c := acts.client(t, m.Object, rs, pod("a", tc.running), pod("b", tc.running), tc.quota)

			out := New(c, tc.inPlace, testEvictionOpts()...).Apply(context.Background(), declaringCPU(m, tc.declared), Recommendation{AllNodes: applyRecs}, ApplySettings{})

			if out.Kind != ResultDone {
				t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
			}
			if !slices.Equal(acts.resized, tc.wantResized) || !slices.Equal(acts.evicted, tc.wantEvicted) {
				t.Errorf("resized %v evicted %v, want %v and %v", acts.resized, acts.evicted, tc.wantResized, tc.wantEvicted)
			}
			if got := out.Withheld[WithheldQuota]; !slices.Equal(got, tc.wantWithheld) {
				t.Errorf("withheld for the quota = %v, want %v", got, tc.wantWithheld)
			}
			if out.Pods.Stale != len(tc.wantWithheld) {
				t.Errorf("stale pods = %d, want the %d withheld", out.Pods.Stale, len(tc.wantWithheld))
			}
		})
	}
}

// A kind whose replacement is created once the pod is gone needs only the room
// the pod frees.
func TestApply_AReplacementThatWaitsNeedsOnlyTheRoomFreed(t *testing.T) {
	m := declaringCPU(wanting(testMember(), 1), "100m")
	var acts podActions
	c := acts.client(t, m.Object, cpuPod("p", "100m"), cpuQuota("450m", "300m"))

	out := New(c, false, testEvictionOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{EvictLastReady: true})

	if want := []string{"p"}; out.Kind != ResultDone || !slices.Equal(acts.evicted, want) {
		t.Errorf("result = kind %v err %v, evicted %v withheld %v; want %v evicted", out.Kind, out.Err, acts.evicted, out.Withheld, want)
	}
}

// Another pod may take the room between the read and the resize: the
// apiserver's refusal is read as the withheld change it is. Any other 403 is
// still a failure.
func TestApply_AResizeTheAPIServerRefuses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		message  string
		wantKind ResultKind
		withheld []string
	}{
		{"for its quota", "exceeded quota: compute, requested: requests.cpu=150m, used: requests.cpu=1, limited: requests.cpu=1", ResultDone, []string{"p"}},
		{"for want of a permission", "no RBAC", ResultFailed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testMember()
			evictions := 0
			c := clusterOf(t, m).WithObjects(cpuPod("p", "50m")).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
					return apierrors.NewForbidden(corev1.Resource("pods"), "p", errors.New(tc.message))
				},
				SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
					evictions++
					return nil
				},
			}).Build()

			out := New(c, true).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{EvictLastReady: true})

			if out.Kind != tc.wantKind || !slices.Equal(out.Withheld[WithheldQuota], tc.withheld) {
				t.Errorf("result = kind %v err %v withheld %v, want kind %v withheld %v", out.Kind, out.Err, out.Withheld, tc.wantKind, tc.withheld)
			}
			if evictions != 0 {
				t.Errorf("evicted %d pods: the replacement would not fit either", evictions)
			}
			if out.Kind == ResultDone && out.Pods != (PodCounts{Total: 1, Stale: 1}) {
				t.Errorf("counts = %+v, want the pod still stale", out.Pods)
			}
		})
	}
}

func TestApply_QuotasThatCannotBeReadHoldNothingBack(t *testing.T) {
	for _, inPlace := range []bool{true, false} {
		m := declaringCPU(wanting(testMember(), 1), "50m")
		var acts podActions
		c := interceptor.NewClient(acts.client(t, m.Object, cpuPod("p", "50m"), cpuQuota("100m", "100m")).(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.ResourceQuotaList); ok {
					return errors.New("cache not synced")
				}
				return inner.List(ctx, list, opts...)
			},
		})

		out := New(c, inPlace, testEvictionOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{EvictLastReady: true})

		if out.Kind != ResultDone || out.Changed() != 1 || len(out.Withheld) != 0 {
			t.Errorf("in place %v: result = kind %v err %v, changed %d, withheld %v; want the pod changed", inPlace, out.Kind, out.Err, out.Changed(), out.Withheld)
		}
	}
}
