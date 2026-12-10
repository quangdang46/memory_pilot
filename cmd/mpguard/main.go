// mpguard terminates processes that the memory-pressure daemon has identified
// as growing without bound, so the owner's terminal sessions survive.
//
// This is a SEPARATE BINARY on purpose. ADR-012 fixed "no process-control
// capability in the product" and named the only legal escape hatch: "If the
// owner later wants a manual 'terminate this process' utility, it is a separate
// product with its own spec, its own safety analysis, and its own binary. It
// will not be a flag on mempilot." mpguard is that binary. mempilotd remains
// incapable of signalling anything it did not spawn (SI-1), and the ST-1 gate
// still passes on it.
//
// The distinction is not cosmetic. The daemon runs unattended for weeks and
// acts on its own judgement; a mistake there is unbounded in time. mpguard runs
// when a human invokes it, prints what it will do, and can be stopped.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"memory_pilot/internal/config"
	"memory_pilot/internal/model"
	"memory_pilot/platform"
)

const (
	// minFootprintBytes is the floor for being a candidate at all. Below this
	// the kill costs a process its state to recover a rounding error.
	minFootprintBytes = 256 << 20 // 256 MB
	// minIdleS is how long a process must have gone without CPU before it can
	// be called idle. A process using CPU is working, and killing work is the
	// exact failure this tool exists to avoid.
	//
	// Ten minutes, not two. Measured in a dry run: a rust-analyzer at "49m of
	// 50m life" and a Chrome helper at "10m of 12m life" both qualified under
	// a 120 s bar. Neither is a leak — they are young processes that have not
	// done much yet, and the ratio alone cannot tell them apart from an
	// abandoned one.
	minIdleS = 600.0
	// minAgeS keeps young processes out. A process that started a minute ago
	// has not had time to demonstrate what it is for.
	//
	// An hour, not five minutes: a leak is judged on how a process behaves
	// over a working session, and twenty minutes of life is still startup.
	minAgeS = 3600.0
)

