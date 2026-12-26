# ADR-015 — Owner-invoked termination helper (`mpguard`)

**Status:** Accepted
**Date:** 2026-10-28
**Related:** ADR-012 (amends its practical consequence, not its decision), SI-1, ST-1

---

## Context

ADR-012 decided that the product has **no process-control capability**, and it
anticipated this exact request:

> "If the owner later wants a manual 'terminate this process' utility, it is a
> **separate product** with its own spec, its own safety analysis, and its own
> binary. It will not be a flag on `mempilot`."

The owner has now asked for it. The stated goal, in their words: keep the
machine from freezing overnight while unattended, so long-running coding-agent
sessions in WezTerm survive; the other applications on the machine are not
wanted.

Two facts made the request concrete rather than hypothetical:

1. On 2026-10-26 the machine reached Critical pressure fourteen times. Each
   time the daemon produced a correct recommendation naming abandoned
   processes and the command to release them, and each time nothing happened,
   because nothing can happen: the owner was asleep.
2. A dry run of the helper on the live machine found roughly 5.5 GB held by
   processes that had been idle for 13–107 hours — abandoned `tsx server.ts`,
   `next-server`, a ZCode helper, Telegram. These are exactly the processes
   whose loss costs nothing.

So the capability is wanted, and the danger ADR-012 identified is real but
narrow. Both can be honoured at once, because they apply to different actors.

## Decision

**A second binary, `mpguard`, is added. `mempilotd` keeps ADR-012 exactly as
written.**

The distinction that makes this safe is not cosmetic:

| | `mempilotd` | `mpguard` |
|---|---|---|
| When it runs | always, unattended, for weeks | when a human types the command |
| Who decides | a policy engine on its own judgement | the owner, reading the list first |
| Blast radius of a mistake | unbounded in time, silent | one invocation, printed, interruptible |
| Mode | never signals a foreign process | terminates only what it names, on request |

The prohibition ADR-012 makes is about the *product acting alone*. A person
running a command and reading its output is a different relationship, and it is
the one ADR-012 named as legal.

## What `mpguard` will not do

Each line is enforced by a test, not by intent:

- **Never a process it cannot identify.** Measured: Claude Code's current build
  (pid 58684, `claude --resume …`) makes `proc_pidpath` return 0, so its only
  identity is the version directory `2.1.310`. A process with no readable image
  path is skipped, because killing what cannot be checked against the
  protection lists is the one mistake with no recovery.
- **Never a coding agent.** `claude`, `codex`, `opencode`, `cursor-agent` and
  eleven others, matched on the name *and* every path segment, and with a
  `.exe` suffix stripped — measured, the running OpenCode binary is
  `…/bin/opencode.exe` and an exact-name list let it through.
- **Never the terminal.** `wezterm-gui`, `iTerm2`, `Terminal`, `tmux`,
  `Alacritty`, `kitty`, `sshd`. This is the session the whole exercise protects.
- **Never the desktop or the kernel.** Finder, Dock, WindowServer, loginwindow,
  launchd, the virtualisation host, and anything under `/System/`,
  `/usr/libexec/`, `/usr/sbin/`, `/Library/Apple/`.
- **Never something that is working.** At least 10 minutes of estimated idle
  *and* at least one hour of life. Measured: a 120 s idle bar selected a
  rust-analyzer at "49m of 50m life" and a Chrome helper at "10m of 12m life" —
  young processes that have not done much yet, which is not the same as a leak.
- **Never on missing evidence.** A process whose CPU accounting could not be
  read is skipped (SI-4). Absent data has never authorised an action in this
  product and does not start now.
- **Never without `--yes`.** The default is a printed list and the sentence
  "nothing was killed".

## Consequences

**Given up.** The clean claim "this repository contains no capability that can
terminate a foreign process" becomes "the *daemon* contains no such
capability". That is a weaker, more precise claim, and it must be stated that
way everywhere it appears.

**Gained.** The owner gets the thing they actually asked for — an unattended
machine that survives the night — without the daemon acquiring judgement over
which sessions matter.

**Costs and remaining risk.**

- The helper's decisions are only as good as its idle estimate, which is
  derived from lifetime CPU rather than a per-process "last ran" clock. It
  under-reports idleness for anything that ran hard early and stopped, which
  errs toward not killing.
- Killing a GUI application's main process still loses that application's
  unsaved state. The helper ranks orphans first and never selects an
  unidentifiable process, but it cannot know what is in a window.
