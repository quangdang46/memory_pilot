package ledger

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The live daemon stopped writing on 2026-10-26 13:17:38 and stayed silent for
// 31 hours while remaining alive and answering IPC. Two faults combined:
//
//  1. seqOf parsed "ledger.0006.jsonl" with Sscanf("%s.%04d.jsonl"). %s is
//     greedy, so the pattern never matched and every restart began at seq 0.
//     The first rotation then targeted ledger.0001.jsonl, which already existed.
//  2. rotateFile closed the live handle before opening the replacement. When
//     O_EXCL failed, it returned the error leaving l.f pointing at a closed
//     file — so Append no longer hit its "ledger closed" guard, it failed on
//     every write with EBADF, and all 17 call sites discard that error.
func TestSeqOfReadsTheSequenceNumber(t *testing.T) {
	for _, c := range []struct {
		path string
		want int
	}{
		{"/x/ledger.0001.jsonl", 1},
		{"/x/ledger.0006.jsonl", 6},
		{"/x/ledger.0042.jsonl", 42},
		{"/x/ledger.1234.jsonl", 1234},
	} {
		if got := seqOf(c.path); got != c.want {
			t.Errorf("seqOf(%q) = %d, want %d", c.path, got, c.want)
		}
	}
}

// A restart must continue the numbering, not collide with the files already on
// disk. This is the exact shape that killed the daemon: six ledgers present,
// reopen, rotate, collide, die.
func TestRestartContinuesNumbering(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"0001", "0002", "0003", "0004", "0005", "0006"} {
		p := filepath.Join(dir, "led.0"+n+".jsonl")
		p = filepath.Join(dir, "led."+n+".jsonl")
		if err := os.WriteFile(p, []byte(versionHeader+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l, err := openWith(dir, "led", 1, 8) // rotate on the next append
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if l.seq != 6 {
		t.Fatalf("reopened at seq %d, want 6", l.seq)
	}
	if err := l.Append(map[string]int{"i": 1}); err != nil {
		t.Fatalf("append after restart: %v", err)
	}
	if l.seq != 7 {
		t.Fatalf("rotated to seq %d, want 7", l.seq)
	}
	if _, err := os.Stat(filepath.Join(dir, "led.0007.jsonl")); err != nil {
		t.Fatalf("ledger.0007.jsonl not created: %v", err)
	}
}

// A failed rotation must not destroy the live handle. If the replacement cannot
// be opened, appends into the existing file must keep working — losing the
// rotation is survivable, losing every subsequent record is not.
func TestFailedRotationKeepsWriting(t *testing.T) {
	dir := t.TempDir()
	l, err := openWith(dir, "keep", 1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.Append(map[string]int{"i": 0}); err != nil {
		t.Fatal(err)
	}
	// Force the next rotation target to already exist.
	if err := os.WriteFile(filepath.Join(dir, "keep.0002.jsonl"), []byte(versionHeader+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// This is the path the live daemon took: the executor's rotate_own_ledger
	// action calls Rotate directly, not through the size cap.
	if err := l.Rotate(); err == nil {
		t.Fatal("expected Rotate to report the collision")
	}
	if err := l.Append(map[string]int{"i": 1}); err != nil {
		t.Fatalf("ledger unusable after a failed rotation: %v", err)
	}
	// And it must recover on its own once the collision is gone.
	if err := os.Remove(filepath.Join(dir, "keep.0002.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(map[string]int{"i": 2}); err != nil {
		t.Fatalf("ledger did not recover: %v", err)
	}
	recs, err := l.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	// Records 0 and 1 land in keep.0001.jsonl; record 2 needs a rotation and
	// the cap is 1 MB so it stays in the same file. All three must be readable.
	found := map[int]bool{}
	for _, r := range recs {
		var v map[string]int
		if err := json.Unmarshal(r, &v); err != nil {
			t.Fatal(err)
		}
		found[v["i"]] = true
	}
	for i := 0; i < 3; i++ {
		if !found[i] {
			t.Fatalf("record %d lost across the rotation incident (found %v)", i, found)
		}
	}
}

// Silence and breakage must be distinguishable. Every daemon Append call site
// discards the returned error, so the ledger itself must report the transition.
func TestBrokenLedgerIsReportedNotSilent(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, "tell")
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	l.OnError(func(e error) { events = append(events, e.Error()) })

	if err := l.Append(map[string]int{"i": 0}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("reported a failure while healthy: %v", events)
	}

	l.Close()
	if err := l.Append(map[string]int{"i": 1}); err == nil {
		t.Fatal("append on a closed ledger returned nil")
	}
	if len(events) != 1 {
		t.Fatalf("closed ledger not reported: %v", events)
	}
	// A second failure in the same episode must not repeat the report.
	_ = l.Append(map[string]int{"i": 2})
	if len(events) != 1 {
		t.Fatalf("failure reported more than once per episode: %v", events)
	}
}

// The unit tests above call openWith directly. The daemon goes through Open,
// so the whole lifecycle is exercised here the way the daemon actually drives
// it: reopen, append, rotate on demand, restart, append again.
func TestOpenLifecycleAcrossRotations(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"0001", "0002", "0003"} {
		if err := os.WriteFile(filepath.Join(dir, "life."+n+".jsonl"),
			[]byte(versionHeader+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l, err := Open(dir, "life")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(map[string]int{"i": 0}); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil {
		t.Fatalf("rotate at seq 3: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "life.0004.jsonl")); err != nil {
		t.Fatalf("rotate did not create seq 4: %v", err)
	}
	if err := l.Append(map[string]int{"i": 1}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l2, err := Open(dir, "life")
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if l2.seq != 4 {
		t.Fatalf("reopened at seq %d, want 4", l2.seq)
	}
	if err := l2.Append(map[string]int{"i": 2}); err != nil {
		t.Fatal(err)
	}
	recs, err := l2.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for _, r := range recs {
		var v map[string]int
		if err := json.Unmarshal(r, &v); err != nil {
			t.Fatal(err)
		}
		n += v["i"]
	}
	if n != 3 {
		t.Fatalf("lost records across rotations: sum %d, want 3", n)
	}
}

// Under sustained ENOSPC the live daemon rotated on every failed Append:
// each retry created a fresh segment, failed again, and prune deleted a
// good segment to make room — ledger.0104..0351 in one night. An ongoing
// failure episode must fail fast without touching the segment set.
func TestOngoingFailureDoesNotChurnSegments(t *testing.T) {
	dir := t.TempDir()
	l, err := openWith(dir, "churn", 1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.Append(map[string]int{"i": 0}); err != nil {
		t.Fatal(err)
	}
	before, _ := filepath.Glob(filepath.Join(dir, "churn.*.jsonl"))
	seqBefore := l.seq

	// Simulate the ENOSPC shape: every write fails AND rotation cannot
	// create a replacement segment (read-only dir stands in for a full
	// disk — same code path, errno-agnostic). With only a dead handle the
	// first append legitimately recovers via rotation; churn needs both.
	l.f.Close()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)

	var events []string
	l.OnError(func(e error) { events = append(events, e.Error()) })
	for i := 1; i <= 5; i++ {
		if err := l.Append(map[string]int{"i": i}); err == nil {
			t.Fatalf("append %d succeeded against a dead handle", i)
		}
	}
	if len(events) != 1 {
		t.Fatalf("failure episode reported %d times in 5 appends, want 1: %v", len(events), events)
	}
	if l.seq != seqBefore {
		t.Fatalf("failing appends rotated: seq %d -> %d", seqBefore, l.seq)
	}
	after, _ := filepath.Glob(filepath.Join(dir, "churn.*.jsonl"))
	if len(after) != len(before) {
		t.Fatalf("failing appends churned segments: %v -> %v", before, after)
	}
}

// A real failure episode (handle broken and rotation impossible) must
// not latch forever. Once the underlying condition clears, the next
// Append must probe, land, clear the latch, and report recovery — else
// the daemon runs blind and drops every SI-5 record until restart.
func TestOngoingFailureRecovers(t *testing.T) {
	dir := t.TempDir()
	l, err := openWith(dir, "rec", 1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.Append(map[string]int{"i": 0}); err != nil {
		t.Fatal(err)
	}
	// Break the handle and make rotation impossible (read-only dir, like
	// ENOSPC) so the episode is entered.
	l.f.Close()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	var events []string
	l.OnError(func(e error) { events = append(events, e.Error()) })
	if err := l.Append(map[string]int{"i": 1}); err == nil {
		t.Fatal("expected failure on broken handle + un-rotatable dir")
	}
	if ok, _, _ := l.Health(); ok {
		t.Fatal("ledger reported healthy while failing")
	}
	// Clear the condition (disk freed) — next Append must recover.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(map[string]int{"i": 2}); err != nil {
		t.Fatalf("ledger did not recover after condition cleared: %v", err)
	}
	if ok, _, _ := l.Health(); !ok {
		t.Fatal("healthy after recovery append")
	}
	if len(events) != 2 || events[0] == events[1] {
		t.Fatalf("expected failure+recovery report pair, got %v", events)
	}
	// The recovered record is actually readable.
	recs, err := l.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	found := map[int]bool{}
	for _, r := range recs {
		var v map[string]int
		if json.Unmarshal(r, &v) == nil {
			found[v["i"]] = true
		}
	}
	if !found[0] || !found[2] {
		t.Fatalf("records lost across recovery: %v", found)
	}
}

// Rotate() is an executor action and a size-cap path; during a failure
// episode it must neither churn/prune segments nor leave the latch stuck
// if rotation actually succeeds.
func TestRotateDuringFailureRecoversAndDoesNotChurn(t *testing.T) {
	dir := t.TempDir()
	l, err := openWith(dir, "rr", 1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_ = l.Append(map[string]int{"i": 0})
	l.f.Close()
	_ = os.Chmod(dir, 0o500)
	_ = l.Append(map[string]int{"i": 1}) // enter episode
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	before, _ := filepath.Glob(filepath.Join(dir, "rr.*.jsonl"))
	if err := l.Rotate(); err != nil {
		t.Fatalf("rotate should succeed once dir is writable: %v", err)
	}
	after, _ := filepath.Glob(filepath.Join(dir, "rr.*.jsonl"))
	if len(after) != len(before)+1 {
		t.Fatalf("rotate did not create exactly one new segment: before=%d after=%d", len(before), len(after))
	}
	if err := l.Append(map[string]int{"i": 2}); err != nil {
		t.Fatalf("append after recovery rotate failed: %v", err)
	}
	if ok, _, _ := l.Health(); !ok {
		t.Fatal("ledger unhealthy after recovery rotate + append")
	}
}

// OpenWith must normalize bad keep/rotate so callers never get the
// keep<=0 "delete every segment" or keep<0 panic footgun.
func TestOpenWithNormalizesBadConfig(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenWith(dir, "bad", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if l.rotateBytes != defaultRotateBytes || l.keep != defaultKeep {
		t.Fatalf("normalized to rotate=%d keep=%d, want %d/%d", l.rotateBytes, l.keep, defaultRotateBytes, defaultKeep)
	}
	for i := 0; i < 5; i++ {
		if err := l.Append(map[string]int{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "bad.*.jsonl"))
	if len(files) == 0 {
		t.Fatal("keep normalization lost all segments")
	}
}

// The daemon validates rotate_bytes/ledger_keep from config, then used to
// ignore them (ledger.Open hardcoded the defaults — bead 85m). OpenWith
// must make both fields govern: rotation at the configured byte cap, and
// prune at the configured keep count.
func TestOpenWithHonoursRotateAndKeep(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenWith(dir, "cfg", 200, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if l.rotateBytes != 200 || l.keep != 3 {
		t.Fatalf("OpenWith wired rotate=%d keep=%d, want 200/3", l.rotateBytes, l.keep)
	}
	for i := 0; i < 30; i++ {
		if err := l.Append(map[string]int{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "cfg.*.jsonl"))
	if len(files) > 3 {
		t.Fatalf("keep=3 not honoured: %d segments remain", len(files))
	}
	if len(files) < 2 {
		t.Fatalf("rotate_bytes=200 not honoured: only %d segment(s) after 30 appends", len(files))
	}
}

// `status` used to report only the size of the ledger on disk, which stays
// healthy-looking after every write has started failing. Health must report
// the write path, not the files.
func TestHealthReportsTheWritePathNotTheFileSize(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, "h")
	if err != nil {
		t.Fatal(err)
	}
	if ok, msg, seq := l.Health(); !ok || msg != "" || seq != 1 {
		t.Fatalf("healthy ledger reported ok=%v msg=%q seq=%d", ok, msg, seq)
	}
	if err := l.Append(map[string]int{"i": 0}); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := l.Health(); !ok {
		t.Fatal("healthy after a successful append")
	}
	// The exact production state: handle closed, records still on disk.
	l.Close()
	if l.SizeBytes() <= 0 {
		t.Fatal("size should still be non-zero; that is the trap")
	}
	_ = l.Append(map[string]int{"i": 1})
	ok, msg, _ := l.Health()
	if ok {
		t.Fatal("reported healthy while every write fails")
	}
	if msg == "" {
		t.Fatal("unhealthy but gave no reason")
	}
}
