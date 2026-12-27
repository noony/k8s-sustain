package surgewatch

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain catches a watcher still asking after its context ended.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m, goleak.IgnoreCurrent())
}
