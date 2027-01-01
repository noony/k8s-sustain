package dashboard

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/config"
	"github.com/noony/k8s-sustain/internal/governance"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// memHealthSignals is the in-memory HealthSignals adapter: identity health as
// a plain map, so tests state signals instead of PromQL.
type memHealthSignals map[promclient.WorkloadIdentity]identityHealth

func (m memHealthSignals) forIdentities(_ context.Context, ids []promclient.WorkloadIdentity) (map[promclient.WorkloadIdentity]identityHealth, error) {
	out := map[promclient.WorkloadIdentity]identityHealth{}
	for _, id := range ids {
		if h, ok := m[id]; ok {
			out[id] = h
		}
	}
	return out, nil
}

func identity(ns, kind, name string) promclient.WorkloadIdentity {
	return promclient.WorkloadIdentity{Namespace: ns, OwnerKind: kind, OwnerName: name}
}

func TestRiskStateOfPrecedence(t *testing.T) {
	blocked := &blockedSignal{Reason: "patch", Attempts: 2}
	cases := []struct {
		name string
		h    identityHealth
		want riskState
	}{
		{"no signal", identityHealth{}, riskSafe},
		{"pods all on the recommendation", identityHealth{TotalPods: 3}, riskSafe},
		{"stale pods", identityHealth{StalePods: 1}, riskDrifted},
		{"OOM", identityHealth{OOM24h: 1}, riskAtRisk},
		{"blocked", identityHealth{Blocked: blocked}, riskBlocked},
		{"OOM over stale pods", identityHealth{OOM24h: 1, StalePods: 2}, riskAtRisk},
		{"blocked over stale pods", identityHealth{Blocked: blocked, StalePods: 2}, riskBlocked},
		{"blocked over OOM", identityHealth{Blocked: blocked, OOM24h: 3}, riskBlocked},
		{"blocked over OOM and stale pods", identityHealth{Blocked: blocked, OOM24h: 3, StalePods: 2}, riskBlocked},
		{"conflicted", identityHealth{Conflicted: true}, riskConflicted},
		{"conflicted over everything", identityHealth{Conflicted: true, Blocked: blocked, OOM24h: 3, StalePods: 2}, riskConflicted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := riskStateOf(tc.h); got != tc.want {
				t.Errorf("riskStateOf(%+v) = %q, want %q", tc.h, got, tc.want)
			}
		})
	}
}

// stubSignalQuerier answers each query by the first metric name it contains,
// standing in for Prometheus's aggregation output.
type stubSignalQuerier struct {
	byMetric map[string]map[string]float64
	failing  string
}

func (s stubSignalQuerier) QueryByLabels(_ context.Context, query string, _ ...string) (map[string]float64, error) {
	if s.failing != "" && strings.Contains(query, s.failing) {
		return nil, errors.New("prometheus unavailable")
	}
	for metric, v := range s.byMetric {
		if strings.Contains(query, metric+"{") || strings.Contains(query, metric+")") || strings.Contains(query, metric+" ") {
			return v, nil
		}
	}
	return map[string]float64{}, nil
}

func TestPrometheusHealthSignalsFoldsSignalsPerIdentity(t *testing.T) {
	api, web := identity("prod", "Deployment", "api"), identity("prod", "Deployment", "web")
	q := stubSignalQuerier{byMetric: map[string]map[string]float64{
		promclient.MetricWorkloadOOM24h:        {"prod|Deployment|web": 2, "prod|Deployment|api": 0},
		promclient.MetricWorkloadStalePods:     {"prod|Deployment|api": 2},
		promclient.MetricWorkloadPods:          {"prod|Deployment|api": 5},
		promclient.MetricWorkloadWithheldPods:  {"prod|Deployment|api|quota": 2, "prod|Deployment|api|last-ready": 1},
		promclient.MetricWorkloadRetryState:    {"prod|Deployment|api|patch": 1},
		promclient.MetricWorkloadRetryAttempts: {"prod|Deployment|api": 4, "prod|Deployment|web": 9},
		promclient.MetricAutoscalerPresent:     {"prod|Deployment|api": 1},
	}}

	got, err := NewPrometheusHealthSignals(q).forIdentities(context.Background(), []promclient.WorkloadIdentity{api, web})
	if err != nil {
		t.Fatal(err)
	}
	a := got[api]
	if a.StalePods != 2 || a.TotalPods != 5 || a.OOM24h != 0 {
		t.Errorf("api pods = %+v, want stale 2 of 5, no OOM", a)
	}
	if want := map[string]int{"quota": 2, "last-ready": 1}; !maps.Equal(a.Withheld, want) {
		t.Errorf("api withheld = %v, want %v", a.Withheld, want)
	}
	if a.Blocked == nil || a.Blocked.Reason != "patch" || a.Blocked.Attempts != 4 {
		t.Errorf("api blocked = %+v, want patch after 4 attempts", a.Blocked)
	}
	if !a.AutoscalerPresent {
		t.Error("api autoscaler absent, want present")
	}
	w := got[web]
	if w.OOM24h != 2 || w.Blocked != nil || w.AutoscalerPresent {
		t.Errorf("web = %+v, want 2 OOMs, not blocked despite a retry counter, no autoscaler", w)
	}
}

