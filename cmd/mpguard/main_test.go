package main

import (
	"errors"
	"syscall"
	"testing"
	"time"

	"memory_pilot/internal/model"
)

// Every test here is a near-miss observed on the live machine. The tool kills
// processes, so a rule that only works in theory is not a rule.

// snapAt is the instant every fixture snapshot is taken. A process's age is
// the distance from its StartTime to this, so fixtures must derive StartTime
// from the age they mean — hard-coding both silently made every fixture the
// same age, and the young-process test passed against code that did not
// implement the rule.
var snapAt = time.Unix(1793000000, 0)

func proc(pid, ppid int32, name, exe string, mb int, ageS, cpuS float64) model.ProcessSample {
	return model.ProcessSample{
		Identity: model.ProcessIdentity{
			Pid: pid, Ppid: ppid, Name: name, Executable: exe,
			StartTime: snapAt.Add(-time.Duration(ageS) * time.Second),
		},
		FootprintBytes: uint64(mb) << 20,
		CpuUserS:       cpuS,
		Quality:        model.QualGood,
	}
}

func snapOf(procs ...model.ProcessSample) model.ProcessSnapshot {
	return model.ProcessSnapshot{
		At:        snapAt,
		Processes: procs,
		Quality:   model.QualGood,
	}
}

// Measured live: pid 58684 was `claude --resume d3786ac4…`, the owner's active
// session, and proc_pidpath returned 0 for it so its identity was only the
// version directory "2.1.310". It appeared as an anonymous 337 MB process.
func TestUnidentifiableProcessIsNeverKilled(t *testing.T) {
	snap := snapOf(proc(58684, 1, "2.1.310", "2.1.310", 337, 7200, 0.5))
	got := selectVictims(snap, 256<<20, nil)
	if len(got) != 0 {
		t.Fatalf("selected a process with no readable image path: %+v", got[0])
	}
}

// Measured live: the running OpenCode binary is "…/bin/opencode.exe" — the
// npm package keeps the Windows suffix on macOS — and an exact-name list let
// it through as releasable.
func TestAgentWithExeSuffixIsProtected(t *testing.T) {
	exe := "/Users/x/node_modules/.pnpm/@opencode+cli@2.0.32/node_modules/@opencode/cli/bin/opencode.exe"
	snap := snapOf(proc(91083, 1, "opencode.exe", exe, 508, 400000, 133))
	if got := selectVictims(snap, 256<<20, nil); len(got) != 0 {
		t.Fatalf("selected a coding agent: %+v", got[0])
	}
}

// The terminal the work lives in is never a candidate.
func TestTerminalAndDesktopAreProtected(t *testing.T) {
	snap := snapOf(
		proc(100, 1, "wezterm-gui", "/Applications/WezTerm.app/Contents/MacOS/wezterm-gui", 900, 90000, 1),
		proc(101, 1, "Finder", "/System/Library/CoreServices/Finder.app/Contents/MacOS/Finder", 800, 90000, 1),
		proc(102, 1, "WindowServer", "/System/Library/PrivateFrameworks/SkyLight.framework/WindowServer", 700, 90000, 1),
	)
	if got := selectVictims(snap, 256<<20, nil); len(got) != 0 {
		t.Fatalf("selected a protected process: %+v", got[0])
	}
}

// A process using CPU is working. A leak allocates and does nothing; it does
// not burn cycles.
func TestBusyProcessIsNotACandidate(t *testing.T) {
	// 20 minutes of CPU over 300 minutes of life: clearly working.
	snap := snapOf(proc(200, 1, "worker", "/opt/bin/worker", 900, 18000, 1200))
	if got := selectVictims(snap, 256<<20, nil); len(got) != 0 {
		t.Fatalf("selected a working process: %+v", got[0])
	}
}

// Measured in a dry run: a rust-analyzer at "49m of 50m life" and a Chrome
// helper at "10m of 12m life" both qualified under a 120 s idle bar. Neither
// is a leak; they are young.
func TestYoungProcessIsNotACandidate(t *testing.T) {
	// 49 minutes old, 0.2 s CPU — exactly the rust-analyzer case.
	snap := snapOf(proc(22896, 1, "rust-analyzer", "/opt/rust-analyzer", 831, 49*60, 0.2))
	if got := selectVictims(snap, 256<<20, nil); len(got) != 0 {
		t.Fatalf("selected a 49-minute-old process: %+v", got[0])
	}
}

