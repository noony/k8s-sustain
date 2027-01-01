package dashboard

import (
	"context"

	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// identityHealth is one identity's health signals. The zero value is an
// identity with no signal at all.
type identityHealth struct {
	// Conflicted comes from the inventory (set by board), never from
	// HealthSignals: no Policy governs a Conflicted identity, so no controller
	// series exists for it.
	Conflicted bool
	OOM24h     int
	Blocked    *blockedSignal
	StalePods  int
	TotalPods  int
	// Withheld counts the pods with a change the controller chose not to
	// make, by reason.
	Withheld map[string]int
	// AutoscalerPresent is whether an autoscaler shapes the identity's
	// recommendation. The coordination factors it applied are read from the
	// stored trace instead (coordinationFactorsOf).
	AutoscalerPresent bool
}

type blockedSignal struct {
	// Reason is the reconcile step that failed: prometheus, patch or resize.
	Reason   string
	Attempts int
}

// HealthSignals is the port the board reads identity health through, so every
// view shares one source and one classification (riskStateOf).
type HealthSignals interface {
	// forIdentities returns the health of each of ids that has any signal; an
	// identity missing from the result has none. A non-nil error comes with
	// whatever could still be read.
	forIdentities(ctx context.Context, ids []promclient.WorkloadIdentity) (map[promclient.WorkloadIdentity]identityHealth, error)
}

// riskState is an identity's Risk state, the single most actionable
// condition the dashboard shows for it.
type riskState string

const (
	riskSafe       riskState = "safe"
	riskDrifted    riskState = "drifted"
	riskAtRisk     riskState = "at-risk"
	riskBlocked    riskState = "blocked"
	riskConflicted riskState = "conflicted"
)

var riskStates = []string{string(riskSafe), string(riskDrifted), string(riskAtRisk), string(riskBlocked), string(riskConflicted)}

// riskStateOf classifies one identity in the glossary's precedence:
// Conflicted, then Blocked, then At risk (an OOM kill in the last 24h), then
// Drifted (stale pods), else Safe.
func riskStateOf(h identityHealth) riskState {
	switch {
	case h.Conflicted:
		return riskConflicted
	case h.Blocked != nil:
		return riskBlocked
	case h.OOM24h > 0:
		return riskAtRisk
	case h.StalePods > 0:
		return riskDrifted
	default:
		return riskSafe
	}
}