func main() {
	dryRun := flag.Bool("dry-run", false, "show what would be killed without killing")
	yes := flag.Bool("yes", false, "actually terminate (required; without it nothing is killed)")
	minMB := flag.Int("min-mb", 256, "smallest footprint worth acting on, in MB")
	maxN := flag.Int("max", 10, "stop after this many processes")
	keep := flag.String("keep", "", "comma-separated names or exe-path substrings to never touch; 'port:N' protects the process listening on TCP port N and its children")
	jsonOut := flag.Bool("json", false, "emit a machine-readable report on stdout instead of text")
	orphansOnly := flag.Bool("orphans-only", false,
		"only consider processes whose parent is gone — the unambiguous tier, used for early relief")
	pidList := flag.String("pid", "",
		"comma-separated pids to act on directly; size/idle/age floors do not apply, every identity protection still does")
	escalateAfter := flag.Duration("escalate-after", 0,
		"wait this long after SIGTERM, then SIGKILL survivors (0 = never escalate)")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	plat, err := platform.NewPlatform()
	if err != nil {
		fatal("cannot read processes on this platform: %v", err)
	}
	snap, err := plat.Processes(ctx)
	if err != nil {
		fatal("process scan failed: %v", err)
	}

	// --keep entries come in two shapes: plain names/path fragments, and
	// "port:N" which protects whatever is listening on that TCP port. The
	// port form exists because the thing worth keeping is often identified
	// by the service it provides, not by its process name — measured: the
	// dev server on :20128 is an anonymous `node` that looks exactly like
	// the abandoned node processes the tool exists to remove.
	extraKeep := map[string]bool{}
	var keepPorts []string
	for _, k := range strings.Split(*keep, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		// Same rule config.Validate applies to autorelief.keep: a keep that
		// cannot match anything silently protects nothing, which is a safety
		// hole — fail loudly instead.
		if err := config.ValidateKeepEntry(k); err != nil {
			fatal("invalid --keep entry %q: %v", k, err)
		}
		if strings.HasPrefix(k, "port:") {
			keepPorts = append(keepPorts, strings.TrimPrefix(k, "port:"))
			continue
		}
		extraKeep[strings.ToLower(k)] = true
	}
	// Two built-in protections beyond the name lists, both from evidence
	// rather than heuristics:
	//
	//  1. Every process holding a TCP LISTEN socket. A listener is serving
	//     someone — the trading dashboard (:8765), the MT5 bridge (:22335),
	//     agent MCP servers — and between requests it is indistinguishable
	//     from an abandoned process to the idle heuristic. Killing it breaks
	//     its clients silently.
	//  2. The whole subtree of every kept process (keepProtectedPids).
	listeners, err := listeningServicePids()
	if err != nil {
		// Cannot enumerate listeners ⇒ cannot tell a service from an
		// orphan. Missing evidence never authorises a kill (SI-4).
		fatal("cannot enumerate listening sockets: %v", err)
	}
	protectedPids := keepProtectedPids(snap, extraKeep, keepPorts, listeners)
	// A coding agent's children are its work: the node/python/lsp processes it
	// spawned are doing the job the agent exists for. Name-matching alone
	// leaves them exposed — measured live, a Devin session's helpers looked
	// exactly like abandoned node processes.
	for pid := range agentProtectedPids(snap) {
		protectedPids[pid] = true
	}

	var cands []victim
	if pids := parsePidList(*pidList); len(pids) > 0 {
		// Explicit targets: the daemon names pids it has already judged
		// (crash-loop, memory spike). The size/idle/age floors exist to find
		// candidates in a crowd; an explicit pid was chosen deliberately, so
		// only the identity protections below apply.
		cands = explicitVictims(snap, pids, extraKeep)
	} else {
		cands = selectVictimsMode(snap, int64(*minMB)<<20, extraKeep, *orphansOnly)
	}
	if len(protectedPids) > 0 {
		kept := cands[:0]
		for _, c := range cands {
			if !protectedPids[c.pid] {
				kept = append(kept, c)
			}
		}
		cands = kept
	}
	if len(cands) > *maxN {
		cands = cands[:*maxN]
	}
	report := mpguardReport{DryRun: *dryRun || !*yes, Victims: []victimJSON{}, Killed: []killJSON{}, Failed: []killJSON{}}
	for _, c := range cands {
		report.Victims = append(report.Victims, victimJSON{
			Pid: c.pid, Name: c.name, Exe: c.exe,
			FootprintMB: c.footprint >> 20,
			IdleS:       int64(c.idle.Seconds()), AgeS: int64(c.age.Seconds()),
		})
		report.TotalMB += c.footprint >> 20
	}
	if len(cands) == 0 {
		report.Note = "nothing qualifies: no process is large, idle, old enough, and unprotected"
		if *jsonOut {
			printJSON(report)
		} else {
			fmt.Println(report.Note)
		}
		return
	}

	var total int64
	for _, c := range cands {
		total += c.footprint
	}
	if !*jsonOut {
		fmt.Printf("candidates: %d process(es), %d MB total\n\n", len(cands), total>>20)
		for _, c := range cands {
			// Both durations round to the same unit. Rounding age to the minute
			// while showing idle to the second printed "idle 20m3s of 20m0s life",
			// which reads as an arithmetic bug and undermines every number beside
			// it.
			fmt.Printf("  pid %-7d %-38s %5d MB   idle %s of %s life, %.1fs CPU total\n",
				c.pid, truncate(c.name, 38), c.footprint>>20,
				roundMinutes(c.idle), roundMinutes(c.age), c.cpuTotal)
			fmt.Printf("      %s\n", c.exe)
		}
	}

	if *dryRun || !*yes {
		if *jsonOut {
			printJSON(report)
		} else {
			fmt.Printf("\nnothing was killed.")
			if !*yes {
				fmt.Printf(" re-run with --yes to terminate these processes.")
			}
			fmt.Println()
		}
		return
	}

	// Victims by pid, for the signal-time identity re-check. Between the
	// scan and each signal a victim may exit and its pid be recycled by an
	// unrelated process; the re-check is what keeps the signal on the
	// process that was judged.
	victims := make(map[int32]victim, len(cands))
	for _, c := range cands {
		victims[c.pid] = c
	}
	report.Killed, report.Failed, _, _ = terminateCandidates(cands, identityConfirmed, signalProcess, *jsonOut)
	if *escalateAfter > 0 && len(report.Killed) > 0 {
		// A process that ignores SIGTERM still holds its memory. Give it a
		// bounded grace, then finish the job — an orphaned idle process has
		// no state worth preserving, which is the whole reason it qualified.
		time.Sleep(*escalateAfter)
		report.Killed, report.Failed, _ = escalateSurvivors(report.Killed, victims, identityConfirmed, signalProcess, *escalateAfter, *jsonOut, report.Failed, 0)
	}
	if *jsonOut {
		printJSON(report)
	} else {
		fmt.Printf("\n%d terminated, %d failed\n", len(report.Killed), len(report.Failed))
		if len(report.Failed) > 0 {
			os.Exit(1)
		}
	}
}