// The real case worth acting on: an old, large, idle, orphaned process.
func TestRealOrphanIsSelected(t *testing.T) {
	snap := snapOf(proc(96329, 1, "node", "/usr/local/bin/node", 1909, 264000, 24.2))
	got := selectVictims(snap, 256<<20, nil)
	if len(got) != 1 || got[0].pid != 96329 {
		t.Fatalf("did not select a genuine orphan: %+v", got)
	}
}

// Orphans come first. Measured live: the two largest candidates had live
// parents, so without ordering the biggest number would always be an ambiguous
// one.
func TestOrphansRankAboveParentedCandidates(t *testing.T) {
	snap := snapOf(
		proc(300, 1, "node", "/opt/bin/node", 1909, 264000, 24),   // huge, orphan
		proc(301, 302, "node", "/opt/bin/node", 1000, 264000, 24), // parented
		proc(302, 1, "node", "/opt/bin/node", 100, 264000, 24),    // the parent
	)
	got := selectVictims(snap, 256<<20, nil)
	if len(got) < 2 {
		t.Fatalf("expected at least two candidates, got %d", len(got))
	}
	if got[0].pid != 300 {
		t.Fatalf("largest orphan is not first: %+v", got[0])
	}
}

// Missing CPU evidence must never authorise a kill (SI-4).
func TestUnknownCpuIsNotEvidenceOfIdleness(t *testing.T) {
	p := proc(400, 1, "node", "/opt/bin/node", 900, 264000, 0)
	p.CpuUnavailable = true
	if got := selectVictims(snapOf(p), 256<<20, nil); len(got) != 0 {
		t.Fatalf("selected a process whose CPU could not be read: %+v", got[0])
	}
}

// Measured live 2026-11-28: a dry run selected this machine's Devin session
// (1.3 GB) and two droid agents (~5.5 GB) as killable. Neither name was on
// the agent list — the tool would have killed the work it exists to protect.
func TestDevinAndDroidAgentsAreProtected(t *testing.T) {
	snap := snapOf(
		proc(46729, 1, "devin", "/Users/x/.local/share/devin/cli/_versions/3000.15.14/bin/devin", 1271, 41126, 5),
		proc(4816, 1, "droid", "/Users/x/.local/bin/droid", 3042, 27199, 5),
	)
	if got := selectVictims(snap, 256<<20, nil); len(got) != 0 {
		t.Fatalf("selected a coding agent: %+v", got[0])
	}
}

// An agent's children carry generic names — node, python, an LSP — and pass
// every per-process check. The subtree, not just the root, is the work.
func TestAgentSubtreeIsProtected(t *testing.T) {
	snap := snapOf(
		proc(800, 1, "devin", "/Users/x/.local/bin/devin", 500, 90000, 5),
		proc(801, 800, "node", "/usr/local/bin/node", 900, 90000, 1),         // child
		proc(802, 801, "rust-analyzer", "/opt/rust-analyzer", 800, 90000, 1), // grandchild
		proc(803, 1, "node", "/usr/local/bin/node", 1909, 264000, 24),        // unrelated orphan
	)
	protected := agentProtectedPids(snap)
	for _, pid := range []int32{800, 801, 802} {
		if !protected[pid] {
			t.Fatalf("agent subtree pid %d not protected", pid)
		}
	}
	if protected[803] {
		t.Fatal("unrelated process swept into agent subtree")
	}
}

// --orphans-only is the Warn-tier contract: a live parent means the process
// may still be doing someone's work, so it must not be selected at all —
// not even ranked below the true orphans.
func TestOrphansOnlySkipsParented(t *testing.T) {
	snap := snapOf(
		proc(300, 1, "node", "/opt/bin/node", 1909, 264000, 24),   // orphan
		proc(301, 302, "node", "/opt/bin/node", 1000, 264000, 24), // parented
		proc(302, 1, "node", "/opt/bin/node", 100, 264000, 24),    // the parent
	)
	got := selectVictimsMode(snap, 256<<20, nil, true)
	if len(got) != 1 || got[0].pid != 300 {
		t.Fatalf("orphans-only selected wrong set: %+v", got)
	}
	// And the default mode still offers the parented candidate after orphans.
	if all := selectVictims(snap, 256<<20, nil); len(all) != 2 {
		t.Fatalf("default mode lost the parented tier: %+v", all)
	}
}

