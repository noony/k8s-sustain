package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/config"
	"github.com/noony/k8s-sustain/internal/governance"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
	"github.com/noony/k8s-sustain/internal/wlrcache"
)

const (
	smallNodes = "8c-32Gi"
	largeNodes = "64c-256Gi"
)

var agentID = promclient.WorkloadIdentity{Namespace: "default", OwnerKind: "DaemonSet", OwnerName: "agent"}

func sizedNode(name, cpu, memory string) corev1.Node {
	rl := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Capacity: rl, Allocatable: rl,
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// twoSizes is a cluster of two small nodes and a large one.
var twoSizes = recommendertest.StaticCapacity{Nodes: []corev1.Node{
	sizedNode("small-a", "8", "32Gi"), sizedNode("small-b", "8", "32Gi"), sizedNode("large", "64", "256Gi"),
}}

func mainUsage(cores, bytes float64) []recommender.InputsOption {
	return []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"main": cores}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"main": bytes}),
	}
}

// newDaemonSetServer serves DaemonSet default/agent, a day old and running
// container main, governed by policy "p", on twoSizes, with objs beside it.
// Its inputs hold 2 cores over all nodes: 200m on small nodes, 2 cores on
// large ones.
func newDaemonSetServer(t *testing.T, now time.Time, objs ...client.Object) (*Server, *recommendertest.StaticInputs) {
	t.Helper()
	mode := sustainv1alpha1.UpdateModeOnCreate
	policy := &sustainv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	policy.Spec.RightSizing.Update.Types.DaemonSet = &mode
	agent := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "agent", UID: "agent-uid", CreationTimestamp: metav1.NewTime(now.Add(-24 * time.Hour)),
	}}
	agent.Spec.Template.Annotations = map[string]string{sustainv1alpha1.PolicyAnnotation: "p"}
	agent.Spec.Template.Spec.Containers = []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
	}}}
	c := fake.NewClientBuilder().WithScheme(config.Scheme()).WithObjects(append(objs, policy, agent)...).Build()
	inputs := recommendertest.NewStaticInputs().
		Set(agentID, mainUsage(2, 800<<20)...).
		SetForSize(agentID, smallNodes, mainUsage(0.2, 100<<20)...).
		SetForSize(agentID, largeNodes, mainUsage(2, 800<<20)...)
	return &Server{
		Policies: governance.NewPolicyLister(nil), Clock: clocktesting.NewFakePassiveClock(now), K8sClient: c, Logger: testLogger(t),
		PromClient: &fakePromClient{}, Health: memHealthSignals{}, Inputs: inputs, Capacity: twoSizes, Bounds: recommendertest.StaticBounds{},
	}, inputs
}

// agentRecommendation is the WorkloadRecommendation of DaemonSet agent,
// computed by policy "p" at 2 cores over all nodes, holding variants.
func agentRecommendation(variants map[string]sustainv1alpha1.RecommendationVariant) *sustainv1alpha1.WorkloadRecommendation {
	key := wlrcache.Key(agentID)
	return &sustainv1alpha1.WorkloadRecommendation{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Spec:       sustainv1alpha1.WorkloadRecommendationSpec{WorkloadRef: wlrcache.WorkloadRef(agentID), Policy: "p"},
		Status: sustainv1alpha1.WorkloadRecommendationStatus{
			Outcome:    sustainv1alpha1.OutcomeComputed,
			ComputedBy: "p",
			Containers: map[string]sustainv1alpha1.ContainerRecommendation{"main": {CPURequest: ptr.To(resource.MustParse("2"))}},
			Variants:   variants,
		},
	}
}

type detailedRecommendation struct {
	Recommendation struct {
		Containers map[string]simulationContainerResult `json:"containers"`
		Variants   *[]nodeSizeVariant                   `json:"variants"`
	} `json:"recommendation"`
}

func detailOf(t *testing.T, srv *Server, kind, name string) detailedRecommendation {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.handleWorkloadDetail(rec, httptest.NewRequest(http.MethodGet, "/api/workloads/default/"+kind+"/"+name, nil), "default", kind, name)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var got detailedRecommendation
	decodeEnvelopeData(t, rec.Body, &got)
	return got
}

