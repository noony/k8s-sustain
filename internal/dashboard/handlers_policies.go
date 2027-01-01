package dashboard

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/maintenance"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

type policyListItem struct {
	Name            string                      `json:"name"`
	Namespaces      []string                    `json:"namespaces"`
	Update          sustainv1alpha1.UpdateTypes `json:"update"`
	Conditions      []conditionSummary          `json:"conditions"`
	CreatedAt       string                      `json:"createdAt"`
	WorkloadCount   int                         `json:"workloadCount"`
	CPUSavingsCores float64                     `json:"cpuSavingsCores"`
	MemSavingsBytes float64                     `json:"memSavingsBytes"`
	BlockedCount    int                         `json:"blockedCount"`
}

type conditionSummary struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type policyDetail struct {
	policyListItem
	// Maintenance is absent for a Policy that sets no window.
	Maintenance *maintenanceStatus         `json:"maintenance,omitempty"`
	Spec        sustainv1alpha1.PolicySpec `json:"spec"`
}

// maintenanceStatus is how far a Policy's maintenance windows let the
// controller disturb a running pod.
type maintenanceStatus struct {
	// Allowed is what they allow now: Nothing, or a window's allow value.
	Allowed string `json:"allowed"`
	// ChangesAt is when that changes, on the wall clock of TimeZone, and
	// ChangesTo to what. Both are empty when it never does.
	ChangesAt string `json:"changesAt,omitempty"`
	ChangesTo string `json:"changesTo,omitempty"`
	TimeZone  string `json:"timeZone"`
	// Error is why the windows cannot be read; nothing is allowed then.
	Error string `json:"error,omitempty"`
}

func maintenanceStatusOf(m *sustainv1alpha1.Maintenance, now time.Time) *maintenanceStatus {
	windows, err := maintenance.Of(m)
	if !windows.Restricted() {
		return nil
	}
	out := &maintenanceStatus{Allowed: windows.At(now).String(), TimeZone: windows.Zone().String()}
	if err != nil {
		out.TimeZone, out.Error = m.TimeZone, err.Error()
	}
	if at, to, ok := windows.Next(now); ok {
		out.ChangesAt, out.ChangesTo = at.Format(time.RFC3339), to.String()
	}
	return out
}

// policyRollups holds the four per-policy gauge maps the list/detail handlers
// both need. Keyed by policy name.
type policyRollups struct {
	workloadCount   map[string]float64
	cpuSavingsCores map[string]float64
	memSavingsBytes map[string]float64
	blockedCount    map[string]float64
}

func (s *Server) fetchPolicyRollups(ctx context.Context) policyRollups {
	wl, _ := s.PromClient.QueryByLabel(ctx, promclient.MetricPolicyWorkloadCount, "policy")
	cpu, _ := s.PromClient.QueryByLabel(ctx, promclient.MetricPolicyCPUSavingsCores, "policy")
	mem, _ := s.PromClient.QueryByLabel(ctx, promclient.MetricPolicyMemorySavingsBytes, "policy")
	blocked, _ := s.PromClient.QueryByLabel(ctx, promclient.MetricPolicyBlockedCount, "policy")
	return policyRollups{workloadCount: wl, cpuSavingsCores: cpu, memSavingsBytes: mem, blockedCount: blocked}
}

func policyListItemFor(p sustainv1alpha1.Policy, rollups policyRollups) policyListItem {
	return policyListItem{
		Name:            p.Name,
		Namespaces:      p.Spec.Selector.Namespaces,
		Update:          p.Spec.RightSizing.Update.Types,
		Conditions:      conditionSummariesFor(p),
		CreatedAt:       p.CreationTimestamp.Format("2006-01-02T15:04:05Z"),
		WorkloadCount:   int(rollups.workloadCount[p.Name]),
		CPUSavingsCores: rollups.cpuSavingsCores[p.Name],
		MemSavingsBytes: rollups.memSavingsBytes[p.Name],
		BlockedCount:    int(rollups.blockedCount[p.Name]),
	}
}

func conditionSummariesFor(p sustainv1alpha1.Policy) []conditionSummary {
	out := make([]conditionSummary, 0, len(p.Status.Conditions))
	for _, c := range p.Status.Conditions {
		out = append(out, conditionSummary{
			Type:    c.Type,
			Status:  string(c.Status),
			Reason:  c.Reason,
			Message: c.Message,
		})
	}
	return out
}

func (s *Server) handlePolicies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	ctx := r.Context()
	var list sustainv1alpha1.PolicyList
	if err := s.K8sClient.List(ctx, &list); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("listing policies: %s", err))
		return
	}

	rollups := s.fetchPolicyRollups(ctx)

	items := make([]policyListItem, 0, len(list.Items))
	for _, p := range list.Items {
		items = append(items, policyListItemFor(p, rollups))
	}
	w.Header().Set("Cache-Control", "public, max-age=30")
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handlePolicyDetail(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	policy := &sustainv1alpha1.Policy{}
	if err := s.K8sClient.Get(ctx, client.ObjectKey{Name: name}, policy); err != nil {
		writeK8sGetError(w, err, fmt.Sprintf("policy %q: %v", name, err))
		return
	}

	q := r.URL.Query()
	tr, perr := parseTimeRange(q, "30d", time.Now())
	if perr != nil {
		writeFieldError(w, http.StatusBadRequest, perr.Msg, perr.Field)
		return
	}
	step, perr := parseStepParam(q, time.Hour)
	if perr != nil {
		writeFieldError(w, http.StatusBadRequest, perr.Msg, perr.Field)
		return
	}
	cpuSeries, _ := s.PromClient.QueryRange(ctx, fmt.Sprintf(`%s{policy=%q}`, promclient.MetricPolicyCPUSavingsCores, name), tr, step)
	memSeries, _ := s.PromClient.QueryRange(ctx, fmt.Sprintf(`%s{policy=%q}`, promclient.MetricPolicyMemorySavingsBytes, name), tr, step)
	if cpuSeries == nil {
		cpuSeries = []promclient.TimeValue{}
	}
	if memSeries == nil {
		memSeries = []promclient.TimeValue{}
	}

	rollups := s.fetchPolicyRollups(ctx)

	writeJSON(w, http.StatusOK, struct {
		policyDetail
		EffectivenessSeries map[string][]promclient.TimeValue `json:"effectivenessSeries"`
	}{
		policyDetail: policyDetail{
			policyListItem: policyListItemFor(*policy, rollups),
			Maintenance:    maintenanceStatusOf(policy.Spec.RightSizing.Update.Maintenance, s.Clock.Now()),
			Spec:           policy.Spec,
		},
		EffectivenessSeries: map[string][]promclient.TimeValue{"cpu": cpuSeries, "memory": memSeries},
	})
}
