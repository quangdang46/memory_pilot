package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"memory_pilot/internal/model"
)

// Anomaly detection: two failure shapes the orphan/idle selection cannot see.
//
//   - crash_loop: the same executable keeps respawning — an app that crashes
//     on launch and is restarted by its launcher, or a helper stuck in a
//     restart cycle. Each instance is young, so mpguard's age floor would
//     never select it; the daemon names the pids explicitly instead.
//   - memory_spike: a process whose footprint jumps by hundreds of MB inside
//     one process tick. It is working, not idle, so the normal selection
//     skips it — but at Critical, a runaway allocation is exactly what must
//     stop.
//
// Both still go through mpguard --pid, which applies every identity
// protection (agents, keeps, listeners, terminals, system paths). The
// daemon's judgement chooses targets; it never signals anything itself.

const (
	// crashLoopWindow is how far back spawn events count.
	crashLoopWindow = 10 * time.Minute
	// crashLoopMinSpawns is the respawn count that makes a loop, not a retry.
	crashLoopMinSpawns = 5
	// crashLoopMinMB floors the footprint of instances worth killing — a
	// 2 MB helper respawning is a nuisance, not a memory problem.
	crashLoopMinMB = 32
	// crashLoopMaxInstances caps how many live instances an exe may have and
	// still count as a loop. Above it the exe is a service with normal
	// lifecycle churn, not a crash-restart cycle.
	crashLoopMaxInstances = 3
	// spikeMinDeltaMB is the single-tick footprint jump that counts as a
	// spike. Process samples land every 15 s; half a GB in that window is
	// not normal allocation behaviour.
	spikeMinDeltaMB = 512
	// spikeMinFootprintMB floors the total size — a spike to 300 MB is noise.
	spikeMinFootprintMB = 1024
	// anomalyCooldown bounds how often anomaly kills may run, shared across
	// kinds: two anomaly classes firing at once is one event, not two.
	anomalyCooldown = 10 * time.Minute
)

// detectAnomalies inspects one process snapshot for crash loops and memory
// spikes, records what it finds, and — when pressure authorises it — hands
// the named pids to mpguard. Called from the process-sample tick.
func (h *daemonHandler) detectAnomalies(snap model.ProcessSnapshot) {
	if !h.autoReliefAnomalies {
		h.noteProcPids(snap)
		return
	}
	h.mu.Lock()
	level := model.PressureLevel(h.lastLevel)
	h.mu.Unlock()

	var kills []anomalyKill
	for _, c := range h.crashLoopCandidates(snap) {
		// Record once per episode per exe, not once per tick — a loop that
		// persists is one fact, and the ledger is evidence, not a firehose.
		if h.anomalyRecorded("crash_loop", c.exe, snap.At) {
			h.lg.Append(map[string]any{
				"kind": "anomaly", "anomaly": "crash_loop", "at": snap.At,
				"exe": c.exe, "spawns": c.spawns, "pids": c.pids,
				"kernel_level": int(level),
			})
		}
		// Crash loops are killed from Warn up: the loop itself is the defect,
		// and each respawn is a fresh leak window.
		if level >= model.LevelWarn {
			kills = append(kills, anomalyKill{trigger: "crash_loop", pids: c.pids})
		}
	}
	for _, s := range h.spikeCandidates(snap) {
		key := fmt.Sprintf("%d", s.pid)
		if h.anomalyRecorded("memory_spike", key, snap.At) {
			h.lg.Append(map[string]any{
				"kind": "anomaly", "anomaly": "memory_spike", "at": snap.At,
				"pid": s.pid, "name": s.name, "exe": s.exe,
				"footprint_mb": s.footprintMB, "delta_mb": s.deltaMB,
				"kernel_level": int(level),
			})
		}
		// A spike means the process is working — killing it is only justified
		// at Critical, where the alternative is the OOM dialog.
		if level >= model.LevelCritical {
			kills = append(kills, anomalyKill{trigger: "memory_spike", pids: []int32{s.pid}})
		}
	}
	h.noteProcPids(snap)
	if len(kills) == 0 {
		return
	}
	h.mu.Lock()
	tooSoon := !h.lastAnomalyKillAt.IsZero() && snap.At.Sub(h.lastAnomalyKillAt) < anomalyCooldown
	if !tooSoon {
		h.lastAnomalyKillAt = snap.At
	}
	h.mu.Unlock()
	if tooSoon {
		return
	}
	h.runAnomalyKills(kills, level, snap.At)
}

