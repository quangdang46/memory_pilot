# 2026-11-28 — autoRelief: graduated tiers, agent-subtree protection

Owner report: three weeks of warnings mempilot did not prevent; forced
reboots while coding agents worked. Ledger audit found the autonomous path
had never actually fired.

## What the logs showed

- `ledger.0180/0184` (2026-11-23): `auto_relief … "result":"mpguard_not_found"`
  at `kernel_level: 4` (Critical), twice. The daemon invoked nothing because
  `bin/mpguard` had never been built. Auto-relief was dead in production.
- `relief_recommendation` at Critical named ~13.5 GB of abandoned workloads
  (e.g. `BloodyRoar2_Recompiled`, parent gone, hours without CPU) — correct
  diagnosis, zero execution.
- Only at Critical, and only when a *fresh* recommendation was emitted:
  recommendation dedup could silence the kill path entirely.

## What a live dry run showed

`mpguard --dry-run --json` selected a running Devin session (1.3 GB) and two
Factory `droid` agents (~5.5 GB) as killable. `devin`/`droid` were absent
from `protectedAgentNames`; an agent's children carry generic names
(`node`, `python`, LSP) that no name list can match.

## Changes (commit 0fa058e)

- `mpguard`: `devin`, `droid` added to `protectedAgentNames`; new
  `agentProtectedPids` protects the whole subtree of every coding-agent
  process; new `--orphans-only` flag restricts selection to parent-dead
  processes.
- `mempilotd`: autoRelief graduated — Warn runs `mpguard --orphans-only`,
  Critical runs the full selection; separate 10-minute cooldowns per tier;
  driven by kernel level every tick instead of riding recommendation dedup;
  ledger records carry `tier`/`orphans_only`.
- `config`: `autorelief.orphans_at_warn` (default on).
- ADR-015 amendment records the evidence and the new contract.

## Verification

- `go build ./...`, `go vet`, `gofmt`, `go test -race ./...` — all green;
  `make gates` ST-1/2/3/4/13 pass (daemon still cannot signal; mpguard
  remains a separate binary invoked via exec).
- Live `mpguard --dry-run` after the fix: 0 candidates with the owner's
  keep list (previously 7.4 GB of agents). Without keep: one 367 MB `wine`
  process, which the keep list correctly protects.
- Daemon rebuilt and restarted via launchd (pid 94934); `mempilot status`
  healthy, ~9.5 MB RSS.

## Not proven / honest limits

- The Warn→orphans kill path has unit coverage (`TestOrphansOnlySkipsParented`,
  `TestMPGuardArgsOrphansOnly`) but has not fired against real Warn pressure —
  `memory_pressure -S` needs root (`kern.memorypressure_manual_trigger:
  Operation not permitted`). First real Warn will be the live test; the
  ledger `auto_relief` row will show `tier:"orphans"`.
- Right now the releasable pool is ~empty: the memory is held by live,
  protected agents doing work. The tool cannot and should not kill those.
  Prevention now means catching *future* abandoned workloads at Warn instead
  of Critical — plus the owner's keep list staying accurate.
- `purge` (disk-cache reclaim) requires root and remains unimplemented;
  it is the one remaining lever that frees memory without killing anything.
