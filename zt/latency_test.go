package zt

import (
	"testing"
	"time"
)

// A router connection that has stopped answering is closed by the latency probe
// after at most one interval and one timeout. Dials stay on it until then.
func TestSilentRouterIsDroppedQuickly(t *testing.T) {
	if d := LatencyCheckInterval + LatencyCheckTimeout; d > 5*time.Second {
		t.Fatalf("a silent router is held for %v, want at most 5s", d)
	}
}