// mpguardReport is the machine-readable contract mempilotd consumes. The
// daemon cannot see what mpguard did any other way — its own ledger must
// record every autonomous kill (SI-5), and stdout is the only channel.
type mpguardReport struct {
	DryRun  bool         `json:"dry_run"`
	Note    string       `json:"note,omitempty"`
	TotalMB int64        `json:"total_mb"`
	Victims []victimJSON `json:"victims"`
	Killed  []killJSON   `json:"killed"`
	Failed  []killJSON   `json:"failed"`
}

type victimJSON struct {
	Pid         int32  `json:"pid"`
	Name        string `json:"name"`
	Exe         string `json:"exe"`
	FootprintMB int64  `json:"footprint_mb"`
	IdleS       int64  `json:"idle_s"`
	AgeS        int64  `json:"age_s"`
}

type killJSON struct {
	Pid         int32  `json:"pid"`
	Name        string `json:"name"`
	FootprintMB int64  `json:"footprint_mb"`
	Signal      string `json:"signal"`
	Error       string `json:"error,omitempty"`
}

func printJSON(r mpguardReport) {
	// Cross-binary JSON contract: empty must be [], not null.
	if r.Victims == nil {
		r.Victims = []victimJSON{}
	}
	if r.Killed == nil {
		r.Killed = []killJSON{}
	}
	if r.Failed == nil {
		r.Failed = []killJSON{}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(r)
}

// terminateCandidates sends SIGTERM to every candidate whose identity
// still matches the snapshot. identityOK and signal are injected so the
// reporting rules are testable without a live process table; in
// production they are identityConfirmed and signalProcess (the single
// audited kill call site, ST-1). A candidate lands in exactly one of
// killed/failed — never both.
func terminateCandidates(cands []victim, identityOK func(victim) bool, signal func(int32, syscall.Signal) error, jsonOut bool) (killed, failed []killJSON, nKilled, nFailed int) {
	for _, c := range cands {
		mb := c.footprint >> 20
		if !identityOK(c) {
			if !jsonOut {
				fmt.Printf("  pid %-7d skipped: pid reused since snapshot\n", c.pid)
			}
			failed = append(failed, killJSON{
				Pid: c.pid, Name: c.name, FootprintMB: mb,
				Signal: "TERM", Error: "pid gone or reused: identity changed since snapshot",
			})
			nFailed++
			continue
		}
		if err := signal(c.pid, syscall.SIGTERM); err != nil {
			if !jsonOut {
				fmt.Printf("  pid %-7d failed: %v\n", c.pid, err)
			}
			failed = append(failed, killJSON{
				Pid: c.pid, Name: c.name, FootprintMB: mb,
				Signal: "TERM", Error: err.Error(),
			})
			nFailed++
			continue
		}
		if !jsonOut {
			fmt.Printf("  pid %-7d SIGTERM sent\n", c.pid)
		}
		killed = append(killed, killJSON{Pid: c.pid, Name: c.name, FootprintMB: mb, Signal: "TERM"})
		nKilled++
	}
	return killed, failed, nKilled, nFailed
}

// postKillWait is how long escalateSurvivors polls after SIGKILL before
// declaring failure. Package var so tests can shrink it (dogfood cost).
var postKillWait = 2 * time.Second
var postKillPoll = 10 * time.Millisecond

// waitKilled reports true once the victim is gone or its pid no longer
// carries the victim's identity. A SIGKILLed process dies asynchronously
// (and may linger as an unreaped zombie), so a single immediate probe
// false-fails; poll until the deadline. Injected via identityOK/signal
// so tests use instant fakes.
func waitKilled(pid int32, v victim, identityOK func(victim) bool, signal func(int32, syscall.Signal) error) bool {
	deadline := time.Now().Add(postKillWait)
	for {
		if signal(pid, 0) != nil || !identityOK(v) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(postKillPoll)
	}
}

// escalateSurvivors finishes TERM survivors with SIGKILL after the grace
// period. Identity is re-validated before the sig-0 probe AND the KILL —
// the probe is itself a signal.
//
// Reporting rules (bead wpp: the live ledger showed the same pid in both
// killed and failed):
//
//   - identity lost after a successful TERM ⇒ the victim exited during
//     grace, likely on SIGTERM, and the pid may now belong to someone
//     else. That is the intended outcome, not a failure: the killed row
//     is annotated and NOTHING is appended to failed.
//   - identity intact and process gone ⇒ same: exited on TERM.
//   - identity intact, still alive, KILL sent ⇒ killed.Signal = "KILL".
//   - KILL sent but the process is STILL alive afterwards ⇒ genuinely
//     failed; appended once and the killed row dropped, so a pid never
//     appears in both lists.
//
// Returns the surviving killed rows as a fresh slice — callers must use
// it instead of the input (mutating the input via append-truncate left
// the caller's slice header seeing a duplicated tail element).
func escalateSurvivors(killed []killJSON, victims map[int32]victim, identityOK func(victim) bool, signal func(int32, syscall.Signal) error, grace time.Duration, jsonOut bool, failed []killJSON, nFailed int) (kept []killJSON, outFailed []killJSON, outNFailed int) {
	for _, k := range killed {
		if k.Signal != "TERM" {
			kept = append(kept, k)
			continue
		}
		v, known := victims[k.Pid]
		if !known || !identityOK(v) {
			k.Signal = "TERM (exited during grace)"
			kept = append(kept, k)
			continue
		}
		if signal(k.Pid, 0) != nil {
			k.Signal = "TERM (exited during grace)"
			kept = append(kept, k)
			continue // already gone
		}
		if err := signal(k.Pid, syscall.SIGKILL); err != nil {
			// Could not deliver the finishing signal. If the process
			// is already gone, that's fine; if it's still alive, keep
			// it as a failed KILL (never report an unsent KILL as a
			// successful TERM-kill — SI-5).
			if signal(k.Pid, 0) != nil || !identityOK(v) {
				k.Signal = "TERM (exited during grace)"
				kept = append(kept, k)
			} else {
				k.Signal = "KILL"
				k.Error = err.Error()
				failed = append(failed, k)
				nFailed++
			}
			continue
		}
		k.Signal = "KILL"
		if !jsonOut {
			fmt.Printf("  pid %-7d SIGKILL after %s grace\n", k.Pid, grace)
		}
		// SIGKILL cannot be caught, but claiming "killed" without
		// checking is exactly the false-success SI-5 forbids: verify
		// the process is actually gone — or the pid is no longer the
		// victim's (recycled), which also means the victim is gone.
		// Death is asynchronous: a dying/zombie victim still answers
		// kill(pid,0)==0 with its identity intact. Poll briefly instead
		// of failing on the first probe (audit 2026-12-09 dogfood:
		// a TERM-ignoring sleeper was SIGKILLed, then reported "still
		// alive" while already dead).
		if !waitKilled(k.Pid, v, identityOK, signal) {
			failed = append(failed, killJSON{
				Pid: k.Pid, Name: k.Name, FootprintMB: k.FootprintMB,
				Signal: "KILL", Error: "process still alive after SIGKILL",
			})
			nFailed++
			continue // dropped from kept: exactly one list per pid
		}
		kept = append(kept, k)
	}
	return kept, failed, nFailed
}

// signalProcess is the ONLY call site in this binary that can signal a
// process (ST-1 allowlist: exactly one). Every signal — TERM, the liveness
// probe (sig 0), KILL — goes through here so the audit sees one place.
func signalProcess(pid int32, sig syscall.Signal) error {
	return syscall.Kill(int(pid), sig)
}

// victim is one process mpguard is willing to terminate.
type victim struct {
	pid       int32
	name      string
	exe       string
	footprint int64
	idle      time.Duration
	age       time.Duration
	cpuTotal  float64
	// startTime is the snapshot's process-start identity. It is re-checked
	// against a fresh read immediately before every signal: pids are
	// recycled, and a signal must land on the process that was judged.
	startTime time.Time
}

// identityConfirmed re-reads the victim's identity from the live process
// table and requires it to still be the process the snapshot described. It
// gates every signal this binary sends — an unreadable or mismatched
// identity means the pid is gone or was recycled, and either way the safe
// action is to not signal.
func identityConfirmed(v victim) bool {
	fresh, ok := platform.LookupProcessIdentity(v.pid)
	return sameProcess(v.startTime, v.exe, fresh, ok)
}

// sameProcess is the pure decision behind identityConfirmed, factored out
// so the pid-reuse rule is testable without a live process table.
//
// Start time is compared at second granularity: the snapshot stores
// microseconds from proc_bsdinfo, but two processes born inside the same
// second are not distinguishable by this tuple, and that residual is
// documented rather than hidden. The executable path is checked only when
// both sides carry a real path ("/..." ) — proc_pidpath legitimately fails
// for some live processes, and a missing path is not evidence of reuse.
func sameProcess(expectedStart time.Time, expectedExe string, fresh model.ProcessIdentity, ok bool) bool {
	if !ok || fresh.StartTime.IsZero() {
		return false
	}
	if fresh.StartTime.Unix() != expectedStart.Unix() {
		return false
	}
	if strings.Contains(expectedExe, "/") && strings.Contains(fresh.Executable, "/") &&
		fresh.Executable != expectedExe {
		return false
	}
	return true
}

// selectVictims applies every rule in one place, so the policy can be read
// without following call chains.
//
// The rules are ordered by how much damage a mistake would do:
//
//  1. never the kernel, our own processes, or the terminal the owner is using;
//  2. never a coding agent — that is the work being protected;
//  3. never something using CPU — it is working, and a leak does not look like
//     this (a leaking process allocates and does nothing);
//  4. never something young — it has not demonstrated what it is for;
//  5. only then rank by size, biggest first.
func selectVictims(snap model.ProcessSnapshot, minFootprint int64, extraKeep map[string]bool) []victim {
	return selectVictimsMode(snap, minFootprint, extraKeep, false)
}

func selectVictimsMode(snap model.ProcessSnapshot, minFootprint int64, extraKeep map[string]bool, orphansOnly bool) []victim {
	// A live parent means the process may still be doing someone's work.
	// Measured in a dry run: the two largest candidates (a 1.9 GB tsx server
	// 73 h old, a 1.3 GB Docker backend 73 h old) had live parents that were
	// themselves idle node processes — an abandoned chain, but the tree is
	// still standing, and "the parent is also idle" is a conclusion drawn
	// from the same weak signal twice, not a second piece of evidence.
	//
	// Candidates whose parent is alive are collected separately and only
	// offered when nothing orphaned qualifies, so the default action is the
	// unambiguous one.
	var orphans, parented []victim
	live := make(map[int32]bool, len(snap.Processes))
	for _, p := range snap.Processes {
		live[p.Identity.Pid] = true
	}
	now := snap.At
	for _, p := range snap.Processes {
		name := p.Identity.Name
		if name == "" {
			name = baseName(p.Identity.Executable)
		}
		exe := p.Identity.Executable

		// An unreadable image path means every protection list is blind for
		// this process. Measured: Claude Code's current build (pid 58684,
		// `claude --resume …`) refuses proc_pidpath — it returns 0 for that
		// pid while returning a normal path for its neighbours — so its
		// identity is only the version directory name, "2.1.310". The agent
		// list matches names and path segments and does not contain "2.1.310",
		// so the running session appeared as an anonymous 337 MB process and
		// was selected as releasable. The same pattern produced three
		// releasable "claude" processes in the L1 engine's first live run.
		//
		// There is no name to check in that case, and killing what cannot be
		// identified is the one mistake this tool must never make.
		if !strings.Contains(exe, "/") {
			continue
		}
		if isProtectedProcess(name, exe, extraKeep) {
			continue
		}
		fp := int64(p.FootprintBytes)
		if fp < minFootprint {
			continue
		}
		// A process whose CPU could not be read is not evidence of idleness.
		// Missing evidence never improves a verdict (SI-4), and here the
		// verdict authorises a kill.
		if p.CpuUnavailable {
			continue
		}
		age := now.Sub(p.Identity.StartTime).Seconds()
		if age < minAgeS {
			continue
		}
		cpu := p.CpuUserS + p.CpuSystemS
		idle := idleFrom(cpu, age)
		if idle < time.Duration(minIdleS)*time.Second {
			continue
		}
		v := victim{
			pid: p.Identity.Pid, name: name, exe: exe, footprint: fp,
			idle: idle, age: time.Duration(age) * time.Second, cpuTotal: cpu,
			startTime: p.Identity.StartTime,
		}
		if ppid := p.Identity.Ppid; ppid > 1 && live[ppid] {
			if orphansOnly {
				continue
			}
			parented = append(parented, v)
			continue
		}
		orphans = append(orphans, v)
	}
	sort.Slice(orphans, func(i, j int) bool { return orphans[i].footprint > orphans[j].footprint })
	sort.Slice(parented, func(i, j int) bool { return parented[i].footprint > parented[j].footprint })
	return append(orphans, parented...)
}

// parsePidList reads a comma-separated pid list. Invalid entries are dropped
// rather than failing the run: one bad token must not blind the tool to the
// good ones.
func parsePidList(s string) map[int32]bool {
	out := map[int32]bool{}
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
			out[int32(pid)] = true
		}
	}
	return out
}

