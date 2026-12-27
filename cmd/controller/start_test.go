package controller

import (
	"testing"

	"github.com/noony/k8s-sustain/internal/config"
)

// The surge watcher runs only where a hurried pass resizes pods in place:
// not when turned off, not under recommend-only, not on a cluster without
// in-place resize.
func TestSurgeTriggerOff(t *testing.T) {
	on := config.ControllerConfig{SurgeTrigger: true}
	recommendOnly := on
	recommendOnly.RecommendOnly = true
	for _, tc := range []struct {
		name    string
		cfg     config.ControllerConfig
		inPlace bool
		started bool
	}{
		{"on, with in-place resize", on, true, true},
		{"turned off", config.ControllerConfig{}, true, false},
		{"recommend-only", recommendOnly, true, false},
		{"no in-place resize", on, false, false},
	} {
		if reason := surgeTriggerOff(tc.cfg, tc.inPlace); (reason == "") != tc.started {
			t.Errorf("%s: reason %q, want started = %v", tc.name, reason, tc.started)
		}
	}
}
