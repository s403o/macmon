# macmon

Terminal monitor for macOS. Answers what a generic resource meter cannot: on a
machine that has been up for weeks, what is growing without bound, and what can
safely be reclaimed.

## Why

- **RSS lies on macOS.** The memory compressor holds pages that never appear in
  a resident set. `coreaudiod` reports 21 MB RSS against a 971 MB real
  footprint. macmon reads the footprint.
- **Large is not leaking.** A browser at 5 GB is a working set. A daemon at
  971 MB after 74 days of uptime is a defect. macmon ranks by growth rate.
- **Nothing tracks abandoned sessions.** Closing a terminal window leaves Claude
  Code's `bg-pty-host` and `bg-spare` helpers running for weeks.

## Install

```sh
go install github.com/s403o/macmon@latest
```

Or from a clone: `go build -o macmon .`. No cgo, no sudo, no external services.

## Use

```sh
macmon                 # live dashboard
macmon -once           # text snapshot
macmon -json | jq .    # for cron or an alert rule
```

Keys: `1`–`4`/`tab` views · `j`/`k` scroll · `r` reclaim leaks · `K` kill stale ·
`p` pause · `q` quit.

`r` and `K` only open a confirmation pane. Nothing is signalled until you press `y`.

## Gauges

```
MEM   used / total, split into wired · app · cache
SWAP  swapfile occupancy, plus live thrash counters
CMPR  bytes the compressor occupies, and the logical amount it holds
CPU   user + sys, load average, core count
GPU   utilisation and allocated system memory
```

Watch `CMPR`. A ratio above about 4x means the machine is staying afloat only by
compressing; with swap near 100%, that is a machine that needs a reboot rather
than another closed tab.

`MEM` counts everything the kernel cannot hand out immediately, so it sits near
100% on a healthy busy Mac. Read it alongside `SWAP` and `CMPR`.

## Leak detection

Two rate sources, preferred in this order:

1. **Measured slope** — least-squares fit over on-disk history. Requires the
   same pid across at least three samples spanning 20 minutes.
2. **Memory divided by age** — daemons older than 72 hours only. Crude, but it
   works on the first run and is exactly right for a daemon that started near
   zero and never releases.

Limits that keep it trustworthy: apps need measured proof, since their footprint
tracks what you opened; an estimate never reports critical severity; findings
under 150 MB or younger than 12 hours are ignored.

History lives at `~/Library/Application Support/macmon/history.jsonl`, one line
every five minutes, pruned to 30 days. Leave macmon running and the estimates
become measurements.

## Safety

- A confirmation pane precedes any signal, listing every process, what happens
  to it, and how much it frees.
- `SIGTERM`, never `SIGKILL`.
- Root-owned processes are never signalled. They go to a reviewable shell script
  whose path is printed.
- A never-kill list is enforced in code: `WindowServer`, `launchd`,
  `loginwindow`, `securityd`, and friends. Killing `WindowServer` logs you out
  and loses unsaved work; the honest fix for that one is a reboot.
- The live session is excluded. macmon skips its own ancestor chain and their
  descendants, so it cannot kill the session running it.

## Data sources

All read without elevated privileges: `sysctl` (RAM, cores, load, swap, boot
time), `vm_stat` (exact page counts), `ps` (pid, ppid, uid, RSS, age, CPU time),
`top -l 1` (real footprint), `top -l 0` (CPU and swapin/out deltas), `ioreg`
(GPU). `powermetrics` offers more but requires root.

## Tests

```sh
go test ./...
```

Covers the output parsers against real captured formats, the leak-scoring rules,
and the safety properties above.
