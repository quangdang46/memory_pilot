// Package selfmonitor: budgets, monotonic degradation, honest self-measurement
// (SI-6, SI-7; ADR-008). Reads its own RSS via proc_pidinfo — same API as for
// other processes (no ReadMemStats-as-RSS lie).
package selfmonitor

import (
	"context"
	"fmt"
	"runtime"
	"sync/atomic"
	"time"

	"memory_pilot/internal/clock"
	"memory_pilot/internal/config"
)

const (
	// hardRSSMB is the SI-7 self-protective hard limit on the daemon's own
	// RSS (failure-recovery §2 step 5, ErrOverBudget's 400MB).
	hardRSSMB = 400
	// overBudgetChecks is the consecutive-breach count before the supervisor
	// exits 10. A single spike must not flap the daemon.
	overBudgetChecks = 3
)

type Budget struct {
	MaxRSSMB    float64
	MaxCPUPct   float64
	SampleEvery time.Duration
	// SI-6: shrinks monotonically with pressure escalation.
	Detail string // full | reduced | minimal
}

type snapshot struct {
	rssBytes       atomic.Int64
	footprintBytes atomic.Int64
	rssOK          atomic.Bool  // last selfRSSBytes() read succeeded
	sampledAt      atomic.Int64 // unix nanos of last successful RSS/footprint read
	cpuSeconds     atomic.Int64 // user+sys via rusage, sampled
	goroutines     atomic.Int64
	ledgerSize     atomic.Int64
}

type Monitor struct {
	clk      clock.Clock
	budget   atomic.Pointer[Budget]
	snap     snapshot
	startCPU time.Time // wall for % calc
	lastCPU  int64
	healthy  atomic.Bool
	// overBudget is the current-condition half of Healthy(): true while the
	// last self-sample is over the hard RSS budget. overBudgetStreak counts
	// consecutive over-budget samples for the exit-10 decision.
	overBudget       atomic.Bool
	overBudgetStreak atomic.Int64
	// overBudgetSource names which measurement tripped the hard cap on the
	// last over-budget sample ("rss" or "footprint"). The cap keys on
	// max(RSS, phys_footprint) but the exit message used to say only "RSS",
	// which read as a contradiction whenever the footprint was the trigger.
	overBudgetSource atomic.Pointer[string]
	// rssFailStreak counts consecutive samples where self-RSS could not be
	// read at all. A daemon that cannot measure itself must not report
	// calm: enough consecutive failures trigger the same self-exit as an
	// over-budget streak (SI-4 — missing evidence never looks calm).
	rssFailStreak atomic.Int64
}

func New(clk clock.Clock, cfg config.Defaults) *Monitor {
	m := &Monitor{clk: clk}
	m.budget.Store(&Budget{MaxRSSMB: cfg.IDLEMaxRSSMB, MaxCPUPct: cfg.IDLEMaxCPUPct,
		SampleEvery: cfg.SystemSampleEvery, Detail: "full"})
	m.startCPU = time.Now()
	// Starts healthy: Run used to assert this every tick, which is exactly
	// what made the over-budget exit dead code. Now it is set once here;
	// faults latch via SetHealthy(false) until explicitly cleared.
	m.healthy.Store(true)
	// Optimistic until proven otherwise: the first Sample either confirms
	// readability or latches rssOK=false. Starting false would make every
	// pre-sample observation a "failed read".
	m.snap.rssOK.Store(true)
	return m
}

func (m *Monitor) Budget() Budget { return *m.budget.Load() }

// Degrade applies SI-6: budgets only shrink, never grow.
func (m *Monitor) Degrade(detail string) {
	rank := map[string]int{"full": 0, "reduced": 1, "minimal": 2}
	for {
		cur := m.budget.Load()
		if rank[cur.Detail] >= rank[detail] {
			return // monotone: only shrink (SI-6)
		}
		n := *cur
		n.Detail = detail
		if detail == "reduced" {
			n.SampleEvery = cur.SampleEvery * 2
		} else if detail == "minimal" {
			n.SampleEvery = cur.SampleEvery * 2 // from reduced, or 2x from full
		}
		if m.budget.CompareAndSwap(cur, &n) {
			return
		}
	}
}

