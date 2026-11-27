package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// version is set at build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

// ---- labels (--label key=value, repeatable) ----

const (
	maxLabels        = 20
	maxLabelKeyLen   = 32
	maxLabelValueLen = 200 // characters (runes)
)

var labelKeyRe = regexp.MustCompile(`^[a-z0-9_.-]{1,32}$`)

type Label struct {
	Key, Value string
}

// LabelSet keeps labels in the order given. Config holds a *LabelSet that
// stays nil until the first --label, so Config remains comparable.
type LabelSet struct {
	List []Label
}

func (l *LabelSet) add(raw string) error {
	key, value, ok := strings.Cut(raw, "=")
	switch {
	case !ok:
		return errors.New("label must be key=value")
	case !labelKeyRe.MatchString(key):
		return fmt.Errorf("label key must be 1-%d characters of a-z 0-9 _ . -", maxLabelKeyLen)
	case utf8.RuneCountInString(value) > maxLabelValueLen:
		return fmt.Errorf("label %q: value longer than %d characters", key, maxLabelValueLen)
	case !utf8.ValidString(value):
		return fmt.Errorf("label %q: value is not valid UTF-8", key)
	case len(l.List) >= maxLabels:
		return fmt.Errorf("at most %d labels", maxLabels)
	}
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("label %q: value must be printable text on one line", key)
		}
	}
	for _, x := range l.List {
		if x.Key == key {
			return fmt.Errorf("label %q given twice", key)
		}
	}
	l.List = append(l.List, Label{key, value})
	return nil
}

// Map returns the labels as a key/value map (nil-safe).
func (l *LabelSet) Map() map[string]string {
	m := map[string]string{}
	if l != nil {
		for _, x := range l.List {
			m[x.Key] = x.Value
		}
	}
	return m
}

// labelFlag is the flag.Value behind --label. Errors never contain the
// value (the flag package's message is rewritten, see flagValueErr).
type labelFlag struct{ dst **LabelSet }

func (f labelFlag) String() string { return "" }
func (f labelFlag) Set(s string) error {
	if *f.dst == nil {
		*f.dst = &LabelSet{}
	}
	return (*f.dst).add(s)
}

// ---- run identity, tool version, generator host ----

// newRunID returns <UTC timestamp>-<6 random hex chars>, e.g.
// 20261127T143000Z-a3f9c1.
func newRunID(t time.Time) string {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		b = []byte{0, 0, 0}
	}
	return t.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b)
}

type ToolInfo struct {
	Version     string `json:"version"`
	VCSRevision string `json:"vcs_revision"` // "" when built outside a VCS checkout
	VCSModified *bool  `json:"vcs_modified"` // dirty tree; null when unknown
	VCSTime     string `json:"vcs_time"`
	GoVersion   string `json:"go_version"`
}

func toolInfo() ToolInfo {
	t := ToolInfo{Version: version, GoVersion: runtime.Version()}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				t.VCSRevision = s.Value
			case "vcs.modified":
				v := s.Value == "true"
				t.VCSModified = &v
			case "vcs.time":
				t.VCSTime = s.Value
			}
		}
	}
	return t
}

// HostInfo describes the generator host. Unknown values are "" or -1.
type HostInfo struct {
	Hostname      string     `json:"hostname"`
	OS            string     `json:"os"`
	Arch          string     `json:"arch"`
	KernelRelease string     `json:"kernel_release"`
	LogicalCPUs   int        `json:"logical_cpus"`
	CPUModel      string     `json:"cpu_model"`
	MemTotalBytes int64      `json:"mem_total_bytes"`
	FDSoftLimit   int64      `json:"open_files_soft_limit"`
	FDHardLimit   int64      `json:"open_files_hard_limit"`
	TCPSysctls    TCPSysctls `json:"tcp_sysctls"` // the self-check's reading, not read again
}

func hostInfo() HostInfo {
	h := HostInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, LogicalCPUs: runtime.NumCPU(), MemTotalBytes: -1, FDSoftLimit: -1, FDHardLimit: -1}
	h.Hostname, _ = os.Hostname()
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		h.KernelRelease = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		h.CPUModel = parseCPUModel(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		h.MemTotalBytes = parseMemTotal(string(b))
	}
	if h.KernelRelease == "" || h.CPUModel == "" || h.MemTotalBytes < 0 {
		rel, model, mem := platformHostInfo() // non-Linux fallbacks
		if h.KernelRelease == "" {
			h.KernelRelease = rel
		}
		if h.CPUModel == "" {
			h.CPUModel = model
		}
		if h.MemTotalBytes < 0 {
			h.MemTotalBytes = mem
		}
	}
	if cur, max, err := fdLimit(); err == nil {
		h.FDSoftLimit, h.FDHardLimit = clampInt64(cur), clampInt64(max)
	}
	return h
}

