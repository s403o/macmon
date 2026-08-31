package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// neverKill lists processes that must never be signalled by macmon.
//
// WindowServer is the important one: it is frequently the largest leak on a
// long-uptime desktop, and killing it force-logs-out the user, losing every
// unsaved document. The honest answer for those is "log out" or "reboot", not
// a signal. The rest are launchd-critical plumbing where a kill risks a panic
// or an unrecoverable session.
var neverKill = map[string]bool{
	"WindowServer":     true,
	"kernel_task":      true,
	"launchd":          true,
	"loginwindow":      true,
	"logd":             true,
	"opendirectoryd":   true,
	"securityd":        true,
	"configd":          true,
	"UserEventAgent":   true,
	"powerd":           true,
	"watchdogd":        true,
	"kernelmanagerd":   true,
	"syslogd":          true,
	"notifyd":          true,
	"diskarbitrationd": true,
	"amfid":            true,
	"trustd":           true,
	"nsurlsessiond":    true,
	"macmon":           true,
}

// ActionKind distinguishes what macmon can do itself from what it can only
// prepare for the user.
type ActionKind int

const (
	ActionSignal   ActionKind = iota // macmon sends SIGTERM directly
	ActionScripted                   // root-owned; emitted to a script for the user to run
	ActionBlocked                    // on the never-kill list; reported, never acted on
)

// Action is one proposed remediation.
type Action struct {
	Kind    ActionKind
	Name    string
	PIDs    []int
	Reclaim uint64
	Reason  string
}

func (a Action) Command() string {
	pids := make([]string, len(a.PIDs))
	for i, p := range a.PIDs {
		pids[i] = strconv.Itoa(p)
	}
	switch a.Kind {
	case ActionScripted:
		return "sudo kill " + strings.Join(pids, " ")
	default:
		return "kill " + strings.Join(pids, " ")
	}
}

// Plan is an ordered remediation proposal, always shown before anything runs.
type Plan struct {
	Title      string
	Actions    []Action
	ScriptPath string
}

func (p Plan) Reclaimable() uint64 {
	var total uint64
	for _, a := range p.Actions {
		if a.Kind != ActionBlocked {
			total += a.Reclaim
		}
	}
	return total
}

func (p Plan) Empty() bool { return len(p.Actions) == 0 }

// buildLeakPlan turns leak findings into per-process actions. Daemons restart
// on demand under launchd, which is what makes bouncing them safe; apps are
// left alone because killing one loses the user's work.
func buildLeakPlan(leaks []Leak, uid int) Plan {
	plan := Plan{Title: "Bounce leaked daemons"}
	for _, l := range leaks {
		p := l.Proc
		if p.Kind != KindDaemon && p.Kind != KindUser {
			continue
		}
		a := Action{
			Name:    p.Name,
			PIDs:    []int{p.PID},
			Reclaim: p.Mem(),
			Reason:  fmt.Sprintf("%s/day, up %s", humanBytes(uint64(l.RatePday)), humanDuration(p.Age)),
		}
		switch {
		case neverKill[p.Name]:
			a.Kind = ActionBlocked
			a.Reason = "protected: killing this ends your login session"
		case p.UID == uid:
			a.Kind = ActionSignal
		default:
			a.Kind = ActionScripted
		}
		plan.Actions = append(plan.Actions, a)
	}
	sort.Slice(plan.Actions, func(i, j int) bool {
		return plan.Actions[i].Reclaim > plan.Actions[j].Reclaim
	})
	return plan
}

// buildStalePlan proposes terminating abandoned sessions. These are always
// user-owned, so macmon can signal them directly.
func buildStalePlan(stale []Stale, uid int) Plan {
	plan := Plan{Title: "Terminate stale sessions"}
	for _, s := range stale {
		a := Action{
			Kind:    ActionSignal,
			Name:    fmt.Sprintf("%s (%s)", s.Proc.Name, s.Note),
			PIDs:    []int{s.Proc.PID},
			Reclaim: s.Proc.Mem(),
			Reason:  "idle " + humanDuration(s.Proc.Age),
		}
		if neverKill[s.Proc.Name] {
			a.Kind = ActionBlocked
			a.Reason = "protected"
		} else if s.Proc.UID != uid {
			a.Kind = ActionScripted
		}
		plan.Actions = append(plan.Actions, a)
	}
	return plan
}

// Result records what actually happened, including per-pid failures. Nothing
// is reported as done unless the signal returned without error.
type Result struct {
	Signalled  []int
	Failed     map[int]error
	Reclaimed  uint64
	ScriptPath string
	Skipped    int
}

// Execute sends SIGTERM to every ActionSignal pid and writes the root-owned
// ones to a shell script for the user to review and run under sudo.
//
// SIGTERM, never SIGKILL: launchd daemons need the chance to flush state, and
// a daemon that ignores SIGTERM is a bug worth seeing rather than papering over.
func (p Plan) Execute(scriptDir string) (Result, error) {
	res := Result{Failed: map[int]error{}}
	var scripted []Action

	for _, a := range p.Actions {
		switch a.Kind {
		case ActionBlocked:
			res.Skipped++
		case ActionScripted:
			scripted = append(scripted, a)
		case ActionSignal:
			for _, pid := range a.PIDs {
				if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
					res.Failed[pid] = err
					continue
				}
				res.Signalled = append(res.Signalled, pid)
				res.Reclaimed += a.Reclaim
			}
		}
	}

	if len(scripted) > 0 {
		path, err := writeScript(scriptDir, p.Title, scripted)
		if err != nil {
			return res, err
		}
		res.ScriptPath = path
	}
	return res, nil
}

// writeScript emits a reviewable shell script rather than prompting for a
// password inside the TUI. Handing the user a file they can read before
// running keeps the privileged step under their control.
func writeScript(dir, title string, actions []Action) (string, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("script dir: %w", err)
	}
	name := fmt.Sprintf("macmon-reclaim-%s.sh", time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)

	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# Generated by macmon. Review before running.\n")
	fmt.Fprintf(&b, "# %s\n", title)
	b.WriteString("# These processes are root-owned and are expected to be\n")
	b.WriteString("# restarted automatically by launchd.\n")
	b.WriteString("set -eu\n\n")
	for _, a := range actions {
		fmt.Fprintf(&b, "# %s - %s, reclaims ~%s\n", a.Name, a.Reason, humanBytes(a.Reclaim))
		fmt.Fprintf(&b, "%s\n\n", a.Command())
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		return "", fmt.Errorf("write script: %w", err)
	}
	return path, nil
}
