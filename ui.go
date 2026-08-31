package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type view int

const (
	viewDashboard view = iota
	viewProcs
	viewLeaks
	viewStale
)

var viewNames = []string{"dashboard", "processes", "leaks", "stale"}

// Messages delivered by the background collectors.
type (
	tickMsg    time.Time
	historyMsg time.Time
	sampleMsg  struct {
		sys   System
		procs []Proc
		err   error
	}
	footprintMsg struct{ fp map[int]uint64 }
	gpuMsg       struct{ gpu GPU }
)

// Model is the bubbletea state for the whole app.
type Model struct {
	cfg  Config
	top  *topStream
	hist *History
	uid  int

	sys    System
	gpu    GPU // sampled on its own slower cadence, see applySample
	procs  []Proc
	groups []Group
	leaks  []Leak
	stale  []Stale

	prevCPUTime map[int]time.Duration
	lastSample  time.Time
	footprints  map[int]uint64

	view     view
	offset   int
	paused   bool
	pending  *Plan
	status   string
	statusOK bool
	err      error

	width, height int
	samples       int
}

func NewModel(cfg Config, top *topStream, hist *History) Model {
	return Model{
		cfg:        cfg,
		top:        top,
		hist:       hist,
		uid:        os.Getuid(),
		footprints: map[int]uint64{},
		width:      100,
		height:     40,
	}
}

func (m Model) Init() tea.Cmd {
	return tea.Batch(
		sampleCmd(),
		footprintCmd(m.cfg.FootprintCount),
		gpuCmd(),
		tick(m.cfg.Interval),
		historyTick(m.cfg.HistoryInterval),
	)
}

// --- commands ---------------------------------------------------------------

func tick(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func historyTick(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(t time.Time) tea.Msg { return historyMsg(t) })
}

func sampleCmd() tea.Cmd {
	return func() tea.Msg {
		sys, err := sampleSystem()
		if err != nil {
			return sampleMsg{err: err}
		}
		procs, err := sampleProcs()
		if err != nil {
			return sampleMsg{err: err}
		}
		return sampleMsg{sys: sys, procs: procs}
	}
}

func footprintCmd(n int) tea.Cmd {
	return func() tea.Msg {
		fp, err := sampleFootprints(n)
		if err != nil {
			return footprintMsg{}
		}
		return footprintMsg{fp: fp}
	}
}

func gpuCmd() tea.Cmd {
	return func() tea.Msg { return gpuMsg{gpu: readGPU()} }
}

// --- update -----------------------------------------------------------------

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case tickMsg:
		cmds := []tea.Cmd{tick(m.cfg.Interval)}
		if !m.paused {
			cmds = append(cmds, sampleCmd())
			if m.samples%m.cfg.FootprintEvery == 0 {
				cmds = append(cmds, footprintCmd(m.cfg.FootprintCount))
			}
			if m.samples%m.cfg.GPUEvery == 0 {
				cmds = append(cmds, gpuCmd())
			}
		}
		return m, tea.Batch(cmds...)

	case historyMsg:
		if len(m.procs) > 0 {
			if err := m.hist.Append(time.Now(), m.procs, m.cfg.HistoryMinMem); err != nil {
				m.err = err
			}
		}
		return m, historyTick(m.cfg.HistoryInterval)

	case sampleMsg:
		return m.applySample(msg), nil

	case footprintMsg:
		if len(msg.fp) > 0 {
			m.footprints = msg.fp
			mergeFootprints(m.procs, m.footprints)
			m.recompute()
		}
		return m, nil

	case gpuMsg:
		m.gpu = msg.gpu
		m.sys.GPU = msg.gpu
		return m, nil
	}
	return m, nil
}

func (m Model) applySample(msg sampleMsg) Model {
	if msg.err != nil {
		m.err = msg.err
		return m
	}
	m.err = nil
	m.samples++

	now := time.Now()
	elapsed := now.Sub(m.lastSample)
	computeCPU(msg.procs, m.prevCPUTime, elapsed)
	m.prevCPUTime = cpuTimeMap(msg.procs)
	m.lastSample = now

	mergeFootprints(msg.procs, m.footprints)

	// sampleSystem deliberately leaves the slow sources empty, so the values
	// carried on their own cadence have to be re-applied after the assignment
	// or every refresh would blank them out.
	m.sys = msg.sys
	m.sys.GPU = m.gpu
	m.top.merge(&m.sys)
	m.procs = msg.procs
	m.recompute()
	return m
}