- `mpguard` is not run automatically by default and is not scheduled as a
  standalone cron. However, `mempilotd` may invoke it automatically as a
  separate binary when pressure reaches Warn/Critical and L1 relief is
  recommended (ADR-012/015 integration). The binary remains separate; the
  daemon has no process-control capability and calls it via `exec`. The
  safety rules inside `mpguard` still apply (wezterm-gui and all coding agents
  are never terminated). Nothing in this decision makes `mempilotd` acquire
  signalling capability.

## Amendment — 2026-11-28: graduated auto-relief and agent subtrees

Live evidence changed two things the original text assumed:

1. **`mpguard` was never found by the daemon.** Ledger rows on 2026-11-23
   record `auto_relief … "result":"mpguard_not_found"` at real Critical
   pressure — the helper had not been built into `bin/` yet. `make build`
   now produces all three binaries side by side, which is the layout the
   executable-dir candidate already searches.
2. **The agent list was incomplete for this machine.** A dry run selected a
   live Devin session and two droid agents (~7 GB combined) as killable —
   `devin` and `droid` were missing from `protectedAgentNames`, and an
   agent's children (node, python, LSP helpers) carry generic names that no
   list can match. Both names were added, and `mpguard` now protects the
   whole subtree of every coding-agent process, not just the root.

The daemon invocation is now graduated:

- **Warn** → `mpguard --orphans-only`: only processes whose parent is gone.
  This is the tier that *prevents* the Critical dialog rather than arriving
  after it. The 2026-11-07 incident that moved the bar to Critical killed
  parented processes; orphans-only is the narrower claim that incident does
  not falsify. Config: `autorelief.orphans_at_warn` (default on).
- **Critical** → the full selection, orphans ranked first.

Auto-relief is driven by kernel level and its own per-tier cooldown, not by
recommendation dedup — a suppressed or empty recommendation no longer
silences a kill the machine still needs. Every run still lands in the ledger
as `auto_relief` with `tier`, `victims`, `killed`, and the free-memory delta.

### Amendment 2 — 2026-11-28 (same day): anomalies and cache purge

Owner direction: handle crashing/spiking apps and clean caches
autonomously, WezTerm and coding agents untouchable.

- **`mpguard --pid`**: explicit-target mode. The daemon names pids it has
  judged; size/idle/age floors do not apply, but *every* identity
  protection does — unidentifiable exe, protected names, agent subtrees,
  listeners, keep lists. A caller's judgement never outranks the lists.
- **Anomaly detection** (`mempilotd`, `autorelief.anomalies`, default on):
  - *crash_loop*: ≥5 respawns of the same exe inside 10 min, instances
    ≥32 MB → kill at Warn+.
  - *memory_spike*: ≥512 MB footprint jump in one 15 s tick, total ≥1 GB →
    kill at Critical only (the process is working; Warn is too early).
  - Every detection is an `anomaly` ledger row; kills reuse the
    `auto_relief` record with `trigger` set.
- **`mempilot-purger`**: a root LaunchDaemon that runs `/usr/sbin/purge`
  on request over `/var/tmp/mempilot-purger.sock`. It is the only relief
  that frees RAM without killing anything. `mempilotd` asks at Warn+
  (`autorelief.purge`, default on, 15 min cooldown) and records
  `cache_purge` with the free-memory delta. Install is a one-time sudo:
  `scripts/install-purger.sh`. The socket protocol is one word — there is
  no command channel to abuse.

### Amendment 3 — 2026-12-26: restart churn is not crash evidence

The canary ledger showed ordinary build tools (`rustc`, `clippy-driver`) being
classified as crash loops from repeated new PIDs. A 2026-12-23 action also
terminated three MuseDesk renderer processes from this count-only heuristic.
The ledger records the process starts and memory effects, but no abnormal exit
reason; polling cannot tell a crash from a normal short-lived command.

- Repeated starts are now recorded as `restart_churn` for review only. They
  do not authorize `mpguard --pid`.
- Critical memory-spike handling retains its existing thresholds and identity
  protections.
- Re-enable automatic action for restart churn only if reliable abnormal-exit
  evidence becomes available.

## Revisit triggers

- `mpguard` ever terminates a process the owner did not expect, in a way the
  rules above should have prevented.
- A request to run it on a schedule. That would reintroduce the unattended
  actor ADR-012 rejects and needs a new decision, not a flag.
