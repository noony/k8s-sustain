package workload

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/maintenance"
)

// noon is when the tests below apply, and closed a window that opens at
// another hour.
var noon = time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)

func scheduleOf(t *testing.T, windows ...sustainv1alpha1.MaintenanceWindow) maintenance.Schedule {
	t.Helper()
	s, err := maintenance.Of(&sustainv1alpha1.Maintenance{Windows: windows})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func allowing(t *testing.T, level maintenance.Level) maintenance.Schedule {
	t.Helper()
	if level == maintenance.Nothing {
		return scheduleOf(t, sustainv1alpha1.MaintenanceWindow{Start: "22:00", Duration: "1h"})
	}
	return scheduleOf(t, sustainv1alpha1.MaintenanceWindow{Start: "00:00", Duration: "24h", Allow: sustainv1alpha1.MaintenanceAllow(level.String())})
}

func sized(cpuRequest, memoryRequest, cpuLimit, memoryLimit string) corev1.ResourceRequirements {
	out := corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}
	set := func(l corev1.ResourceList, name corev1.ResourceName, q string) {
		if q != "" {
			l[name] = resource.MustParse(q)
		}
	}
	set(out.Requests, corev1.ResourceCPU, cpuRequest)
	set(out.Requests, corev1.ResourceMemory, memoryRequest)
	set(out.Limits, corev1.ResourceCPU, cpuLimit)
	set(out.Limits, corev1.ResourceMemory, memoryLimit)
	return out
}

// shown is r as "cpu/limit memory/limit", "-" for what is not set.
func shown(r corev1.ResourceRequirements) string {
	q := func(l corev1.ResourceList, name corev1.ResourceName) string {
		if v, ok := l[name]; ok {
			return v.String()
		}
		return "-"
	}
	return fmt.Sprintf("%s/%s %s/%s", q(r.Requests, corev1.ResourceCPU), q(r.Limits, corev1.ResourceCPU),
		q(r.Requests, corev1.ResourceMemory), q(r.Limits, corev1.ResourceMemory))
}

func restartingFor(names ...corev1.ResourceName) []corev1.ContainerResizePolicy {
	var out []corev1.ContainerResizePolicy
	for _, n := range names {
		out = append(out, corev1.ContainerResizePolicy{ResourceName: n, RestartPolicy: corev1.RestartContainer})
	}
	return out
}

// resizes records the resources each pod's /resize asked for, by container.
type resizes map[string]string

func (r resizes) client(t *testing.T, acts *podActions, objs ...client.Object) client.Client {
	t.Helper()
	return interceptor.NewClient(acts.client(t, objs...).(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			var body struct {
				Spec map[string]json.RawMessage `json:"spec"`
			}
			if err := json.Unmarshal(data, &body); err != nil {
				return err
			}
			pod := obj.(*corev1.Pod)
			if _, ok := body.Spec["containers"]; ok {
				for _, c := range pod.Spec.Containers {
					r[c.Name] = shown(c.Resources)
				}
			}
			if _, ok := body.Spec["initContainers"]; ok {
				for _, c := range pod.Spec.InitContainers {
					r[c.Name] = shown(c.Resources)
				}
			}
			return nil
		},
	})
}