// Healthy is the executor's gate (SI-7, module-contracts §3): false after a
// fault latched via SetHealthy(false), and false while the last self-sample
// is over the hard RSS budget. The over-budget half recovers by itself on the
// next under-budget sample — Run must not unconditionally SetHealthy(true),
// which used to re-open the gate in the same tick it was closed and made the
// self-protective exit dead code.
func (m *Monitor) Healthy() bool {
	return m.healthy.Load() && !m.overBudget.Load()
}
func (m *Monitor) SetHealthy(h bool) { m.healthy.Store(h) }

// Sample records self-usage; called once per tick from the supervisor.
func (m *Monitor) Sample(ledgerBytes int64) {
	if rss, footprint, ok := selfRSSBytes(); ok {
		m.snap.rssBytes.Store(int64(rss))
		m.snap.footprintBytes.Store(int64(footprint))
		m.snap.sampledAt.Store(time.Now().UnixNano())
		m.snap.rssOK.Store(true)
	} else {
		// Keep the last known RSS for display, but mark the read failed so
		// ObserveAndMaybeDegrade neither clears nor extends the breach
		// streak on evidence it does not have.
		m.snap.rssOK.Store(false)
	}
	m.snap.goroutines.Store(int64(runtime.NumGoroutine()))
	m.snap.ledgerSize.Store(ledgerBytes)
}

type SelfSnapshot struct {
	RSSMB       float64
	FootprintMB float64
	RSSOK       bool // false: last self-RSS read failed; RSSMB/FootprintMB are stale
	SampledAt   time.Time
	Goroutines  int
	LedgerMB    float64
	CPUPct      float64
	Budget      Budget
}

func (m *Monitor) Snapshot() SelfSnapshot {
	elapsed := time.Since(m.startCPU).Seconds()
	var cpuUser, cpuSys float64
	// getrusage of self via Go runtime is not exposed; use /proc-less rusage
	// through the same proc_pid_rusage API (honest self-measurement).
	cpuUser, cpuSys = selfCPURusage()
	cpu := cpuUser + cpuSys
	pct := 0.0
	if elapsed > 0 {
		pct = cpu / elapsed * 100
	}
	var sampled time.Time
	if ns := m.snap.sampledAt.Load(); ns > 0 {
		sampled = time.Unix(0, ns)
	}
	return SelfSnapshot{
		RSSMB:       float64(m.snap.rssBytes.Load()) / 1e6,
		FootprintMB: float64(m.snap.footprintBytes.Load()) / 1e6,
		RSSOK:       m.snap.rssOK.Load(),
		SampledAt:   sampled,
		Goroutines:  int(m.snap.goroutines.Load()),
		LedgerMB:    float64(m.snap.ledgerSize.Load()) / 1e6,
		CPUPct:      pct,
		Budget:      m.Budget(),
	}
}

