# Memory Pilot

<div align="center">
  <img src="assets/mempilot_illustration.webp" alt="Memory Pilot — a macOS daemon that relieves memory pressure without killing the work">
</div>

<div align="center">

![Platform](https://img.shields.io/badge/platform-macOS-blue.svg)
![Go](https://img.shields.io/badge/Go-1.26-00ADD8.svg)
![Status](https://img.shields.io/badge/status-working-yellow.svg)
![License](https://img.shields.io/badge/license-TBD-lightgrey.svg)

</div>

**A macOS daemon that prevents memory exhaustion for long-running coding-agent workloads — without ever killing your work.**

> Status: **working, measured, and honest about what is not proven.**
>
> Three evidence-first passes. The first (2026-10-25) replaced guessing with
> labelled workloads and fixed nine defects; four of five labelled shapes now
> classify correctly (0/5 before). The second fixed twenty-eight more, all found
> by comparing the daemon's numbers against the process tree at the same moment.
>
> **It can now act, through a separate binary.** The daemon itself still cannot
> signal any process (SI-1, ST-1-gated). But `mpguard` — a separate,
> owner-invoked helper (ADR-012/ADR-015) — can terminate processes that are
> large, old, idle, and unprotected, and `mempilotd` invokes it automatically:
>
> - **Warn** → cache purge (via the optional root helper `mempilot-purger`),
>   then `mpguard --orphans-only` (only processes whose parent is gone).
>   Repeated starts of one executable are recorded as `restart_churn`, but do
>   not authorize a kill because process polling cannot prove the prior instance
>   crashed.
> - **Critical** → the full selection, orphans ranked first, plus kills for
>   processes whose footprint spikes by ≥512 MB in one tick and reaches ≥1 GB.
>
> Everything it does lands in the ledger: every candidate, every signal, every
> byte of free memory before and after. Coding agents and their whole
> subtrees, terminals (WezTerm included), listeners, VMs, and the owner's keep
> list are never touched.
>
> **L1 exists.** It names the specific idle processes holding memory, their
> evidence, the total relief, and the gap it does or does not cover —
> demonstrated on a real orphan holding 905 MB, all six figures matching
> `/usr/bin/footprint` to the megabyte
> (`evidence/2026-10-26-l1-works-end-to-end.md`).
>
> Live evidence and remaining limits:
> - **The canary has executed a field kill.** On 2026-12-23, the restart-count
>   heuristic selected three MuseDesk renderer processes (536 MB total). The
>   ledger did not establish that they had crashed, so this was not valid
>   evidence for an automatic crash-loop kill. The daemon now records that
>   pattern as `restart_churn` without acting on it. The remaining live kill
>   tiers still need continued observation under real pressure.
> - **Thresholds are chosen, not fitted.** No false-positive corpus exists.
> - **Long-run soak** (72 h) is still calendar-bound.
> - **`mempilot-purger` is opt-in** — `purge` needs root; without the one-time
>   `scripts/install-purger.sh` install, cache purge records `unavailable`.
>
> Evidence: [`evidence/`](evidence/FINAL-STATUS.md). Fix log:
> [`evidence/2026-10-25-fix-log.md`](evidence/2026-10-25-fix-log.md). Session
> records: [`execution-records/`](execution-records/). The
> specification set lives in [`docs/`](docs/README.md).

---

## The problem

On a 16 GB Mac running several coding agents, a browser, an IDE and MCP servers, macOS eventually shows:

> *"Your system has run out of application memory."*

Apps are marked `(paused)` and you must choose **Resume** or **Force Quit**. The apps it pauses are not necessarily the cause, and the process using the most memory is usually the one doing your work.

A RAM cleaner, a process killer, or a "free memory" button does not fix this. Killing the biggest process destroys the thing you were protecting.

## The approach

Measure memory pressure the way macOS defines it, forecast when it becomes dangerous, attribute growth to workloads, and relieve pressure only through mechanisms proven safe — while recording everything so any incident can be reconstructed.

**Eight invariants** ([`docs/04-safety/safety-invariants.md`](docs/04-safety/safety-invariants.md)):

| # | Invariant |
|---|---|
| SI-1 | No code path can signal, suspend or terminate a process the daemon did not spawn — absent, not disabled. (Single audited exception: stopping a pre-authorized, daemon-spawned workload — ADR-014 L2, one SIGTERM call site, ST-1-gated) |
| SI-2 | Analysis cannot act; only the executor acts, on a closed allowlist, after re-validating preconditions |
| SI-3 | No filesystem writes outside the daemon's own data directory; no deletion of user data |
| SI-4 | Missing evidence never improves the verdict; a dead collector never looks like calm |
| SI-5 | Uncertainty is always visible — no output can state a forecast or a cause without confidence and evidence |
| SI-6 | Degrade before the host does — sampling, detail, logging and retention shrink under pressure |
| SI-7 | Fail closed — any internal fault demotes to observe-only and stops acting |
| SI-8 | Single writer, single controller — at most one daemon instance per user/host |

## What it will not do

- Signal, suspend or terminate a process from inside `mempilotd` — that
  capability does not exist in the daemon (SI-1). Termination lives only in
  the separate `mpguard` binary, which never touches protected processes.
- Kill your coding agents, terminals, or anything on the keep list —
  including their whole process subtrees
- "Free RAM" to make a number look better
- Hide macOS's out-of-memory dialog
- Move another app's memory to SSD
- Claim a process is leaking

Reasoning for each is in [`docs/00-product/goals-and-non-goals.md`](docs/00-product/goals-and-non-goals.md) and the ADRs.

## Repository layout

```
cmd/                     the binaries
  ├── mempilotd/         the daemon: sampling, estimator, forecast, policy, ledger
  ├── mempilot/          the CLI: status, report, explain, relief, forecast,
  │                      policy, doctor, run (admission control)
  ├── mpguard/           owner-invoked termination helper (ADR-015)
  ├── mempilot-purger/   root helper for cache purge (opt-in)
  ├── mpcorpus/          deterministic trace-corpus generator (12 traces)
  └── mpreplay/          replays traces through estimator + forecaster and
                         verifies manifest hashes (bit-identical, no clock)
internal/                daemon internals: attribution, classify, executor,
                         forecast, ledger, pipeline, policy, pressure, relief,
                         replay, reporting, store, supervisor, verify, wire
docs/                     the specification set (start at docs/README.md)
  ├── 00-product/         scope contract (read first), charter, goals, requirements, scenarios, roadmap
  ├── 01-research/        audits of the two reference projects, traceability
  ├── 02-architecture/    layers, macOS APIs, module contracts, runtime, storage, CLI, security
  ├── 03-algorithms/      telemetry model, pressure estimator, forecasting, attribution, leak suspicion
  ├── 04-safety/          invariants, authorization, protection, failure recovery
  ├── 05-testing/         strategy, replay corpus, fault injection, budgets, safety suite
  ├── adr/                decision records tagged Proposed / Verified / Rejected
  ├── appendix/           glossary, FAQ, constants, JSON schemas
  └── spec-completion-checklist.md   what "spec done" means, and what remains
schemas/                  JSON Schema contracts + fixtures + validator
evidence/                 measured runs and incident records
execution-records/        per-session work logs
launchd/                  LaunchAgent/Daemon plist sources
scripts/                  install-purger, gates (ST-1..ST-13), probes
bench/ spike/ traces/     corpora and spike tooling
.tmp/                     shallow clones of the reference repositories (not part of the product)
```


## Run it

```sh
make build          # builds bin/mempilotd, bin/mempilot, bin/mpguard, bin/mempilot-purger
make ci             # vet + test + race + gates + build
make gates          # the ST-1..ST-13 safety gates alone
```

Daemon install is a user LaunchAgent (`mempilot service install`); the plist
source is `launchd/plist.go`. Optional cache purge needs one sudo:
`scripts/install-purger.sh`.

Config lives at `~/.config/mempilot/config.json`; `autorelief` controls the
kill tiers (`enabled`, `orphans_at_warn`, `anomalies`, `purge`, `keep`).

## Next step

Keep the canary running on the safer restart-churn policy and observe the
remaining relief tiers under real pressure. The validation queue is largely
executed: 24h daemon run (G-P1), 72h soak (`qh9`), 7-day baseline (`2w1`),
canary mode in config (live since 2026-12-19), and pre-release replay (G-P6)
are recorded (`execution-records/`). What remains is the owner freeze
signature (G-FREEZE) and continued field evidence for the remaining kill
tiers. Phase 0 spikes and ADR measurements are complete (G-P0 closed).

## License

TBD.
