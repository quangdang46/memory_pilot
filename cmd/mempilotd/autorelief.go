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
// processes, so it gets its own floor.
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

// mpguardCandidates lists where the helper binary may live, most likely
// first. The daemon's own directory wins: `make build` puts both binaries in
// bin/, which is also where the launchd plist points.
func mpguardCandidates(exePath, home, pathEnv string) []string {
	var out []string
	if exePath != "" {
		out = append(out, filepath.Join(filepath.Dir(exePath), "mpguard"))
	}
	if home != "" {
		out = append(out, filepath.Join(home, "bin", "mpguard"),
			filepath.Join(home, ".local", "bin", "mpguard"))
	}
	out = append(out, "/opt/homebrew/bin/mpguard", "/usr/local/bin/mpguard")
	for _, dir := range strings.Split(pathEnv, string(os.PathListSeparator)) {
		if dir != "" {
			out = append(out, filepath.Join(dir, "mpguard"))
		}
	}
	return out
}

func findMPGuard() string {
	exe, _ := os.Executable()
	home, _ := os.UserHomeDir()
	for _, p := range mpguardCandidates(exe, home, os.Getenv("PATH")) {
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
// Every invocation is recorded: what ran, what it selected, what it
// signalled, and how much free memory moved. An autonomous kill that leaves
// no trace is indistinguishable from a bug, which is exactly the failure the
// ledger exists to prevent.
func (h *daemonHandler) autoRelief(level model.PressureLevel) {
	// Only Critical authorises a kill. Warn still gets the recommendation and
	// the notification — the owner can act on those — but an autonomous
	// SIGTERM is reserved for the level where doing nothing risks the OOM
	// dialog the product exists to prevent. Measured 2026-11-07: the first
	// live fire happened at Warn and took down processes the owner wanted
	// kept; the bar moved up the same day.
	if level < model.LevelCritical || !h.autoReliefEnabled {
		return
	}
	h.mu.Lock()
	if !h.lastAutoReliefAt.IsZero() && time.Since(h.lastAutoReliefAt) < autoReliefCooldown {
		h.mu.Unlock()
		return
	}
	h.lastAutoReliefAt = time.Now()
	h.mu.Unlock()

	freeBefore := h.freeMB()
	mp := findMPGuard()
	if mp == "" {
		_ = h.lg.Append(map[string]any{"kind": "auto_relief", "at": time.Now(),
			"kernel_level": int(level), "result": "mpguard_not_found",
			"keep": h.autoReliefKeep, "free_mb_before": freeBefore})
		return
	}
	go h.runMPGuard(mp, level, freeBefore)
}

// runMPGuard executes mpguard --json and writes the outcome to the ledger.
// It runs in a goroutine: the helper takes seconds (scan + grace period) and
// the system tick must not stall behind it.
func (h *daemonHandler) runMPGuard(mp string, level model.PressureLevel, freeBefore float64) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	args := []string{"--yes", "--json", "--escalate-after", "5s"}
	if len(h.autoReliefKeep) > 0 {
		args = append(args, "--keep", strings.Join(h.autoReliefKeep, ","))
	}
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
