package main

import (
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Memory is a decoded vm_stat snapshot combined with hw.memsize.
//
// macOS accounting note: "used" here is total minus what the kernel can hand
// out immediately (free + speculative). Activity Monitor's "Memory Used" is a
// slightly different sum; the breakdown fields below are the honest primitives.
type Memory struct {
	Total      uint64
	Free       uint64 // free + speculative pages
	Wired      uint64
	Compressor uint64 // bytes physically occupied by the compressor
	App        uint64 // anonymous pages resident outside the compressor
	Cached     uint64 // file-backed pages
	Used       uint64 // Total - Free

	CompressedStored uint64 // logical bytes the compressor holds
	PageSize         uint64
}

// CompressionRatio reports how much logical memory each physical compressor
// byte is holding. Above ~4x means the machine is leaning hard on compression.
func (m Memory) CompressionRatio() float64 {
	if m.Compressor == 0 {
		return 0
	}
	return float64(m.CompressedStored) / float64(m.Compressor)
}

type Swap struct {
	Total uint64
	Used  uint64
	Free  uint64
}

func (s Swap) Pct() float64 {
	if s.Total == 0 {
		return 0
	}
	return float64(s.Used) / float64(s.Total)
}

type CPU struct {
	NCPU int
	Load [3]float64
	User float64
	Sys  float64
	Idle float64
}

func (c CPU) Busy() float64 { return c.User + c.Sys }

type GPU struct {
	Available    bool
	Util         int
	RendererUtil int
	TilerUtil    int
	Alloc        uint64
	InUse        uint64
}

// System is one full sample of machine-wide state.
type System struct {
	At       time.Time
	Model    string
	OSName   string
	Boot     time.Time
	Uptime   time.Duration
	Mem      Memory
	Swap     Swap
	CPU      CPU
	GPU      GPU
	SwapIns  uint64 // cumulative since boot
	SwapOuts uint64
	SwapInR  uint64 // pages per top sample interval
	SwapOutR uint64
}

// sampleSystem collects everything cheap: sysctl scalars plus vm_stat.
// The expensive sources (GPU via ioreg, CPU% via the top stream) are merged
// in by the caller so a slow ioreg never stalls the refresh loop.
func sampleSystem() (System, error) {
	var s System
	s.At = time.Now()

	sc, err := readSysctl()
	if err != nil {
		return s, err
	}
	s.Model = sc.model
	s.OSName = sc.osName
	s.Boot = sc.boot
	s.Uptime = time.Since(sc.boot)
	s.CPU.NCPU = sc.ncpu
	s.CPU.Load = sc.load
	s.Swap = sc.swap
	s.Mem.Total = sc.memTotal
	s.Mem.PageSize = sc.pageSize

	vm, err := readVMStat()
	if err != nil {
		return s, err
	}
	ps := sc.pageSize
	if v, ok := vm["page size of"]; ok && v > 0 {
		ps = v
	}
	s.Mem.PageSize = ps
	s.Mem.Free = (vm["Pages free"] + vm["Pages speculative"]) * ps
	s.Mem.Wired = vm["Pages wired down"] * ps
	s.Mem.Compressor = vm["Pages occupied by compressor"] * ps
	s.Mem.Cached = vm["File-backed pages"] * ps
	s.Mem.CompressedStored = vm["Pages stored in compressor"] * ps

	anon := vm["Anonymous pages"] * ps
	if anon > s.Mem.Compressor {
		s.Mem.App = anon - s.Mem.Compressor
	} else {
		s.Mem.App = anon
	}
	if s.Mem.Total > s.Mem.Free {
		s.Mem.Used = s.Mem.Total - s.Mem.Free
	}
	return s, nil
}

type sysctlValues struct {
	memTotal uint64
	pageSize uint64
	ncpu     int
	load     [3]float64
	swap     Swap
	boot     time.Time
	model    string
	osName   string
}

var (
	loadRe = regexp.MustCompile(`([0-9.]+)\s+([0-9.]+)\s+([0-9.]+)`)
	swapRe = regexp.MustCompile(`total = ([0-9.]+)M\s+used = ([0-9.]+)M\s+free = ([0-9.]+)M`)
	bootRe = regexp.MustCompile(`sec = (\d+)`)
)

// readSysctl pulls every scalar we need in a single exec. The keys are
// requested in a fixed order because `sysctl -n` prints values only.
func readSysctl() (sysctlValues, error) {
	var v sysctlValues
	keys := []string{
		"hw.memsize", "hw.pagesize", "hw.ncpu",
		"vm.loadavg", "vm.swapusage", "kern.boottime",
		"hw.model", "kern.osproductversion",
	}
	out, err := exec.Command("sysctl", append([]string{"-n"}, keys...)...).Output()
	if err != nil {
		return v, fmt.Errorf("sysctl: %w", err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) < len(keys) {
		return v, fmt.Errorf("sysctl: got %d lines, want %d", len(lines), len(keys))
	}

	v.memTotal, _ = strconv.ParseUint(strings.TrimSpace(lines[0]), 10, 64)
	v.pageSize, _ = strconv.ParseUint(strings.TrimSpace(lines[1]), 10, 64)
	v.ncpu, _ = strconv.Atoi(strings.TrimSpace(lines[2]))

	if m := loadRe.FindStringSubmatch(lines[3]); m != nil {
		for i := 0; i < 3; i++ {
			v.load[i], _ = strconv.ParseFloat(m[i+1], 64)
		}
	}
	if m := swapRe.FindStringSubmatch(lines[4]); m != nil {
		mb := func(s string) uint64 {
			f, _ := strconv.ParseFloat(s, 64)
			return uint64(f * 1024 * 1024)
		}
		v.swap = Swap{Total: mb(m[1]), Used: mb(m[2]), Free: mb(m[3])}
	}
	if m := bootRe.FindStringSubmatch(lines[5]); m != nil {
		sec, _ := strconv.ParseInt(m[1], 10, 64)
		v.boot = time.Unix(sec, 0)
	}
	v.model = strings.TrimSpace(lines[6])
	v.osName = "macOS " + strings.TrimSpace(lines[7])
	return v, nil
}

var vmStatPageSizeRe = regexp.MustCompile(`page size of (\d+) bytes`)

// readVMStat returns raw page counts keyed by their vm_stat label.
func readVMStat() (map[string]uint64, error) {
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return nil, fmt.Errorf("vm_stat: %w", err)
	}
	stats := make(map[string]uint64)
	for _, line := range strings.Split(string(out), "\n") {
		if m := vmStatPageSizeRe.FindStringSubmatch(line); m != nil {
			n, _ := strconv.ParseUint(m[1], 10, 64)
			stats["page size of"] = n
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(val), "."))
		n, err := strconv.ParseUint(val, 10, 64)
		if err != nil {
			continue
		}
		stats[strings.TrimSpace(key)] = n
	}
	if len(stats) == 0 {
		return nil, fmt.Errorf("vm_stat: no counters parsed")
	}
	return stats, nil
}

var gpuKeyRe = regexp.MustCompile(`"([^"]+)"=(\d+)`)

// readGPU scrapes the IOAccelerator performance counters. This is the only
// no-sudo way to see Apple Silicon GPU load; powermetrics needs root.
func readGPU() GPU {
	var g GPU
	out, err := exec.Command("ioreg", "-r", "-d", "1", "-c", "IOAccelerator", "-w", "0").Output()
	if err != nil {
		return g
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "PerformanceStatistics") {
			continue
		}
		for _, m := range gpuKeyRe.FindAllStringSubmatch(line, -1) {
			n, _ := strconv.ParseUint(m[2], 10, 64)
			switch m[1] {
			case "Device Utilization %":
				g.Util, g.Available = int(n), true
			case "Renderer Utilization %":
				g.RendererUtil = int(n)
			case "Tiler Utilization %":
				g.TilerUtil = int(n)
			case "Alloc system memory":
				g.Alloc = n
			case "In use system memory":
				g.InUse = n
			}
		}
		if g.Available {
			return g
		}
	}
	return g
}
