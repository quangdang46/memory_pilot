# 2026-11-28 (later) — anomaly kills, cache purge, dead-code sweep

Owner direction: handle crashing/spiking apps and clean caches
autonomously; delete redundant code.

## Added

- `mpguard --pid`: explicit-target mode for daemon-judged pids. Floors
  (size/idle/age) waived; every identity protection kept — agent subtrees,
  listeners, keeps, terminals, system paths, unidentifiable exes.
- `mempilotd` anomaly detection (`autorelief.anomalies`, default on):
  - crash_loop: ≥5 respawns of one exe in 10 min, instances ≥32 MB → kill
    at Warn+ via `mpguard --pid`.
  - memory_spike: ≥512 MB jump in one 15 s tick, ≥1 GB total → kill at
    Critical only.
  - Kills reuse `auto_relief` ledger rows with `trigger`; detections are
    `anomaly` rows. 10-minute shared cooldown.
- `mempilot-purger`: root LaunchDaemon running `/usr/sbin/purge` on request
  via `/var/tmp/mempilot-purger.sock` (one-word protocol, no command
  channel). `mempilotd` calls it at Warn+ (`autorelief.purge`, default
  on, 15 min cooldown), records `cache_purge` with free-memory delta.
  Install: `scripts/install-purger.sh` (one sudo, once).

## Removed (dead code, verified with `deadcode -test ./...`)

- `Attributor.sampleIntervalS`, `Attributor.ensureHistory` — zero callers.
- `wire.Canonical` — zero callers.
- Kept `internal/providers` despite being unreferenced: it is the spec'd
  Provider contract in `docs/02-architecture/module-contracts.md` §5 and
  carries the ST-23 boundary test — design surface, not slop.

## Bug found by the new tests

`noteProcPids` pruned spawn-history keys below the loop floor, so crash-loop
detection could never accumulate 5 events. Fixed: prune only expired
entries; the floor check lives in `crashLoopCandidates`.

## Verification

- `go build`, `go vet`, `gofmt`, `go test -race ./...` — all green.
- `make gates` ST-1/2/3/4/13 pass (purger's socket cleanup uses Go's
  built-in unlink-on-bind; no `os.Remove` in tree).
- New tests: crash-loop floor/expiry, spike thresholds, explicit-pid
  protections, pid-list parsing, mpguard arg contract.
- Daemon rebuilt + restarted (pid 27046), healthy at Prevent pressure.

## Still needs the owner

- `scripts/install-purger.sh` needs one sudo run before `cache_purge`
  records show `ok` instead of `unavailable`.
- End-to-end anomaly/purge fires await real Warn/Critical pressure.
