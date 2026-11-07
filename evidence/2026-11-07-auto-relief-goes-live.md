# 2026-11-07 — autoRelief goes live, fires once at Warn, threshold moved to Critical

## What changed

The daemon's automatic relief path (ADR-015) had never run: `bin/` had been
deleted after the previous daemon start, `mpguard` existed nowhere on the
machine, and the invocation left no ledger trace. This batch:

- `mpguard --json` — machine-readable report (victims, killed, failed,
  signals, MB) so the daemon can record exactly what was signalled.
- `mpguard --escalate-after` — SIGTERM, bounded grace, SIGKILL survivors.
  All signals funnel through one `signalProcess` call site (ST-1 still
  counts exactly one).
- `mpguard --keep` — now accepts exe-path fragments ("metatrader" protects
  MetaTrader 5's `wine` processes) and `port:N` (protects the listener and
  its whole subtree, resolved via lsof). Subtree protection matters: killing
  a kept service's parent would orphan its children into the "parent gone"
  bucket where the next run kills them anyway.
- `mempilotd` `autoRelief` rewritten: finds mpguard beside its own binary,
  passes the configured keep list, and writes an `auto_relief` ledger row
  for every outcome — completed (with per-pid kill records and free-MB
  delta), error, unparseable output, or `mpguard_not_found`.
- `autorelief` config section: `enabled` (default true) and `keep` list.
  Owner config keeps `metatrader` and `port:20128` (the node dev server).
- mpguard built by `make build` alongside the other binaries.

## The first live fire — and why the threshold moved

Daemon restarted 10:52. At 10:53, kernel level 2 (Warn), a relief
recommendation emitted and `autoRelief` ran `mpguard --yes --json
--escalate-after 5s`. Ledger row `auto_relief`:

```
kernel_level=2  victims=10  killed_mb=5101
free_mb 274 → 6757  (delta +6482)
signals: 9×TERM, 1×KILL (python3.14 pid 64479 ignored TERM)
```

It worked — 5.1 GB returned in 5.4 s. It also killed `wine` pid 37743
(435 MB, MetaTrader 5) because the keep config did not exist yet, and it
fired at Warn, which the owner has now ruled out: "only kill when truly
dangerous". `autoRelief` now requires `LevelCritical` (kernel 4). Warn
still produces the recommendation and the notification; the kill is
reserved for the level where inaction risks the OOM dialog.

Chrome and Telegram respawned/reopened on their own; MT5's terminal64 was
restarted by its own machinery within the hour.

## Verified

- `make gates`: ST-1 (2 audited call sites), ST-2, ST-3, ST-4, ST-13 pass.
- `go test ./...`: all packages pass, including new tests for the --json
  contract, candidate path ordering, keep-fragment matching, and
  descendant protection.
- Live dry-run after the kill: 0 qualifying victims — the machine was
  genuinely clean, not blind (coverage rows continue normally).

## Still open

- No Critical-pressure fire has happened yet with the new threshold;
  the first one is the real test of the full chain.
- `mempilot relief` / `mpguard --dry-run` remain the manual path.
- Ledger retention: ~64 MB/day at current cadence; `ledger_keep=8` holds
  roughly a week. Worth revisiting before the false-positive corpus work.
