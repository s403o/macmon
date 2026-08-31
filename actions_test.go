package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func daemon(pid int, name string, mem uint64, age time.Duration, uid int) Proc {
	return Proc{
		PID: pid, PPID: 1, UID: uid, Name: name, Group: name,
		Command: "/usr/libexec/" + name, Kind: KindDaemon,
		RSS: mem, Age: age,
	}
}

// A plan must never contain a signal action for a process on the never-kill
// list. WindowServer is the case that matters: it is usually the largest leak
// on a long-uptime desktop and killing it destroys the user's session.
func TestBuildLeakPlanBlocksProtected(t *testing.T) {
	uid := os.Getuid()
	leaks := []Leak{
		{Proc: daemon(165, "WindowServer", 1200*mib, 74*24*time.Hour, 0), RatePday: 16 * mib},
		{Proc: daemon(180, "coreaudiod", 971*mib, 74*24*time.Hour, 0), RatePday: 13 * mib},
		{Proc: daemon(483, "fileproviderd", 1600*mib, 74*24*time.Hour, uid), RatePday: 22 * mib},
	}
	plan := buildLeakPlan(leaks, uid)

	byName := map[string]Action{}
	for _, a := range plan.Actions {
		byName[a.Name] = a
	}
	if got := byName["WindowServer"].Kind; got != ActionBlocked {
		t.Errorf("WindowServer kind = %v, want ActionBlocked", got)
	}
	if got := byName["coreaudiod"].Kind; got != ActionScripted {
		t.Errorf("root-owned coreaudiod kind = %v, want ActionScripted", got)
	}
	if got := byName["fileproviderd"].Kind; got != ActionSignal {
		t.Errorf("own-uid fileproviderd kind = %v, want ActionSignal", got)
	}
	// Blocked entries must not be counted as memory the user will get back.
	if plan.Reclaimable() != 971*mib+1600*mib {
		t.Errorf("Reclaimable() = %d, counted a blocked action", plan.Reclaimable())
	}
}

// Execute must actually deliver SIGTERM, and must skip blocked entries.
func TestExecuteSignalsOnlyOwnedProcesses(t *testing.T) {
	victim := exec.Command("sleep", "600")
	if err := victim.Start(); err != nil {
		t.Fatalf("spawn victim: %v", err)
	}
	pid := victim.Process.Pid
	t.Cleanup(func() { _ = victim.Process.Kill() })

	plan := Plan{
		Title: "test",
		Actions: []Action{
			{Kind: ActionSignal, Name: "sleep", PIDs: []int{pid}, Reclaim: 1 * mib},
			{Kind: ActionBlocked, Name: "WindowServer", PIDs: []int{165}, Reclaim: 1 * gib},
		},
	}
	res, err := plan.Execute(t.TempDir())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.Signalled) != 1 || res.Signalled[0] != pid {
		t.Fatalf("Signalled = %v, want [%d]", res.Signalled, pid)
	}
	if res.Skipped != 1 {
		t.Errorf("Skipped = %d, want 1", res.Skipped)
	}
	if res.ScriptPath != "" {
		t.Errorf("wrote a script with no scripted actions: %q", res.ScriptPath)
	}

	done := make(chan error, 1)
	go func() { done <- victim.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("victim survived SIGTERM")
	}
}

// Root-owned work is handed over as a reviewable script, never executed.
func TestExecuteWritesSudoScript(t *testing.T) {
	dir := t.TempDir()
	plan := Plan{
		Title: "Bounce leaked daemons",
		Actions: []Action{
			{Kind: ActionScripted, Name: "coreaudiod", PIDs: []int{180},
				Reclaim: 971 * mib, Reason: "13M/day, up 74d"},
		},
	}
	res, err := plan.Execute(dir)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ScriptPath == "" {
		t.Fatal("no script written for scripted action")
	}
	if len(res.Signalled) != 0 {
		t.Errorf("scripted action was signalled directly: %v", res.Signalled)
	}
	body, err := os.ReadFile(res.ScriptPath)
	if err != nil {
		t.Fatalf("read script: %v", err)
	}
	if !strings.Contains(string(body), "sudo kill 180") {
		t.Errorf("script missing kill line:\n%s", body)
	}
	info, err := os.Stat(res.ScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Errorf("script is not executable: %v", info.Mode())
	}
}

