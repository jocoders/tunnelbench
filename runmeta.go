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

// version, commit and buildDate are set at build time, e.g.
// -ldflags "-X main.version=v0.1.0 -X main.commit=abc1234 -X main.buildDate=2026-11-27T12:00:00Z".
// Without them the commit and time come from the Go build info when available.
var (
	version   = "dev"
	commit    = ""
	buildDate = ""
)

// toolName is the binary and report name; legacyToolName is the name of
// the tool before v0.1.0, whose reports report and redact still read.
const (
	toolName       = "tunnelbench"
	legacyToolName = "proxy-capacity"
)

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
	BuildDate   string `json:"build_date,omitempty"` // from -ldflags, when set
}

func toolInfo() ToolInfo {
	t := ToolInfo{Version: version, GoVersion: runtime.Version(), VCSRevision: commit, BuildDate: buildDate}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if t.VCSRevision == "" {
					t.VCSRevision = s.Value
				}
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
	sourceNotUsed = "not used" // e.g. the proxy endpoint in a direct control run
	sourceSteps   = "steps"    // clients of a stepped run: the largest --steps value
)

type Param struct {
	Name   string `json:"name"`
	Value  any    `json:"value"`
	Source string `json:"source"` // flag, prompt or default
}

// RunMeta is filled by main (sources, labels) and the runner (identity).
type RunMeta struct {
	// GroupID, RepeatIndex and RepeatOf identify a --repeat series (empty
	// and 0 for a single run).
	GroupID               string
	RepeatIndex, RepeatOf int
	Labels                *LabelSet
	Flags                 map[string]bool // flags given on the command line
	Asked                 map[string]bool // questions answered interactively
	Host                  HostInfo
	Tool                  ToolInfo
}

// RunInfo is the JSON "run" object.
type RunInfo struct {
	ID       string `json:"run_id"`
	Mode     string `json:"mode"`     // "proxy" or "direct" (control run)
	Workload string `json:"workload"` // "slow" or "hold"
	// GroupID is shared by every run of a --repeat series (omitted for a
	// single run); Repeat is "i/N".
	GroupID    string            `json:"group_id,omitempty"`
	Repeat     string            `json:"repeat,omitempty"`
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
	proto := p(fieldProtocol, d.protocol())
	proxyHost, proxyPort := prompted("proxy_host", d.ep.ProxyHost), prompted("proxy_port", d.ep.ProxyPort)
	if d.direct {
		// The mode decides the protocol; no proxy endpoint exists.
		proto.Source = m.source(fieldDirect)
		proxyHost = Param{"proxy_host", "", sourceNotUsed}
		proxyPort = Param{"proxy_port", 0, sourceNotUsed}
	}
	params := []Param{
		p(fieldDirect, d.direct),
		proto,
		proxyHost,
		proxyPort,
		prompted("file_url", d.ep.DisplayURL),
		p(fieldClients, cfg.Clients),
		p(fieldConns, cfg.ConnsPerClient),
		p(fieldMbps, cfg.MbpsPerClient),
		p(fieldDuration, fmtDurationShort(cfg.Duration)),
		p(fieldStartup, fmtDurationShort(cfg.Startup)),
		p(fieldProgress, fmtDurationShort(cfg.ProgressInterval)),
		p("steps", stepsValue(cfg)),
		p("step-ramp", fmtDurationShort(cfg.StepRamp)),
		p("step-duration", fmtDurationShort(cfg.StepDuration)),
		p(fieldWorkload, cfg.Workload),
		p(fieldHoldInterval, fmtDurationShort(cfg.HoldProbeInterval)),
		p(fieldRate, cfg.Rate),
		p(fieldGenSchedLag, fmtDurationShort(cfg.GenMaxSchedLag)),
		p(fieldRateBytes, cfg.RateBytes),
		p(fieldRateInflight, cfg.RateMaxInflight),
		p(fieldMaxP99, fmtDurationShort(cfg.MaxP99)),
		p(fieldMaxBytes, cfg.MaxBytes),
		p(fieldMinMbps, cfg.MinMbps),
		p(fieldSatGain, cfg.SaturationGain),
		p("knee-latency-factor", cfg.KneeLatencyFactor),
		p("knee-latency-floor", fmtDurationShort(cfg.KneeLatencyFloor)),
		p("stop-at-knee", cfg.StopAtKnee),
		p(fieldMaxErrorRate, cfg.MaxErrorRate),
		p(fieldGenDropRatio, cfg.GenMaxDropRatio),
		p(fieldGenPressures, cfg.GenMaxPressures),
		p(fieldRepeat, cfg.Repeat),
		p(fieldRepeatPause, fmtDurationShort(cfg.RepeatPause)),
		p(fieldRepeatSpread, cfg.RepeatMaxSpread),
		p("results-dir", cfg.ResultsDir),
		p("ca-file", cfg.CAFile),
	}
	for i := range params {
		switch name := params[i].Name; {
		case cfg.Repeat <= 1 && (name == fieldRepeatPause || name == fieldRepeatSpread):
			params[i].Source = sourceNotUsed
		case cfg.isRate() && (name == fieldClients || name == fieldConns || name == fieldMbps):
			params[i].Source = sourceNotUsed // the rate workload uses --rate instead
		case !cfg.isRate() && (name == fieldRate || name == fieldRateBytes || name == fieldRateInflight || name == fieldMaxP99 || name == fieldGenSchedLag):
			params[i].Source = sourceNotUsed
		case cfg.isRate() && cfg.Steps != nil && name == fieldRate:
			params[i].Source = sourceNotUsed // the step values are the rates
		case (cfg.isHold() || cfg.isThroughput()) && name == fieldMbps:
			params[i].Source = sourceNotUsed // hold downloads nothing; throughput is unpaced
		case !cfg.isThroughput() && (name == fieldMaxBytes || name == fieldMinMbps || name == fieldSatGain):
			params[i].Source = sourceNotUsed
		case cfg.isThroughput() && cfg.Steps == nil && name == fieldSatGain:
			params[i].Source = sourceNotUsed
		case !cfg.isHold() && name == fieldHoldInterval:
			params[i].Source = sourceNotUsed
		case cfg.Steps != nil && name == fieldClients:
			params[i].Source = sourceSteps // the largest step
		case cfg.Steps != nil && (name == fieldDuration || name == fieldStartup):
			params[i].Source = sourceNotUsed
		case cfg.Steps == nil && (name == "steps" || name == "step-ramp" || name == "step-duration" ||
			name == "knee-latency-factor" || name == "knee-latency-floor" || name == "stop-at-knee"):
			params[i].Source = sourceNotUsed
		}
	}
	return params
}

