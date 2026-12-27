package controller_test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/config"
	"github.com/noony/k8s-sustain/internal/controller"
	"github.com/noony/k8s-sustain/internal/dashboard"
	"github.com/noony/k8s-sustain/internal/governance"
	"github.com/noony/k8s-sustain/internal/limitrange"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
	"github.com/noony/k8s-sustain/internal/webhook"
)

var (
	webKey   = promclient.WorkloadIdentity{Namespace: "default", OwnerKind: "Deployment", OwnerName: "web"}
	freshKey = promclient.WorkloadIdentity{Namespace: "default", OwnerKind: "Deployment", OwnerName: "fresh"}
)

// parityInstant is what both sides compute as of, far from the wall clock: a
// side that dates identities by the wall clock instead finds fresh old
// enough.
var parityInstant = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)

// parityDeployment is Deployment name opting into Policy p, created at
// created, running container main at 500m and 128Mi under a CPU limit of 4;
// ownerName, when set, groups it under that identity.
func parityDeployment(name, ownerName string, created time.Time) *appsv1.Deployment {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: name, UID: types.UID(name + "-uid"),
		CreationTimestamp: metav1.NewTime(created),
	}}
	d.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}
	d.Spec.Template.Labels = map[string]string{"app": name}
	d.Spec.Template.Annotations = map[string]string{sustainv1alpha1.PolicyAnnotation: "p"}
	if ownerName != "" {
		d.Spec.Template.Annotations[sustainv1alpha1.OwnerNameAnnotation] = ownerName
	}
	d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
	}}}
	return d
}

// parityCluster holds Policy p, coordinating with autoscalers, excluding init
// containers or not, fetching at windows and percentiles of its own and
// setting memory limits at 1.5 times the request; the
// owner-name identity Deployment/web of members web-blue and web-green, an
// hour old; and Deployment/fresh, half the minimum age old, Too young. Only
// web-green runs the init container migrate, and an HPA at 50% CPU targets
// web-green, never web. Neither member's template asks anything of a node:
// web-blue's one pod mounts the claim web-data, as admission would have added
// it.
func parityCluster(t *testing.T, excludeInit bool) client.Client {
	t.Helper()
	ongoing := sustainv1alpha1.UpdateModeOngoing
	policy := &sustainv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	policy.Spec.RightSizing.Update.Types.Deployment = &ongoing
	policy.Spec.RightSizing.AutoscalerCoordination.Enabled = true
	policy.Spec.RightSizing.ExcludeInitContainers = excludeInit
	resources := &policy.Spec.RightSizing.ResourcesConfigs
	resources.CPU.Window, resources.CPU.Requests.Percentile = "24h", ptr.To[int32](90)
	resources.Memory.Window, resources.Memory.Requests.Percentile = "72h", ptr.To[int32](99)
	resources.Memory.Requests.Headroom = ptr.To[int32](20)
	resources.Memory.Limits.RequestsLimitsRatio = ptr.To(1.5)

	blue := parityDeployment("web-blue", "web", parityInstant.Add(-time.Hour))
	green := parityDeployment("web-green", "web", parityInstant.Add(-time.Hour))
	green.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "migrate"}}
	controlled := func(kind, name string, uid types.UID) []metav1.OwnerReference {
		return []metav1.OwnerReference{{Kind: kind, Name: name, UID: uid, Controller: ptr.To(true)}}
	}
	objs := []client.Object{
		policy,
		blue,
		green,
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "web-blue-1", UID: "web-blue-1-uid", OwnerReferences: controlled("Deployment", blue.Name, blue.UID),
		}},
		// Without the labels web-blue selects, so the apply step, which
		// lists pods by selector, leaves it alone.
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web-blue-1-a", OwnerReferences: controlled("ReplicaSet", "web-blue-1", "web-blue-1-uid")},
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "web-data"},
			}}}},
		},
		parityDeployment("fresh", "", parityInstant.Add(-recommender.MinWorkloadAge/2)),
	}
	objs = append(objs, &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web-green"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "web-green"},
			MaxReplicas:    5,
			Metrics: []autoscalingv2.MetricSpec{{
				Type: autoscalingv2.ResourceMetricSourceType,
				Resource: &autoscalingv2.ResourceMetricSource{
					Name:   corev1.ResourceCPU,
					Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To[int32](50)},
				},
			}},
		},
	})
	return fake.NewClientBuilder().
		WithScheme(config.Scheme()).
		WithStatusSubresource(&sustainv1alpha1.Policy{}, &sustainv1alpha1.WorkloadRecommendation{}).
		WithObjects(objs...).
		Build()
}