// --pid is the daemon's anomaly channel: explicit targets skip the
// size/idle/age floors but never the identity protections. A pid that is
// protected, unidentifiable, or gone must silently not qualify.
func TestExplicitPidMode(t *testing.T) {
	snap := snapOf(
		proc(600, 1, "BadApp", "/Applications/BadApp.app/Contents/MacOS/BadApp", 50, 60, 1), // young + small: floors would reject
		proc(601, 1, "devin", "/Users/x/.local/bin/devin", 900, 90000, 1),                   // protected agent
		proc(602, 1, "node", "/usr/local/bin/node", 900, 90000, 1),                          // normal orphan
	)
	got := explicitVictims(snap, map[int32]bool{600: true, 601: true, 602: true, 999: true}, nil)
	if len(got) != 2 {
		t.Fatalf("explicit mode selected wrong set: %+v", got)
	}
	if got[0].pid != 602 && got[1].pid != 602 {
		t.Fatalf("protected agent pid 601 became a victim: %+v", got)
	}
}

// parsePidList drops garbage instead of failing the whole run.
func TestParsePidList(t *testing.T) {
	got := parsePidList("12, abc, 0, -3, 45,")
	if len(got) != 2 || !got[12] || !got[45] {
		t.Fatalf("parsePidList: %+v", got)
	}
}

// The idle estimate can never exceed the process's own lifetime.
func TestIdleNeverExceedsLifetime(t *testing.T) {
	for _, c := range []struct{ cpu, age float64 }{
		{0, 3600}, {0.2, 2940}, {24, 264000}, {5000, 3600},
	} {
		idle := idleFrom(c.cpu, c.age)
		if idle > time.Duration(c.age)*time.Second {
			t.Errorf("cpu=%.1f age=%.0f: idle %s exceeds lifetime", c.cpu, c.age, idle)
		}
	}
}

// The owner keeps MetaTrader 5 by path fragment: its processes run as `wine`
// binaries under "MetaTrader 5.app", which no exact-name list can express.
func TestKeepMatchesPathFragment(t *testing.T) {
	exe := "/Applications/MetaTrader 5.app/Contents/SharedSupport/wine/lib/wine/x86_64-unix/wine"
	if !isProtectedProcess("wine", exe, map[string]bool{"metatrader": true}) {
		t.Fatal("keep fragment 'metatrader' did not protect the MT5 wine process")
	}
	if isProtectedProcess("wine", exe, nil) {
		t.Fatal("unkept wine process should remain selectable")
	}
}

// pbi_comm is mutable (setprogname): a process can rename itself "finder"
// or "claude". A comm-only match must be corroborated by the executable's
// basename, or every protection list is one rename away from useless.
func TestCommRenameDoesNotConferProtection(t *testing.T) {
	if isProtectedProcess("finder", "/tmp/evil/memdump", nil) {
		t.Fatal("comm 'finder' protected an unrelated exe — rename evasion")
	}
	if isAgentProcess("claude", "/tmp/evil/memdump") {
		t.Fatal("comm 'claude' claimed agent protection on an unrelated exe")
	}
	// Legitimate processes still match: the image basename carries the name.
	if !isProtectedProcess("Finder", "/System/Library/CoreServices/Finder.app/Contents/MacOS/Finder", nil) {
		t.Fatal("real Finder lost protection")
	}
	if !isAgentProcess("claude", "/Users/x/.local/bin/claude") {
		t.Fatal("real claude lost agent protection")
	}
	// exe path segments still protect without any comm involvement.
	if !isProtectedProcess("2.1.310", "/opt/WezTerm.app/Contents/MacOS/wezterm-gui", nil) {
		t.Fatal("wezterm-gui exe segment lost protection")
	}
}

