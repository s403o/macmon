// Command macmon is a terminal monitor for macOS that answers the question a
// generic resource meter cannot: on a machine that has been up for weeks, what
// is growing without bound, and what can safely be reclaimed right now.
//
// It reports memory the way macOS actually accounts for it — including the
// compressor, which routinely holds more than physical RAM — surfaces leak
// suspects by growth rate rather than absolute size, finds abandoned sessions,
// and prepares reviewable remediation instead of killing things on its own.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// Config is the full runtime configuration, all of it flag-settable.
type Config struct {
	Interval        time.Duration
	FootprintEvery  int // refresh ticks between `top -l 1` footprint samples
	FootprintCount  int // how many processes top reports
	GPUEvery        int // refresh ticks between ioreg GPU samples
	HistoryInterval time.Duration
	HistoryKeep     time.Duration
	HistoryMinMem   uint64
	HistoryPath     string
	ScriptDir       string
	Leak            LeakConfig
	StaleRules      []StaleRule
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "macmon:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		interval    = flag.Duration("interval", 2*time.Second, "refresh interval")
		histEvery   = flag.Duration("history-interval", 5*time.Minute, "how often to record a history sample")
		histKeep    = flag.Duration("history-keep", 30*24*time.Hour, "how long to retain history samples")
		histPath    = flag.String("history", DefaultHistoryPath(), "history file path")
		staleAfter  = flag.Duration("stale-after", 24*time.Hour, "age at which a claude session counts as abandoned")
		fpCount     = flag.Int("footprint-count", 60, "processes to pull real memory footprint for")
		fpEvery     = flag.Int("footprint-every", 8, "refresh ticks between footprint samples")
		scriptDir   = flag.String("script-dir", "", "where to write sudo reclaim scripts (default: temp dir)")
		once        = flag.Bool("once", false, "print one plain-text snapshot and exit")
		asJSON      = flag.Bool("json", false, "print one JSON snapshot and exit")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println("macmon", version)
		return nil
	}

	cfg := Config{
		Interval:        *interval,
		FootprintEvery:  maxInt(*fpEvery, 1),
		FootprintCount:  *fpCount,
		GPUEvery:        3,
		HistoryInterval: *histEvery,
		HistoryKeep:     *histKeep,
		HistoryMinMem:   50 * mib,
		HistoryPath:     *histPath,
		ScriptDir:       *scriptDir,
		Leak:            DefaultLeakConfig(),
		StaleRules:      DefaultStaleRules(),
	}
	for i := range cfg.StaleRules {
		if cfg.StaleRules[i].Name == "claude" {
			cfg.StaleRules[i].MaxAge = *staleAfter
		}
	}

	hist := LoadHistory(cfg.HistoryPath, cfg.HistoryKeep)

	if *once || *asJSON {
		return snapshot(cfg, hist, *asJSON)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	top := startTopStream(ctx, cfg.Interval)

	p := tea.NewProgram(NewModel(cfg, top, hist), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		return fmt.Errorf("tui: %w", err)
	}

	// Best effort: keep the log from growing without bound across months of use.
	if err := hist.Prune(cfg.HistoryKeep); err != nil {
		fmt.Fprintln(os.Stderr, "macmon: prune history:", err)
	}
	return nil
}

const version = "0.1.0"

// snapshotOut is the -json payload. Field names are stable so it can be piped
// into jq or scraped by a cron job without parsing the human output.
type snapshotOut struct {
	At        time.Time `json:"at"`
	Model     string    `json:"model"`
	OS        string    `json:"os"`
	UptimeSec float64   `json:"uptime_sec"`

	MemTotal      uint64  `json:"mem_total"`
	MemUsed       uint64  `json:"mem_used"`
	MemWired      uint64  `json:"mem_wired"`
	MemApp        uint64  `json:"mem_app"`
	MemCached     uint64  `json:"mem_cached"`
	Compressor    uint64  `json:"compressor_bytes"`
	CompressorFor uint64  `json:"compressor_holding_bytes"`
	CompressRatio float64 `json:"compression_ratio"`

	SwapTotal uint64 `json:"swap_total"`
	SwapUsed  uint64 `json:"swap_used"`

	LoadAvg [3]float64 `json:"load_avg"`
	NCPU    int        `json:"ncpu"`

	GPUAvailable bool   `json:"gpu_available"`
	GPUUtil      int    `json:"gpu_util_pct"`
	GPUAlloc     uint64 `json:"gpu_alloc_bytes"`

	TopApps []snapshotApp   `json:"top_apps"`
	Leaks   []snapshotLeak  `json:"leaks"`
	Stale   []snapshotStale `json:"stale"`
}

type snapshotApp struct {
	Name  string `json:"name"`
	Mem   uint64 `json:"mem"`
	Procs int    `json:"procs"`
}

type snapshotLeak struct {
	Name     string  `json:"name"`
	PID      int     `json:"pid"`
	Mem      uint64  `json:"mem"`
	RatePday float64 `json:"bytes_per_day"`
	Measured bool    `json:"measured"`
	Severity string  `json:"severity"`
}

type snapshotStale struct {
	Name   string  `json:"name"`
	PID    int     `json:"pid"`
	Mem    uint64  `json:"mem"`
	AgeSec float64 `json:"age_sec"`
}

