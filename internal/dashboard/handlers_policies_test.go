package dashboard

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newTestServerWithPolicy(t *testing.T, name string) *Server {
	t.Helper()
	p := &sustainv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c := fake.NewClientBuilder().WithScheme(config.Scheme()).WithObjects(p).Build()
	return &Server{K8sClient: c, Clock: clock.RealClock{}, Logger: testLogger(t)}
}

func TestHandlePoliciesIncludesEffectiveness(t *testing.T) {
	srv := newTestServerWithPolicy(t, "p")
	srv.PromClient = &fakePromClient{
		byLabel: map[string]map[string]float64{
			"k8s_sustain_policy_workload_count":       {"p": 5},
			"k8s_sustain:policy_cpu_savings_cores":    {"p": 1.2},
			"k8s_sustain:policy_memory_savings_bytes": {"p": 2_000_000_000},
			"k8s_sustain_policy_blocked_count":        {"p": 1},
		},
	}
	rec := httptest.NewRecorder()
	srv.handlePolicies(rec, httptest.NewRequest(http.MethodGet, "/api/policies", nil))
	var got []map[string]any
	decodeEnvelopeData(t, rec.Body, &got)
	if len(got) != 1 || got[0]["cpuSavingsCores"] != 1.2 {
		t.Fatalf("unexpected: %+v", got)
	}
	if got[0]["blockedCount"] != 1.0 {
		t.Errorf("blockedCount = %v, want 1", got[0]["blockedCount"])
	}
}

func TestHandlePolicyDetailIncludesEffectivenessSeries(t *testing.T) {
	srv := newTestServerWithPolicy(t, "p")
	srv.PromClient = &fakePromClient{}
	rec := httptest.NewRecorder()
	srv.handlePolicyDetail(rec, httptest.NewRequest(http.MethodGet, "/api/policies/p", nil), "p")
	var got map[string]any
	decodeEnvelopeData(t, rec.Body, &got)
	if _, ok := got["effectivenessSeries"]; !ok {
		t.Fatal("expected effectivenessSeries in payload")
	}
}

// The detail says what the Policy's windows allow now, by the server's clock,
// and when that changes, on the clock of their time zone.
func TestHandlePolicyDetailMaintenance(t *testing.T) {
	night := []sustainv1alpha1.MaintenanceWindow{
		{Start: "22:00", Duration: "8h"},
		{Start: "06:00", Duration: "12h", Allow: sustainv1alpha1.MaintenanceAllowIncreaseInPlace},
	}
	for name, tc := range map[string]struct {
		set  *sustainv1alpha1.Maintenance
		want map[string]any
	}{
		"no window": {nil, nil},
		"restricted": {
			&sustainv1alpha1.Maintenance{TimeZone: "Europe/Paris", Windows: night},
			map[string]any{"allowed": "IncreaseInPlace", "changesAt": "2027-01-04T18:00:00+01:00", "changesTo": "Nothing", "timeZone": "Europe/Paris"},
		},
		"never changing": {
			&sustainv1alpha1.Maintenance{Windows: []sustainv1alpha1.MaintenanceWindow{{Start: "00:00", Duration: "24h"}}},
			map[string]any{"allowed": "Everything", "timeZone": "UTC"},
		},
		"unknown zone": {
			&sustainv1alpha1.Maintenance{TimeZone: "Europe/Atlantis", Windows: night},
			map[string]any{"allowed": "Nothing", "timeZone": "Europe/Atlantis", "error": `maintenance time zone "Europe/Atlantis": unknown time zone Europe/Atlantis`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := &sustainv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
			p.Spec.RightSizing.Update.Maintenance = tc.set
			srv := &Server{
				K8sClient:  fake.NewClientBuilder().WithScheme(config.Scheme()).WithObjects(p).Build(),
				Clock:      clocktesting.NewFakeClock(time.Date(2027, 1, 4, 11, 0, 0, 0, time.UTC)),
				Logger:     testLogger(t),
				PromClient: &fakePromClient{},
			}
			rec := httptest.NewRecorder()
			srv.handlePolicyDetail(rec, httptest.NewRequest(http.MethodGet, "/api/policies/p", nil), "p")
			var got struct {
				Maintenance map[string]any `json:"maintenance"`
			}
			decodeEnvelopeData(t, rec.Body, &got)
			if !reflect.DeepEqual(got.Maintenance, tc.want) {
				t.Errorf("maintenance = %v, want %v", got.Maintenance, tc.want)
			}
		})
	}
}

// TestHandlePolicyDetailAbsoluteRange verifies that ?from=&to= epoch seconds are
// forwarded to QueryRange as an absolute TimeRange.
func TestHandlePolicyDetailAbsoluteRange(t *testing.T) {
	const wantFrom = int64(1718000000)
	const wantTo = int64(1718003600)

	fp := &fakePromClient{}
	srv := newTestServerWithPolicy(t, "p")
	srv.PromClient = fp
	rec := httptest.NewRecorder()
	srv.handlePolicyDetail(rec, httptest.NewRequest(http.MethodGet, "/api/policies/p?from=1718000000&to=1718003600", nil), "p")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body=%s", rec.Code, rec.Body.String())
	}
	if fp.capturedRange.Start.Unix() != wantFrom {
		t.Errorf("Start.Unix() = %d, want %d", fp.capturedRange.Start.Unix(), wantFrom)
	}
	if fp.capturedRange.End.Unix() != wantTo {
		t.Errorf("End.Unix() = %d, want %d", fp.capturedRange.End.Unix(), wantTo)
	}
}