type anomalyKill struct {
	trigger string
	pids    []int32
}

// anomalyRecorded reports whether this anomaly key was already logged inside
// the cooldown window, and claims the slot when it was not. Detection is
// continuous but the ledger records episodes, not ticks.
func (h *daemonHandler) anomalyRecorded(kind, key string, at time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.anomalySeen == nil {
		h.anomalySeen = map[string]time.Time{}
	}
	k := kind + "|" + key
	if t, ok := h.anomalySeen[k]; ok && at.Sub(t) < anomalyCooldown {
		return false
	}
	h.anomalySeen[k] = at
	return true
}

// crashLoopCandidate is one exe in a respawn loop, with the live pids to kill.
type crashLoopCandidate struct {
	exe    string
	spawns int
	pids   []int32
}

// procIdent is the full process identity used to key per-tick state. A bare
// pid is not an identity: the kernel recycles pids, and a recycled pid whose
// new process is larger would read as a >512 MB "spike" and get killed at
// Critical. Keying on (pid, start) makes a recycle look like a new process —
// no delta, no false spike.
type procIdent struct {
	pid       int32
	startSec  int64
	startUsec int64
}

func identKey(id model.ProcessIdentity) procIdent {
	return procIdent{pid: id.Pid, startSec: id.StartTime.Unix(),
		startUsec: int64(id.StartTime.Nanosecond() / 1000)}
}

// spikeSample is one process that jumped in footprint since the last tick.
type spikeSample struct {
	pid         int32
	name        string
	exe         string
	footprintMB int64
	deltaMB     int64
}

// crashLoopCandidates finds executables that spawned too often inside the
// window and still have live instances worth killing.
func (h *daemonHandler) crashLoopCandidates(snap model.ProcessSnapshot) []crashLoopCandidate {
	// Count live instances per exe and their spawn recency is already tracked
	// by noteProcPids; here we only need exe -> current pids.
	byExe := map[string][]int32{}
	fp := map[int32]uint64{}
	for _, p := range snap.Processes {
		exe := p.Identity.Executable
		if !strings.Contains(exe, "/") {
			continue
		}
		fp[p.Identity.Pid] = p.FootprintBytes
		byExe[exe] = append(byExe[exe], p.Identity.Pid)
	}
	var out []crashLoopCandidate
	h.mu.Lock()
	spawnTimes := h.spawnTimes
	h.mu.Unlock()
	for exe, times := range spawnTimes {
		if len(times) < crashLoopMinSpawns {
			continue
		}
		live := byExe[exe]
		// A crash loop is a singleton failure: one instance dies, the next
		// respawns. An exe with many concurrent instances is a busy service
		// (devin's ten helpers, Chrome's renderer pool, a node fleet) whose
		// spawns are lifecycle, not crashes — measured live 2026-11-28, every
		// long-running agent on the machine was flagged without this cap.
		if len(live) > crashLoopMaxInstances {
			continue
		}
		if len(live) == 0 {
			continue
		}
		// Only count instances big enough to matter.
		var pids []int32
		for _, pid := range live {
			if fp[pid] >= crashLoopMinMB<<20 {
				pids = append(pids, pid)
			}
		}
		if len(pids) == 0 {
			continue
		}
		out = append(out, crashLoopCandidate{exe: exe, spawns: len(times), pids: pids})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].spawns > out[j].spawns })
	return out
}