// What a window allows, change by change, for a pod that evicts and the
// fields a resize writes.
func TestApply_MaintenanceWindows(t *testing.T) {
	const (
		nothing  = maintenance.Nothing
		increase = maintenance.IncreaseInPlace
		resizing = maintenance.ResizeInPlace
		all      = maintenance.Everything
	)
	increased := ContainerRecommendation{CPURequest: qtyp("200m"), MemoryRequest: qtyp("200Mi"), CPULimit: qtyp("400m"), MemoryLimit: qtyp("400Mi")}
	decreased := ContainerRecommendation{CPURequest: qtyp("50m"), MemoryRequest: qtyp("50Mi"), CPULimit: qtyp("100m"), MemoryLimit: qtyp("100Mi")}
	running := sized("100m", "100Mi", "200m", "200Mi")
	both := restartingFor(corev1.ResourceCPU, corev1.ResourceMemory)
	memory := restartingFor(corev1.ResourceMemory)
	for _, tc := range []struct {
		name     string
		running  corev1.ResourceRequirements
		policy   []corev1.ContainerResizePolicy
		rec      ContainerRecommendation
		level    maintenance.Level
		want     string
		withheld bool
		stale    int
	}{
		{"an increase, everything", running, nil, increased, all, "200m/400m 200Mi/400Mi", false, 0},
		{"an increase, resizes", running, nil, increased, resizing, "200m/400m 200Mi/400Mi", false, 0},
		{"an increase, increases", running, nil, increased, increase, "200m/400m 200Mi/400Mi", false, 0},
		{"an increase, nothing", running, nil, increased, nothing, "", true, 1},
		{"a decrease, everything", running, nil, decreased, all, "50m/100m 50Mi/100Mi", false, 0},
		{"a decrease, resizes", running, nil, decreased, resizing, "50m/100m 50Mi/100Mi", false, 0},
		{"a decrease, increases", running, nil, decreased, increase, "", true, 1},
		{"a decrease, nothing", running, nil, decreased, nothing, "", true, 1},
		{"a restart, everything", running, both, increased, all, "200m/400m 200Mi/400Mi", false, 0},
		{"a restart, resizes", running, both, increased, resizing, "", true, 1},
		{"a restart, increases", running, both, increased, increase, "", true, 1},
		{"a restart, nothing", running, both, increased, nothing, "", true, 1},
		{"a restart for memory alone", running, memory, increased, resizing, "200m/400m 100Mi/200Mi", true, 1},
		{"a memory limit alone, restarting", running, memory, ContainerRecommendation{MemoryLimit: qtyp("400Mi")}, resizing, "", true, 0},
		{"a small increase", running, nil, ContainerRecommendation{CPURequest: qtyp("105m")}, nothing, "", true, 0},
		{"CPU up and memory down, increases", running, nil, ContainerRecommendation{CPURequest: qtyp("300m"), CPULimit: qtyp("300m"), MemoryRequest: qtyp("50Mi"), MemoryLimit: qtyp("50Mi")}, increase, "300m/300m 100Mi/200Mi", true, 1},
		{"a request up under a limit that falls, increases", running, nil, ContainerRecommendation{CPURequest: qtyp("150m"), CPULimit: qtyp("150m")}, increase, "150m/200m 100Mi/200Mi", true, 0},
		{"a request up past the limit it keeps, increases", running, nil, ContainerRecommendation{CPURequest: qtyp("300m")}, increase, "300m/300m 100Mi/200Mi", false, 0},
		{"a limit set where there was none, increases", sized("100m", "", "", ""), nil, ContainerRecommendation{CPURequest: qtyp("200m"), CPULimit: qtyp("400m")}, increase, "200m/- -/-", true, 0},
		{"a limit removed, increases", running, nil, ContainerRecommendation{CPURequest: qtyp("200m"), RemoveCPULimit: true}, increase, "200m/200m 100Mi/200Mi", true, 0},
		{"nothing to change, nothing", running, nil, ContainerRecommendation{CPURequest: qtyp("100m")}, nothing, "", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := runningPod("p", nil)
			pod.Spec.Containers[0].Resources, pod.Spec.Containers[0].ResizePolicy = tc.running, tc.policy
			m := declaring(wanting(testMember(), 1), pod)
			var acts podActions
			got := resizes{}
			p := New(got.client(t, &acts, m.Object, pod), true, WithClock(clocktesting.NewFakeClock(noon)))

			out := p.Apply(context.Background(), m, Recommendation{AllNodes: map[string]ContainerRecommendation{"app": tc.rec}}, ApplySettings{
				EvictLastReady: true, Maintenance: allowing(t, tc.level),
				Tolerance: Tolerance{Upsize: Thresholds{CPU: Band{Percent: 10}, Memory: Band{Percent: 10}}},
			})

			if out.Kind != ResultDone {
				t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
			}
			if got["app"] != tc.want {
				t.Errorf("resized to %q, want %q", got["app"], tc.want)
			}
			if held := slices.Equal(out.Withheld[WithheldMaintenance], []string{"p"}); held != tc.withheld {
				t.Errorf("withheld = %v, want withheld %v", out.Withheld, tc.withheld)
			}
			if out.Pods.Stale != tc.stale || len(acts.evicted) != 0 {
				t.Errorf("stale %d, evicted %v; want stale %d and nothing evicted", out.Pods.Stale, acts.evicted, tc.stale)
			}
			if len(out.Suppressed) != 0 {
				t.Errorf("suppressed = %v: what a window holds is not the threshold's doing", out.Suppressed)
			}
		})
	}
}

