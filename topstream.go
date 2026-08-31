package main

import (
	"bufio"
	"context"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// topStream keeps one long-lived `top -l 0 -n 0` child alive and reads the
// machine-wide header it prints each interval.
//
// Why a child process instead of arithmetic on ps output: ps cannot see
// kernel_task (pid 0), which regularly burns 10% of this machine, and only top
// reports the per-interval swapin/swapout deltas that reveal live thrashing.
type topStream struct {
	mu       sync.RWMutex
	cpu      CPU
	swapIns  uint64
	swapOuts uint64
	inRate   uint64
	outRate  uint64
	seen     bool
}

var (
	topCPURe  = regexp.MustCompile(`CPU usage: *([0-9.]+)% user, *([0-9.]+)% sys, *([0-9.]+)% idle`)
	topSwapRe = regexp.MustCompile(`(\d+)\((\d+)\) swapins, *(\d+)\((\d+)\) swapouts`)
)

// startTopStream launches the reader goroutine. It returns immediately; the
// first sample lands roughly one interval later. A dead child is not fatal —
// the UI simply shows CPU as unavailable.
func startTopStream(ctx context.Context, interval time.Duration) *topStream {
	ts := &topStream{}
	secs := int(interval.Seconds())
	if secs < 1 {
		secs = 1
	}
	go ts.run(ctx, secs)
	return ts
}

func (t *topStream) run(ctx context.Context, secs int) {
	for {
		if ctx.Err() != nil {
			return
		}
		cmd := exec.CommandContext(ctx, "top", "-l", "0", "-s", strconv.Itoa(secs), "-n", "0")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return
		}
		if err := cmd.Start(); err != nil {
			return
		}
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			t.parse(sc.Text())
		}
		_ = cmd.Wait()

		// top died (terminal resize, transient error). Back off, then retry
		// rather than leaving the CPU gauge dark for the rest of the session.
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (t *topStream) parse(line string) {
	switch {
	case strings.HasPrefix(line, "CPU usage:"):
		m := topCPURe.FindStringSubmatch(line)
		if m == nil {
			return
		}
		user, _ := strconv.ParseFloat(m[1], 64)
		sys, _ := strconv.ParseFloat(m[2], 64)
		idle, _ := strconv.ParseFloat(m[3], 64)
		t.mu.Lock()
		t.cpu.User, t.cpu.Sys, t.cpu.Idle = user, sys, idle
		t.seen = true
		t.mu.Unlock()

	case strings.HasPrefix(line, "VM:"):
		m := topSwapRe.FindStringSubmatch(line)
		if m == nil {
			return
		}
		ins, _ := strconv.ParseUint(m[1], 10, 64)
		inR, _ := strconv.ParseUint(m[2], 10, 64)
		outs, _ := strconv.ParseUint(m[3], 10, 64)
		outR, _ := strconv.ParseUint(m[4], 10, 64)
		t.mu.Lock()
		t.swapIns, t.inRate = ins, inR
		t.swapOuts, t.outRate = outs, outR
		t.mu.Unlock()
	}
}

// merge copies the latest streamed values into a System sample.
func (t *topStream) merge(s *System) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.seen {
		s.CPU.User, s.CPU.Sys, s.CPU.Idle = t.cpu.User, t.cpu.Sys, t.cpu.Idle
	}
	s.SwapIns, s.SwapOuts = t.swapIns, t.swapOuts
	s.SwapInR, s.SwapOutR = t.inRate, t.outRate
}

func (t *topStream) ready() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.seen
}