// spikeCandidates compares each process's footprint with the previous tick's.
// A jump of spikeMinDeltaMB in one interval, landing above spikeMinFootprintMB,
// is a runaway allocation signature.
func (h *daemonHandler) spikeCandidates(snap model.ProcessSnapshot) []spikeSample {
	h.mu.Lock()
	prev := h.prevProcFp
	h.mu.Unlock()
	var out []spikeSample
	for _, p := range snap.Processes {
		old, ok := prev[identKey(p.Identity)]
		if !ok || p.FootprintBytes <= old {
			continue
		}
		delta := int64(p.FootprintBytes - old)
		fpMB := int64(p.FootprintBytes) >> 20
		if delta < spikeMinDeltaMB<<20 || fpMB < spikeMinFootprintMB {
			continue
		}
		name := p.Identity.Name
		if name == "" {
			name = p.Identity.Executable
			if i := strings.LastIndexByte(name, '/'); i >= 0 {
				name = name[i+1:]
			}
		}
		out = append(out, spikeSample{
			pid: p.Identity.Pid, name: name, exe: p.Identity.Executable,
			footprintMB: fpMB, deltaMB: delta >> 20,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].deltaMB > out[j].deltaMB })
	return out
}

// noteProcPids records this snapshot for the next tick's comparisons: which
// pids are new (spawn events for crash-loop detection) and their footprints
// (for spike deltas).
func (h *daemonHandler) noteProcPids(snap model.ProcessSnapshot) {
	now := snap.At
	cutoff := now.Add(-crashLoopWindow)
	h.mu.Lock()
	defer h.mu.Unlock()
	// The first snapshot after daemon start is a baseline, not a spawn storm:
	// every process already running would otherwise count as a fresh spawn and
	// any exe with enough instances trips crash-loop on tick one.
	baseline := h.prevProcPids == nil
	if h.prevProcPids == nil {
		h.prevProcPids = map[procIdent]bool{}
		h.prevProcFp = map[procIdent]uint64{}
		h.spawnTimes = map[string][]time.Time{}
	}
	live := make(map[procIdent]bool, len(snap.Processes))
	fp := make(map[procIdent]uint64, len(snap.Processes))
	for _, p := range snap.Processes {
		k := identKey(p.Identity)
		live[k] = true
		fp[k] = p.FootprintBytes
		if baseline || h.prevProcPids[k] {
			continue
		}
		// First sighting of this pid = a spawn. Key on the image path: two
		// different apps named "node" are different workloads.
		key := p.Identity.Executable
		if !strings.Contains(key, "/") {
			key = p.Identity.Name
		}
		if key == "" {
			continue
		}
		h.spawnTimes[key] = append(h.spawnTimes[key], now)
	}
	h.prevProcPids = live
	h.prevProcFp = fp
	// Prune spawn history outside the window and empty keys.
	for k, times := range h.spawnTimes {
		kept := times[:0]
		for _, t := range times {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(h.spawnTimes, k)
			continue
		}
		h.spawnTimes[k] = kept
	}
}

// runAnomalyKills hands the judged pids to mpguard --pid. Same contract as
// autoRelief: separate binary, JSON report, every outcome in the ledger.
func (h *daemonHandler) runAnomalyKills(kills []anomalyKill, level model.PressureLevel, at time.Time) {
	freeBefore := h.freeMB()
	mp := findMPGuard()
	if mp == "" {
		_ = h.lg.Append(map[string]any{"kind": "auto_relief", "at": at,
			"kernel_level": int(level), "trigger": "anomaly",
			"result": "mpguard_not_found", "free_mb_before": freeBefore})
		return
	}
	// One mpguard invocation per trigger kind — merging every flagged pid
	// into a single call keeps the ledger to a handful of rows per episode
	// instead of one auto_relief record per exe.
	byTrigger := map[string][]int32{}
	for _, k := range kills {
		byTrigger[k.trigger] = append(byTrigger[k.trigger], k.pids...)
	}
	for trigger, pids := range byTrigger {
		args := make([]string, 0, len(pids))
		for _, pid := range pids {
			args = append(args, fmt.Sprint(pid))
		}
		go h.runMPGuard(mp, level, false, freeBefore,
			[]string{"--pid", strings.Join(args, ",")}, trigger)
	}
}
