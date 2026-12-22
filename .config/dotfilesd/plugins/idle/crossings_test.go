package main

import (
	"testing"
	"time"

	pb "plugins/idle/proto/idle"
)

// newTestService builds a service whose idle clock is fixed at `seconds`.
func newTestService(seconds int64) *service {
	s := newService()
	s.idleFn = func() (int64, error) { return seconds * 1000, nil }
	return s
}

// A subscriber asking for a 300s threshold must be woken when the 300s mark
// passes, not only when logind flips IdleHint. Without the threshold cache, the
// poller would have no reason to wake anyone at 300s and the backlight would
// stay lit forever.
func TestCrossingsFireAtSubscribersThreshold(t *testing.T) {
	s := newTestService(100)
	s.thresholdSeconds = 600

	// The first call primes lastVerdict and always reports a change, which is
	// how a fresh subscriber gets its baseline.
	s.crossings()
	if s.crossings() {
		t.Error("crossings() fired at 100s with no threshold reached")
	}

	// A subscriber wanting 300s, with the timer now past it.
	s.addWatcher(make(chan struct{}), 300)
	s.idleFn = func() (int64, error) { return 300 * 1000, nil }
	if !s.crossings() {
		t.Error("crossings() did not fire at the subscriber's 300s threshold")
	}
	// Idempotent: no repeat notification while nothing changes.
	if s.crossings() {
		t.Error("crossings() fired twice without a state change")
	}
}

func TestFullscreenSuppressesCrossing(t *testing.T) {
	s := newTestService(600)
	s.thresholdSeconds = 300
	s.crossings() // prime

	s.snap.fullscreen = true
	s.crossings() // the transition itself is a change
	if s.crossings() {
		t.Error("a fullscreen window must suppress the idle crossing")
	}

	s.snap.fullscreen = false
	if !s.crossings() {
		t.Error("removing fullscreen must re-fire the crossing")
	}
}

// The X timer is the source of truth; logind must not be able to report "idle"
// and drive the verdict.
func TestVerdictUsesIdleTimer(t *testing.T) {
	s := newTestService(10_000)
	s.thresholdSeconds = 300

	if st, suppressed := s.verdict(300); st != pb.IdleState_IDLE_STATE_IDLE || suppressed {
		t.Errorf("verdict(300) = %v, %v; want IDLE, false", st, suppressed)
	}

	s.idleFn = func() (int64, error) { return 0, nil }
	if st, _ := s.verdict(300); st != pb.IdleState_IDLE_STATE_ACTIVE {
		t.Errorf("verdict(300) at 0s idle = %v; want ACTIVE", st)
	}
}

// An unreadable idle timer must read as 0, never as a long spell: a transient
// failure must not be able to lock the screen or dim the backlight.
func TestIdleTimerFailureFailsSafe(t *testing.T) {
	s := newService()
	s.idleFn = func() (int64, error) { return 0, errTest }

	// logind claims idle — the fallback path would otherwise time out from
	// `since`, which is the bug this guards.
	s.snap.idle = true
	s.snap.since = time.Now().Add(-3600 * time.Second)

	if got := s.idleSeconds(); got > 300 {
		t.Errorf("idleSeconds = %d with a failed X read and idle logind; want ~0", got)
	}
}

func TestSuppressedByFullscreenInVerdict(t *testing.T) {
	s := newTestService(10_000)
	s.snap.fullscreen = true
	st, suppressed := s.verdict(300)
	if st != pb.IdleState_IDLE_STATE_ACTIVE || !suppressed {
		t.Errorf("verdict fullscreen = %v, %v; want ACTIVE, true", st, suppressed)
	}
}

var errTest = errTestType{}

type errTestType struct{}

func (errTestType) Error() string { return "simulated idle-source failure" }