// A resize the kubelet could not enact is eased to what still raises what the
// pod runs while increases alone are allowed, and no lower.
func TestApply_AStagedResizeIsEasedWhileOnlyIncreasesAreAllowed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		verdict  string
		runs     corev1.ResourceRequirements
		rec      ContainerRecommendation
		want     string
		withheld bool
	}{
		{"still above what it runs", corev1.PodReasonInfeasible, sized("200m", "", "400m", ""), ContainerRecommendation{CPURequest: qtyp("500m"), CPULimit: qtyp("1")}, "500m/1 -/-", false},
		{"deferred", corev1.PodReasonDeferred, sized("200m", "", "400m", ""), ContainerRecommendation{CPURequest: qtyp("500m"), CPULimit: qtyp("1")}, "500m/1 -/-", false},
		{"back to what it runs", corev1.PodReasonInfeasible, sized("200m", "", "400m", ""), ContainerRecommendation{CPURequest: qtyp("200m"), CPULimit: qtyp("400m")}, "200m/400m -/-", false},
		{"below what it runs", corev1.PodReasonInfeasible, sized("200m", "", "400m", ""), ContainerRecommendation{CPURequest: qtyp("100m"), CPULimit: qtyp("200m")}, "", true},
		{"enacted, a decrease", "", sized("1", "", "2", ""), ContainerRecommendation{CPURequest: qtyp("500m"), CPULimit: qtyp("1")}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := runningPod("p", nil)
			pod.Spec.Containers[0].Resources = sized("1", "", "2", "")
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: &tc.runs}}
			if tc.verdict != "" {
				pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: tc.verdict})
			}
			m := declaring(wanting(testMember(), 1), pod)
			var acts podActions
			got := resizes{}
			p := New(got.client(t, &acts, m.Object, pod), true, WithClock(clocktesting.NewFakeClock(noon)))

			out := p.Apply(context.Background(), m, Recommendation{AllNodes: map[string]ContainerRecommendation{"app": tc.rec}}, ApplySettings{
				EvictLastReady: true, Maintenance: allowing(t, maintenance.IncreaseInPlace),
			})

			if out.Kind != ResultDone || len(acts.evicted) != 0 {
				t.Fatalf("result = kind %v err %v evicted %v, want done with no eviction", out.Kind, out.Err, acts.evicted)
			}
			if got["app"] != tc.want {
				t.Errorf("resized to %q, want %q", got["app"], tc.want)
			}
			if held := len(out.Withheld[WithheldMaintenance]) > 0; held != tc.withheld {
				t.Errorf("withheld = %v, want withheld %v", out.Withheld, tc.withheld)
			}
		})
	}
}

