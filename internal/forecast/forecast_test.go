package forecast

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

// TTE guard rails: d<=0 ⇒ 0; v<=0 ⇒ ∞(-1); negative discriminant ⇒ ∞;
// conjugate form for a<0; unphysical projection rejected.
func TestTTEGuardRails(t *testing.T) {
	if got := tte(10, 1, 0); got != 0 {
		t.Errorf("d<=0 must be 0, got %v", got)
	}
	if got := tte(-5, 1, 100); got != -1 {
		t.Errorf("v<=0 must be none, got %v", got)
	}
	if got := tte(10, -10, 100); got != -1 {
		t.Errorf("strong deceleration must be none, got %v", got)
	}
	// linear: t = d/v
	if got := tte(10, 0, 100); math.Abs(got-10) > 1e-9 {
		t.Errorf("linear tte got %v", got)
	}
	// a>0: t=(-v+sqrt(v²+2ad))/a = (-10+sqrt(100+400))/1 ≈ 12.36
	if got := tte(10, 1, 200); math.Abs(got-12.36068) > 1e-4 {
		t.Errorf("quadratic tte got %v", got)
	}
	// a<0 near-cancellation must not lose precision: v=1e-3, a=-1e-9, d=1e-3
	got := tte(1e-3, -1e-9, 1e-3)
	if got <= 0 || math.IsNaN(got) {
		t.Errorf("conjugate form failed: %v", got)
	}
}

// Conformal fail-safe: after warmup with all-worst scores, k>n ⇒ lo=0.
func TestConformalFailSafe(t *testing.T) {
	f := New(100)
	for i := 0; i < CfgWarmup; i++ {
		f.scores = append(f.scores, resolved{score: 1.0})
	}
	if lo := f.lowerBound(500); lo != 0 {
		t.Errorf("k>n must yield lo=0, got %v", lo)
	}
	// warmup returns the point
	f2 := New(100)
	if lo := f2.lowerBound(500); lo != 500 {
		t.Errorf("warmup must return point, got %v", lo)
	}
}

// E-process: only under-prediction penalized; clamps responsive.
func TestEprocDirectional(t *testing.T) {
	f := New(100)
	for i := 0; i < 50; i++ {
		f.ObserveDrift(0.5) // over-prediction (safe direction) — no penalty
	}
	if math.Exp(f.elog) >= EprocThreshold {
		t.Errorf("safe-direction drift must not alarm: e=%v", math.Exp(f.elog))
	}
	f2 := New(100)
	for i := 0; i < 50; i++ {
		f2.ObserveDrift(2.0) // severe under-prediction
	}
	if math.Exp(f2.elog) < EprocThreshold {
		t.Errorf("sustained severe drift must alarm: e=%v", math.Exp(f2.elog))
	}
	if f2.elog > EprocMax+1e-9 {
		t.Errorf("elog clamp violated: %v", f2.elog)
	}
}

// Burst vs trend: a single spike must not be treated as sustained ramp signal.
func TestBurstDamping(t *testing.T) {
	f := New(0)
	// steady consumption 1MB/s for 40 ticks
	mono := int64(0)
	for i := 0; i < 40; i++ {
		mono += 5000
		f.Update(Sample{MonotonicMs: mono, HeadroomBytes: float64(1e9 - (i+1)*5e6)})
	}
	// spike: 500MB gone in one tick
	o := f.Update(Sample{MonotonicMs: mono + 5000, HeadroomBytes: float64(1e9 - 45*5e6 - 5e8)})
	if o.BurstActive != true {
		t.Errorf("spike should register as burst (prob=%v)", o.BurstProb)
	}
	// EWMA rate should stay well below inst rate (damped)
	if o.RateBytesS > 1e8 {
		t.Errorf("EWMA chased the spike: %v B/s", o.RateBytesS)
	}
}