// noRunning is a Prometheus that knows nothing of what pods ran with: a
// Simulation's numbers and history come from its Inputs alone.
type noRunning struct{ dashboard.PromQuerier }

func (noRunning) QueryRangeByLabel(context.Context, string, string, promclient.TimeRange, time.Duration) (map[string][]promclient.TimeValue, error) {
	return nil, nil
}

// recommended is a container's Recommendation as the Simulation API renders
// it.
type recommended struct {
	CPURequest         string `json:"cpuRequest"`
	MemoryRequest      string `json:"memoryRequest"`
	CPULimit           string `json:"cpuLimit,omitempty"`
	MemoryLimit        string `json:"memoryLimit,omitempty"`
	CPULimitRemoved    bool   `json:"cpuLimitRemoved,omitempty"`
	MemoryLimitRemoved bool   `json:"memoryLimitRemoved,omitempty"`
}

func quantityString(q *resource.Quantity) string {
	if q == nil {
		return ""
	}
	return q.String()
}

func renderStored(recs map[string]sustainv1alpha1.ContainerRecommendation) map[string]recommended {
	out := make(map[string]recommended, len(recs))
	for name, r := range recs {
		out[name] = recommended{
			CPURequest:         quantityString(r.CPURequest),
			MemoryRequest:      quantityString(r.MemoryRequest),
			CPULimit:           quantityString(r.CPULimit),
			MemoryLimit:        quantityString(r.MemoryLimit),
			CPULimitRemoved:    r.RemoveCPULimit,
			MemoryLimitRemoved: r.RemoveMemoryLimit,
		}
	}
	return out
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// serve runs one request against the dashboard's API and decodes the data of
// its envelope into out.
func serve(t *testing.T, srv *dashboard.Server, req *http.Request, out any) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s %s = %d: %s", req.Method, req.URL, rec.Code, rec.Body)
	}
	if err := json.NewDecoder(rec.Body).Decode(&struct {
		Data any `json:"data"`
	}{Data: out}); err != nil {
		t.Fatalf("decode %s: %v", req.URL, err)
	}
}

// simulation is a Simulation as the API renders it, as far as the
// controller's WorkloadRecommendation can say what it should be.
type simulation struct {
	Outcome    sustainv1alpha1.RecommendationOutcome     `json:"outcome"`
	Containers map[string]recommended                    `json:"containers"`
	Trace      map[string]sustainv1alpha1.ContainerTrace `json:"trace"`
	Variants   []simulatedVariant                        `json:"variants"`
	History    struct {
		Containers map[string]struct {
			CPU    computedHistory `json:"cpu"`
			Memory computedHistory `json:"memory"`
		} `json:"containers"`
	} `json:"history"`
}

// simulatedVariant is one node size's variant as a Simulation renders it.
type simulatedVariant struct {
	NodeSize   string                                    `json:"nodeSize"`
	Nodes      int                                       `json:"nodes"`
	Since      time.Time                                 `json:"since"`
	Trusted    bool                                      `json:"trusted"`
	Containers map[string]recommended                    `json:"containers"`
	Trace      map[string]sustainv1alpha1.ContainerTrace `json:"trace"`
}

// computedHistory is what a Simulation's history computed for one resource.
type computedHistory struct {
	Request []promclient.TimeValue `json:"recommendedRequest"`
	Limit   []promclient.TimeValue `json:"recommendedLimit"`
}