func sizesOf(variants []nodeSizeVariant) []string {
	out := make([]string, len(variants))
	for i, v := range variants {
		out[i] = v.NodeSize
	}
	return out
}

// The detail of a DaemonSet shows, beside its Recommendation over all nodes,
// the variants its WorkloadRecommendation holds, smallest node size first:
// each with how many nodes of the size the cluster has, since when the size
// has been seen, and its values and trace once it is trusted. A size with no
// node left is shown as long as it is stored, and a size the DaemonSet has no
// data for any more as one not trusted yet, without a first-seen time.
func TestHandleWorkloadDetail_ShowsADaemonSetsStoredVariants(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := metav1.NewTime(now.Add(-time.Hour))
	trace := map[string]sustainv1alpha1.ContainerTrace{"main": {CPU: &sustainv1alpha1.ResourceTrace{
		Request: []sustainv1alpha1.TraceStage{{Stage: "percentile", Value: ptr.To(resource.MustParse("200m"))}},
	}}}
	srv, _ := newDaemonSetServer(t, now, agentRecommendation(map[string]sustainv1alpha1.RecommendationVariant{
		largeNodes: {Since: metav1.NewTime(now.Add(-time.Minute)), LastSeen: metav1.NewTime(now)},
		smallNodes: {
			Since: since, LastSeen: metav1.NewTime(now), Trace: trace,
			Containers: map[string]sustainv1alpha1.ContainerRecommendation{"main": {
				CPURequest: ptr.To(resource.MustParse("200m")), MemoryRequest: ptr.To(resource.MustParse("100Mi")), RemoveCPULimit: true,
			}},
		},
		"4c-16Gi":    {Since: since, LastSeen: metav1.NewTime(now.Add(-2 * time.Hour))},
		"128c-512Gi": {LastSeen: metav1.NewTime(now)},
	}))

	got := detailOf(t, srv, "DaemonSet", "agent").Recommendation

	if all := got.Containers["main"]; all.CPURequest != "2" {
		t.Errorf("recommendation over all nodes = %+v, want the stored 2 cores", all)
	}
	if got.Variants == nil || !slices.Equal(sizesOf(*got.Variants), []string{"4c-16Gi", smallNodes, largeNodes, "128c-512Gi"}) {
		t.Fatalf("variants = %+v, want the four stored sizes, smallest first", got.Variants)
	}
	if noData := (*got.Variants)[3]; noData.Trusted || noData.Since != "" || len(noData.Containers) != 0 {
		t.Errorf("128c-512Gi = %+v, want it not trusted, without values or a first-seen time", noData)
	}
	gone, small, large := (*got.Variants)[0], (*got.Variants)[1], (*got.Variants)[2]
	if !small.Trusted || *small.Nodes != 2 || small.Since != since.UTC().Format(time.RFC3339) {
		t.Errorf("small = %+v, want it trusted, on 2 nodes, seen since %v", small, since)
	}
	if c := small.Containers["main"]; c.CPURequest != "200m" || c.MemoryRequest != "100Mi" || !c.CPULimitRemoved {
		t.Errorf("small values = %+v, want its stored 200m and 100Mi, CPU limit removed", c)
	}
	if cpu := small.Trace["main"].CPU; cpu == nil || len(cpu.Request) != 1 || cpu.Request[0].Stage != "percentile" {
		t.Errorf("small trace = %+v, want the variant's own", small.Trace)
	}
	if large.Trusted || *large.Nodes != 1 || len(large.Containers) != 0 || large.Since == "" {
		t.Errorf("large = %+v, want it not trusted yet, on 1 node, without values", large)
	}
	if gone.Trusted || *gone.Nodes != 0 {
		t.Errorf("4c-16Gi = %+v, want it shown with no node left", gone)
	}
}

