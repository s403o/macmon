package main

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kind separates things that are supposed to stay flat forever (daemons,
// menu-bar agents) from things whose memory legitimately tracks what the user
// is doing (apps). Leak scoring treats them very differently.
type Kind int

const (
	KindDaemon Kind = iota // launchd-managed system service
	KindApp                // bundled .app
	KindUser               // anything else the user started, e.g. a CLI
)

func (k Kind) String() string {
	switch k {
	case KindDaemon:
		return "daemon"
	case KindApp:
		return "app"
	default:
		return "user"
	}
}

// Proc is one process as seen by ps, optionally enriched with the real memory
// footprint from top.
type Proc struct {
	PID       int
	PPID      int
	UID       int
	Command   string // full path as ps reports it
	Name      string // executable basename
	Group     string // aggregation key: app bundle name, or the daemon name
	Kind      Kind
	RSS       uint64
	Footprint uint64 // 0 when top has not reported this pid yet
	Age       time.Duration
	CPUTime   time.Duration
	CPUPct    float64
}

// Mem prefers the footprint because RSS on macOS excludes everything the
// compressor swallowed. dory-hv reports 638 MB RSS against a 4.5 GB footprint.
func (p Proc) Mem() uint64 {
	if p.Footprint > 0 {
		return p.Footprint
	}
	return p.RSS
}

const psFormat = "pid=,ppid=,uid=,rss=,etime=,time=,comm="

// sampleProcs runs one ps over every process. Roughly 700 rows and a few
// milliseconds on this machine, so it is safe on the refresh path.
func sampleProcs() ([]Proc, error) {
	out, err := exec.Command("ps", "-Ao", psFormat).Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	var procs []Proc
	for _, line := range strings.Split(string(out), "\n") {
		p, ok := parsePSLine(line)
		if !ok {
			continue
		}
		procs = append(procs, p)
	}
	if len(procs) == 0 {
		return nil, fmt.Errorf("ps: no processes parsed")
	}
	return procs, nil
}

// parsePSLine splits the six fixed columns off the front; whatever remains is
// the command, which may itself contain spaces.
func parsePSLine(line string) (Proc, bool) {
	fields := strings.Fields(line)
	if len(fields) < 7 {
		return Proc{}, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return Proc{}, false
	}
	ppid, _ := strconv.Atoi(fields[1])
	uid, _ := strconv.Atoi(fields[2])
	rssKB, _ := strconv.ParseUint(fields[3], 10, 64)

	// Rejoin the command from the original line to preserve internal spacing.
	cmd := strings.TrimSpace(line)
	for i := 0; i < 6; i++ {
		cmd = strings.TrimSpace(cmd)
		idx := strings.IndexByte(cmd, ' ')
		if idx < 0 {
			return Proc{}, false
		}
		cmd = cmd[idx:]
	}
	cmd = strings.TrimSpace(cmd)

	p := Proc{
		PID:     pid,
		PPID:    ppid,
		UID:     uid,
		Command: cmd,
		RSS:     rssKB * 1024,
		Age:     parseETime(fields[4]),
		CPUTime: parseCPUTime(fields[5]),
	}
	p.Name, p.Group, p.Kind = classify(cmd)
	return p, true
}

// parseETime decodes ps elapsed time: [[DD-]HH:]MM:SS.
func parseETime(s string) time.Duration {
	var days int
	if d, rest, ok := strings.Cut(s, "-"); ok {
		days, _ = strconv.Atoi(d)
		s = rest
	}
	parts := strings.Split(s, ":")
	var h, m, sec int
	switch len(parts) {
	case 3:
		h, _ = strconv.Atoi(parts[0])
		m, _ = strconv.Atoi(parts[1])
		sec, _ = strconv.Atoi(parts[2])
	case 2:
		m, _ = strconv.Atoi(parts[0])
		sec, _ = strconv.Atoi(parts[1])
	default:
		return 0
	}
	return time.Duration(days)*24*time.Hour +
		time.Duration(h)*time.Hour +
		time.Duration(m)*time.Minute +
		time.Duration(sec)*time.Second
}

// parseCPUTime decodes ps cumulative CPU time: MM:SS.ss, where MM is total
// minutes and may exceed 59 (launchd shows 904:58.44).
func parseCPUTime(s string) time.Duration {
	mins, rest, ok := strings.Cut(s, ":")
	if !ok {
		return 0
	}
	m, _ := strconv.Atoi(mins)
	secs, _ := strconv.ParseFloat(rest, 64)
	return time.Duration(m)*time.Minute + time.Duration(secs*float64(time.Second))
}

// classify derives a display name, an aggregation group, and a kind from the
// executable path. Grouping by bundle is what collapses Brave's 59 helper
// processes into one honest 5 GB row.
func classify(cmd string) (name, group string, kind Kind) {
	// ps -o comm reports the executable path without arguments, so the whole
	// string is the path. Splitting on whitespace here would truncate every
	// app under /Applications with a space in its name.
	name = path.Base(cmd)

	if i := strings.Index(cmd, ".app/"); i >= 0 {
		bundle := cmd[:i]
		// Prefer the outermost bundle so "Brave Browser Helper.app" nested
		// inside "Brave Browser.app" still groups under the browser.
		if j := strings.Index(bundle, "/Applications/"); j >= 0 {
			bundle = bundle[j+len("/Applications/"):]
			if k := strings.Index(bundle, "/"); k >= 0 {
				bundle = bundle[:k]
			}
			bundle = strings.TrimSuffix(bundle, ".app")
		} else {
			bundle = path.Base(bundle)
		}
		return name, bundle, KindApp
	}

	switch {
	case strings.HasPrefix(cmd, "/usr/"),
		strings.HasPrefix(cmd, "/System/"),
		strings.HasPrefix(cmd, "/sbin/"),
		strings.HasPrefix(cmd, "/bin/"),
		strings.HasPrefix(cmd, "/Library/"):
		return name, name, KindDaemon
	}
	return name, name, KindUser
}

// sampleFootprints asks top for the real memory footprint of the heaviest n
// processes. `top -l 1` takes on the order of a second, so callers run this on
// a slower cadence than the main refresh and merge the result in.
func sampleFootprints(n int) (map[int]uint64, error) {
	out, err := exec.Command("top", "-l", "1", "-o", "mem",
		"-stats", "pid,mem", "-n", strconv.Itoa(n)).Output()
	if err != nil {
		return nil, fmt.Errorf("top: %w", err)
	}
	res := make(map[int]uint64, n)
	body := false
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "PID") {
			body = true
			continue
		}
		if !body {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, ok := parseTopPID(fields[0])
		if !ok {
			continue
		}
		if b, ok := parseTopSize(fields[1]); ok {
			res[pid] = b
		}
	}
	return res, nil
}