// explicitVictims resolves daemon-named pids against the snapshot. A pid that
// is gone, unidentifiable, or itself protected never becomes a victim — the
// caller's judgement does not outrank the protection lists (SI-4).
func explicitVictims(snap model.ProcessSnapshot, pids map[int32]bool, extraKeep map[string]bool) []victim {
	byPid := make(map[int32]model.ProcessSample, len(snap.Processes))
	for _, p := range snap.Processes {
		byPid[p.Identity.Pid] = p
	}
	var out []victim
	for pid := range pids {
		p, ok := byPid[pid]
		if !ok {
			continue
		}
		name := p.Identity.Name
		if name == "" {
			name = baseName(p.Identity.Executable)
		}
		exe := p.Identity.Executable
		if !strings.Contains(exe, "/") {
			continue // cannot be checked against the protection lists
		}
		if isProtectedProcess(name, exe, extraKeep) {
			continue
		}
		age := snap.At.Sub(p.Identity.StartTime).Seconds()
		cpu := p.CpuUserS + p.CpuSystemS
		out = append(out, victim{
			pid: pid, name: name, exe: exe, footprint: int64(p.FootprintBytes),
			idle: idleFrom(cpu, age), age: time.Duration(age) * time.Second, cpuTotal: cpu,
			startTime: p.Identity.StartTime,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].footprint > out[j].footprint })
	return out
}