// ObserveAndMaybeDegrade applies the degradation ladder (SI-6) from
// performance-budget.md §5.
func (m *Monitor) ObserveAndMaybeDegrade() SelfSnapshot {
	s := m.Snapshot()
	if !s.RSSOK {
		// No measurement, no verdict: leave overBudget and its streak
		// exactly as they were and skip the degrade ladder — a failed read
		// must neither clear a real breach nor invent one. The failure
		// streak is what SelfExitReason watches.
		m.rssFailStreak.Add(1)
		return s
	}
	m.rssFailStreak.Store(0)
	// Footprint floors the hard cap: kernel compression/swap moves a
	// leaking daemon's untouched pages out of resident size while the
	// charge (and the failure) remains. Ladder thresholds still key on
	// resident size (live cost), but over-budget uses the larger number.
	service := s.RSSMB
	if s.FootprintMB > service {
		service = s.FootprintMB
	}
	over := service > hardRSSMB
	m.overBudget.Store(over)
	if over {
		// failure-recovery §2 step 5: the exit itself is the supervisor's
		// call; here we only count consecutive breaches so a single spike
		// cannot flap the daemon. Polled via SelfExitReason.
		m.overBudgetStreak.Add(1)
	} else {
		m.overBudgetStreak.Store(0)
	}
	// Record which source tripped the cap so SelfExitReason can name it.
	// 2026-12-20: the daemon exited three times reporting "own RSS > 400MB"
	// while status showed ~14 MB RSS — the breach was on phys_footprint,
	// which the message never mentioned. Store the trigger for honest
	// reporting (SI-5: uncertainty is always visible).
	if s.FootprintMB > s.RSSMB {
		src := "footprint"
		m.overBudgetSource.Store(&src)
	} else {
		src := "rss"
		m.overBudgetSource.Store(&src)
	}
	switch {
	case over:
		// nothing to degrade into — the gate closes via Healthy()
	case s.RSSMB > 200:
		m.Degrade("minimal")
	case s.RSSMB > 120:
		m.Degrade("reduced")
	}
	return s
}

// Run wires periodic self-sampling; returns when ctx is done.
func (m *Monitor) Run(ctx context.Context, ledgerBytes func() int64) {
	interval := m.Budget().SampleEvery
	t := m.clk.NewTicker(interval)
	// Closure, not `defer t.Stop()`: the ticker is replaced when Degrade()
	// changes SampleEvery, and the deferred call must stop the CURRENT one.
	defer func() { t.Stop() }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			m.Sample(ledgerBytes())
			// No SetHealthy(true) here: Healthy() already reflects the
			// over-budget condition through overBudget, and an unconditional
			// reset would also clear faults latched via SetHealthy(false).
			m.ObserveAndMaybeDegrade()
			// Degrade() may have stretched SampleEvery (SI-6 backoff);
			// the ticker is the only consumer, so rebuild it when the
			// budget changes or the backoff would be dead code.
			if b := m.Budget().SampleEvery; b != interval {
				t.Stop()
				interval = b
				t = m.clk.NewTicker(interval)
			}
		}
	}
}

// ErrOverBudget returns a reason string when a hard cap is breached, else "".
func (m *Monitor) ErrOverBudget() string {
	s := m.Snapshot()
	if s.RSSMB > hardRSSMB {
		return "RSS > 400MB: self-protective exit (exit 10)"
	}
	return ""
}

// SelfExitReason reports the self-protective-exit reason once the hard RSS
// limit has been breached for overBudgetChecks consecutive self-samples
// (failure-recovery §2 step 5 → exit 10). "" means keep running. The caller
// (cmd/mempilotd) polls this once per system tick and exits on non-empty.
func (m *Monitor) SelfExitReason() string {
	if m.rssFailStreak.Load() >= overBudgetChecks {
		return fmt.Sprintf("own RSS unreadable for %d consecutive checks: self-protective exit (exit 10)",
			overBudgetChecks)
	}
	if m.overBudgetStreak.Load() < overBudgetChecks {
		return ""
	}
	// Name the measurement that actually tripped the cap. The hard limit
	// keys on max(RSS, phys_footprint); before 2026-12-20 the message said
	// only "RSS", so a footprint-driven breach read as a lie next to a
	// status line showing a small RSS.
	src := "rss"
	if s := m.overBudgetSource.Load(); s != nil {
		src = *s
	}
	snap := m.Snapshot()
	if src == "footprint" {
		return fmt.Sprintf("own phys_footprint > %dMB for %d consecutive checks (rss %.1fMB, footprint %.1fMB): self-protective exit (exit 10)",
			hardRSSMB, overBudgetChecks, snap.RSSMB, snap.FootprintMB)
	}
	return fmt.Sprintf("own RSS > %dMB for %d consecutive checks (rss %.1fMB): self-protective exit (exit 10)",
		hardRSSMB, overBudgetChecks, snap.RSSMB)
}
