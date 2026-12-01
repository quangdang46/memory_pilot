package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The daemon's own directory must win: `make build` drops mempilotd and
// mpguard side by side in bin/, and that is where the launchd plist points.
// Measured failure this guards: the first autoRelief searched fixed paths and
// PATH only, found nothing, and the autonomous path was dead in production.
func TestMPGuardCandidatesPrefersExecutableDir(t *testing.T) {
	got := mpguardCandidates("/x/bin/mempilotd")
	if got[0] != "/x/bin/mpguard" {
		t.Fatalf("first candidate is not beside the daemon: %v", got)
	}
}

// User-writable locations are excluded on purpose: ~/bin, ~/.local/bin and
// PATH dirs are all writable by any same-uid process, and the daemon execs
// the first hit with --yes. Only the exe-adjacent path and the admin-managed
// bin dirs are trusted.
func TestMPGuardCandidatesSkipsUserWritableDirs(t *testing.T) {
	got := mpguardCandidates("")
	want := []string{"/opt/homebrew/bin/mpguard", "/usr/local/bin/mpguard"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidate %d: got %q want %q", i, got[i], want[i])
		}
	}
}

// The --json contract is the only channel that says what mpguard signalled.
// A schema drift between the two binaries would silently produce
// "unparseable_output" rows — this fixture pins the shape.
func TestMPGuardReportParsesDaemonContract(t *testing.T) {
	fixture := `{
	  "dry_run": false,
	  "total_mb": 800,
	  "victims": [{"pid": 42, "name": "node", "exe": "/usr/local/bin/node",
	               "footprint_mb": 500, "idle_s": 700, "age_s": 9000}],
	  "killed": [{"pid": 42, "name": "node", "footprint_mb": 500, "signal": "KILL"}],
	  "failed": [{"pid": 43, "name": "python", "footprint_mb": 300,
	              "signal": "TERM", "error": "no such process"}]
	}`
	var rep mpguardReport
	if err := json.Unmarshal([]byte(fixture), &rep); err != nil {
		t.Fatalf("daemon cannot parse mpguard --json output: %v", err)
	}
	if rep.TotalMB != 800 || len(rep.Victims) != 1 || len(rep.Killed) != 1 || len(rep.Failed) != 1 {
		t.Fatalf("report fields lost in parse: %+v", rep)
	}
	if rep.Killed[0].Signal != "KILL" || rep.Killed[0].Pid != 42 {
		t.Fatalf("kill record wrong: %+v", rep.Killed[0])
	}
}

// The Warn tier must reach the binary as --orphans-only; a flag dropped in
// transit silently widens an early kill to the full selection.
func TestMPGuardArgsOrphansOnly(t *testing.T) {
	got := mpguardArgs([]string{"metatrader", "port:20128"}, true)
	if !contains(got, "--orphans-only") {
		t.Fatalf("orphans tier missing --orphans-only: %v", got)
	}
	if !contains(got, "--keep") || !contains(got, "metatrader,port:20128") {
		t.Fatalf("keep list lost: %v", got)
	}
	for _, a := range mpguardArgs(nil, false) {
		if a == "--orphans-only" {
			t.Fatalf("critical tier must not pass --orphans-only: %v", got)
		}
	}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// findMPGuard must return "" rather than a guess when nothing exists — a
// wrong path recorded as mpguard_not_found is honest; exec'ing a stale path
// is not.
func TestFindMPGuardEmptyWhenAbsent(t *testing.T) {
	// Point PATH and HOME at an empty dir. The executable-dir candidate is
	// skipped by the guard below when a real mpguard happens to sit there.
	tmp := t.TempDir()
	t.Setenv("PATH", tmp)
	t.Setenv("HOME", tmp)
	exe, _ := os.Executable()
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "mpguard")); err == nil {
		t.Skip("mpguard exists beside test binary; cannot test absence")
	}
	got := findMPGuard()
	if got == "" {
		return
	}
	// Whatever it returns must be an existing file — never a guess.
	if st, err := os.Stat(got); err != nil || st.IsDir() {
		t.Fatalf("findMPGuard returned nonexistent path %q", got)
	}
}