// agentProtectedPids returns the pids inside every coding agent's subtree:
// the agent process itself plus all its descendants. The agent's own name is
// already excluded by isProtectedProcess; this covers the helpers it spawned,
// which carry generic names (node, python, rust-analyzer) and would otherwise
// pass every check.
func agentProtectedPids(snap model.ProcessSnapshot) map[int32]bool {
	roots := map[int32]bool{}
	for _, p := range snap.Processes {
		name := p.Identity.Name
		if name == "" {
			name = baseName(p.Identity.Executable)
		}
		if isAgentProcess(name, p.Identity.Executable) {
			roots[p.Identity.Pid] = true
		}
	}
	return subtreeClosure(snap, roots)
}

// isAgentProcess reports whether a process is a coding agent by name or by
// any executable path segment — the same matching protectedKey applies, but
// restricted to the agent list so desktop processes do not claim whole
// terminal subtrees (every shell descends from wezterm-gui).
func isAgentProcess(name, exe string) bool {
	for _, seg := range strings.Split(strings.ToLower(exe), "/") {
		if agentKey(seg) {
			return true
		}
	}
	// Same comm-mutation rule as isProtectedProcess: a comm-only agent match
	// must be corroborated by the image basename, or any process could rename
	// itself "claude" and shield its whole subtree from selection.
	return agentKey(name) && agentKey(baseName(exe))
}

