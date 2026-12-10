// Package forecast: MP-ALG-003. Pure (timestamps in the sample).
// One-sided conformal lower bound is what policy acts on; the point estimate
// is display-only. fallback_active ⇒ not actionable, ever.
package forecast

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"memory_pilot/internal/model"
)

const calibrationStateFile = "forecast-calibration-v1.json"

// CalibrationState is the minimal durable conformal scorecard. Persisting
// every score would turn the ledger/state into a second forecast history;
// persisting alpha/elog/counters plus the bounded score window preserves
// calibration across daemon restarts (scores capped at CfgWindow).
type CalibrationState struct {
	Version       int       `json:"version"`
	Alpha         float64   `json:"alpha"`
	Elog          float64   `json:"elog"`
	Scores        []float64 `json:"scores"`
	Realized      int       `json:"realized"`
	Intervened    int       `json:"intervened"`
	FalseAlarms   int       `json:"false_alarms"`
	Inactive      int       `json:"inactive"`
	ThresholdByte float64   `json:"threshold_bytes,omitempty"`
}

// Constants (forecasting.md §2; sbh-adopted starting points).
const (
	BaseAlpha   = 0.30
	MinAlpha    = 0.10
	MaxAlpha    = 0.75
	MinSamples  = 5
	HistoryCap  = 30 * time.Minute // time-based burst history (ADR-005)
	BurstMinCal = 30

	CfgWindow         = 500
	CfgWarmup         = 30
	CfgGamma          = 0.01
	CfgCoverageTarget = 0.90
	HorizonCapS       = 7200

	EprocPenaltyLog = 0.405465  // ln(1.5)
	EprocRewardLog  = -0.405465 // ln(2/3)
	EprocMin        = -5.0
	EprocMax        = 3.5
	EprocThreshold  = 20.0
	MaxRateError    = 0.3
)

type Sample struct {
	At              time.Time
	MonotonicMs     int64
	HeadroomBytes   float64
	SwapUsedBytes   float64
	CompressorPages float64
}

type Out struct {
	RateBytesS     float64
	AccelBytesS2   float64
	TteS           float64 // -1 = none within horizon
	Confidence     float64
	Samples        int
	FallbackActive bool
	BurstProb      float64
	BurstActive    bool
	Calibrated     bool
	LowerBoundS    float64 // conformal one-sided lower bound; what policy acts on
	GuardAlarm     bool
	FarPct         float64 // PredictionScorecard false-alarm rate
	Actionable     bool
}

type resolved struct {
	score float64 // nonconformity: relative overestimate of remaining time
}

type Forecaster struct {
	thresholdBytes float64 // Critical free-bytes level (coupled via constants module)

	// EWMA state
	prevHeadroom     float64
	prevS            int64
	rate, accel      float64
	prevRateAtUpdate float64
	residualEWMA     float64
	jitterEWMA       float64
	prevTte          float64
	n                int

	// burst history: (t, |rate|)
	rateHist []struct {
		s    int64
		rate float64
	}
	burstDur int

	// conformal state
	scores   []resolved
	pending  *pendingForecast
	alpha    float64 // ACI adaptive alpha, starts at coverage_target complement
	pendingN int

	// guardrail e-process
	elog float64

	// scorecard
	realized, intervened, falseAlarms, inactive int
}

type pendingForecast struct {
	tteS    float64
	loS     float64
	issuedS int64
}

func New(thresholdBytes float64) *Forecaster {
	return &Forecaster{thresholdBytes: thresholdBytes, alpha: 1 - CfgCoverageTarget, prevTte: -1}
}