// Every way to an eviction waits for a window that allows everything, before
// anything else is asked: the last Ready pod is not named as the reason.
func TestApply_EvictionsWaitForAWindow(t *testing.T) {
	running := cpuResources("100m", "400m")
	for _, tc := range []struct {
		name    string
		inPlace bool
		arrange func(*corev1.Pod)
	}{
		{"a cluster without in-place resize", false, func(pod *corev1.Pod) { pod.Spec.Containers[0].Resources = *running }},
		{"a resize rejected as invalid", true, func(pod *corev1.Pod) { pod.Spec.Containers[0].Resources = *running }},
		{"an infeasible resize", true, func(pod *corev1.Pod) {
			pendingSince(pod, corev1.PodReasonInfeasible, noon)
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: running}}
		}},
		{"an increase deferred past its deadline", true, func(pod *corev1.Pod) {
			pendingSince(pod, corev1.PodReasonDeferred, noon.Add(-2*deferredTimeout))
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: running}}
		}},
	} {
		for level := maintenance.Nothing; level <= maintenance.Everything; level++ {
			t.Run(tc.name+", "+level.String(), func(t *testing.T) {
				m, pod, objs := stagedFixture(t, "Deployment")
				tc.arrange(pod)
				var acts podActions
				c := interceptor.NewClient(acts.client(t, objs...).(client.WithWatch), interceptor.Funcs{
					SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
						return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "p", nil)
					},
				})
				p := New(c, tc.inPlace, WithClock(clocktesting.NewFakeClock(noon)), WithResizeDeferredTimeout(deferredTimeout))

				out := p.Apply(context.Background(), m, Recommendation{AllNodes: stagedRecs}, ApplySettings{Maintenance: allowing(t, level)})

				want := map[Withholding][]string{WithheldMaintenance: {"p"}}
				if level == maintenance.Everything {
					want = map[Withholding][]string{WithheldLastReady: {"p"}}
				}
				if out.Kind != ResultDone || fmt.Sprint(out.Withheld) != fmt.Sprint(want) {
					t.Errorf("result = kind %v err %v, withheld %v; want %v", out.Kind, out.Err, out.Withheld, want)
				}
				if len(acts.evicted) != 0 || out.Pods.Stale != 1 {
					t.Errorf("evicted %v, stale %d; want nothing evicted and the pod stale", acts.evicted, out.Pods.Stale)
				}
			})
		}
	}
}

// A replacement that crash-loops fails a pass that evicts, not one that may
// not evict at this hour.
func TestApply_ClosedWindowAsksNothingOfTheGate(t *testing.T) {
	for level, want := range map[maintenance.Level]ResultKind{maintenance.Nothing: ResultDone, maintenance.Everything: ResultFailed} {
		m, rs, pod := webDeployment(2)
		var acts podActions
		c := acts.client(t, m.Object, rs, pod("a", "50m"), crashLooping(pod("b", "200m")))

		out := New(c, false, WithClock(clocktesting.NewFakeClock(noon))).
			Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{Maintenance: allowing(t, level)})

		if out.Kind != want || len(acts.evicted) != 0 {
			t.Errorf("%v: result = kind %v err %v, evicted %v; want kind %v and nothing evicted", level, out.Kind, out.Err, acts.evicted, want)
		}
	}
}

// The window is read at each eviction: one that closes during the wait for a
// replacement stops the pass there.
func TestApply_WindowClosingDuringAPass(t *testing.T) {
	m, rs, pod := webDeployment(3)
	clk := clocktesting.NewFakeClock(noon)
	var evicted []string
	replacing := replacingEvictions(&evicted, applyRecs)
	c := clusterOf(t, m).WithObjects(rs, pod("a", "50m"), pod("b", "50m"), pod("c", "50m")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
				defer clk.Step(time.Hour)
				return replacing.SubResourceCreate(ctx, inner, sub, obj, subObj, opts...)
			},
		}).Build()

	out := New(c, false, WithClock(leapingClock{clk})).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{
		Maintenance: scheduleOf(t, sustainv1alpha1.MaintenanceWindow{Start: "11:30", Duration: "1h"}),
	})

	if want := []string{"a"}; out.Kind != ResultDone || !slices.Equal(evicted, want) {
		t.Errorf("result = kind %v err %v, evicted %v; want done with %v evicted", out.Kind, out.Err, evicted, want)
	}
	if want := []string{"b", "c"}; !slices.Equal(out.Withheld[WithheldMaintenance], want) || out.Pods.Stale != 2 {
		t.Errorf("withheld %v, stale %d; want %v, both stale", out.Withheld, out.Pods.Stale, want)
	}
}

