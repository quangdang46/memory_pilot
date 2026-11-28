package main

import (
	"bufio"
	"net"
	"strings"
	"time"

	"memory_pilot/internal/model"
)

// Cache purge: the one relief action that frees memory without killing
// anything. `purge` needs root, so the work happens in mempilot-purger, a
// root LaunchDaemon listening on a unix socket. This client is deliberately
// tiny: dial, ask, record. A missing helper is a normal state (not every
// install wants the root daemon), recorded once per cooldown — not an error.

const (
	purgeSocketPath = "/var/tmp/mempilot-purger.sock"
	// purgeCooldown bounds how often a purge may run. Each run does real
	// disk-cache IO; at Warn pressure once every 15 minutes is plenty.
	purgeCooldown = 15 * time.Minute
)

// tryCachePurge asks the root helper to purge disk caches, if it is
// installed and due. The outcome always lands in the ledger: a purge that
// ran is evidence; a purge that could not run is also evidence.
func (h *daemonHandler) tryCachePurge(level model.PressureLevel, at time.Time) {
	h.mu.Lock()
	if !h.lastPurgeAt.IsZero() && at.Sub(h.lastPurgeAt) < purgeCooldown {
		h.mu.Unlock()
		return
	}
	h.lastPurgeAt = at
	h.mu.Unlock()

	freeBefore := h.freeMB()
	rec := map[string]any{
		"kind": "cache_purge", "at": at, "kernel_level": int(level),
		"free_mb_before": freeBefore,
	}
	finish := func(result string, err error) {
		rec["result"] = result
		if err != nil {
			rec["error"] = err.Error()
		}
		_ = h.lg.Append(rec)
	}

	conn, err := net.DialTimeout("unix", purgeSocketPath, 2*time.Second)
	if err != nil {
		finish("unavailable", err)
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(70 * time.Second))
	if _, err := conn.Write([]byte("purge\n")); err != nil {
		finish("error", err)
		return
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		finish("error", err)
		return
	}
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) == 0 {
		finish("error", nil)
		rec["error"] = "empty reply"
		_ = h.lg.Append(rec)
		return
	}
	rec["reply"] = strings.TrimSpace(line)
	time.Sleep(2 * time.Second) // let reclaimed pages settle before the delta
	freeAfter := h.freeMB()
	rec["free_mb_after"] = freeAfter
	rec["delta_mb"] = int64(freeAfter - freeBefore)
	finish(fields[0], nil)
}