// parseTopPID decodes top's pid column. When stdout is not a terminal top
// appends '*' to every pid it sampled in a degraded mode, so a plain Atoi
// silently drops the entire table.
func parseTopPID(s string) (int, bool) {
	s = strings.TrimRight(s, "*+-")
	pid, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return pid, true
}

// parseTopSize decodes top's size column: "4571M", "1603M", "7488K", "12G".
// A trailing +/- marks growth since the previous sample and is not part of the
// number.
func parseTopSize(s string) (uint64, bool) {
	s = strings.TrimRight(s, "+-")
	if s == "" {
		return 0, false
	}
	mult := uint64(1)
	switch s[len(s)-1] {
	case 'K':
		mult, s = 1<<10, s[:len(s)-1]
	case 'M':
		mult, s = 1<<20, s[:len(s)-1]
	case 'G':
		mult, s = 1<<30, s[:len(s)-1]
	case 'T':
		mult, s = 1<<40, s[:len(s)-1]
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return uint64(f * float64(mult)), true
}

// mergeFootprints applies a footprint map onto a process slice in place.
func mergeFootprints(procs []Proc, fp map[int]uint64) {
	if len(fp) == 0 {
		return
	}
	for i := range procs {
		if b, ok := fp[procs[i].PID]; ok {
			procs[i].Footprint = b
		}
	}
}

// computeCPU fills CPUPct from the growth in cumulative CPU time between two
// samples of the same pid. Absent a previous sample the field stays zero
// rather than reporting ps's lifetime average, which is misleading on a
// machine that has been up for months.
func computeCPU(procs []Proc, prev map[int]time.Duration, elapsed time.Duration) {
	if elapsed <= 0 || len(prev) == 0 {
		return
	}
	for i := range procs {
		was, ok := prev[procs[i].PID]
		if !ok {
			continue
		}
		delta := procs[i].CPUTime - was
		if delta <= 0 {
			continue
		}
		procs[i].CPUPct = 100 * float64(delta) / float64(elapsed)
	}
}

func cpuTimeMap(procs []Proc) map[int]time.Duration {
	m := make(map[int]time.Duration, len(procs))
	for _, p := range procs {
		m[p.PID] = p.CPUTime
	}
	return m
}

// Group is several processes of one application rolled up.
type Group struct {
	Name   string
	Kind   Kind
	Mem    uint64
	CPUPct float64
	Count  int
	Oldest time.Duration
	PIDs   []int
}

// groupProcs rolls the process list up by application bundle or daemon name.
func groupProcs(procs []Proc) []Group {
	byName := make(map[string]*Group)
	for _, p := range procs {
		g, ok := byName[p.Group]
		if !ok {
			g = &Group{Name: p.Group, Kind: p.Kind}
			byName[p.Group] = g
		}
		g.Mem += p.Mem()
		g.CPUPct += p.CPUPct
		g.Count++
		g.PIDs = append(g.PIDs, p.PID)
		if p.Age > g.Oldest {
			g.Oldest = p.Age
		}
	}
	groups := make([]Group, 0, len(byName))
	for _, g := range byName {
		groups = append(groups, *g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Mem > groups[j].Mem })
	return groups
}

// selfAncestors returns every pid on the chain from this process up to launchd.
// Kill actions must never touch these, and neither must the stale-session
// detector: the claude process supervising this very run is on that chain.
func selfAncestors(procs []Proc) map[int]bool {
	parent := make(map[int]int, len(procs))
	for _, p := range procs {
		parent[p.PID] = p.PPID
	}
	chain := map[int]bool{}
	for pid := os.Getpid(); pid > 1; {
		if chain[pid] {
			break // defensive: never loop on a malformed parent map
		}
		chain[pid] = true
		next, ok := parent[pid]
		if !ok {
			break
		}
		pid = next
	}
	return chain
}
