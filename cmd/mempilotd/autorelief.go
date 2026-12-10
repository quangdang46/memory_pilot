package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"memory_pilot/internal/model"
)

// autoReliefCooldown bounds how often the daemon may invoke mpguard. The
// recommendation path already dedups and rate-limits, but an escalating
// pressure episode can emit again minutes later — and every run signals real
// processes, so it gets its own floor. Warn-tier (orphans only) and
// Critical-tier (full selection) keep separate floors: an early run must not
// delay the escalation, and a Critical run must not re-fire the moment Warn
// would have.
const autoReliefCooldown = 10 * time.Minute

// mpguardReport mirrors cmd/mpguard's --json contract. The daemon cannot see
// inside mpguard; this is the only channel that says what was actually
// signalled, which is why every field lands in the ledger (SI-5).
type mpguardReport struct {
	DryRun  bool   `json:"dry_run"`
	Note    string `json:"note,omitempty"`
	TotalMB int64  `json:"total_mb"`
	Victims []struct {
		Pid         int32  `json:"pid"`
		Name        string `json:"name"`
		Exe         string `json:"exe"`
		FootprintMB int64  `json:"footprint_mb"`
		IdleS       int64  `json:"idle_s"`
		AgeS        int64  `json:"age_s"`
	} `json:"victims"`
	Killed []struct {
		Pid         int32  `json:"pid"`
		Name        string `json:"name"`
		FootprintMB int64  `json:"footprint_mb"`
		Signal      string `json:"signal"`
		Error       string `json:"error,omitempty"`
	} `json:"killed"`
	Failed []struct {
		Pid         int32  `json:"pid"`
		Name        string `json:"name"`
		FootprintMB int64  `json:"footprint_mb"`
		Signal      string `json:"signal"`
		Error       string `json:"error,omitempty"`
	} `json:"failed"`
}

// mpguardCandidates lists where the helper binary may live. Only locations
// an unprivileged same-uid process cannot trivially plant a file in are
// trusted: the daemon's own directory (make build puts both binaries in
// bin/) and the two admin-managed bin dirs. ~/bin, ~/.local/bin and PATH
// dirs are deliberately absent — any same-uid process can write there, and
// the daemon would exec whatever it found with --yes, bypassing mpguard's
// entire protection analysis.
func mpguardCandidates(exePath string) []string {
	var out []string
	if exePath != "" {
		out = append(out, filepath.Join(filepath.Dir(exePath), "mpguard"))
	}
	return append(out, "/opt/homebrew/bin/mpguard", "/usr/local/bin/mpguard")
}