// RestoreCalibration loads durable conformal state saved by a previous
// daemon process. It is deliberately fail-soft at the format layer and
// fail-loud at the caller layer: missing file is a fresh start; a present
// but unreadable/corrupt file is reported so the daemon can log it rather
// than silently pretend calibration was never earned.
func (f *Forecaster) RestoreCalibration(dir string) error {
	state, err := LoadCalibrationState(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	f.ApplyCalibrationState(state)
	return nil
}

// ApplyCalibrationState installs previously persisted calibration state.
// Threshold mismatch is ignored for scores/alpha: headroom threshold can
// legitimately change with RAM/config, while relative nonconformity
// scores remain a memory of forecast quality, not a threshold identity.
func (f *Forecaster) ApplyCalibrationState(state CalibrationState) {
	if state.Version != 1 {
		return
	}
	if !math.IsNaN(state.Alpha) && !math.IsInf(state.Alpha, 0) {
		f.alpha = clamp(state.Alpha, -0.5, 1)
	}
	if !math.IsNaN(state.Elog) && !math.IsInf(state.Elog, 0) {
		f.elog = clamp(state.Elog, EprocMin, EprocMax)
	}
	f.scores = f.scores[:0]
	for _, s := range state.Scores {
		if math.IsNaN(s) || math.IsInf(s, 0) {
			continue
		}
		f.scores = append(f.scores, resolved{score: clamp(s, 0, 1)})
	}
	f.trimScores()
	f.realized = maxInt(state.Realized, 0)
	f.intervened = maxInt(state.Intervened, 0)
	f.falseAlarms = maxInt(state.FalseAlarms, 0)
	f.inactive = maxInt(state.Inactive, 0)
	// Pending forecasts are runtime-only: after restart their monotonic
	// deadline is meaningless, so they are discarded by construction.
	f.pending = nil
}

// CalibrationState returns a copy of the durable calibration state.
func (f *Forecaster) CalibrationState() CalibrationState {
	state := CalibrationState{
		Version: 1, Alpha: f.alpha, Elog: f.elog,
		Scores:   make([]float64, 0, len(f.scores)),
		Realized: f.realized, Intervened: f.intervened,
		FalseAlarms: f.falseAlarms, Inactive: f.inactive,
		ThresholdByte: f.thresholdBytes,
	}
	for _, s := range f.scores {
		state.Scores = append(state.Scores, s.score)
	}
	return state
}

// SaveCalibration persists CalibrationState atomically (tmp + rename in
// the same directory). Directory must already be the daemon data root.
func (f *Forecaster) SaveCalibration(dir string) error {
	return SaveCalibrationState(dir, f.CalibrationState())
}

func (f *Forecaster) trimScores() {
	if len(f.scores) > CfgWindow {
		f.scores = append([]resolved(nil), f.scores[len(f.scores)-CfgWindow:]...)
	}
}

func (f *Forecaster) addScore(score float64) {
	f.scores = append(f.scores, resolved{score: clamp(score, 0, 1)})
	f.trimScores()
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// DiscardPendingIfRecovered invalidates a pending forecast when pressure
// has recovered before its predicted crossing. This is the lifecycle hook
// the audit found unwired: without it, a recovered pending blocks new
// enrollment (and calibrated status) for up to HorizonCapS.
func (f *Forecaster) DiscardPendingIfRecovered(headroomBytes float64) bool {
	if f.pending == nil {
		return false
	}
	if headroomBytes > f.thresholdBytes {
		f.DiscardPending()
		return true
	}
	return false
}

// LoadCalibrationState reads the durable calibration state from dir.
// Missing file returns an os.IsNotExist error (fresh start is valid).
func LoadCalibrationState(dir string) (CalibrationState, error) {
	b, err := os.ReadFile(filepath.Join(dir, calibrationStateFile))
	if err != nil {
		return CalibrationState{}, err
	}
	var state CalibrationState
	if err := json.Unmarshal(b, &state); err != nil {
		return CalibrationState{}, fmt.Errorf("parse %s: %w", calibrationStateFile, err)
	}
	if state.Version != 0 && state.Version != 1 {
		return CalibrationState{}, fmt.Errorf("parse %s: unsupported version %d", calibrationStateFile, state.Version)
	}
	if state.Version == 0 {
		state.Version = 1
	}
	return state, nil
}

// SaveCalibrationState writes state atomically via tmp+rename. The target
// directory is the daemon's own data root (0700, same-uid), so a plain
// rename within it cannot cross filesystems or leak to other users.
func SaveCalibrationState(dir string, state CalibrationState) error {
	if state.Version == 0 {
		state.Version = 1
	}
	if state.Scores == nil {
		state.Scores = []float64{}
	}
	if len(state.Scores) > CfgWindow {
		state.Scores = state.Scores[len(state.Scores)-CfgWindow:]
	}
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".forecast-calibration-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, calibrationStateFile))
}

func clamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }

// Update advances one sample; threshold crossing is forecast on headroom.
func (f *Forecaster) Update(s Sample) Out {
	out := Out{}
	dtS := 0.0
	if f.prevS > 0 {
		dtS = float64(s.MonotonicMs-f.prevS) / 1000
	}
	if dtS <= 0 {
		dtS = 0 // first sample or non-monotone; rate stays 0
	}
	f.prevS = s.MonotonicMs

	instRate := 0.0
	if dtS > 0 && f.n > 0 {
		instRate = (f.prevHeadroom - s.HeadroomBytes) / dtS // positive = consuming
	}
	// 2.1 adaptive alpha with burst damping
	burstiness := math.Abs(instRate-f.rate) / (math.Abs(f.rate) + 1)
	damping := 1 / (2*burstiness + 1)
	alpha := clamp(BaseAlpha*damping, MinAlpha, MaxAlpha)
	if f.n == 0 {
		f.rate = instRate
	} else {
		f.rate += alpha * (instRate - f.rate)
	}

	// 2.2 acceleration from smoothed rate
	if dtS > 0 && f.n > 0 {
		smAccel := (f.rate - f.prevRateAtUpdate) / dtS
		f.accel += 0.3 * (smAccel - f.accel)
	}
	f.prevRateAtUpdate = f.rate
	f.prevHeadroom = s.HeadroomBytes
	f.n++
	out.Samples = f.n
	out.FallbackActive = f.n < MinSamples
	out.RateBytesS = f.rate
	out.AccelBytesS2 = f.accel

	// burst detection (time-based history)
	f.rateHist = append(f.rateHist, struct {
		s    int64
		rate float64
	}{s.MonotonicMs / 1000, math.Abs(instRate)})
	cutoff := s.MonotonicMs/1000 - int64(HistoryCap/time.Second)
	i := 0
	for i < len(f.rateHist) && f.rateHist[i].s < cutoff {
		i++
	}
	f.rateHist = f.rateHist[i:]
	out.BurstProb, out.BurstActive = f.burst()

	// 2.3 quadratic TTE with guard rails
	d := s.HeadroomBytes - f.thresholdBytes
	out.TteS = tte(f.rate, f.accel, d)

	// residual + jitter for confidence
	if f.prevTte >= 0 && !out.FallbackActive {
		resid := math.Abs(out.TteS-f.prevTte) / (math.Abs(out.TteS) + 1)
		f.residualEWMA += 0.2 * (resid - f.residualEWMA)
		jitter := math.Abs(out.TteS-f.prevTte) / math.Max(math.Max(math.Abs(out.TteS), math.Abs(f.prevTte)), 60)
		f.jitterEWMA += 0.2 * (jitter - f.jitterEWMA)
	}
	f.prevTte = out.TteS

	// conformal enrollment: resolve pending, enroll new (only when crossing imminent).
	// Require TteS > 0: at-floor episodes (TteS==0) resolve to a perfect 0
	// score each tick, completing warmup on floor-sitting instead of
	// predicted crossings. Recovery first: if headroom is back above the
	// floor, a pending prediction was never tested and must not block
	// enrollment/calibration for up to HorizonCapS.
	f.resolvePending(s, out)
	f.DiscardPendingIfRecovered(s.HeadroomBytes)
	if out.TteS > 0 && out.TteS <= HorizonCapS && !out.FallbackActive {
		f.enroll(out.TteS, s.MonotonicMs/1000)
	}
	out.Calibrated = len(f.scores) >= CfgWarmup && !f.pendingActive()
	out.LowerBoundS = f.lowerBound(out.TteS)

	// 2.4 confidence
	sampleTerm := math.Min(float64(f.n)/float64(MinSamples), 1)
	residualTerm := 1 / (1 + f.residualEWMA/(math.Abs(f.rate)+1))
	stabilityTerm := 1 / (1 + 3*f.jitterEWMA)
	conf := clamp(0.3*stabilityTerm+0.2*residualTerm+0.5*sampleTerm, 0, 1)
	if out.Calibrated {
		// coverage term: penalize when empirical coverage is below target
		cov := f.empiricalCoverage()
		conf *= clamp(0.7+0.3*cov/CfgCoverageTarget, 0, 1)
	}
	out.Confidence = conf
	out.GuardAlarm = math.Exp(f.elog) >= EprocThreshold
	out.FarPct = f.far()
	out.Actionable = !out.FallbackActive && !out.GuardAlarm &&
		// No crossing to act on ⇒ nothing to be actionable about. The old
		// rule let tte=-1 ("no crossing in horizon") report actionable:true
		// with lower bound 0, which reads as "pressure is about to happen"
		// when the opposite is true.
		out.TteS > 0 &&
		(!out.Calibrated || out.LowerBoundS > 0) && conf >= 0.5
	return out
}

// tte implements forecasting.md §2.3 verbatim, including the conjugate form.
func tte(v, a, d float64) float64 {
	if d <= 0 {
		return 0
	}
	if v <= 0 {
		return -1 // not consuming
	}
	if math.Abs(a) < 1e-12 {
		return d / v
	}
	disc := v*v + 2*a*d
	if disc < 0 {
		return -1
	}
	root := math.Sqrt(disc)
	if a > 0 {
		return (-v + root) / a
	}
	t := 2 * d / (v + root) // conjugate form for a<0
	if t > -v/a {           // unphysical: rate hits zero first
		return -1
	}
	return t
}

func (f *Forecaster) burst() (prob float64, active bool) {
	if len(f.rateHist) < BurstMinCal {
		return 0, false
	}
	mags := make([]float64, len(f.rateHist))
	for i, r := range f.rateHist {
		mags[i] = math.Abs(r.rate)
	}
	sort.Float64s(mags)
	median := mags[len(mags)/2]
	// sbh skips when median < 1 (disk rates, always nonzero). Headroom rates
	// sit at 0 on an idle machine, so a flat baseline uses an absolute floor
	// (1 MB/s) instead of the relative MAD bound — otherwise a single spike
	// on an idle machine would be undetectable.
	devs := make([]float64, len(mags))
	for i, m := range mags {
		devs[i] = math.Abs(m - median)
	}
	sort.Float64s(devs)
	mad := 1.4826 * devs[len(devs)/2]
	upper := median + 3*mad
	if median < 1<<10 {
		upper = 1 << 20 // 1 MB/s absolute floor on a flat baseline
	}
	last := f.rateHist[len(f.rateHist)-1]
	if math.Abs(last.rate) > upper {
		f.burstDur++
		devFactor := math.Max(math.Abs(last.rate)/median-1, 0)
		w := math.Max(math.Min(devFactor/10, 1), math.Min(float64(f.burstDur)/5, 1))
		return devFactor * w / (devFactor + 1), true
	}
	f.burstDur = 0
	return 0, false
}

// conformal: one-sided lower bound, k>n ⇒ 0 fail-safe (forecasting.md §4.1).
func (f *Forecaster) lowerBound(tteS float64) float64 {
	n := len(f.scores)
	if n < CfgWarmup {
		return tteS // warmup: point (marked untrustworthy separately)
	}
	sorted := make([]float64, n)
	for i, s := range f.scores {
		sorted[i] = s.score
	}
	sort.Float64s(sorted)
	k := int(math.Ceil(float64(n+1) * f.alpha)) // alpha = 1 - coverage target
	var q float64
	if k > n {
		q = 1.0 // fail-safe: zero guaranteed headroom after severe misses
	} else {
		q = sorted[k-1]
	}
	lo := tteS * (1 - q)
	return clamp(lo, 0, math.Max(tteS, 0))
}

func (f *Forecaster) pendingActive() bool { return f.pending != nil }

func (f *Forecaster) enroll(tteS float64, nowS int64) {
	if f.pending != nil {
		return // wait for resolution (enrollment gate: no replace-before-deadline blindness)
	}
	f.pending = &pendingForecast{tteS: tteS, issuedS: nowS}
}

// resolvePending resolves the outstanding forecast when it crosses or expires.
func (f *Forecaster) resolvePending(s Sample, out Out) {
	if f.pending == nil {
		return
	}
	age := float64(s.MonotonicMs/1000 - f.pending.issuedS)
	actualCrossed := s.HeadroomBytes <= f.thresholdBytes
	if actualCrossed {
		// predicted tte vs actual: score = relative overestimate
		score := clamp((f.pending.tteS-age)/math.Max(f.pending.tteS, 1), 0, 1)
		f.addScore(score)
		if age < f.pending.tteS*(1-0.3) {
			f.bumpEproc(true, 1.0) // under-predicted badly? actual came early ⇒ bad
			f.falseAlarms = 0
			f.realized++
		} else {
			f.bumpEproc(false, 0)
			f.realized++
		}
		f.aciUpdate(false)
		f.pending = nil
	} else if age >= HorizonCapS {
		// censored resolution: score 0 (true time ≥ prediction)
		f.addScore(0)
		f.bumpEproc(false, 0)
		f.inactive++
		f.pending = nil
	}
	// Recovery discard is handled in Update via DiscardPendingIfRecovered.
}

// DiscardPending invalidates a forecast never tested because the system recovered.
func (f *Forecaster) DiscardPending() {
	if f.pending != nil {
		f.inactive++
		f.pending = nil
	}
}

// aciUpdate: adaptive conformal inference step; err=true when bound missed.
func (f *Forecaster) aciUpdate(err bool) {
	e := 0.0
	if err {
		e = 1
	}
	f.alpha += CfgGamma * ((1 - CfgCoverageTarget) - e)
	f.alpha = clamp(f.alpha, -0.5, 1)
}

func (f *Forecaster) empiricalCoverage() float64 {
	if len(f.scores) == 0 {
		return CfgCoverageTarget
	}
	// fraction of actuals that were >= the bound issued at the time
	// (approximated by score<=0 fraction — exact replay keeps this honest)
	ok := 0
	for _, s := range f.scores {
		if s.score <= 0.01 {
			ok++
		}
	}
	return float64(ok) / float64(len(f.scores))
}

// bumpEproc: directional guardrail (only under-prediction penalized, §4.2).
func (f *Forecaster) bumpEproc(bad bool, severity float64) {
	if bad {
		scale := 0.3 + 0.7*clamp(severity, 0, 1)
		f.elog += EprocPenaltyLog * scale
	} else {
		f.elog += EprocRewardLog
	}
	f.elog = clamp(f.elog, EprocMin, EprocMax)
}

// ObserveDrift feeds a rate-vs-actual observation to the guardrail
// (under-prediction only penalizes; over-prediction is the safe direction).
func (f *Forecaster) ObserveDrift(ratioActualOverPred float64) {
	if ratioActualOverPred > 1+MaxRateError {
		severity := clamp((ratioActualOverPred-(1+MaxRateError))/(1-(1+MaxRateError)+1e-9), 0, 1)
		f.bumpEproc(true, severity)
	} else {
		f.bumpEproc(false, 0)
	}
}

func (f *Forecaster) far() float64 {
	den := float64(f.realized + f.intervened + f.falseAlarms)
	if den == 0 {
		return 0
	}
	return float64(f.falseAlarms) / den * 100
}

// Scorecard records §4.2b outcomes. Intervened is NOT a false alarm.
func (f *Forecaster) Scorecard(outcome string) {
	switch outcome {
	case "intervened":
		f.intervened++
	case "false_alarm":
		f.falseAlarms++
	case "realized":
		f.realized++
	case "inactive":
		f.inactive++
	}
}

// Trustworthy is what policy consults.
func (o Out) Trustworthy() bool { return o.Actionable && o.Confidence >= 0.5 && !o.FallbackActive }

func ToModel(o Out, at time.Time) model.Forecast {
	return model.Forecast{
		At: at, RateBytesS: o.RateBytesS, EtaS: math.Round(o.TteS),
		Confidence: o.Confidence, Calibrated: o.Calibrated,
		Fallback: o.FallbackActive, Actionable: o.Actionable, Bound: o.LowerBoundS > 0,
	}
}
