# macmon

Terminal monitor for macOS. Finds what is leaking and what can be safely
reclaimed on a machine that has been up for weeks.

## Install

```sh
go install github.com/s403o/macmon@latest
```

## Use

```sh
macmon                 # live dashboard
macmon -once           # text snapshot
macmon -json | jq .    # for cron or alerts
```

Keys: `1`–`4` views · `r` reclaim leaks · `K` kill stale · `p` pause · `q` quit.

## What it shows

```
MEM   used / total (wired · app · cache)
SWAP  swapfile occupancy + live thrash counters
CMPR  compressor size, and the logical memory it holds
CPU   user + sys, load, cores
GPU   utilisation, allocated memory
```

It reads real memory footprint, not RSS: the compressor hides pages from a
resident set, so `coreaudiod` shows 21 MB RSS against 971 MB real. Leaks are
ranked by growth rate rather than size, so a 5 GB browser stays quiet while a
daemon that has grown 13 MB/day for 74 days does not.

## Safety

`r` and `K` open a confirmation pane; nothing is signalled until you press `y`.
SIGTERM only. Root-owned processes go to a reviewable script instead of being
killed. `WindowServer`, `launchd` and friends can never be signalled. macmon
excludes its own process tree, so it cannot kill the session running it.

## Tests

```sh
go test ./...
```

MIT.