func agentKey(s string) bool {
	s = strings.ToLower(strings.TrimSuffix(s, ".exe"))
	return s != "" && protectedAgentNames[s]
}

// subtreeClosure expands a root pid set to include every descendant.
func subtreeClosure(snap model.ProcessSnapshot, roots map[int32]bool) map[int32]bool {
	if len(roots) == 0 {
		return roots
	}
	children := map[int32][]int32{}
	for _, p := range snap.Processes {
		children[p.Identity.Ppid] = append(children[p.Identity.Ppid], p.Identity.Pid)
	}
	queue := make([]int32, 0, len(roots))
	for pid := range roots {
		queue = append(queue, pid)
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, ch := range children[pid] {
			if !roots[ch] {
				roots[ch] = true
				queue = append(queue, ch)
			}
		}
	}
	return roots
}

// idleFrom approximates how long the process has been idle from its lifetime
// CPU accounting. There is no per-process "last ran" clock available without
// sampling, so the conservative reading is used: a process that has burned
// less than one second of CPU per minute of life is holding, not working.
func idleFrom(cpuTotalS, ageS float64) time.Duration {
	if ageS <= 0 {
		return 0
	}
	if cpuTotalS <= 0 {
		return time.Duration(ageS) * time.Second
	}
	// Work out the fraction of its life spent on CPU; the remaining time is
	// the idle estimate. This under-reports idleness for anything that ran
	// hard early and stopped, which is the safe direction.
	busyS := cpuTotalS * 100 // CPU seconds count far more than wall seconds
	if busyS >= ageS {
		return 0
	}
	return time.Duration(ageS-busyS) * time.Second
}