// A kept process's children are part of the same workload. Killing the
// parent would orphan them into the "parent gone" bucket, where the next
// run kills them anyway — protection must cover the subtree.
func TestKeepProtectsDescendants(t *testing.T) {
	snap := snapOf(
		proc(700, 1, "metatrader", "/Applications/MetaTrader 5.app/Contents/MacOS/MetaTrader 5", 900, 90000, 1),
		proc(701, 700, "wine", "/opt/wine/bin/wine", 900, 90000, 1),     // child, exe doesn't match keep
		proc(702, 701, "wine64", "/opt/wine/bin/wine64", 900, 90000, 1), // grandchild
		proc(703, 1, "node", "/usr/local/bin/node", 1909, 264000, 24),   // unrelated orphan
	)
	keep := map[string]bool{"metatrader": true}
	// pid 704 simulates a process discovered only via its LISTEN socket —
	// no name or path gives it away, which is exactly the trading dashboard
	// and MT5 bridge case.
	snap.Processes = append(snap.Processes,
		proc(704, 1, "node", "/usr/local/bin/node", 900, 90000, 1),
		proc(705, 704, "helper", "/opt/helper/bin/helper", 900, 90000, 1))
	protected := keepProtectedPids(snap, keep, nil, map[int32]bool{704: true})
	for _, pid := range []int32{700, 701, 702, 704, 705} {
		if !protected[pid] {
			t.Fatalf("pid %d in kept subtree not protected", pid)
		}
	}
	if protected[703] {
		t.Fatal("unrelated process swept into keep set")
	}
	// And the pid filter actually removes them from the candidate list.
	cands := selectVictims(snap, 256<<20, keep)
	kept := cands[:0]
	for _, c := range cands {
		if !protected[c.pid] {
			kept = append(kept, c)
		}
	}
	for _, c := range kept {
		if c.pid == 701 || c.pid == 702 {
			t.Fatalf("kept descendant %d still a candidate", c.pid)
		}
	}
}

// Pid reuse is the signal-time hazard: between the snapshot and the signal
// the victim may exit and its number be recycled. sameProcess is the gate —
// a fresh identity read must describe the same start time (and, when both
// sides have a real path, the same executable) or no signal is sent.
func TestSameProcessIdentityGate(t *testing.T) {
	start := snapAt.Add(-3600 * time.Second)
	exe := "/usr/local/bin/node"
	fresh := func(startT time.Time, exePath string) model.ProcessIdentity {
		return model.ProcessIdentity{Pid: 96329, StartTime: startT, Executable: exePath}
	}

	cases := []struct {
		name  string
		start time.Time
		exe   string
		fresh model.ProcessIdentity
		ok    bool
		want  bool
	}{
		{"same identity", start, exe, fresh(start, exe), true, true},
		{"pid gone", start, exe, model.ProcessIdentity{}, false, false},
		{"recycled pid, new start", start, exe,
			fresh(start.Add(30*time.Second), exe), true, false},
		// Microseconds are part of proc_bsdinfo identity: a different
		// usec in the same second is not the same process.
		{"same second, different usec is reuse", start, exe,
			fresh(start.Add(500*time.Microsecond), exe), true, false},
		{"different exe, same start", start, exe,
			fresh(start, "/usr/local/bin/other"), true, false},
		// Expected exe is a real path but fresh lookup lost it: cannot
		// positively re-identify, so fail closed.
		{"fresh exe unreadable is fail-closed", start, exe,
			fresh(start, "node"), true, false},
		{"zero fresh start", start, exe,
			fresh(time.Time{}, exe), true, false},
	}
	for _, c := range cases {
		if got := sameProcess(c.start, c.exe, c.fresh, c.ok); got != c.want {
			t.Errorf("%s: sameProcess = %v, want %v", c.name, got, c.want)
		}
	}
}

// Victims must carry the snapshot start time or the signal-time re-check has
// nothing to compare against — every selector populates it.
func TestVictimsCarryStartTime(t *testing.T) {
	snap := snapOf(proc(96329, 1, "node", "/usr/local/bin/node", 1909, 264000, 24.2))
	for _, v := range selectVictims(snap, 256<<20, nil) {
		if v.startTime.IsZero() {
			t.Fatal("selected victim has no start time; signal-time revalidation impossible")
		}
	}
	for _, v := range explicitVictims(snap, map[int32]bool{96329: true}, nil) {
		if v.startTime.IsZero() {
			t.Fatal("explicit victim has no start time; signal-time revalidation impossible")
		}
	}
}