func findMPGuard() string {
	exe, _ := os.Executable()
	for _, p := range mpguardCandidates(exe) {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// autoRelief runs the separate termination helper (ADR-015) when pressure
// reaches Warn and a relief recommendation was actually emitted. mempilotd
// still never signals a foreign process itself — mpguard is a different
// binary with its own protection lists, invoked as a child process.
//
// Two tiers, graduated by kernel level:
//
//   - Warn: --orphans-only. Only processes whose parent is gone qualify —
//     the unambiguous tier. Abandoned workloads are what actually hold the
//     memory this product exists to free, and acting at Warn is what
//     *prevents* the Critical dialog instead of arriving after it. The
//     2026-11-07 incident that moved the bar up to Critical killed
//     parented processes at Warn; orphans-only is the narrower claim that
//     incident does not falsify.
//   - Critical: the full selection, orphans ranked first then parented.
//
// Every invocation is recorded: what ran, what it selected, what it
// signalled, and how much free memory moved. An autonomous kill that leaves
// no trace is indistinguishable from a bug, which is exactly the failure the
// ledger exists to prevent.
func (h *daemonHandler) autoRelief(level model.PressureLevel) {
	if level < model.LevelWarn || !h.autoReliefEnabled {
		return
	}
	// Cache purge runs first and regardless of tier: it is the only relief
	// that frees memory without killing anything, so it is tried before any
	// termination is even considered.
	if h.autoReliefPurge {
		h.tryCachePurge(level, time.Now())
	}
	orphansOnly := level == model.LevelWarn
	if orphansOnly && !h.autoReliefOrphansAtWarn {
		return
	}

	h.mu.Lock()
	last := h.lastAutoReliefAt
	if orphansOnly {
		last = h.lastOrphanReliefAt
	}
	if !last.IsZero() && time.Since(last) < autoReliefCooldown {
		h.mu.Unlock()
		return
	}
	if orphansOnly {
		h.lastOrphanReliefAt = time.Now()
	} else {
		h.lastAutoReliefAt = time.Now()
	}
	h.mu.Unlock()

	freeBefore := h.freeMB()
	mp := findMPGuard()
	if mp == "" {
		_ = h.lg.Append(map[string]any{"kind": "auto_relief", "at": time.Now(),
			"kernel_level": int(level), "orphans_only": orphansOnly,
			"result": "mpguard_not_found",
			"keep":   h.autoReliefKeep, "free_mb_before": freeBefore})
		return
	}
	go h.runMPGuard(mp, level, orphansOnly, freeBefore, nil, "pressure")
}

// mpguardArgs builds the helper invocation. Extracted so the flag contract —
// especially --orphans-only reaching the binary — is testable without exec.
func mpguardArgs(keep []string, orphansOnly bool) []string {
	args := []string{"--yes", "--json", "--escalate-after", "5s"}
	if orphansOnly {
		args = append(args, "--orphans-only")
	}
	if len(keep) > 0 {
		args = append(args, "--keep", strings.Join(keep, ","))
	}
	return args
}

// runMPGuard executes mpguard --json and writes the outcome to the ledger.
// It runs in a goroutine: the helper takes seconds (scan + grace period) and
// the system tick must not stall behind it. extraArgs carries anomaly-mode
// flags (e.g. --pid); trigger names what asked for the run in the ledger.
//
// Mode gate (SI-5 / observe doctrine): mpguard signals foreign processes,
// so it is armed only in canary/enforce — the same rule as L2 stop
// authorization (stopArmedForMode). Observe records the decision but never
// acts; cache purge is the only pre-kill action and is handled above.
func (h *daemonHandler) runMPGuard(mp string, level model.PressureLevel, orphansOnly bool, freeBefore float64, extraArgs []string, trigger string) {
	if !stopArmedForMode(h.mode, true) {
		_ = h.lg.Append(map[string]any{
			"kind": "auto_relief", "at": time.Now(), "kernel_level": int(level),
			"trigger": trigger, "orphans_only": orphansOnly, "tier": tierName(orphansOnly),
			"result": "mode_observe_skipped", "mode": h.mode, "mpguard": mp,
			"keep": h.autoReliefKeep, "free_mb_before": freeBefore,
		})
		return
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	args := mpguardArgs(h.autoReliefKeep, orphansOnly)
	args = append(args, extraArgs...)
	cmd := exec.CommandContext(ctx, mp, args...)
	out, err := cmd.Output()
	dur := time.Since(started)

	// Exit and page reclaim are not instant: give the kernel a moment before
	// reading the "after" number, or the delta measures the signal, not the
	// relief.
	time.Sleep(3 * time.Second)
	freeAfter := h.freeMB()
	rec := map[string]any{
		"kind": "auto_relief", "at": started, "kernel_level": int(level),
		"trigger":      trigger,
		"orphans_only": orphansOnly, "tier": tierName(orphansOnly),
		"mpguard": mp, "duration_ms": dur.Milliseconds(),
		"keep":           h.autoReliefKeep,
		"free_mb_before": freeBefore, "free_mb_after": freeAfter,
		"delta_mb": int64(freeAfter - freeBefore),
	}
	if err != nil {
		rec["result"] = "error"
		rec["error"] = err.Error()
		rec["output_tail"] = tail(string(out), 500)
		_ = h.lg.Append(rec)
		return
	}
	var rep mpguardReport
	if jerr := json.Unmarshal(out, &rep); jerr != nil {
		rec["result"] = "unparseable_output"
		rec["error"] = jerr.Error()
		rec["output_tail"] = tail(string(out), 500)
		_ = h.lg.Append(rec)
		return
	}

	killedMB := int64(0)
	killed := make([]map[string]any, 0, len(rep.Killed))
	for _, k := range rep.Killed {
		killedMB += k.FootprintMB
		killed = append(killed, map[string]any{
			"pid": k.Pid, "name": k.Name, "mb": k.FootprintMB, "signal": k.Signal,
		})
	}
	failed := make([]map[string]any, 0, len(rep.Failed))
	for _, f := range rep.Failed {
		failed = append(failed, map[string]any{
			"pid": f.Pid, "name": f.Name, "mb": f.FootprintMB, "error": f.Error,
		})
	}
	rec["result"] = "completed"
	rec["victims"] = len(rep.Victims)
	rec["candidate_mb"] = rep.TotalMB
	rec["killed"] = killed
	rec["killed_mb"] = killedMB
	rec["failed"] = failed
	if rep.Note != "" {
		rec["note"] = rep.Note
	}
	_ = h.lg.Append(rec)
}

func tierName(orphansOnly bool) string {
	if orphansOnly {
		return "orphans"
	}
	return "full"
}

// freeMB is the current free-memory reading in MB, for the before/after
// delta on an auto_relief record.
func (h *daemonHandler) freeMB() float64 {
	s := h.lastSystem()
	if s.PageBytes == 0 {
		return 0
	}
	return float64(s.FreePages) * float64(s.PageBytes) / 1e6
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