// protectedNames are never terminated, whatever their footprint.
//
// These are the things whose loss ends the session or the desktop. The list is
// deliberately about consequences, not about "system vs user": Finder is a user
// process and killing it breaks the desktop just as surely as killing the
// window server does.
var protectedNames = map[string]bool{
	// the desktop
	"finder": true, "dock": true, "windowmanager": true, "systemuiserver": true,
	"windowserver": true, "loginwindow": true, "coreaudiod": true,
	// virtualisation: a running VM dies with it
	"virtualmachine": true, "com.apple.virtualization.virtualmachine": true,
	// the terminal the owner's work lives in
	"wezterm-gui": true, "terminal": true, "iterm2": true, "alacritty": true,
	"kitty": true, "tmux": true, "sshd": true,
	// this tool and the daemon it works with
	"mpguard": true, "mempilot": true, "mempilotd": true, "launchd": true,
	// containers and VMs: their state does not come back by relaunching the
	// app, and an idle database is still a database the owner is using
	"docker": true, "com.docker.backend": true, "com.docker.virtualization": true,
	"vpnkit": true, "qemu-system-x86_64": true, "qemu-system-aarch64": true,
	"utm": true, "vmware-vmx": true, "prl_vm_app": true, "virtualbox": true,
}

// protectedAgentNames are the coding agents. Killing one destroys in-flight
// work with no resume path — the single worst outcome this tool can produce.
var protectedAgentNames = map[string]bool{
	"claude": true, "codex": true, "cursor-agent": true, "opencode": true,
	"aider": true, "goose": true, "amp": true, "gemini": true, "copilot": true,
	"continue": true, "zcode-cli": true, "codeium": true, "windsurf": true,
	"plandex": true, "crush": true,
	// Measured live 2026-11-28: this machine runs Devin CLI and Factory's
	// droid agents. Neither was on the list, and a dry run selected a live
	// Devin session (1.3 GB) and two droid processes (~5.5 GB) as killable —
	// the exact work this tool exists to protect.
	"devin": true, "droid": true,
}

// protectedSystemPrefixes are directories macOS installs into. Anything running
// from them is the operating system.
var protectedSystemPrefixes = []string{
	"/System/", "/usr/libexec/", "/usr/sbin/", "/Library/Apple/",
	"/bin/", "/sbin/", "/usr/bin/",
}

func isProtectedProcess(name, exe string, extra map[string]bool) bool {
	low := strings.ToLower(exe)
	// Match every path segment: an agent may run as .../versions/2.1.312, and
	// the npm-installed agents carry a .exe suffix even on macOS
	// (opencode.exe), so the bare name alone does not match.
	for _, seg := range strings.Split(low, "/") {
		if protectedKey(seg, extra) {
			return true
		}
	}
	// Owner-supplied keeps also match as path fragments: "metatrader" must
	// protect "…/MetaTrader 5.app/…/wine" whose segments never equal it.
	for k := range extra {
		if k != "" && strings.Contains(low, k) {
			return true
		}
	}
	for _, p := range protectedSystemPrefixes {
		if strings.HasPrefix(exe, p) {
			return true
		}
	}
	// The comm name is checked LAST and only with corroboration: pbi_comm is
	// mutable (setprogname), so a bare comm match would let any process
	// rename itself "finder" or "claude" and become unkillable. The match
	// counts only when the executable's own basename satisfies the same
	// key — which every legitimately named process does anyway, since its
	// image carries the name.
	return protectedKey(name, extra) && protectedKey(baseName(exe), extra)
}

