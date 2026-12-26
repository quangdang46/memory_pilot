package main

import (
	"testing"
	"time"

	"memory_pilot/internal/model"
)

func aproc(pid, ppid int32, name, exe string, mb int, at time.Time) model.ProcessSample {
	return model.ProcessSample{
		Identity: model.ProcessIdentity{
			Pid: pid, Ppid: ppid, Name: name, Executable: exe,
			StartTime: at.Add(-time.Hour),
		},
		FootprintBytes: uint64(mb) << 20,
		Quality:        model.QualGood,
	}
}

func asnap(at time.Time, procs ...model.ProcessSample) model.ProcessSnapshot {
	return model.ProcessSnapshot{At: at, Processes: procs, Quality: model.QualGood}
}

// Repeated starts under one executable are recorded as churn, not assumed to
// be crashes.
func TestRestartChurnDetection(t *testing.T) {
	h := &daemonHandler{}
	base := time.Unix(1793000000, 0)
	exe := "/Applications/BadApp.app/Contents/MacOS/BadApp"

	// First snapshot is the daemon-start baseline: pre-existing pids are not
	// spawns. Seed it empty, then five sequential pids for the same exe.
	h.noteProcPids(asnap(base.Add(-15 * time.Second)))
	for i := int32(0); i < 5; i++ {
		pid := 1000 + i
		h.noteProcPids(asnap(base.Add(time.Duration(i)*15*time.Second),
			aproc(pid, 1, "BadApp", exe, 200, base)))
	}
	// The latest instance is still alive at observation time.
	live := asnap(base.Add(75*time.Second), aproc(1004, 1, "BadApp", exe, 200, base))
	cands := h.restartChurnCandidates(live)
	if len(cands) != 1 || cands[0].exe != exe || cands[0].spawns < restartChurnMinSpawns {
		t.Fatalf("restart churn not detected: %+v", cands)
	}
	if len(cands[0].pids) != 1 || cands[0].pids[0] != 1004 {
		t.Fatalf("wrong live pids: %+v", cands[0].pids)
	}
}

// An exe with many live instances is a service with normal churn (Chrome's
// renderer pool, a fleet of node helpers).
func TestRestartChurnMultiInstanceIsQuiet(t *testing.T) {
	h := &daemonHandler{}
	base := time.Unix(1793000000, 0)
	exe := "/Applications/Busy.app/Contents/MacOS/Busy"
	h.noteProcPids(asnap(base.Add(-15 * time.Second)))
	// Five spawns across ticks, but four instances alive at once.
	for i := int32(0); i < 5; i++ {
		h.noteProcPids(asnap(base.Add(time.Duration(i)*15*time.Second),
			aproc(5000+i, 1, "Busy", exe, 200, base)))
	}
	live := asnap(base.Add(75*time.Second),
		aproc(5001, 1, "Busy", exe, 200, base),
		aproc(5002, 1, "Busy", exe, 200, base),
		aproc(5003, 1, "Busy", exe, 200, base),
		aproc(5004, 1, "Busy", exe, 200, base))
	if cands := h.restartChurnCandidates(live); len(cands) != 0 {
		t.Fatalf("multi-instance service flagged as restart churn: %+v", cands)
	}
}

func TestRestartChurnBelowFloorIsQuiet(t *testing.T) {
	h := &daemonHandler{}
	base := time.Unix(1793000000, 0)
	exe := "/opt/bin/flaky"
	h.noteProcPids(asnap(base.Add(-15 * time.Second)))
	for i := int32(0); i < restartChurnMinSpawns-1; i++ {
		h.noteProcPids(asnap(base.Add(time.Duration(i)*15*time.Second),
			aproc(2000+i, 1, "flaky", exe, 200, base)))
	}
	live := asnap(base.Add(60*time.Second), aproc(2004, 1, "flaky", exe, 200, base))
	if cands := h.restartChurnCandidates(live); len(cands) != 0 {
		t.Fatalf("sub-floor starts flagged as churn: %+v", cands)
	}
}

// A process that jumped half a GB in one tick and now holds over a GB is a
// spike; one that grew slowly or stays small is not.
func TestSpikeDetection(t *testing.T) {
	h := &daemonHandler{}
	at := time.Unix(1793000000, 0)
	exe := "/opt/bin/runaway"

	h.noteProcPids(asnap(at, aproc(3000, 1, "runaway", exe, 900, at)))
	spiked := asnap(at.Add(15*time.Second), aproc(3000, 1, "runaway", exe, 1600, at))
	got := h.spikeCandidates(spiked)
	if len(got) != 1 || got[0].pid != 3000 || got[0].deltaMB < spikeMinDeltaMB {
		t.Fatalf("spike not detected: %+v", got)
	}

	// Same pid, modest growth: no spike.
	h2 := &daemonHandler{}
	h2.noteProcPids(asnap(at, aproc(3001, 1, "steady", exe, 900, at)))
	steady := asnap(at.Add(15*time.Second), aproc(3001, 1, "steady", exe, 1000, at))
	if got := h2.spikeCandidates(steady); len(got) != 0 {
		t.Fatalf("100 MB growth flagged as spike: %+v", got)
	}

	// Big jump but small total: still noise.
	h3 := &daemonHandler{}
	h3.noteProcPids(asnap(at, aproc(3002, 1, "small", exe, 100, at)))
	small := asnap(at.Add(15*time.Second), aproc(3002, 1, "small", exe, 700, at))
	if got := h3.spikeCandidates(small); len(got) != 0 {
		t.Fatalf("spike below footprint floor flagged: %+v", got)
	}
}

// Spawn history must age out once it leaves the measurement window.
func TestRestartChurnHistoryExpires(t *testing.T) {
	h := &daemonHandler{}
	base := time.Unix(1793000000, 0)
	exe := "/opt/bin/old-loop"
	h.noteProcPids(asnap(base.Add(-15 * time.Second)))
	for i := int32(0); i < 6; i++ {
		h.noteProcPids(asnap(base.Add(time.Duration(i)*15*time.Second),
			aproc(4000+i, 1, "old-loop", exe, 200, base)))
	}
	// Jump far past the window with an empty snapshot, then check the key is gone.
	later := base.Add(restartChurnWindow + time.Hour)
	h.noteProcPids(asnap(later))
	if _, ok := h.spawnTimes[exe]; ok {
		t.Fatal("expired spawn history was not pruned")
	}
}

func TestRestartChurnDoesNotAuthorizeKills(t *testing.T) {
	for _, level := range []model.PressureLevel{model.LevelWarn, model.LevelCritical} {
		if anomalyKillAuthorized("restart_churn", level) {
			t.Fatalf("restart churn authorized a kill at pressure level %d", level)
		}
	}
	if anomalyKillAuthorized("memory_spike", model.LevelWarn) {
		t.Fatal("memory spike authorized a kill below Critical")
	}
	if !anomalyKillAuthorized("memory_spike", model.LevelCritical) {
		t.Fatal("Critical memory spike did not authorize a kill")
	}
}