func (m *Model) recompute() {
	protected := selfAncestors(m.procs)
	m.groups = groupProcs(m.procs)
	m.leaks = detectLeaks(m.procs, m.hist, m.cfg.Leak, protected)
	m.stale = detectStale(m.procs, m.cfg.StaleRules, protected)
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// A pending plan takes over the keyboard: nothing destructive runs without
	// an explicit y on the confirmation pane.
	if m.pending != nil {
		switch msg.String() {
		case "y", "Y":
			return m.executePending(), nil
		default:
			m.pending = nil
			m.status = "cancelled"
			m.statusOK = false
			return m, nil
		}
	}

	switch msg.String() {
	case "q", "ctrl+c", "esc":
		return m, tea.Quit
	case "1":
		m.view, m.offset = viewDashboard, 0
	case "2":
		m.view, m.offset = viewProcs, 0
	case "3":
		m.view, m.offset = viewLeaks, 0
	case "4":
		m.view, m.offset = viewStale, 0
	case "tab":
		m.view = (m.view + 1) % 4
		m.offset = 0
	case "p":
		m.paused = !m.paused
	case "up", "k":
		if m.offset > 0 {
			m.offset--
		}
	case "down", "j":
		m.offset++
	case "r":
		plan := buildLeakPlan(m.leaks, m.uid)
		if plan.Empty() {
			m.status = "no leak suspects to reclaim"
			m.statusOK = true
		} else {
			m.pending = &plan
		}
	case "K":
		plan := buildStalePlan(m.stale, m.uid)
		if plan.Empty() {
			m.status = "no stale sessions"
			m.statusOK = true
		} else {
			m.pending = &plan
		}
	}
	return m, nil
}

func (m Model) executePending() Model {
	res, err := m.pending.Execute(m.cfg.ScriptDir)
	m.pending = nil
	if err != nil {
		m.err = err
		m.status = "execute failed"
		m.statusOK = false
		return m
	}
	var parts []string
	if n := len(res.Signalled); n > 0 {
		parts = append(parts, fmt.Sprintf("SIGTERM to %d pid(s), ~%s freed", n, humanBytes(res.Reclaimed)))
	}
	if len(res.Failed) > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", len(res.Failed)))
	}
	if res.ScriptPath != "" {
		parts = append(parts, "sudo script: "+res.ScriptPath)
	}
	if res.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d protected, skipped", res.Skipped))
	}
	if len(parts) == 0 {
		parts = append(parts, "nothing to do")
	}
	m.status = strings.Join(parts, " | ")
	m.statusOK = len(res.Failed) == 0
	return m
}

// --- styles -----------------------------------------------------------------

var (
	styTitle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	styDim   = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	styHead  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("252"))
	styOK    = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	styWarn  = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	styCrit  = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	styBox   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("240")).Padding(0, 1)
	styConfirm = lipgloss.NewStyle().Border(lipgloss.DoubleBorder()).
			BorderForeground(lipgloss.Color("214")).Padding(0, 2)
)

// gaugeStyle colours a meter by how close it is to saturation.
func gaugeStyle(frac float64) lipgloss.Style {
	switch {
	case frac >= 0.90:
		return styCrit
	case frac >= 0.75:
		return styWarn
	default:
		return styOK
	}
}

func sevStyle(s Severity) lipgloss.Style {
	switch s {
	case SevCritical:
		return styCrit
	case SevWarn:
		return styWarn
	default:
		return styDim
	}
}

// --- view -------------------------------------------------------------------

func (m Model) View() string {
	if m.width < 64 || m.height < 20 {
		return "terminal too small: need at least 64x20\n"
	}
	if m.pending != nil {
		return m.renderConfirm()
	}

	var b strings.Builder
	b.WriteString(m.renderHeader())
	b.WriteString("\n")
	b.WriteString(m.renderGauges())
	b.WriteString("\n")

	switch m.view {
	case viewDashboard:
		b.WriteString(m.renderLeaks(m.bodyRows() / 2))
		b.WriteString("\n")
		b.WriteString(m.renderStale(m.bodyRows() / 2))
	case viewProcs:
		b.WriteString(m.renderGroups(m.bodyRows()))
	case viewLeaks:
		b.WriteString(m.renderLeaks(m.bodyRows()))
	case viewStale:
		b.WriteString(m.renderStale(m.bodyRows()))
	}

	b.WriteString("\n")
	b.WriteString(m.renderFooter())
	return b.String()
}

// bodyRows is the space left for tables after the fixed chrome.
func (m Model) bodyRows() int {
	n := m.height - 16
	if n < 4 {
		return 4
	}
	return n
}