// Scorecard: Intervened is not a false alarm.
func TestScorecard(t *testing.T) {
	f := New(0)
	f.Scorecard("intervened")
	f.Scorecard("false_alarm")
	if f.far() != 50 {
		t.Errorf("FAR=%v want 50 (intervened excluded)", f.far())
	}
}

// Calibration must survive a daemon restart and must be capped at the
// conformal window. A pending forecast is runtime-only and is discarded
// when headroom recovers, instead of blocking calibration for hours.
func TestCalibrationPersistenceAndRecoveryDiscard(t *testing.T) {
	dir := t.TempDir()
	f := New(100)
	for i := 0; i < CfgWindow+25; i++ {
		f.addScore(float64(i%10) / 10)
	}
	f.alpha = 0.222
	f.elog = -1.25
	f.realized, f.intervened, f.falseAlarms, f.inactive = 11, 2, 3, 4
	if err := f.SaveCalibration(dir); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(dir, calibrationStateFile)); st == nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode = %v, want 0600", st.Mode().Perm())
	}
	g := New(999) // threshold may differ after restart; calibration still applies
	if err := g.RestoreCalibration(dir); err != nil {
		t.Fatal(err)
	}
	if len(g.scores) != CfgWindow || g.alpha != 0.222 || g.elog != -1.25 {
		t.Fatalf("restored scores=%d alpha=%v elog=%v", len(g.scores), g.alpha, g.elog)
	}
	if g.realized != 11 || g.intervened != 2 || g.falseAlarms != 3 || g.inactive != 4 {
		t.Fatalf("counters not restored: %+v", g.CalibrationState())
	}

	// Missing file is a clean fresh start, not an error to the daemon.
	if err := New(100).RestoreCalibration(t.TempDir()); err != nil {
		t.Fatalf("missing calibration file should be fresh start: %v", err)
	}
	// Corrupt present file is reported (daemon logs and starts uncalibrated).
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, calibrationStateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New(100).RestoreCalibration(bad); err == nil {
		t.Fatal("corrupt calibration file must be reported")
	}

	// Recovery discards pending immediately in Update (not only manual API).
	p := New(1 << 20)
	// Enroll a pending forecast with positive TTE, then recover headroom.
	for i := int64(0); i < 8; i++ {
		p.Update(Sample{MonotonicMs: i * 5000, HeadroomBytes: float64(2<<20 - i*(1<<16))})
	}
	if p.pending == nil {
		// If rate was not consuming enough to enroll, force the state the
		// lifecycle hook exists to clear.
		p.enroll(600, 8)
	}
	if p.pending == nil {
		t.Fatal("test setup: expected pending forecast")
	}
	beforeInactive := p.inactive
	p.Update(Sample{MonotonicMs: 8 * 5000, HeadroomBytes: float64(4 << 20)})
	if p.pending != nil {
		t.Fatal("recovered headroom must discard pending forecast")
	}
	if p.inactive != beforeInactive+1 {
		t.Fatalf("inactive=%d, want %d after discard", p.inactive, beforeInactive+1)
	}
}

// At/below threshold (tte==0) is a state, not a prediction. The old rule
// reported it actionable with confidence ~0.99 for hours on a machine whose
// free pages sit permanently below the 2% floor, which policy read as
// "forecast says act now" while the estimator independently said Normal.
func TestNotActionableAtFloor(t *testing.T) {
	f := New(1 << 30)
	var out Out
	for i := 0; i < 10; i++ {
		// Headroom below threshold and falling: tte must sit at 0, never actionable.
		out = f.Update(Sample{MonotonicMs: int64(i * 5000), HeadroomBytes: float64(1<<29 - i*(1<<24))})
	}
	if out.TteS != 0 {
		t.Fatalf("expected tte 0 at/below floor, got %v", out.TteS)
	}
	if out.Actionable {
		t.Fatal("tte==0 (at floor) must not be actionable — it is a state, not a forecast")
	}
}
