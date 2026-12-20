package selfmonitor

import (
	"strings"
	"testing"
	"time"

	"memory_pilot/internal/clock"
	"memory_pilot/internal/config"
)

// ST-19: degradation is monotone — budgets only shrink.
func TestST19MonotoneDegradation(t *testing.T) {
	m := New(clock.NewFake(time.Unix(0, 0)), config.DefaultsForTests())
	m.Degrade("reduced")
	if m.Budget().Detail != "reduced" || m.Budget().SampleEvery != 10*time.Second {
		t.Fatalf("reduced not applied: %+v", m.Budget())
	}
	m.Degrade("full") // attempt to grow — must be ignored
	if m.Budget().Detail != "reduced" {
		t.Errorf("budget grew (SI-6 violation): %+v", m.Budget())
	}
	m.Degrade("minimal")
	if m.Budget().Detail != "minimal" || m.Budget().SampleEvery != 20*time.Second {
		t.Errorf("minimal not applied: %+v", m.Budget())
	}
	m.Degrade("reduced") // cannot go back up
	if m.Budget().Detail != "minimal" {
		t.Errorf("de-escalation of budget allowed")
	}
}

// ST-20: hard-limit exit signals unhealthy at RSS > 400MB.
func TestST20HardLimitExit(t *testing.T) {
	m := New(clock.NewFake(time.Unix(0, 0)), config.DefaultsForTests())
	m.SetHealthy(true)
	m.snap.rssBytes.Store(401 << 20)
	s := m.ObserveAndMaybeDegrade()
	if m.Healthy() {
		t.Errorf("RSS>400MB must mark unhealthy (self-protective exit)")
	}
	_ = s
	if m.ErrOverBudget() == "" {
		t.Errorf("over-budget reason missing")
	}
}

// SI-7 / failure-recovery §2 step 5: exit 10 requires overBudgetChecks
// consecutive over-budget samples, not a single spike.
func TestSelfExitRequiresConsecutiveBreaches(t *testing.T) {
	m := New(clock.NewFake(time.Unix(0, 0)), config.DefaultsForTests())
	over := func() { m.snap.rssBytes.Store(401 << 20); m.ObserveAndMaybeDegrade() }

	// Below the threshold: no exit reason, even though each sample breaches.
	for i := 0; i < overBudgetChecks-1; i++ {
		over()
		if r := m.SelfExitReason(); r != "" {
			t.Fatalf("exit reason after %d breaches: %q", i+1, r)
		}
	}
	// Third consecutive breach trips the exit.
	over()
	if r := m.SelfExitReason(); r == "" {
		t.Fatal("no exit reason after 3 consecutive breaches")
	}
}

// The hard cap keys on max(RSS, phys_footprint), so the exit reason must
// name the measurement that actually tripped it. 2026-12-20: the daemon
// exited three times reporting "own RSS > 400MB" while status showed ~14 MB
// RSS — the breach was on phys_footprint and the message never said so.
func TestSelfExitReasonNamesTheTrippingMeasurement(t *testing.T) {
	// Footprint-driven breach: RSS small, footprint over the cap.
	m := New(clock.NewFake(time.Unix(0, 0)), config.DefaultsForTests())
	m.snap.rssBytes.Store(14 << 20)
	m.snap.footprintBytes.Store(450 << 20)
	for i := 0; i < overBudgetChecks; i++ {
		m.ObserveAndMaybeDegrade()
	}
	r := m.SelfExitReason()
	if r == "" {
		t.Fatal("footprint breach did not trip the exit")
	}
	if !strings.Contains(r, "phys_footprint") {
		t.Errorf("footprint-driven breach must name phys_footprint, got: %q", r)
	}
	if strings.Contains(r, "own RSS > ") {
		t.Errorf("footprint-driven breach must not blame RSS, got: %q", r)
	}

	// RSS-driven breach: both over the cap, RSS is the larger source.
	m2 := New(clock.NewFake(time.Unix(0, 0)), config.DefaultsForTests())
	m2.snap.rssBytes.Store(450 << 20)
	m2.snap.footprintBytes.Store(420 << 20)
	for i := 0; i < overBudgetChecks; i++ {
		m2.ObserveAndMaybeDegrade()
	}
	r2 := m2.SelfExitReason()
	if r2 == "" {
		t.Fatal("RSS breach did not trip the exit")
	}
	if !strings.Contains(r2, "own RSS > ") {
		t.Errorf("RSS-driven breach must name RSS, got: %q", r2)
	}
}