func (m Model) renderHeader() string {
	left := styTitle.Render("macmon")
	mid := styDim.Render(fmt.Sprintf("%s  %s", m.sys.Model, m.sys.OSName))
	up := fmt.Sprintf("up %s", humanDuration(m.sys.Uptime))
	if m.sys.Uptime > 14*24*time.Hour {
		up = styWarn.Render(up)
	} else {
		up = styDim.Render(up)
	}
	return fmt.Sprintf("%s  %s  %s", left, mid, up)
}

func (m Model) renderGauges() string {
	w := m.width - 42
	if w < 10 {
		w = 10
	}
	if w > 40 {
		w = 40
	}

	// Pad before styling: lipgloss wraps the string in escape sequences, and a
	// %-5s applied afterwards counts those bytes instead of visible cells.
	line := func(label string, frac float64, right string) string {
		st := gaugeStyle(frac)
		return fmt.Sprintf("%s %s %s",
			styHead.Render(fmt.Sprintf("%-4s", label)), st.Render(bar(frac, w)), right)
	}

	mem := m.sys.Mem
	memFrac := 0.0
	if mem.Total > 0 {
		memFrac = float64(mem.Used) / float64(mem.Total)
	}
	memRight := fmt.Sprintf("%s/%s  wired %s  app %s  cache %s",
		humanBytes(mem.Used), humanBytes(mem.Total),
		humanBytes(mem.Wired), humanBytes(mem.App), humanBytes(mem.Cached))

	swapRight := fmt.Sprintf("%s/%s", humanBytes(m.sys.Swap.Used), humanBytes(m.sys.Swap.Total))
	if m.sys.SwapOutR > 0 || m.sys.SwapInR > 0 {
		swapRight += styWarn.Render(fmt.Sprintf("  thrash in %d / out %d", m.sys.SwapInR, m.sys.SwapOutR))
	}

	cmprFrac := 0.0
	if mem.Total > 0 {
		cmprFrac = float64(mem.Compressor) / float64(mem.Total)
	}
	cmprRight := fmt.Sprintf("%s holding %s (%.1fx)",
		humanBytes(mem.Compressor), humanBytes(mem.CompressedStored), mem.CompressionRatio())

	cpuFrac := m.sys.CPU.Busy() / 100
	cpuRight := fmt.Sprintf("%.0f%%  load %.2f on %d cores",
		m.sys.CPU.Busy(), m.sys.CPU.Load[0], m.sys.CPU.NCPU)
	if !m.top.ready() {
		cpuRight = styDim.Render("sampling...")
	}

	gpuFrac := float64(m.sys.GPU.Util) / 100
	gpuRight := fmt.Sprintf("%d%%  alloc %s", m.sys.GPU.Util, humanBytes(m.sys.GPU.Alloc))
	if !m.sys.GPU.Available {
		gpuRight = styDim.Render("unavailable")
	}

	rows := []string{
		line("MEM", memFrac, memRight),
		line("SWAP", m.sys.Swap.Pct(), swapRight),
		line("CMPR", cmprFrac, cmprRight),
		line("CPU", cpuFrac, cpuRight),
		line("GPU", gpuFrac, gpuRight),
	}
	return styBox.Width(m.width - 2).Render(strings.Join(rows, "\n"))
}

func (m Model) renderGroups(rows int) string {
	var b strings.Builder
	b.WriteString(styHead.Render(fmt.Sprintf("%-28s %8s %7s %6s  %s",
		"APPLICATION", "MEM", "CPU", "PROCS", "OLDEST")) + "\n")

	list := m.groups
	start := clamp(m.offset, 0, maxInt(0, len(list)-rows))
	for i := start; i < len(list) && i < start+rows; i++ {
		g := list[i]
		b.WriteString(fmt.Sprintf("%-28s %8s %6.1f%% %6d  %s\n",
			truncate(g.Name, 28), humanBytes(g.Mem), g.CPUPct, g.Count,
			styDim.Render(humanDuration(g.Oldest))))
	}
	return sectionBox(m.width, fmt.Sprintf("PROCESSES BY APP (%d)", len(list)), b.String())
}

func (m Model) renderLeaks(rows int) string {
	var b strings.Builder
	b.WriteString(styHead.Render(fmt.Sprintf("%-24s %7s %9s %8s  %s",
		"PROCESS", "MEM", "PER DAY", "AGE", "BASIS")) + "\n")

	if len(m.leaks) == 0 {
		b.WriteString(styOK.Render("no growth suspects above threshold") + "\n")
	}
	list := m.leaks
	start := clamp(m.offset, 0, maxInt(0, len(list)-rows))
	for i := start; i < len(list) && i < start+rows; i++ {
		l := list[i]
		basis := styDim.Render("estimate (mem/age)")
		if l.Measured {
			basis = styHead.Render("measured over " + humanDuration(l.Span))
		}
		mark := sevStyle(l.Severity).Render(sevMark(l.Severity))
		b.WriteString(fmt.Sprintf("%-24s %7s %9s %8s  %s %s\n",
			truncate(l.Proc.Name, 24),
			humanBytes(l.Proc.Mem()),
			humanBytes(uint64(l.RatePday)),
			humanDuration(l.Proc.Age),
			mark, basis))
	}
	title := fmt.Sprintf("LEAK SUSPECTS (%d, holding %s)", len(m.leaks), humanBytes(leakTotal(m.leaks)))
	return sectionBox(m.width, title, b.String())
}

