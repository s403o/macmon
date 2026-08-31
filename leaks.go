package main

import (
	"sort"
	"time"
)

// Severity ranks how confident macmon is that something is growing without
// bound, not merely large.
type Severity int

const (
	SevNone Severity = iota
	SevWatch
	SevWarn
	SevCritical
)

func (s Severity) String() string {
	switch s {
	case SevCritical:
		return "critical"
	case SevWarn:
		return "warn"
	case SevWatch:
		return "watch"
	}
	return "ok"
}

const (
	mib = 1 << 20
	gib = 1 << 30
)

// LeakConfig holds the thresholds. They are deliberately conservative: a false
// "your audio daemon is leaking" costs trust, and the fix (killing a daemon)
// is not free.
type LeakConfig struct {
	MinAge     time.Duration // ignore anything too young to have drifted
	MinMem     uint64        // ignore small processes regardless of rate
	AppMinRate float64       // bytes/day before an app counts, measured only
	WatchRate  float64       // bytes/day
	WarnRate   float64
	CritRate   float64
	MinSpan    time.Duration // history span required to trust a measured slope

	// EstimateMinAge gates the mem/age fallback. Dividing memory by age is only
	// meaningful once a process has been up long enough that its startup
	// working set is noise against the accumulated drift; below this age the
	// estimate flags every healthy young process as a runaway leaker.
	EstimateMinAge time.Duration
}

func DefaultLeakConfig() LeakConfig {
	return LeakConfig{
		MinAge:     12 * time.Hour,
		MinMem:     150 * mib,
		AppMinRate: 50 * mib,
		WatchRate:  3 * mib,
		WarnRate:   8 * mib,
		CritRate:   20 * mib,
		MinSpan:    20 * time.Minute,

		EstimateMinAge: 72 * time.Hour,
	}
}

// Leak is one process suspected of unbounded growth.
type Leak struct {
	Proc     Proc
	RatePday float64 // bytes per day
	Measured bool    // true when the rate came from observed history
	Span     time.Duration
	Severity Severity
}

// detectLeaks scores every process against the config.
//
// Two rate sources, in order of preference:
//
//  1. Measured slope from history. Requires the same pid across at least three
//     samples spanning MinSpan. This is the only evidence that survives an
//     argument.
//  2. Memory divided by process age, for daemons older than EstimateMinAge.
//     Crude, but available on the very first run, and it is exactly right for a
//     launchd daemon that started near zero and never releases — the dominant
//     leak shape on a long-uptime desktop. It is deliberately not applied to
//     anything else: a two-day-old editor holding 300 MB is not leaking
//     150 MB/day, it simply loaded your project.
//
// Apps are held to the measured-only standard because their footprint tracks
// what the user opened; a browser at 5 GB is a working set, not a defect.
func detectLeaks(procs []Proc, h *History, cfg LeakConfig, protected map[int]bool) []Leak {
	var leaks []Leak
	for _, p := range procs {
		if protected[p.PID] {
			continue
		}
		if p.Age < cfg.MinAge || p.Mem() < cfg.MinMem {
			continue
		}

		rate, span, measured := h.Slope(p.PID, cfg.MinSpan)
		if !measured {
			if p.Kind != KindDaemon || p.Age < cfg.EstimateMinAge {
				continue
			}
			days := p.Age.Hours() / 24
			if days <= 0 {
				continue
			}
			rate = float64(p.Mem()) / days
		}
		if rate <= 0 {
			continue
		}

		if p.Kind == KindApp && rate < cfg.AppMinRate {
			continue
		}

		sev := severityFor(rate, cfg)
		if sev == SevNone {
			continue
		}
		// An unmeasured rate is an inference from a single data point. It is
		// good enough to raise a flag, never good enough to claim certainty, so
		// estimates are capped below critical.
		if !measured && sev > SevWarn {
			sev = SevWarn
		}
		leaks = append(leaks, Leak{
			Proc: p, RatePday: rate, Measured: measured, Span: span, Severity: sev,
		})
	}

	sort.Slice(leaks, func(i, j int) bool {
		if leaks[i].Severity != leaks[j].Severity {
			return leaks[i].Severity > leaks[j].Severity
		}
		return leaks[i].RatePday > leaks[j].RatePday
	})
	return leaks
}

func severityFor(rate float64, cfg LeakConfig) Severity {
	switch {
	case rate >= cfg.CritRate:
		return SevCritical
	case rate >= cfg.WarnRate:
		return SevWarn
	case rate >= cfg.WatchRate:
		return SevWatch
	}
	return SevNone
}

// StaleRule matches long-lived processes that are almost certainly abandoned
// rather than in use. The default set targets Claude Code sessions, whose
// bg-pty-host and bg-spare helpers outlive a closed terminal window.
type StaleRule struct {
	Name   string // exact executable basename
	MaxAge time.Duration
	Note   string
}

func DefaultStaleRules() []StaleRule {
	return []StaleRule{
		{Name: "claude", MaxAge: 24 * time.Hour, Note: "abandoned session"},
		{Name: "node", MaxAge: 7 * 24 * time.Hour, Note: "long-lived node process"},
	}
}

// Stale is one abandoned process.
type Stale struct {
	Proc Proc
	Note string
}

// detectStale finds processes matching the rules, skipping anything on this
// process's own ancestor chain and anything descended from it. That exclusion
// is what keeps the live Claude Code session — and the pty helpers it owns —
// off the kill list.
func detectStale(procs []Proc, rules []StaleRule, protected map[int]bool) []Stale {
	byRule := make(map[string]time.Duration, len(rules))
	notes := make(map[string]string, len(rules))
	for _, r := range rules {
		byRule[r.Name] = r.MaxAge
		notes[r.Name] = r.Note
	}

	descendants := descendantsOf(procs, protected)

	var stale []Stale
	for _, p := range procs {
		maxAge, ok := byRule[p.Name]
		if !ok {
			continue
		}
		if protected[p.PID] || descendants[p.PID] {
			continue
		}
		if p.Age < maxAge {
			continue
		}
		stale = append(stale, Stale{Proc: p, Note: notes[p.Name]})
	}
	sort.Slice(stale, func(i, j int) bool { return stale[i].Proc.Age > stale[j].Proc.Age })
	return stale
}

// descendantsOf returns every pid whose ancestry passes through the seed set.
func descendantsOf(procs []Proc, seed map[int]bool) map[int]bool {
	parent := make(map[int]int, len(procs))
	for _, p := range procs {
		parent[p.PID] = p.PPID
	}
	out := make(map[int]bool)
	for _, p := range procs {
		for pid, hops := p.PID, 0; pid > 1 && hops < 64; hops++ {
			if seed[pid] {
				out[p.PID] = true
				break
			}
			next, ok := parent[pid]
			if !ok {
				break
			}
			pid = next
		}
	}
	return out
}

// TotalMem sums the reclaimable memory across a set of stale processes.
func staleTotal(stale []Stale) uint64 {
	var total uint64
	for _, s := range stale {
		total += s.Proc.Mem()
	}
	return total
}

func leakTotal(leaks []Leak) uint64 {
	var total uint64
	for _, l := range leaks {
		total += l.Proc.Mem()
	}
	return total
}