// A single spike below the consecutive threshold must not trigger exit, and
// the streak must reset on an under-budget sample.
func TestSelfExitStreakResets(t *testing.T) {
	m := New(clock.NewFake(time.Unix(0, 0)), config.DefaultsForTests())
	setRSS := func(mb int) { m.snap.rssBytes.Store(int64(mb) << 20); m.ObserveAndMaybeDegrade() }

	setRSS(401)
	setRSS(401)
	setRSS(100) // dip below the hard limit — streak resets
	setRSS(401)
	setRSS(401)
	if r := m.SelfExitReason(); r != "" {
		t.Fatalf("exit after interrupted streak: %q", r)
	}
	setRSS(401) // now genuinely 3 consecutive
	if r := m.SelfExitReason(); r == "" {
		t.Fatal("no exit reason after 3 consecutive breaches")
	}
}

// Healthy() must reflect the over-budget condition and recover on its own,
// and a latched fault via SetHealthy(false) must survive under-budget ticks.
func TestHealthySemantics(t *testing.T) {
	m := New(clock.NewFake(time.Unix(0, 0)), config.DefaultsForTests())
	if !m.Healthy() {
		t.Fatal("new monitor should start healthy")
	}
	m.snap.rssBytes.Store(401 << 20)
	m.ObserveAndMaybeDegrade()
	if m.Healthy() {
		t.Error("over-budget sample must close the gate")
	}
	m.snap.rssBytes.Store(100 << 20)
	m.ObserveAndMaybeDegrade()
	if !m.Healthy() {
		t.Error("gate must reopen once RSS is back under budget")
	}
	// A latched fault is not cleared by the monitor's own observations.
	m.SetHealthy(false)
	m.ObserveAndMaybeDegrade()
	if m.Healthy() {
		t.Error("SetHealthy(false) fault must persist across observations")
	}
	m.SetHealthy(true)
	if !m.Healthy() {
		t.Error("SetHealthy(true) must clear the fault")
	}
}

// SI-4: an unreadable self-RSS is missing evidence, not a calm zero. Failed
// reads must neither reset the over-budget streak nor report a verdict, and
// enough consecutive failures trigger the same self-exit.
func TestSelfExitOnUnreadableRSS(t *testing.T) {
	m := New(clock.NewFake(time.Unix(0, 0)), config.DefaultsForTests())
	m.snap.rssBytes.Store(401 << 20)
	m.snap.rssOK.Store(true)
	m.ObserveAndMaybeDegrade() // one genuine breach: streak = 1

	unreadable := func() {
		m.snap.rssOK.Store(false)
		m.ObserveAndMaybeDegrade()
	}
	for i := 0; i < overBudgetChecks; i++ {
		unreadable()
	}
	// The breach streak must have been left alone (still 1, not reset, not
	// extended by phantom reads) — but the failure streak trips the exit.
	if r := m.SelfExitReason(); r == "" {
		t.Fatal("no exit reason after consecutive unreadable samples")
	}
	// A successful under-budget read clears the failure streak.
	m.snap.rssOK.Store(true)
	m.snap.rssBytes.Store(100 << 20)
	m.ObserveAndMaybeDegrade()
	if r := m.SelfExitReason(); r != "" {
		t.Fatalf("exit reason persisted after readable under-budget sample: %q", r)
	}
}