func (m Model) renderStale(rows int) string {
	var b strings.Builder
	b.WriteString(styHead.Render(fmt.Sprintf("%-8s %-22s %8s %8s  %s",
		"PID", "PROCESS", "MEM", "AGE", "NOTE")) + "\n")

	if len(m.stale) == 0 {
		b.WriteString(styOK.Render("no abandoned sessions") + "\n")
	}
	list := m.stale
	start := clamp(m.offset, 0, maxInt(0, len(list)-rows))
	for i := start; i < len(list) && i < start+rows; i++ {
		s := list[i]
		b.WriteString(fmt.Sprintf("%-8d %-22s %8s %8s  %s\n",
			s.Proc.PID, truncate(s.Proc.Name, 22),
			humanBytes(s.Proc.Mem()), humanDuration(s.Proc.Age),
			styDim.Render(s.Note)))
	}
	title := fmt.Sprintf("STALE SESSIONS (%d, holding %s)", len(m.stale), humanBytes(staleTotal(m.stale)))
	return sectionBox(m.width, title, b.String())
}

func (m Model) renderConfirm() string {
	p := m.pending
	var b strings.Builder
	b.WriteString(styTitle.Render(p.Title) + "\n\n")

	for _, a := range p.Actions {
		var tag string
		switch a.Kind {
		case ActionSignal:
			tag = styOK.Render("SIGTERM ")
		case ActionScripted:
			tag = styWarn.Render("sudo    ")
		case ActionBlocked:
			tag = styCrit.Render("BLOCKED ")
		}
		b.WriteString(fmt.Sprintf("%s %-22s %8s  %s\n",
			tag, truncate(a.Name, 22), humanBytes(a.Reclaim), styDim.Render(a.Reason)))
	}

	b.WriteString("\n")
	b.WriteString(fmt.Sprintf("Reclaims approximately %s.\n", styHead.Render(humanBytes(p.Reclaimable()))))
	// Newlines must stay outside the styled span: lipgloss measures a rendered
	// segment as one cell run and mis-pads the box when it contains a break.
	b.WriteString(styDim.Render("Daemons marked SIGTERM are restarted on demand by launchd.") + "\n")
	b.WriteString(styDim.Render("Root-owned entries are written to a script for you to review and run.") + "\n")
	b.WriteString("\n")
	b.WriteString(styWarn.Render("Press y to proceed, any other key to cancel."))

	return styConfirm.Render(b.String())
}

func (m Model) renderFooter() string {
	tabs := make([]string, len(viewNames))
	for i, n := range viewNames {
		label := fmt.Sprintf("%d %s", i+1, n)
		if view(i) == m.view {
			tabs[i] = styTitle.Render("[" + label + "]")
		} else {
			tabs[i] = styDim.Render(" " + label + " ")
		}
	}
	keys := styDim.Render("r reclaim leaks · K kill stale · p pause · q quit")

	status := ""
	switch {
	case m.err != nil:
		status = styCrit.Render("error: " + m.err.Error())
	case m.status != "" && m.statusOK:
		status = styOK.Render(m.status)
	case m.status != "":
		status = styWarn.Render(m.status)
	case m.paused:
		status = styWarn.Render("paused")
	default:
		window := m.hist.Window()
		if window > 0 {
			status = styDim.Render(fmt.Sprintf("history %s over %d samples",
				humanDuration(window), m.hist.Len()))
		} else {
			status = styDim.Render("history warming up; rates are estimates until then")
		}
	}
	return strings.Join(tabs, " ") + "   " + keys + "\n" + status
}

// --- small helpers ----------------------------------------------------------

func sectionBox(width int, title, body string) string {
	inner := styHead.Render(title) + "\n" + strings.TrimRight(body, "\n")
	return styBox.Width(width - 2).Render(inner)
}

func sevMark(s Severity) string {
	switch s {
	case SevCritical:
		return "!!"
	case SevWarn:
		return "! "
	default:
		return "~ "
	}
}

// truncate cuts to n display cells, counting runes rather than bytes so a
// multi-byte process name is never split mid-character.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