// An identity that holds no variant, any kind but a DaemonSet or a DaemonSet
// sized over all nodes, has no variants in its detail at all.
func TestHandleWorkloadDetail_HasNoVariantsWithoutStoredOnes(t *testing.T) {
	now := time.Now()
	web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web"}}
	web.Spec.Template.Annotations = map[string]string{sustainv1alpha1.PolicyAnnotation: "p"}
	srv, _ := newDaemonSetServer(t, now, agentRecommendation(nil), web)

	for kind, name := range map[string]string{"DaemonSet": "agent", "Deployment": "web"} {
		rec := httptest.NewRecorder()
		srv.handleWorkloadDetail(rec, httptest.NewRequest(http.MethodGet, "/api/workloads/default/"+kind+"/"+name, nil), "default", kind, name)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"variants"`) {
			t.Errorf("%s %s = %d %s, want a detail without variants", kind, name, rec.Code, rec.Body)
		}
	}
}

// Nodes that cannot be read leave the variants shown, without a node count.
func TestHandleWorkloadDetail_ShowsVariantsWithoutNodeCountWhenNodesCannotBeRead(t *testing.T) {
	now := time.Now()
	srv, _ := newDaemonSetServer(t, now, agentRecommendation(map[string]sustainv1alpha1.RecommendationVariant{
		smallNodes: {Since: metav1.NewTime(now), LastSeen: metav1.NewTime(now)},
	}))
	srv.Capacity = recommendertest.StaticCapacity{Err: errors.New("nodes forbidden")}

	got := detailOf(t, srv, "DaemonSet", "agent").Recommendation

	if got.Variants == nil || len(*got.Variants) != 1 || (*got.Variants)[0].Nodes != nil {
		t.Errorf("variants = %+v, want the stored size without a node count", got.Variants)
	}
}

// A Simulation of a DaemonSet computes, beside its value over all nodes, one
// variant per node size its inputs hold, each from that size's own usage: a
// size its WorkloadRecommendation has seen for recommender.VariantTrustAge is
// trusted, one first seen now is not and has no values.
func TestRunSimulation_ComputesADaemonSetsVariants(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-recommender.VariantTrustAge)
	srv, _ := newDaemonSetServer(t, now, agentRecommendation(map[string]sustainv1alpha1.RecommendationVariant{
		smallNodes: {Since: metav1.NewTime(since), LastSeen: metav1.NewTime(now)},
	}))

	res, err := srv.runSimulation(context.Background(), simulateRequest{Namespace: "default", OwnerKind: "DaemonSet", OwnerName: "agent"})
	if err != nil {
		t.Fatalf("runSimulation: %v", err)
	}

	if all := res.Containers["main"]; all.CPURequest != "2" {
		t.Errorf("over all nodes = %+v, want 2 cores", all)
	}
	if !slices.Equal(sizesOf(res.Variants), []string{smallNodes, largeNodes}) {
		t.Fatalf("variants = %+v, want the small then the large size", res.Variants)
	}
	small, large := res.Variants[0], res.Variants[1]
	if c := small.Containers["main"]; !small.Trusted || c.CPURequest != "200m" || c.MemoryRequest != "100Mi" || c.CPUUsageCores != 0.2 ||
		*small.Nodes != 2 || small.Since != since.UTC().Format(time.RFC3339) {
		t.Errorf("small = %+v, want it trusted at the 200m and 100Mi its own pods use, on 2 nodes, seen since %v", small, since)
	}
	if _, traced := small.Trace["main"]; !traced {
		t.Errorf("small trace = %+v, want how its values were derived", small.Trace)
	}
	if large.Trusted || len(large.Containers) != 0 || len(large.Trace) != 0 || *large.Nodes != 1 || large.Since != now.UTC().Format(time.RFC3339) {
		t.Errorf("large = %+v, want it not trusted, first seen now, on 1 node", large)
	}
}

// A Simulation trusts a size as the controller would under the settings it
// runs with: a size seen for an hour, longer than a workload waits, is not
// trusted under the Policy's default windows, and is under an override whose
// longest window is that hour.
func TestRunSimulation_TrustsASizeForTheSettingsItRunsWith(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for name, tc := range map[string]struct {
		override string
		trusted  bool
	}{
		"the Policy's windows":         {"", false},
		"windows overridden to 1h":     {`{"resourcesConfigs":{"cpu":{"window":"1h"},"memory":{"window":"30m"}}}`, true},
		"one window overridden to 1h":  {`{"resourcesConfigs":{"cpu":{"window":"1h"}}}`, false},
		"windows overridden to 5m":     {`{"resourcesConfigs":{"cpu":{"window":"5m"},"memory":{"window":"5m"}}}`, true},
		"windows overridden above 4h":  {`{"resourcesConfigs":{"cpu":{"window":"6h"},"memory":{"window":"6h"}}}`, false},
		"sized over all nodes instead": {`{"daemonSetSizing":"AllNodes"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := newDaemonSetServer(t, now, agentRecommendation(map[string]sustainv1alpha1.RecommendationVariant{
				smallNodes: {Since: metav1.NewTime(now.Add(-time.Hour)), LastSeen: metav1.NewTime(now)},
			}))
			req := simulateRequest{Namespace: "default", OwnerKind: "DaemonSet", OwnerName: "agent"}
			if tc.override != "" {
				req.Override = json.RawMessage(tc.override)
			}

			res, err := srv.runSimulation(context.Background(), req)
			if err != nil {
				t.Fatalf("runSimulation: %v", err)
			}

			if res.Outcome != sustainv1alpha1.OutcomeComputed {
				t.Errorf("outcome = %q, want the DaemonSet, a day old, Computed over all nodes", res.Outcome)
			}
			trusted := len(res.Variants) > 0 && res.Variants[0].NodeSize == smallNodes && res.Variants[0].Trusted
			if trusted != tc.trusted {
				t.Errorf("small size trusted = %v in %+v, want %v", trusted, res.Variants, tc.trusted)
			}
		})
	}
}