func stepsValue(cfg Config) string {
	if cfg.Steps == nil {
		return ""
	}
	return cfg.Steps.String()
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
	mode := modeProxy
	if r.d.direct {
		mode = modeDirect
	}
	return RunInfo{
		ID: r.runID, Mode: mode, Workload: r.cfg.Workload, GroupID: m.GroupID, Repeat: repeatLabel(m), StartedAt: r.t0.UTC().Format(time.RFC3339), EndedAt: end.UTC().Format(time.RFC3339),
		Tool: m.Tool, Host: host, Labels: m.Labels.Map(), Parameters: runParameters(r.cfg, r.d, m),
	}
}

func repeatLabel(m *RunMeta) string {
	if m == nil || m.RepeatOf <= 1 {
		return ""
	}
	return fmt.Sprintf("%d/%d", m.RepeatIndex, m.RepeatOf)
}

// clockTag is the progress-line clock: "[mm:ss]" content, prefixed with
// "repeat i/N " inside a --repeat series.
func (r *Runner) clockTag(elapsed time.Duration) string {
	if l := repeatLabel(r.meta); l != "" {
		return "repeat " + l + " " + fmtClock(elapsed)
	}
	return fmtClock(elapsed)
}

// versionText is the --version output.
func versionText() string {
	t := toolInfo()
	c := t.VCSRevision
	if len(c) > 12 {
		c = c[:12]
	}
	if c == "" {
		c = "unknown"
	}
	if t.VCSModified != nil && *t.VCSModified {
		c += "-dirty"
	}
	date := t.BuildDate
	if date == "" {
		date = t.VCSTime
	}
	if date == "" {
		date = "unknown"
	}
	return fmt.Sprintf("%s %s (commit %s, built %s, %s)\n", toolName, t.Version, c, date, t.GoVersion)
}