// endsAt reports whether the last point of series is q at at, in cores or
// bytes; a nil q wants no point at at.
func endsAt(series []promclient.TimeValue, at time.Time, q *resource.Quantity, value func(resource.Quantity) float64) bool {
	ends := len(series) > 0 && series[len(series)-1].Timestamp.Equal(at)
	if q == nil {
		return !ends
	}
	return ends && series[len(series)-1].Value == value(*q)
}

func stageNamesOf(stages []sustainv1alpha1.TraceStage) []string {
	out := make([]string, len(stages))
	for i, st := range stages {
		out[i] = st.Stage
	}
	return out
}

func inCores(q resource.Quantity) float64 { return float64(q.MilliValue()) / 1000 }
func inBytes(q resource.Quantity) float64 { return float64(q.Value()) }

func simulate(t *testing.T, srv *dashboard.Server, name string) simulation {
	t.Helper()
	var sim simulation
	serve(t, srv, httptest.NewRequest(http.MethodPost, "/api/simulate",
		strings.NewReader(`{"namespace":"default","ownerKind":"Deployment","ownerName":"`+name+`"}`)), &sim)
	return sim
}

// With no override, the dashboard's Simulation of an identity and its batch
// simulate recommend what the controller's pass stores in the identity's
// WorkloadRecommendation, from the same objects and inputs at the same
// instant: with init containers excluded or not, for an owner-name group
// coordinated against the HPA of one of its members, fitted to the one node
// its members' node selector admits, smaller than its memory request and
// than another node of the cluster, and bound by its namespace's
// LimitRange, with a memory surge above its percentile and a CPU surge its
// HPA's CPU target leaves out, capped at the CPU limit it keeps, and for an
// identity Too young at that instant.
// Every fetch either side makes is as of that instant,
// under the settings and for the containers the controller's is, and the last
// instant of a Simulation's history computes the stored Recommendation.
func TestSimulationRecommendsWhatTheControllerStores(t *testing.T) {
	for _, excludeInit := range []bool{false, true} {
		t.Run("excludeInitContainers="+strconv.FormatBool(excludeInit), func(t *testing.T) {
			ctx := context.Background()
			c := parityCluster(t, excludeInit)
			clock := clocktesting.NewFakeClock(parityInstant)
			webValues := []recommender.InputsOption{
				recommender.WithCPUUsage(promclient.ContainerValues{"main": 1, "migrate": 0.5}),
				recommender.WithMemoryUsage(promclient.ContainerValues{"main": 64 << 20, "migrate": 32 << 20}),
				recommender.WithCPUSurge(promclient.ContainerValues{"main": 5}),
				recommender.WithMemorySurge(promclient.ContainerValues{"main": 66 << 20}),
				recommender.WithCPUCapped(promclient.ContainerValues{"main": 4}),
			}
			inputs := recommendertest.NewStaticInputs().
				Set(webKey, webValues...).
				SetHistory(webKey, recommender.NewHistory([]recommender.HistoryPoint{
					{At: parityInstant.Add(-time.Hour), Inputs: recommender.NewInputs(recommender.WithCPUUsage(promclient.ContainerValues{"main": 3}))},
					{At: parityInstant, Inputs: recommender.NewInputs(webValues...)},
				})).
				Set(freshKey,
					recommender.WithCPUUsage(promclient.ContainerValues{"main": 1}),
					recommender.WithMemoryUsage(promclient.ContainerValues{"main": 64 << 20}))

			small, large := parityNode("small", "64", "71Mi"), parityNode("large", "64", "64Gi")
			small.Labels, large.Labels = map[string]string{"pool": "small"}, map[string]string{"pool": "large"}
			onSmall := &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"small"}}},
			}}}}
			nodes := recommendertest.StaticCapacity{Nodes: []corev1.Node{small, large}, Storage: capacity.Storage{
				Claims: []corev1.PersistentVolumeClaim{{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web-data"},
					Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-small"},
				}},
				Volumes: []corev1.PersistentVolume{{
					ObjectMeta: metav1.ObjectMeta{Name: "pv-small"},
					Spec:       corev1.PersistentVolumeSpec{NodeAffinity: onSmall},
				}},
			}}

			ranges := recommendertest.StaticBounds{ByNamespace: map[string]limitrange.Bounds{"default": limitrange.Of([]corev1.LimitRange{{
				Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
					Type: corev1.LimitTypeContainer,
					Min:  corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("72Mi")},
					Max:  corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("100Mi")},
				}}},
			}})}}

			r := controller.ReconcilerForTest(c, inputs)
			r.Clock, r.Capacity, r.Bounds = clock, nodes, ranges
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "p"}}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			var wlrs sustainv1alpha1.WorkloadRecommendationList
			if err := c.List(ctx, &wlrs, client.InNamespace("default")); err != nil || len(wlrs.Items) != 2 {
				t.Fatalf("WorkloadRecommendations = %d (%v), want web's and fresh's", len(wlrs.Items), err)
			}
			statuses := map[string]sustainv1alpha1.WorkloadRecommendationStatus{}
			for _, w := range wlrs.Items {
				statuses[w.Spec.WorkloadRef.Name] = w.Status
			}
			stored, storedFresh := statuses["web"], statuses["fresh"]
			want := renderStored(stored.Containers)

			srv := &dashboard.Server{Policies: governance.NewPolicyLister(nil), K8sClient: c, PromClient: noRunning{}, Inputs: inputs, Capacity: nodes, Bounds: ranges, Clock: clock, Logger: logr.Discard()}
			sim, simFresh := simulate(t, srv, "web"), simulate(t, srv, "fresh")
			var batch struct {
				Workloads []struct {
					Name       string                                `json:"name"`
					Outcome    sustainv1alpha1.RecommendationOutcome `json:"outcome"`
					Containers map[string]struct {
						RecommendedCPU    string `json:"recommendedCpu"`
						RecommendedMemory string `json:"recommendedMemory"`
					} `json:"containers"`
				} `json:"workloads"`
			}
			serve(t, srv, httptest.NewRequest(http.MethodGet, "/api/policies/p/batch-simulate", nil), &batch)

			if stored.Outcome != sustainv1alpha1.OutcomeComputed || stored.ComputedBy != "p" {
				t.Fatalf("stored = %s by %q, want Computed by p", stored.Outcome, stored.ComputedBy)
			}
			if names := slices.Sorted(maps.Keys(want)); slices.Contains(names, "migrate") == excludeInit || want["main"].CPURequest != "2200m" {
				t.Errorf("stored containers %v, main %+v; want migrate only when init containers are recommended and main at 2200m: web-green's HPA",
					names, want["main"])
			}
			if want["main"].MemoryRequest != "72Mi" || want["main"].MemoryLimit != "100Mi" {
				t.Errorf("stored main %+v; want the 80Mi of its surge fitted to the 70Mi held by the node its pod's volume can be used from then raised to the LimitRange's 72Mi, and its limit, 1.5 times that, capped at the LimitRange's 100Mi",
					want["main"])
			}
			if memory := stored.Trace["main"].Memory; memory != nil {
				for _, st := range memory.Request {
					if st.Stage == "nodeFit" && st.Facts["placement"] != "pods" {
						t.Errorf("stored main memory node fit = %+v, want it fitted to the node the volume of web-blue's pod can be used from, which its template does not mount", st)
					}
				}
			}
			if memory := stored.Trace["main"].Memory; memory == nil || !slices.Equal(stageNamesOf(memory.Request), []string{"percentile", "surge", "headroom", "clamp", "coordination", "nodeFit", "limitRange"}) ||
				!slices.Equal(stageNamesOf(memory.Limit), []string{"requestsLimitsRatio", "limitRange"}) {
				t.Errorf("stored main memory trace = %+v, want the surge beside the percentile, the node fit then the LimitRange on the request, and the LimitRange after the strategy on the limit", memory)
			}
			if cpu := stored.Trace["main"].CPU; cpu == nil || slices.Contains(stageNamesOf(cpu.Request), "surge") {
				t.Errorf("stored main cpu trace = %+v, want no surge: web-green's HPA scales on CPU", cpu)
			}
			if cpu := stored.Trace["main"].CPU; want["main"].CPULimit != "4800m" || cpu == nil || !slices.Equal(stageNamesOf(cpu.Limit), []string{"keepLimit", "capped"}) {
				t.Errorf("stored main %+v, cpu trace %+v; want the limit of 4 it keeps and was capped at raised to 4800m, the HPA's CPU target or not",
					want["main"], cpu)
			}
			if sim.Outcome != stored.Outcome || !maps.Equal(sim.Containers, want) || !equality.Semantic.DeepEqual(sim.Trace, stored.Trace) {
				t.Errorf("simulation = %s %+v, want the stored %s %+v with its trace", sim.Outcome, sim.Containers, stored.Outcome, want)
			}
			if got := slices.Sorted(maps.Keys(sim.History.Containers)); !slices.Equal(got, slices.Sorted(maps.Keys(want))) {
				t.Errorf("history of %v, want the stored containers' %v", got, slices.Sorted(maps.Keys(want)))
			}
			for name, rec := range stored.Containers {
				h := sim.History.Containers[name]
				if !endsAt(h.CPU.Request, parityInstant, rec.CPURequest, inCores) || !endsAt(h.CPU.Limit, parityInstant, rec.CPULimit, inCores) ||
					!endsAt(h.Memory.Request, parityInstant, rec.MemoryRequest, inBytes) || !endsAt(h.Memory.Limit, parityInstant, rec.MemoryLimit, inBytes) {
					t.Errorf("%s history = %+v, want it to end at the parity instant on the stored %+v", name, h, renderStored(stored.Containers)[name])
				}
			}
			if storedFresh.Outcome != sustainv1alpha1.OutcomeTooYoung || simFresh.Outcome != storedFresh.Outcome {
				t.Errorf("fresh: stored %s, simulated %s; want both Too young", storedFresh.Outcome, simFresh.Outcome)
			}
			batched := map[string]int{}
			for i, w := range batch.Workloads {
				batched[w.Name] = i
			}
			if i, ok := batched["fresh"]; len(batch.Workloads) != 2 || !ok || batch.Workloads[i].Outcome != storedFresh.Outcome {
				t.Errorf("batch = %+v, want fresh %s next to web", batch.Workloads, storedFresh.Outcome)
			}
			i, ok := batched["web"]
			if !ok || batch.Workloads[i].Outcome != stored.Outcome {
				t.Fatalf("batch = %+v, want web %s", batch.Workloads, stored.Outcome)
			}
			got := batch.Workloads[i].Containers
			if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
				t.Errorf("batch containers %v, want the stored %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
			}
			for name, w := range want {
				if g := got[name]; g.RecommendedCPU != w.CPURequest || g.RecommendedMemory != w.MemoryRequest {
					t.Errorf("batch %s = %+v, want the stored %+v", name, g, w)
				}
			}

			calls := inputs.Calls()
			if len(calls) != 4 {
				t.Fatalf("fetches = %+v, want the controller's, two Simulations' and the batch's", calls)
			}
			sized := map[promclient.WorkloadIdentity]int{}
			for _, req := range calls[0].Requests {
				sized[req.Identity] = req.Containers
			}
			for i, call := range calls {
				if !call.At.Equal(parityInstant) {
					t.Errorf("fetch %d as of %v, want the parity instant %v", i, call.At, parityInstant)
				}
			}
			for _, call := range inputs.HistoryCalls() {
				if !call.Span.End.Equal(parityInstant) || !equality.Semantic.DeepEqual(call.Resources, calls[0].Resources) {
					t.Errorf("history fetched to %v under %s, want to the parity instant under the controller's %s",
						call.Span.End, jsonOf(call.Resources), jsonOf(calls[0].Resources))
				}
			}
			for _, call := range calls[1:] {
				if !equality.Semantic.DeepEqual(call.Resources, calls[0].Resources) {
					t.Errorf("dashboard fetched under %s, the controller under %s", jsonOf(call.Resources), jsonOf(calls[0].Resources))
				}
				for _, req := range call.Requests {
					if n, ok := sized[req.Identity]; !ok || req.Containers != n {
						t.Errorf("dashboard fetched %v sized %d, the controller sized %d", req.Identity, req.Containers, n)
					}
				}
			}
		})
	}
}