// Kinds that are never evicted, and sidecars, are held alike.
func TestApply_RestartingResizesHeldEverywhere(t *testing.T) {
	resizePolicy := restartingFor(corev1.ResourceCPU)
	job := jobCPUPod("p", "50m")
	job.Spec.Containers[0].ResizePolicy = resizePolicy
	bare := cpuPod("p", "50m")
	bare.OwnerReferences, bare.Spec.Containers[0].ResizePolicy = nil, resizePolicy
	withSidecar := cpuPod("p", "200m")
	withSidecar.Spec.InitContainers = []corev1.Container{{
		Name: "sidecar", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), ResizePolicy: resizePolicy,
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}},
	}}
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}, "sidecar": {CPURequest: qtyp("200m")}}
	for name, tc := range map[string]struct {
		m   Member
		pod *corev1.Pod
	}{
		"a Job's pod": {jobMember(), job},
		"a bare pod":  {Member{Kind: "Pod", Pods: []*corev1.Pod{bare}, Containers: appContainers}, bare},
		"a sidecar":   {declaring(testMember(), withSidecar), withSidecar},
	} {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{tc.pod}
			if tc.m.Object != nil {
				objs = append(objs, tc.m.Object)
			}
			var acts podActions
			p := New(acts.client(t, objs...), true, WithClock(clocktesting.NewFakeClock(noon)))

			out := p.Apply(context.Background(), tc.m, Recommendation{AllNodes: recs}, ApplySettings{Maintenance: allowing(t, maintenance.ResizeInPlace)})

			if out.Kind != ResultDone || len(acts.resized) != 0 || !slices.Equal(out.Withheld[WithheldMaintenance], []string{"p"}) || out.Pods.Stale != 1 {
				t.Errorf("result = kind %v err %v, resized %v, withheld %v, stale %d; want the pod held and stale", out.Kind, out.Err, acts.resized, out.Withheld, out.Pods.Stale)
			}
		})
	}
}

func TestApplySettingsFor_Maintenance(t *testing.T) {
	settings := func(m *sustainv1alpha1.Maintenance) ApplySettings {
		policy := &sustainv1alpha1.Policy{}
		policy.Spec.RightSizing.Update.Maintenance = m
		return ApplySettingsFor(policy, "Deployment", false)
	}
	windows := []sustainv1alpha1.MaintenanceWindow{{Start: "12:00", Duration: "1h"}}
	for name, tc := range map[string]struct {
		m    *sustainv1alpha1.Maintenance
		want maintenance.Level
	}{
		"unset":            {nil, maintenance.Everything},
		"UTC when unset":   {&sustainv1alpha1.Maintenance{Windows: windows}, maintenance.Everything},
		"its time zone":    {&sustainv1alpha1.Maintenance{TimeZone: "Europe/Paris", Windows: windows}, maintenance.Nothing},
		"an unknown zone":  {&sustainv1alpha1.Maintenance{TimeZone: "Europe/Atlantis", Windows: windows}, maintenance.Nothing},
		"what it allows":   {&sustainv1alpha1.Maintenance{Windows: []sustainv1alpha1.MaintenanceWindow{{Start: "12:00", Duration: "1h", Allow: "IncreaseInPlace"}}}, maintenance.IncreaseInPlace},
		"no window at all": {&sustainv1alpha1.Maintenance{}, maintenance.Everything},
	} {
		if got := settings(tc.m).Maintenance.At(noon); got != tc.want {
			t.Errorf("%s: allowed at noon UTC = %v, want %v", name, got, tc.want)
		}
	}
	if !strings.Contains(maintenance.Nothing.String(), "Nothing") {
		t.Error("the level outside every window has no name")
	}
}