// The live session must never appear on the kill list. This is the property
// that stops macmon from terminating the Claude Code session running it.
func TestDetectStaleExcludesOwnSessionTree(t *testing.T) {
	old := 30 * 24 * time.Hour
	procs := []Proc{
		{PID: 1, PPID: 0, Name: "launchd"},
		{PID: 100, PPID: 1, Name: "claude", Age: old, RSS: 300 * mib},  // live session
		{PID: 101, PPID: 100, Name: "claude", Age: old, RSS: 90 * mib}, // its helper
		{PID: 200, PPID: 1, Name: "claude", Age: old, RSS: 300 * mib},  // abandoned
		{PID: 201, PPID: 200, Name: "claude", Age: old, RSS: 90 * mib}, // its helper
		{PID: 300, PPID: 101, Name: "macmon", Age: time.Minute},        // this process
	}
	protected := map[int]bool{300: true, 101: true, 100: true, 1: true}

	stale := detectStale(procs, DefaultStaleRules(), protected)
	got := map[int]bool{}
	for _, s := range stale {
		got[s.Proc.PID] = true
	}
	if got[100] || got[101] {
		t.Errorf("live session tree marked stale: %v", got)
	}
	if !got[200] || !got[201] {
		t.Errorf("abandoned session tree not detected: %v", got)
	}
}

func TestDetectLeaksRequiresMeasurementForApps(t *testing.T) {
	cfg := DefaultLeakConfig()
	empty := &History{}
	procs := []Proc{
		// A browser holding 5 GB is a working set, not a leak, and there is no
		// history to prove otherwise.
		{PID: 10, Name: "Brave Browser", Kind: KindApp, RSS: 5 * gib, Age: 10 * 24 * time.Hour},
		// A daemon up for 74 days holding 971 MB did not start that way.
		daemon(180, "coreaudiod", 971*mib, 74*24*time.Hour, 0),
		// Same daemon shape but far too young for the estimate to mean anything.
		daemon(900, "youngd", 900*mib, 6*time.Hour, 0),
	}
	leaks := detectLeaks(procs, empty, cfg, map[int]bool{})

	names := map[string]Leak{}
	for _, l := range leaks {
		names[l.Proc.Name] = l
	}
	if _, ok := names["Brave Browser"]; ok {
		t.Error("app flagged as a leak without measured history")
	}
	if _, ok := names["youngd"]; ok {
		t.Error("young daemon flagged from a mem/age estimate")
	}
	l, ok := names["coreaudiod"]
	if !ok {
		t.Fatal("long-lived daemon not flagged")
	}
	if l.Measured {
		t.Error("estimate reported as measured")
	}
	// An estimate is one data point; it must never claim top severity.
	if l.Severity > SevWarn {
		t.Errorf("estimate severity = %v, want at most warn", l.Severity)
	}
}

func TestHistorySlopeNeedsMatchingPID(t *testing.T) {
	now := time.Now()
	h := &History{}
	for i := 0; i < 6; i++ {
		h.samples = append(h.samples, histSample{
			At: now.Add(time.Duration(i) * 10 * time.Minute),
			Procs: []histProc{
				{Name: "leaky", PID: 42, Mem: uint64(100*mib) + uint64(i)*10*mib},
			},
		})
	}
	rate, span, ok := h.Slope(42, 20*time.Minute)
	if !ok {
		t.Fatalf("Slope not ok (span %v)", span)
	}
	// 10 MiB per 10 minutes is 1440 MiB per day.
	if want := 1440.0 * mib; rate < want*0.98 || rate > want*1.02 {
		t.Errorf("rate = %.0f, want about %.0f", rate, want)
	}
	if _, _, ok := h.Slope(43, 20*time.Minute); ok {
		t.Error("Slope returned data for an unknown pid")
	}
}