// The node sizes of the cluster DaemonSet agent runs on.
const (
	smallNodes = "8c-32Gi"
	largeNodes = "64c-256Gi"
)

var agentKey = promclient.WorkloadIdentity{Namespace: "default", OwnerKind: "DaemonSet", OwnerName: "agent"}

func parityNode(name, cpu, memory string) corev1.Node {
	rl := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Capacity: rl, Allocatable: rl,
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// agentPod is a pod of DaemonSet agent as its controller creates it for node:
// opting into p, not bound yet and pinned to node by its required affinity.
func agentPod(node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "agent-" + node, UID: types.UID("agent-" + node + "-uid"),
			Labels:      map[string]string{"app": "agent"},
			Annotations: map[string]string{sustainv1alpha1.PolicyAnnotation: "p"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: "agent", UID: "agent-uid", Controller: ptr.To(true),
			}},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main"}},
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchFields: []corev1.NodeSelectorRequirement{{Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{node}}},
				}}},
			}},
		},
	}
}

// admitted is the resources the webhook's admission of pod sets on its one
// container.
func admitted(t *testing.T, h *webhook.Handler, pod *corev1.Pod) corev1.ResourceRequirements {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatalf("marshal pod: %v", err)
	}
	body, err := json.Marshal(admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
		UID: "uid", Namespace: pod.Namespace, Name: pod.Name, Operation: admissionv1.Create,
		Kind:   metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
		Object: runtime.RawExtension{Raw: raw},
	}})
	if err != nil {
		t.Fatalf("marshal review: %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body)))
	var review admissionv1.AdmissionReview
	if err := json.NewDecoder(rec.Body).Decode(&review); err != nil || review.Response == nil || !review.Response.Allowed {
		t.Fatalf("admission of %s = %d %+v (%v), want it allowed", pod.Name, rec.Code, review.Response, err)
	}
	var patches []struct {
		Path  string                      `json:"path"`
		Value corev1.ResourceRequirements `json:"value"`
	}
	if err := json.Unmarshal(review.Response.Patch, &patches); err != nil || len(patches) != 1 || patches[0].Path != "/spec/containers/0/resources" {
		t.Fatalf("admission of %s patched %s (%v), want its one container's resources", pod.Name, review.Response.Patch, err)
	}
	return patches[0].Value
}

func identityGauge(t *testing.T, metric string, key promclient.WorkloadIdentity) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	want := map[string]string{"namespace": key.Namespace, "owner_kind": key.OwnerKind, "owner_name": key.OwnerName}
	for _, family := range families {
		if family.GetName() != metric {
			continue
		}
		for _, m := range family.Metric {
			matched := 0
			for _, l := range m.Label {
				if want[l.GetName()] == l.GetValue() {
					matched++
				}
			}
			if matched == len(want) {
				return m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("no %s series for %v", metric, key)
	return 0
}

// A DaemonSet on nodes of two sizes is served, by both paths, what the
// controller's pass stored for each size: the webhook injects a pod pinned to
// a node the variant of that node's size, and the controller's next pass
// counts the pods so admitted as running their Recommendation, while a pod
// still on the value over all nodes on a small node counts stale. The
// dashboard's Simulation of the DaemonSet is the stored Recommendation, over
// all nodes and for each node size, from a fetch that asks for the node sizes
// the controller's asks for, and its batch simulate is the stored
// Recommendation over all nodes.
//
// The webhook reads the wall clock, so this runs at it rather than at the
// parity instant.
func TestADaemonSetOnTwoNodeSizesIsServedWhatTheControllerStores(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	onCreate := sustainv1alpha1.UpdateModeOnCreate
	policy := &sustainv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	policy.Spec.RightSizing.Update.Types.DaemonSet = &onCreate
	policy.Spec.RightSizing.ResourcesConfigs.Memory.Limits.EqualsToRequest = true
	agent := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "agent", UID: "agent-uid", CreationTimestamp: metav1.NewTime(now.Add(-24 * time.Hour)),
	}}
	agent.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "agent"}}
	agent.Spec.Template.Labels = map[string]string{"app": "agent"}
	agent.Spec.Template.Annotations = map[string]string{sustainv1alpha1.PolicyAnnotation: "p"}
	agent.Spec.Template.Spec.Containers = []corev1.Container{{Name: "main"}}
	nodeList := []corev1.Node{parityNode("small-a", "8", "32Gi"), parityNode("small-b", "8", "32561Mi"), parityNode("large", "64", "256Gi")}
	c := fake.NewClientBuilder().
		WithScheme(config.Scheme()).
		WithStatusSubresource(&sustainv1alpha1.Policy{}, &sustainv1alpha1.WorkloadRecommendation{}).
		WithObjects(policy, agent, &nodeList[0], &nodeList[1], &nodeList[2]).
		Build()

	usage := func(cores, bytes float64) []recommender.InputsOption {
		return []recommender.InputsOption{
			recommender.WithCPUUsage(promclient.ContainerValues{"main": cores}),
			recommender.WithMemoryUsage(promclient.ContainerValues{"main": bytes}),
		}
	}
	inputs := recommendertest.NewStaticInputs().
		Set(agentKey, usage(2, 800<<20)...).
		SetForSize(agentKey, smallNodes, usage(0.2, 100<<20)...).
		SetForSize(agentKey, largeNodes, usage(2, 800<<20)...)
	nodes := recommendertest.StaticCapacity{Nodes: nodeList}
	clock := clocktesting.NewFakeClock(now.Add(-recommender.VariantTrustAge))

	r := controller.ReconcilerForTest(c, inputs)
	r.Clock, r.Capacity = clock, nodes
	runPass := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "p"}}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	runPass()
	clock.SetTime(now)
	runPass()

	var wlr sustainv1alpha1.WorkloadRecommendation
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "daemonset-agent"}, &wlr); err != nil {
		t.Fatalf("get WorkloadRecommendation: %v", err)
	}
	stored := wlr.Status
	all, small, large := renderStored(stored.Containers)["main"], renderStored(stored.Variants[smallNodes].Containers)["main"], renderStored(stored.Variants[largeNodes].Containers)["main"]
	if all.CPURequest != "2" || small.CPURequest != "200m" || small.MemoryRequest != "100Mi" || large.CPURequest != "2" {
		t.Fatalf("stored %+v over all nodes, %+v on small nodes, %+v on large ones; want 2 cores, 200m and 100Mi, 2 cores", all, small, large)
	}

	h := &webhook.Handler{Client: c, Policies: governance.NewPolicyLister(nil)}
	rendered := func(res corev1.ResourceRequirements) recommended {
		return recommended{
			CPURequest: quantityString(res.Requests.Cpu()), MemoryRequest: quantityString(res.Requests.Memory()),
			MemoryLimit: quantityString(res.Limits.Memory()),
		}
	}
	for node, want := range map[string]recommended{"small-a": small, "small-b": small, "large": large} {
		pod := agentPod(node)
		res := admitted(t, h, pod)
		if got := rendered(res); got != want {
			t.Errorf("pod pinned to %s admitted with %+v, want its node size's stored %+v", node, got, want)
		}
		pod.Spec.NodeName = node
		pod.Spec.Containers[0].Resources = res
		if node == "small-b" {
			// Admitted before its size was trusted.
			pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
				corev1.ResourceCPU: *stored.Containers["main"].CPURequest, corev1.ResourceMemory: *stored.Containers["main"].MemoryRequest,
			}
			pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: *stored.Containers["main"].MemoryLimit}
		}
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
		if err := c.Create(ctx, pod); err != nil {
			t.Fatalf("create pod %s: %v", pod.Name, err)
		}
	}
	if joining := rendered(admitted(t, h, agentPod("joining"))); joining != all {
		t.Errorf("pod pinned to a node the webhook does not hold admitted with %+v, want the stored %+v over all nodes", joining, all)
	}

	runPass()
	if pods, stale := identityGauge(t, "k8s_sustain_workload_pods", agentKey), identityGauge(t, "k8s_sustain_workload_stale_pods", agentKey); pods != 3 || stale != 1 {
		t.Errorf("the controller counts %v stale pods of %v, want only the one of 3 still on the value over all nodes on a small node", stale, pods)
	}

	srv := &dashboard.Server{Policies: governance.NewPolicyLister(nil), K8sClient: c, PromClient: noRunning{}, Inputs: inputs, Capacity: nodes, Bounds: recommendertest.StaticBounds{}, Clock: clock, Logger: logr.Discard()}
	var sim simulation
	serve(t, srv, httptest.NewRequest(http.MethodPost, "/api/simulate",
		strings.NewReader(`{"namespace":"default","ownerKind":"DaemonSet","ownerName":"agent"}`)), &sim)
	if sim.Outcome != stored.Outcome || !maps.Equal(sim.Containers, renderStored(stored.Containers)) {
		t.Errorf("simulation = %s %+v, want the stored %s %+v over all nodes", sim.Outcome, sim.Containers, stored.Outcome, renderStored(stored.Containers))
	}
	calls := inputs.Calls()
	simulated, passed := calls[len(calls)-1], calls[len(calls)-2]
	if len(passed.Requests) != 1 || passed.Requests[0].NodeSizes != 2 || !equality.Semantic.DeepEqual(simulated.Requests, passed.Requests) || !simulated.At.Equal(passed.At) {
		t.Errorf("the Simulation fetched %+v as of %v, the controller %+v as of %v; want both the two node sizes' inputs at one instant",
			simulated.Requests, simulated.At, passed.Requests, passed.At)
	}
	if len(sim.Variants) != 2 || sim.Variants[0].NodeSize != smallNodes || sim.Variants[1].NodeSize != largeNodes ||
		sim.Variants[0].Nodes != 2 || sim.Variants[1].Nodes != 1 {
		t.Fatalf("simulated variants = %+v, want the small size's on its 2 nodes, then the large one's on its 1", sim.Variants)
	}
	for _, v := range sim.Variants {
		held := stored.Variants[v.NodeSize]
		if !v.Trusted || !maps.Equal(v.Containers, renderStored(held.Containers)) || !v.Since.Equal(held.Since.Time) {
			t.Errorf("simulated %s = %+v, want the stored %+v, seen since %v", v.NodeSize, v, renderStored(held.Containers), held.Since)
		}
		if !equality.Semantic.DeepEqual(v.Trace, held.Trace) {
			t.Errorf("simulated %s trace = %s, want the stored %s", v.NodeSize, jsonOf(v.Trace), jsonOf(held.Trace))
		}
	}

	var batch struct {
		Workloads []struct {
			Outcome    sustainv1alpha1.RecommendationOutcome `json:"outcome"`
			Containers map[string]struct {
				RecommendedCPU    string `json:"recommendedCpu"`
				RecommendedMemory string `json:"recommendedMemory"`
			} `json:"containers"`
		} `json:"workloads"`
	}
	serve(t, srv, httptest.NewRequest(http.MethodGet, "/api/policies/p/batch-simulate", nil), &batch)
	if len(batch.Workloads) != 1 || batch.Workloads[0].Outcome != stored.Outcome ||
		batch.Workloads[0].Containers["main"].RecommendedCPU != all.CPURequest || batch.Workloads[0].Containers["main"].RecommendedMemory != all.MemoryRequest {
		t.Errorf("batch = %+v, want the DaemonSet once, at the stored %+v over all nodes", batch.Workloads, all)
	}
}