// Bead wpp, observed in the live ledger 2026-12-08: pid 24324 appeared in
// BOTH killed (Signal TERM) and failed ("pid gone or reused") on the same
// auto_relief row. The victim exited on SIGTERM during the escalate
// grace; the identity re-check then failed, and the old code appended a
// KILL failure for a process that had died exactly as intended. A pid
// must land in exactly one list, and a TERM-killed victim whose identity
// is gone after grace is a success, annotated — not a failure.
func TestEscalationDoesNotDoubleReportTermVictim(t *testing.T) {
	v := victim{pid: 24324, name: "python3.13", exe: "/opt/python3.13", footprint: 88 << 20}
	identityCalls := 0
	identityOK := func(victim) bool {
		identityCalls++
		return identityCalls == 1 // confirmed at TERM time, gone/recycled by escalation
	}
	signal := func(pid int32, sig syscall.Signal) error { return nil }

	killed, failed, nK, nF := terminateCandidates([]victim{v}, identityOK, signal, true)
	if nK != 1 || nF != 0 || len(killed) != 1 || len(failed) != 0 {
		t.Fatalf("after TERM: killed=%+v failed=%+v nk=%d nf=%d", killed, failed, nK, nF)
	}
	victims := map[int32]victim{v.pid: v}
	killed, failed, nF = escalateSurvivors(killed, victims, identityOK, signal, time.Second, true, failed, nF)
	if nF != 0 || len(failed) != 0 {
		t.Fatalf("TERM victim double-reported as failed: %+v", failed)
	}
	if killed[0].Signal != "TERM (exited during grace)" {
		t.Fatalf("killed signal = %q, want TERM (exited during grace)", killed[0].Signal)
	}
}

// The other escalation branches: a survivor that takes SIGKILL and dies is
// a KILL success; one still alive afterwards is a real failure and must
// move lists, never sit in both.
func TestEscalationBranches(t *testing.T) {
	v := victim{pid: 100, name: "node", exe: "/usr/local/bin/node", footprint: 300 << 20}
	victims := map[int32]victim{v.pid: v}
	always := func(victim) bool { return true }

	// Dies on KILL: probe(0) ok -> KILL ok -> verify probe fails (gone).
	seq := []error{nil, nil, errors.New("no such process")}
	i := 0
	sigOK := func(int32, syscall.Signal) error { e := seq[i]; i++; return e }
	killed := []killJSON{{Pid: 100, Name: "node", FootprintMB: 300, Signal: "TERM"}}
	killed, failed, nF := escalateSurvivors(killed, victims, always, sigOK, time.Second, true, nil, 0)
	if nF != 0 || len(failed) != 0 || len(killed) != 1 || killed[0].Signal != "KILL" {
		t.Fatalf("KILL success misreported: killed=%+v failed=%+v nf=%d", killed, failed, nF)
	}

	// Immortal: probe keeps succeeding after SIGKILL -> one failed row,
	// zero killed rows for the pid.
	alive := func(int32, syscall.Signal) error { return nil }
	killed = []killJSON{{Pid: 100, Name: "node", FootprintMB: 300, Signal: "TERM"}}
	killed, failed, nF = escalateSurvivors(killed, victims, always, alive, time.Second, true, nil, 0)
	if nF != 1 || len(failed) != 1 || len(killed) != 0 {
		t.Fatalf("unkillable survivor misreported: killed=%+v failed=%+v nf=%d", killed, failed, nF)
	}
	if failed[0].Signal != "KILL" {
		t.Fatalf("failed signal = %q, want KILL", failed[0].Signal)
	}
}

// The -keep flag adds names without removing any built-in protection.
func TestExtraKeepIsAdditive(t *testing.T) {
	snap := snapOf(proc(500, 1, "mybuild", "/opt/bin/mybuild", 900, 264000, 1))
	if got := selectVictims(snap, 256<<20, nil); len(got) != 1 {
		t.Fatal("baseline: the process should be selectable")
	}
	keep := map[string]bool{"mybuild": true}
	if got := selectVictims(snap, 256<<20, keep); len(got) != 0 {
		t.Fatalf("-keep did not protect it: %+v", got[0])
	}
	// And the built-in list still applies with an extra keep in place.
	term := snapOf(proc(501, 1, "wezterm-gui", "/Applications/WezTerm.app/Contents/MacOS/wezterm-gui", 900, 264000, 1))
	if got := selectVictims(term, 256<<20, keep); len(got) != 0 {
		t.Fatalf("-keep weakened the built-in list: %+v", got[0])
	}
}