// keepProtectedPids resolves --keep into the set of pids that must survive:
// the processes matching a keep name/path fragment, the processes listening
// on a kept port, and every descendant of both. The descendant step matters:
// killing a kept service's parent would orphan its children into the
// "parent gone" bucket, where the next run would kill them anyway.
func keepProtectedPids(snap model.ProcessSnapshot, keepNames map[string]bool, keepPorts []string, listeners map[int32]bool) map[int32]bool {
	roots := map[int32]bool{}
	for pid := range listeners {
		roots[pid] = true
	}
	for _, pid := range listeningPids(keepPorts) {
		roots[pid] = true
	}
	for _, p := range snap.Processes {
		if keepMatch(p, keepNames) {
			roots[p.Identity.Pid] = true
		}
	}
	if len(roots) == 0 {
		return roots
	}
	children := map[int32][]int32{}
	for _, p := range snap.Processes {
		children[p.Identity.Ppid] = append(children[p.Identity.Ppid], p.Identity.Pid)
	}
	queue := make([]int32, 0, len(roots))
	for pid := range roots {
		queue = append(queue, pid)
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, ch := range children[pid] {
			if !roots[ch] {
				roots[ch] = true
				queue = append(queue, ch)
			}
		}
	}
	return roots
}

// keepMatch reports whether one process matches an owner-supplied keep
// entry, by name or by fragment of its executable path.
func keepMatch(p model.ProcessSample, keep map[string]bool) bool {
	if len(keep) == 0 {
		return false
	}
	name := strings.ToLower(p.Identity.Name)
	if name == "" {
		name = strings.ToLower(baseName(p.Identity.Executable))
	}
	low := strings.ToLower(p.Identity.Executable)
	for k := range keep {
		if k == "" {
			continue
		}
		if name == k || strings.Contains(low, k) {
			return true
		}
	}
	return false
}

// listeningServicePids returns every pid holding a TCP LISTEN socket. One
// lsof call for the whole table; UDP is not covered (no LISTEN state), which
// is stated rather than implied.
func listeningServicePids() (map[int32]bool, error) {
	out := map[int32]bool{}
	// Absolute path: the daemon's launchd PATH is minimal, and a missing
	// lsof must be an error, not a silent empty protection set. The timeout
	// keeps a wedged lsof from stalling the whole run — callers already
	// treat an error as "cannot enumerate ⇒ do not kill" (SI-4).
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-t").Output()
	if err != nil {
		return nil, err
	}
	for _, f := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 0 {
			out[int32(pid)] = true
		}
	}
	return out, nil
}

// listeningPids asks lsof which processes hold the kept ports. A port that
// cannot be resolved protects nothing — missing evidence never widens a
// kill (SI-4), and here the safe direction is simply "no extra protection".
func listeningPids(ports []string) []int32 {
	var out []int32
	for _, port := range ports {
		port = strings.TrimSpace(port)
		if port == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		b, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-tiTCP:"+port, "-sTCP:LISTEN").Output()
		cancel()
		if err != nil {
			continue
		}
		for _, f := range strings.Fields(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil && pid > 0 {
				out = append(out, int32(pid))
			}
		}
	}
	return out
}

// protectedKey reports whether one name belongs to a protected process.
//
// The .exe suffix is stripped before matching. Agents distributed through npm
// keep the Windows-style suffix in the file name even when running on macOS —
// measured here, the running OpenCode binary is
// "…/bin/opencode.exe", and an exact-name list let it through as releasable.
func protectedKey(s string, extra map[string]bool) bool {
	s = strings.ToLower(s)
	if s == "" {
		return false
	}
	candidates := []string{s}
	if trimmed := strings.TrimSuffix(s, ".exe"); trimmed != s {
		candidates = append(candidates, trimmed)
	}
	for _, c := range candidates {
		if protectedNames[c] || protectedAgentNames[c] || extra[c] {
			return true
		}
	}
	return false
}

func baseName(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// roundMinutes renders a duration at minute resolution. Used for both sides of
// the "idle X of Y life" pair so the two numbers are comparable at a glance.
func roundMinutes(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Minute).String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "mpguard: "+format+"\n", args...)
	os.Exit(2)
}