// A Simulation sizing the DaemonSet over all nodes, as its override asks, and
// a Simulation of any other kind, return no variants.
func TestRunSimulation_HasNoVariantsUnlessSizedPerNodeSize(t *testing.T) {
	web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web"}}
	web.Spec.Template.Annotations = map[string]string{sustainv1alpha1.PolicyAnnotation: "p"}
	web.Spec.Template.Spec.Containers = []corev1.Container{{Name: "main"}}
	srv, inputs := newDaemonSetServer(t, time.Now(), web)
	inputs.Set(promclient.WorkloadIdentity{Namespace: "default", OwnerKind: "Deployment", OwnerName: "web"}, mainUsage(0.5, 100<<20)...)

	for name, req := range map[string]simulateRequest{
		"a DaemonSet over all nodes": {Namespace: "default", OwnerKind: "DaemonSet", OwnerName: "agent", Override: json.RawMessage(`{"daemonSetSizing":"AllNodes"}`)},
		"a Deployment":               {Namespace: "default", OwnerKind: "Deployment", OwnerName: "web", Policy: "p"},
	} {
		rec := httptest.NewRecorder()
		body, _ := json.Marshal(req)
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/simulate", strings.NewReader(string(body))))
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"variants"`) {
			t.Errorf("simulation of %s = %d %s, want one without variants", name, rec.Code, rec.Body)
		}
	}
}

// The batch simulation reports a DaemonSet once, at its value over all nodes,
// and asks for no inputs per node size.
func TestBatchSimulate_ReportsADaemonSetOverAllNodes(t *testing.T) {
	srv, inputs := newDaemonSetServer(t, time.Now())

	rec := httptest.NewRecorder()
	srv.handlePolicyBatchSimulate(rec, httptest.NewRequest(http.MethodGet, "/api/policies/p/batch-simulate", nil), "p")

	var resp batchSimulateResponse
	decodeEnvelopeData(t, rec.Body, &resp)
	if len(resp.Workloads) != 1 || resp.Workloads[0].Kind != "DaemonSet" || resp.Workloads[0].Error != "" ||
		resp.Workloads[0].Outcome != sustainv1alpha1.OutcomeComputed {
		t.Fatalf("workloads = %+v, want the DaemonSet once, Computed", resp.Workloads)
	}
	if c := resp.Workloads[0].Containers["main"]; c.CurrentCPU != "4" || c.RecommendedCPU != "2" {
		t.Errorf("main = %+v, want its 4 cores against the 2 over all nodes", c)
	}
	if resp.CPU.SavingsMillis != 2000 {
		t.Errorf("cpu savings = %dm, want the 2 cores between the template and the value over all nodes", resp.CPU.SavingsMillis)
	}
	calls := inputs.Calls()
	if len(calls) != 1 || len(calls[0].Requests) != 1 || calls[0].Requests[0].NodeSizes != 0 {
		t.Errorf("fetched %+v, want one fetch asking for no node size", calls)
	}
}
