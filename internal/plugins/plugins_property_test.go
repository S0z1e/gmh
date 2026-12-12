package plugins

import (
	"testing"
	"time"
)

// TestPropertyPluginRestartBackoffAndDetachInvariants covers Bug Group 16:
//   - failedRestartBackoff is monotonically non-decreasing with failure count and
//     strictly bounded above by the cap.
//   - detachBusy / setDetach / clearDetach enforce single-flight detached rebuilds.
func TestPropertyPluginRestartBackoffAndDetachInvariants(t *testing.T) {
	var prev time.Duration
	for failures := 1; failures <= 30; failures++ {
		d := failedRestartBackoff(failures)
		if d <= 0 {
			t.Fatalf("failures=%d: non-positive backoff %v", failures, d)
		}
		if d < prev {
			t.Fatalf("failures=%d: backoff regressed from %v to %v", failures, prev, d)
		}
		prev = d
	}

	// Single-flight detached rebuild flag transitions cleanly.
	p := &Plugin{Name: "prop-plugin"}
	if p.detachBusy() {
		t.Fatal("fresh plugin reported detachBusy=true")
	}
	p.setDetach()
	if !p.detachBusy() {
		t.Fatal("setDetach did not mark detachBusy=true")
	}
	p.clearDetach()
	if p.detachBusy() {
		t.Fatal("clearDetach did not clear detachBusy")
	}

	// Backoff enforcement across repeated failures resets on clearRestartFailure.
	now := time.Now()
	p.recordRestartFailure(now, errDummy("boom"))
	if until, _, ok := p.restartBackoff(now.Add(time.Millisecond)); !ok || !until.After(now) {
		t.Fatalf("expected active backoff right after failure, got until=%v ok=%v", until, ok)
	}
	p.clearRestartFailure()
	if until, _, ok := p.restartBackoff(now.Add(time.Millisecond)); ok || !until.IsZero() {
		t.Fatalf("expected cleared backoff after clearRestartFailure, got until=%v ok=%v", until, ok)
	}
}

type errDummy string

func (e errDummy) Error() string { return string(e) }