func clampInt64(v uint64) int64 {
	if v > 1<<62 {
		return -1 // RLIM_INFINITY
	}
	return int64(v)
}

// parseCPUModel returns the first "model name" in /proc/cpuinfo (x86), or
// the first "Model"/"Hardware" line some ARM kernels use instead.
func parseCPUModel(cpuinfo string) string {
	fallback := ""
	for _, line := range strings.Split(cpuinfo, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "model name":
			return strings.TrimSpace(v)
		case "Model", "Hardware":
			if fallback == "" {
				fallback = strings.TrimSpace(v)
			}
		}
	}
	return fallback
}

// parseMemTotal returns MemTotal from /proc/meminfo in bytes, or -1.
func parseMemTotal(meminfo string) int64 {
	for _, line := range strings.Split(meminfo, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return -1
			}
			return kb * 1024
		}
	}
	return -1
}

// ---- effective parameters and where each came from ----

const (
	sourceFlag    = "flag"
	sourcePrompt  = "prompt"
	sourceDefault = "default"
)

type Param struct {
	Name   string `json:"name"`
	Value  any    `json:"value"`
	Source string `json:"source"` // flag, prompt or default
}

// RunMeta is filled by main (sources, labels) and the runner (identity).
type RunMeta struct {
	Labels *LabelSet
	Flags  map[string]bool // flags given on the command line
	Asked  map[string]bool // questions answered interactively
	Host   HostInfo
	Tool   ToolInfo
}

// RunInfo is the JSON "run" object.
type RunInfo struct {
	ID         string            `json:"run_id"`
	StartedAt  string            `json:"started_at"` // UTC, RFC 3339
	EndedAt    string            `json:"ended_at"`
	Tool       ToolInfo          `json:"tool"`
	Host       HostInfo          `json:"generator_host"`
	Labels     map[string]string `json:"labels"`
	Parameters []Param           `json:"parameters"`
}

func (m *RunMeta) source(name string) string {
	switch {
	case m != nil && m.Flags[name]:
		return sourceFlag
	case m != nil && m.Asked[name]:
		return sourcePrompt
	}
	return sourceDefault
}

// runParameters lists every effective parameter. The proxy endpoint and
// file URL are always entered at the prompt; credentials are never listed.
func runParameters(cfg Config, d *Dialer, m *RunMeta) []Param {
	p := func(name string, v any) Param { return Param{name, v, m.source(name)} }
	prompted := func(name string, v any) Param { return Param{name, v, sourcePrompt} }
	return []Param{
		p(fieldProtocol, d.protocol()),
		prompted("proxy_host", d.ep.ProxyHost),
		prompted("proxy_port", d.ep.ProxyPort),
		prompted("file_url", d.ep.DisplayURL),
		p(fieldClients, cfg.Clients),
		p(fieldConns, cfg.ConnsPerClient),
		p(fieldMbps, cfg.MbpsPerClient),
		p(fieldDuration, fmtDurationShort(cfg.Duration)),
		p(fieldStartup, fmtDurationShort(cfg.Startup)),
		p(fieldProgress, fmtDurationShort(cfg.ProgressInterval)),
		p(fieldMaxErrorRate, cfg.MaxErrorRate),
		p(fieldGenDropRatio, cfg.GenMaxDropRatio),
		p(fieldGenPressures, cfg.GenMaxPressures),
		p("results-dir", cfg.ResultsDir),
		p("ca-file", cfg.CAFile),
	}
}

func (r *Runner) runInfo(end time.Time) RunInfo {
	m := r.meta
	if m == nil {
		m = &RunMeta{Tool: toolInfo(), Host: HostInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, LogicalCPUs: runtime.NumCPU(), MemTotalBytes: -1, FDSoftLimit: -1, FDHardLimit: -1}}
	}
	host := m.Host
	host.TCPSysctls = r.tcpSysctls
	if r.runID == "" {
		r.runID = newRunID(r.t0)
	}
	return RunInfo{
		ID: r.runID, StartedAt: r.t0.UTC().Format(time.RFC3339), EndedAt: end.UTC().Format(time.RFC3339),
		Tool: m.Tool, Host: host, Labels: m.Labels.Map(), Parameters: runParameters(r.cfg, r.d, m),
	}
}