func TestPrometheusHealthSignalsReturnsWhatItCouldRead(t *testing.T) {
	api := identity("prod", "Deployment", "api")
	q := stubSignalQuerier{
		byMetric: map[string]map[string]float64{promclient.MetricWorkloadStalePods: {"prod|Deployment|api": 1}},
		failing:  promclient.MetricWorkloadOOM24h,
	}
	got, err := NewPrometheusHealthSignals(q).forIdentities(context.Background(), []promclient.WorkloadIdentity{api})
	if err == nil {
		t.Error("a failed query must surface as an error")
	}
	if got[api].StalePods != 1 {
		t.Errorf("signals that were read must survive a failed query, got %+v", got[api])
	}
}

func ownerNameGroupServer(t *testing.T, health memHealthSignals) *Server {
	t.Helper()
	policy := &sustainv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	policy.Spec.RightSizing.Update.Types.Deployment = ptrMode(sustainv1alpha1.UpdateModeOngoing)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	objs := []client.Object{
		policy,
		deploymentWithOwnerName("prod", "api-blue", "api", base),
		deploymentWithOwnerName("prod", "api-green", "api", base.Add(time.Hour)),
		deploymentWithOwnerName("prod", "web-blue", "web", base),
		deploymentWithOwnerName("prod", "web-green", "web", base.Add(time.Hour)),
	}
	c := fake.NewClientBuilder().WithScheme(config.Scheme()).WithObjects(objs...).Build()
	return &Server{Policies: governance.NewPolicyLister(nil), Clock: clock.RealClock{}, K8sClient: c, Logger: testLogger(t), PromClient: &fakePromClient{}, Health: health}
}

// Owner-name groups are listed under their identity, so their health must be
// read by the identity too; keyed by a member name it never showed.
func TestOwnerNameGroupShowsBlockedAndDrifted(t *testing.T) {
	srv := ownerNameGroupServer(t, memHealthSignals{
		identity("prod", "Deployment", "api"): {Blocked: &blockedSignal{Reason: "patch", Attempts: 3}, StalePods: 1, TotalPods: 4},
		identity("prod", "Deployment", "web"): {StalePods: 2, TotalPods: 2, Withheld: map[string]int{"quota": 2}},
	})
	want := map[string]riskState{"api": riskBlocked, "web": riskDrifted}

	for _, path := range []string{"/api/workloads", "/api/policies/p/workloads"} {
		rec := httptest.NewRecorder()
		if path == "/api/workloads" {
			srv.handleAllWorkloads(rec, httptest.NewRequest(http.MethodGet, path, nil))
		} else {
			srv.handlePolicyWorkloads(rec, httptest.NewRequest(http.MethodGet, path, nil), "p")
		}
		var resp struct {
			Items []struct {
				Name      string         `json:"name"`
				RiskState riskState      `json:"riskState"`
				StalePods int            `json:"stalePods"`
				Withheld  map[string]int `json:"withheld"`
			} `json:"items"`
		}
		decodeEnvelopeData(t, rec.Body, &resp)
		if len(resp.Items) != 2 {
			t.Fatalf("%s: got %d rows, want one per identity", path, len(resp.Items))
		}
		for _, row := range resp.Items {
			if row.RiskState != want[row.Name] {
				t.Errorf("%s: %s riskState = %q, want %q", path, row.Name, row.RiskState, want[row.Name])
			}
			if n := row.Withheld["quota"]; (n == 2) != (row.Name == "web") {
				t.Errorf("%s: %s withheld = %v, want 2 for the quota on web alone", path, row.Name, row.Withheld)
			}
		}
	}

	for name, state := range want {
		rec := httptest.NewRecorder()
		srv.handleWorkloadDetail(rec, httptest.NewRequest(http.MethodGet, "/api/workloads/prod/Deployment/"+name, nil),
			"prod", "Deployment", name)
		var got struct {
			RiskState riskState      `json:"riskState"`
			StalePods int            `json:"stalePods"`
			TotalPods int            `json:"totalPods"`
			Withheld  map[string]int `json:"withheld"`
			Blocked   *struct {
				Reason   string `json:"reason"`
				Attempts int    `json:"attempts"`
			} `json:"blocked"`
		}
		decodeEnvelopeData(t, rec.Body, &got)
		if got.RiskState != state {
			t.Errorf("detail %s riskState = %q, want %q", name, got.RiskState, state)
		}
		if n := got.Withheld["quota"]; (n == 2) != (name == "web") {
			t.Errorf("detail %s withheld = %v, want 2 for the quota on web alone", name, got.Withheld)
		}
		if state == riskBlocked && (got.Blocked == nil || got.Blocked.Reason != "patch" || got.Blocked.Attempts != 3) {
			t.Errorf("detail %s blocked = %+v, want patch after 3 attempts", name, got.Blocked)
		}
	}
}
