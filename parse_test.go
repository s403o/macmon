package main

import (
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	tests := []struct {
		cmd       string
		wantName  string
		wantGroup string
		wantKind  Kind
	}{
		{
			"/System/Library/PrivateFrameworks/SkyLight.framework/Resources/WindowServer",
			"WindowServer", "WindowServer", KindDaemon,
		},
		{"/usr/sbin/coreaudiod", "coreaudiod", "coreaudiod", KindDaemon},
		{"/usr/libexec/fileproviderd", "fileproviderd", "fileproviderd", KindDaemon},
		{
			"/System/Library/Frameworks/CoreServices.framework/Versions/A/Frameworks/Metadata.framework/Versions/A/Support/mds_stores",
			"mds_stores", "mds_stores", KindDaemon,
		},
		{
			"/Applications/Brave Browser.app/Contents/Frameworks/Brave Browser Framework.framework/Versions/1.0/Helpers/Brave Browser Helper.app/Contents/MacOS/Brave Browser Helper",
			"Brave Browser Helper", "Brave Browser", KindApp,
		},
		{
			"/System/Applications/Mail.app/Contents/MacOS/Mail",
			"Mail", "Mail", KindApp,
		},
		{"claude", "claude", "claude", KindUser},
	}
	for _, tc := range tests {
		name, group, kind := classify(tc.cmd)
		if name != tc.wantName || group != tc.wantGroup || kind != tc.wantKind {
			t.Errorf("classify(%q)\n got  name=%q group=%q kind=%v\n want name=%q group=%q kind=%v",
				tc.cmd, name, group, kind, tc.wantName, tc.wantGroup, tc.wantKind)
		}
	}
}

func TestParsePSLine(t *testing.T) {
	line := "  165     1     0   115936 74-04:13:42 202:11.34 /System/Library/PrivateFrameworks/SkyLight.framework/Resources/WindowServer"
	p, ok := parsePSLine(line)
	if !ok {
		t.Fatal("parsePSLine returned !ok")
	}
	if p.PID != 165 || p.PPID != 1 || p.UID != 0 {
		t.Errorf("ids: got pid=%d ppid=%d uid=%d", p.PID, p.PPID, p.UID)
	}
	if p.RSS != 115936*1024 {
		t.Errorf("rss: got %d", p.RSS)
	}
	if want := 74*24*time.Hour + 4*time.Hour + 13*time.Minute + 42*time.Second; p.Age != want {
		t.Errorf("age: got %v want %v", p.Age, want)
	}
	if p.Kind != KindDaemon {
		t.Errorf("kind: got %v want daemon", p.Kind)
	}
	if p.Name != "WindowServer" {
		t.Errorf("name: got %q", p.Name)
	}
}

func TestParsePSLineCommandWithSpaces(t *testing.T) {
	line := "54047   1  501  471776 09-01:02:03 5:34.04 /Applications/Brave Browser.app/Contents/MacOS/Brave Browser"
	p, ok := parsePSLine(line)
	if !ok {
		t.Fatal("parsePSLine returned !ok")
	}
	if p.Command != "/Applications/Brave Browser.app/Contents/MacOS/Brave Browser" {
		t.Errorf("command: got %q", p.Command)
	}
	if p.Group != "Brave Browser" {
		t.Errorf("group: got %q", p.Group)
	}
}

func TestParseETime(t *testing.T) {
	tests := map[string]time.Duration{
		"74-05:12:27": 74*24*time.Hour + 5*time.Hour + 12*time.Minute + 27*time.Second,
		"05:12:27":    5*time.Hour + 12*time.Minute + 27*time.Second,
		"12:27":       12*time.Minute + 27*time.Second,
	}
	for in, want := range tests {
		if got := parseETime(in); got != want {
			t.Errorf("parseETime(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestParseCPUTime(t *testing.T) {
	tests := map[string]time.Duration{
		"904:58.44": 904*time.Minute + 58*time.Second + 440*time.Millisecond,
		"0:00.03":   30 * time.Millisecond,
	}
	for in, want := range tests {
		if got := parseCPUTime(in); got != want {
			t.Errorf("parseCPUTime(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestParseTopPID(t *testing.T) {
	// top appends '*' to pids whenever its stdout is not a terminal, which is
	// always the case when macmon shells out to it.
	for _, in := range []string{"77467", "77467*", "483*"} {
		if _, ok := parseTopPID(in); !ok {
			t.Errorf("parseTopPID(%q) failed", in)
		}
	}
	if pid, _ := parseTopPID("77467*"); pid != 77467 {
		t.Errorf("parseTopPID(\"77467*\") = %d", pid)
	}
	if _, ok := parseTopPID("PID"); ok {
		t.Error("parseTopPID accepted the header")
	}
}

func TestParseTopSize(t *testing.T) {
	tests := map[string]uint64{
		"4571M": 4571 << 20,
		"7488K": 7488 << 10,
		"12G":   12 << 30,
		"1105M": 1105 << 20,
		"638M+": 638 << 20,
		"115M-": 115 << 20,
	}
	for in, want := range tests {
		got, ok := parseTopSize(in)
		if !ok || got != want {
			t.Errorf("parseTopSize(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
}