// snapshot renders a single non-interactive sample, for cron jobs, dotfile
// prompts, or piping into an alerting rule.
func snapshot(cfg Config, hist *History, asJSON bool) error {
	sys, err := sampleSystem()
	if err != nil {
		return err
	}
	sys.GPU = readGPU()

	procs, err := sampleProcs()
	if err != nil {
		return err
	}
	if fp, err := sampleFootprints(cfg.FootprintCount); err == nil {
		mergeFootprints(procs, fp)
	}

	protected := selfAncestors(procs)
	groups := groupProcs(procs)
	leaks := detectLeaks(procs, hist, cfg.Leak, protected)
	stale := detectStale(procs, cfg.StaleRules, protected)

	if asJSON {
		return emitJSON(sys, groups, leaks, stale)
	}
	emitText(sys, groups, leaks, stale)
	return nil
}

func emitJSON(sys System, groups []Group, leaks []Leak, stale []Stale) error {
	out := snapshotOut{
		At: sys.At, Model: sys.Model, OS: sys.OSName,
		UptimeSec:     sys.Uptime.Seconds(),
		MemTotal:      sys.Mem.Total,
		MemUsed:       sys.Mem.Used,
		MemWired:      sys.Mem.Wired,
		MemApp:        sys.Mem.App,
		MemCached:     sys.Mem.Cached,
		Compressor:    sys.Mem.Compressor,
		CompressorFor: sys.Mem.CompressedStored,
		CompressRatio: sys.Mem.CompressionRatio(),
		SwapTotal:     sys.Swap.Total,
		SwapUsed:      sys.Swap.Used,
		LoadAvg:       sys.CPU.Load,
		NCPU:          sys.CPU.NCPU,
		GPUAvailable:  sys.GPU.Available,
		GPUUtil:       sys.GPU.Util,
		GPUAlloc:      sys.GPU.Alloc,
	}
	for i, g := range groups {
		if i >= 15 {
			break
		}
		out.TopApps = append(out.TopApps, snapshotApp{Name: g.Name, Mem: g.Mem, Procs: g.Count})
	}
	for _, l := range leaks {
		out.Leaks = append(out.Leaks, snapshotLeak{
			Name: l.Proc.Name, PID: l.Proc.PID, Mem: l.Proc.Mem(),
			RatePday: l.RatePday, Measured: l.Measured, Severity: l.Severity.String(),
		})
	}
	for _, s := range stale {
		out.Stale = append(out.Stale, snapshotStale{
			Name: s.Proc.Name, PID: s.Proc.PID, Mem: s.Proc.Mem(),
			AgeSec: s.Proc.Age.Seconds(),
		})
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func emitText(sys System, groups []Group, leaks []Leak, stale []Stale) {
	m := sys.Mem
	fmt.Printf("%s  %s  up %s\n", sys.Model, sys.OSName, humanDuration(sys.Uptime))
	fmt.Printf("MEM   %s / %s used   wired %s   app %s   cache %s\n",
		humanBytes(m.Used), humanBytes(m.Total), humanBytes(m.Wired),
		humanBytes(m.App), humanBytes(m.Cached))
	fmt.Printf("CMPR  %s occupied holding %s (%.1fx)\n",
		humanBytes(m.Compressor), humanBytes(m.CompressedStored), m.CompressionRatio())
	fmt.Printf("SWAP  %s / %s (%.0f%%)\n",
		humanBytes(sys.Swap.Used), humanBytes(sys.Swap.Total), sys.Swap.Pct()*100)
	fmt.Printf("LOAD  %.2f %.2f %.2f on %d cores\n",
		sys.CPU.Load[0], sys.CPU.Load[1], sys.CPU.Load[2], sys.CPU.NCPU)
	if sys.GPU.Available {
		fmt.Printf("GPU   %d%% util, %s allocated\n", sys.GPU.Util, humanBytes(sys.GPU.Alloc))
	}

	fmt.Printf("\nTOP APPS\n")
	for i, g := range groups {
		if i >= 10 {
			break
		}
		fmt.Printf("  %-28s %8s  %d proc\n", truncate(g.Name, 28), humanBytes(g.Mem), g.Count)
	}

	fmt.Printf("\nLEAK SUSPECTS (%s held)\n", humanBytes(leakTotal(leaks)))
	if len(leaks) == 0 {
		fmt.Println("  none above threshold")
	}
	for _, l := range leaks {
		basis := "estimate"
		if l.Measured {
			basis = "measured"
		}
		fmt.Printf("  %-24s %8s  %s/day  up %-8s [%s, %s]\n",
			truncate(l.Proc.Name, 24), humanBytes(l.Proc.Mem()),
			humanBytes(uint64(l.RatePday)), humanDuration(l.Proc.Age),
			l.Severity, basis)
	}

	fmt.Printf("\nSTALE SESSIONS (%s held)\n", humanBytes(staleTotal(stale)))
	if len(stale) == 0 {
		fmt.Println("  none")
	}
	for _, s := range stale {
		fmt.Printf("  %-8d %-22s %8s  idle %s\n",
			s.Proc.PID, truncate(s.Proc.Name, 22),
			humanBytes(s.Proc.Mem()), humanDuration(s.Proc.Age))
	}
}
