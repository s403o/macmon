package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// histProc is one process inside a persisted sample. Field names are short
// because this file grows by a line every few minutes for months.
type histProc struct {
	Name  string `json:"n"`
	PID   int    `json:"p"`
	Mem   uint64 `json:"m"`
	AgeMS int64  `json:"a"`
}

type histSample struct {
	At    time.Time  `json:"t"`
	Procs []histProc `json:"procs"`
}

// History is the on-disk record that turns a single snapshot into a trend.
// Without it macmon can only estimate leak rate as memory divided by process
// age; with it, real slope over the observed window wins.
type History struct {
	path    string
	samples []histSample
}

// DefaultHistoryPath follows the XDG state convention, falling back to the
// macOS-native location when XDG_STATE_HOME is unset.
func DefaultHistoryPath() string {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "macmon", "history.jsonl")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "macmon-history.jsonl"
	}
	return filepath.Join(home, "Library", "Application Support", "macmon", "history.jsonl")
}

// LoadHistory reads the log, dropping samples older than keep. A corrupt or
// missing file is not an error: monitoring must still start.
func LoadHistory(path string, keep time.Duration) *History {
	h := &History{path: path}
	f, err := os.Open(path)
	if err != nil {
		return h
	}
	defer f.Close()

	cutoff := time.Now().Add(-keep)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		var s histSample
		if err := json.Unmarshal(sc.Bytes(), &s); err != nil {
			continue
		}
		if s.At.Before(cutoff) {
			continue
		}
		h.samples = append(h.samples, s)
	}
	return h
}

// Append records the processes above minMem and writes one JSON line.
func (h *History) Append(at time.Time, procs []Proc, minMem uint64) error {
	s := histSample{At: at}
	for _, p := range procs {
		if p.Mem() < minMem {
			continue
		}
		s.Procs = append(s.Procs, histProc{
			Name:  p.Name,
			PID:   p.PID,
			Mem:   p.Mem(),
			AgeMS: p.Age.Milliseconds(),
		})
	}
	if len(s.Procs) == 0 {
		return nil
	}
	h.samples = append(h.samples, s)

	if err := os.MkdirAll(filepath.Dir(h.path), 0o755); err != nil {
		return fmt.Errorf("history dir: %w", err)
	}
	f, err := os.OpenFile(h.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("history open: %w", err)
	}
	defer f.Close()

	line, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("history encode: %w", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("history write: %w", err)
	}
	return nil
}

// Slope returns the least-squares growth rate in bytes per day for one pid,
// plus the time span the fit covers.
//
// The pid must match: a daemon that respawned is a different process, and
// comparing it against its predecessor's memory would invent a phantom leak.
func (h *History) Slope(pid int, minSpan time.Duration) (bytesPerDay float64, span time.Duration, ok bool) {
	type point struct {
		t float64 // days since the first matching sample
		m float64
	}
	var pts []point
	var first time.Time

	for _, s := range h.samples {
		for _, p := range s.Procs {
			if p.PID != pid {
				continue
			}
			if first.IsZero() {
				first = s.At
			}
			pts = append(pts, point{
				t: s.At.Sub(first).Hours() / 24,
				m: float64(p.Mem),
			})
			break
		}
	}
	if len(pts) < 3 {
		return 0, 0, false
	}
	span = time.Duration(pts[len(pts)-1].t * 24 * float64(time.Hour))
	if span < minSpan {
		return 0, span, false
	}

	var sumT, sumM, sumTT, sumTM float64
	n := float64(len(pts))
	for _, p := range pts {
		sumT += p.t
		sumM += p.m
		sumTT += p.t * p.t
		sumTM += p.t * p.m
	}
	den := n*sumTT - sumT*sumT
	if den == 0 {
		return 0, span, false
	}
	return (n*sumTM - sumT*sumM) / den, span, true
}

// Prune rewrites the file keeping only samples newer than the cutoff.
func (h *History) Prune(keep time.Duration) error {
	cutoff := time.Now().Add(-keep)
	kept := h.samples[:0]
	for _, s := range h.samples {
		if s.At.After(cutoff) {
			kept = append(kept, s)
		}
	}
	h.samples = kept

	// Nothing has ever been written, so there is nothing to compact. Creating
	// the directory here just to write an empty file would be noise.
	if _, err := os.Stat(h.path); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	tmp := h.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("prune create: %w", err)
	}
	w := bufio.NewWriter(f)
	for _, s := range h.samples {
		line, err := json.Marshal(s)
		if err != nil {
			continue
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			f.Close()
			return fmt.Errorf("prune write: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return fmt.Errorf("prune flush: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("prune close: %w", err)
	}
	return os.Rename(tmp, h.path)
}

func (h *History) Len() int { return len(h.samples) }

// Window reports how far back the retained samples reach.
func (h *History) Window() time.Duration {
	if len(h.samples) < 2 {
		return 0
	}
	return h.samples[len(h.samples)-1].At.Sub(h.samples[0].At)
}
