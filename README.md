# macmon

A terminal monitor for macOS that answers the question Activity Monitor does not:
on a machine that has been up for weeks, **what is growing without bound, and
what can safely be reclaimed right now?**

Built for long-uptime desktops where the slowdown is not CPU load but memory
pressure — a saturated compressor, a nearly full swap file, and a handful of
daemons that have quietly grown by a few megabytes a day since the last reboot.

## Why not just use Activity Monitor or `top`

Three things they do not tell you:

- **RSS lies on macOS.** The memory compressor holds pages that never appear in
  a process's resident set. `coreaudiod` reports 21 MB of RSS against a real
  footprint of 971 MB. macmon reads the footprint, so the numbers match what is
  actually consuming your RAM.
- **Large is not the same as leaking.** A browser at 5 GB is a working set. A
  daemon at 971 MB after 74 days of uptime is a defect. macmon ranks by growth
  rate, not absolute size.
- **Nothing tracks abandoned sessions.** Closing a terminal window leaves
  Claude Code's `bg-pty-host` and `bg-spare` helpers running. They accumulate
  silently for weeks.

## Install

```sh
go build -o macmon .
cp macmon ~/bin/           # or anywhere on your PATH
```

No cgo, no sudo to run, no external services. Cross-compiling to Apple silicon
from an Intel toolchain works:

```sh
GOOS=darwin GOARCH=arm64 go build -o macmon .
```

## Use

```sh
macmon                 # live dashboard
macmon -once           # one plain-text snapshot
macmon -json | jq .    # one JSON snapshot, for cron or an alert rule
```

### Keys

| Key | Action |
|-----|--------|
| `1` `2` `3` `4` / `tab` | dashboard · processes · leaks · stale |
| `j` `k` / arrows | scroll the current table |
| `r` | propose reclaiming leaked daemons |
| `K` | propose terminating stale sessions |
| `p` | pause sampling |
| `q` | quit |

`r` and `K` only ever open a confirmation pane. Nothing is signalled until you
press `y`.

## What the gauges mean

```
MEM   used / total, split into wired · app · cache
SWAP  swapfile occupancy, plus live thrash counters when pages are moving
CMPR  bytes the compressor physically occupies, and the logical amount it holds
CPU   user + sys, with load average and core count
GPU   Apple silicon utilisation and allocated system memory
```

`CMPR` is the one to watch. A ratio above about 4x means the machine is only
staying afloat by compressing; combined with a swap gauge near 100%, that is
the signature of a machine that needs a reboot rather than another closed tab.

`MEM` counts everything the kernel cannot hand out immediately, so it sits near
100% on a healthy busy Mac. Read it alongside `SWAP` and `CMPR`, not alone.

## How leak detection works

Two rate sources, preferred in this order:

1. **Measured slope.** Least-squares fit over the on-disk history, requiring the
   same pid across at least three samples spanning 20 minutes. The pid must
   match: a daemon that respawned is a different process, and comparing it
   against its predecessor would invent a phantom leak.
2. **Memory divided by age**, for daemons older than 72 hours. Crude, but it
   works on the very first run, and it is exactly right for a launchd daemon
   that started near zero and never releases.

Deliberate limits, so the tool stays worth trusting:

- Applications are held to the **measured-only** standard. Their footprint
  tracks what you opened.
- An estimate never reports **critical** severity. One data point is enough to
  raise a flag, not enough to claim certainty.
- Findings below 150 MB or 12 hours old are ignored entirely.

History lives at `~/Library/Application Support/macmon/history.jsonl`
(or `$XDG_STATE_HOME/macmon/`), one JSON line every five minutes, pruned to
30 days. Leave macmon running occasionally and the estimates become measurements.

## Safety

Reclaiming memory means killing processes, so the rules are explicit:

- **A confirmation pane always precedes any signal**, listing every process,
  what will happen to it, and how much it frees.
- **`SIGTERM`, never `SIGKILL`.** Daemons get the chance to flush state.
- **Root-owned processes are never signalled.** They are written to a
  reviewable shell script whose path is printed, for you to read and run.
- **A never-kill list is enforced in code.** `WindowServer`, `launchd`,
  `loginwindow`, `securityd`, and friends are reported but can never be
  actioned. Killing `WindowServer` force-logs-you-out and loses unsaved work —
  the honest fix for that one is a reboot.
- **The live session is excluded from the stale list.** macmon walks its own
  ancestor chain and skips every process on it, along with their descendants.
  The Claude Code session running macmon cannot be killed by macmon.

## Data sources

Everything is read without elevated privileges:

| Source | Provides |
|--------|----------|
| `sysctl` | RAM size, core count, load average, swap usage, boot time |
| `vm_stat` | exact page counts: wired, anonymous, file-backed, compressor |
| `ps` | every process: pid, ppid, uid, RSS, age, cumulative CPU time |
| `top -l 1` | real memory footprint, including compressed pages |
| `top -l 0` | machine-wide CPU and per-interval swapin/swapout deltas |
| `ioreg` | GPU utilisation and allocated memory |

`powermetrics` would give richer GPU and power data but requires root, so it is
not used.

## Tests

```sh
go test ./...
```

The suite covers the output parsers against real captured `ps`, `top`, and
`vm_stat` formats, the leak-scoring rules, and the safety properties above —
including that a blocked process is never signalled and that the running
session's own process tree is excluded.
