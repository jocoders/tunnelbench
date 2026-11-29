package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// tunnelbench report: one Markdown report combining a load-test run (or a
// --repeat summary) with the inspect snapshots of the servers. It only reads
// JSON, so it works on any OS.

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(s string) error { *l = append(*l, s); return nil }

// inputFile is one --run or --inspect file and what it turned out to be.
type inputFile struct {
	Path      string
	Kind      string // run, repeat-summary, static, dynamic, diff
	Role      string
	Host      string
	Timestamp string
}

// server is everything known about one (role, hostname).
type server struct {
	Role, Host    string
	Static        *StaticSnapshot
	Before, After *DynamicSnapshot
	Diff          *DiffReport
	dynamics      []*DynamicSnapshot
	statics       []*StaticSnapshot
	diffs         []*DiffReport
}

// combined is the loaded input of a report.
type combined struct {
	Run         *Report        // a single run, or
	Summary     *SummaryReport // a --repeat summary
	RunReports  []*Report      // the summary's per-run reports that were found
	RunPath     string
	Start, End  time.Time
	Servers     []*server
	Inputs      []inputFile
	Warnings    []string
	Bottlenecks []string
}

func (c *combined) status() string {
	if c.Run != nil {
		return c.Run.Status
	}
	return c.Summary.Status
}

func (c *combined) id() string {
	if c.Run != nil {
		return c.Run.Run.ID
	}
	return c.Summary.GroupID
}

func loadRun(path string) (*combined, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(b, &probe); err != nil {
		return nil, fmt.Errorf("%s: not JSON: %w", path, err)
	}
	c := &combined{RunPath: path}
	_, hasRuns := probe["runs"]
	_, hasGroup := probe["group_id"]
	switch {
	case hasRuns && hasGroup:
		var s SummaryReport
		if err := json.Unmarshal(b, &s); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		c.Summary, c.Start, c.End = &s, s.StartedAt, s.FinishedAt
		c.Inputs = append(c.Inputs, inputFile{path, "repeat-summary", "generator", s.Host.Hostname, s.StartedAt.UTC().Format(time.RFC3339)})
		c.loadRepeatRuns(filepath.Dir(path))
	default:
		var r Report
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if (r.Tool != toolName && r.Tool != legacyToolName) || r.Run.ID == "" {
			return nil, fmt.Errorf("%s: not a %s run report or --repeat summary", path, toolName)
		}
		c.Run, c.Start, c.End = &r, r.StartedAt, r.FinishedAt
		c.Inputs = append(c.Inputs, inputFile{path, "run", "generator", r.Run.Host.Hostname, r.Run.StartedAt})
	}
	return c, nil
}

// loadRepeatRuns finds each run's own report (by the file name in the
// summary row, else by its run ID) in dir; missing ones become warnings.
func (c *combined) loadRepeatRuns(dir string) {
	for _, row := range c.Summary.Runs {
		if row.RunID == "" {
			c.Warnings = append(c.Warnings, fmt.Sprintf("repeat run %d has no run report (%s)", row.Run, row.Error))
			continue
		}
		var candidates []string
		switch {
		case filepath.IsAbs(row.Report): // written to the temporary directory when the results directory failed
			candidates = append(candidates, row.Report)
		case row.Report != "":
			candidates = append(candidates, filepath.Join(dir, row.Report))
		}
		for _, prefix := range []string{toolName, legacyToolName} { // reports from before the rename too
			if m, _ := filepath.Glob(filepath.Join(dir, prefix+"-"+row.RunID+"-*.json")); len(m) > 0 {
				candidates = append(candidates, m...)
			}
		}
		var found *Report
		var foundPath string
		for _, p := range candidates {
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			var r Report
			if json.Unmarshal(b, &r) == nil && r.Run.ID == row.RunID {
				found, foundPath = &r, p
				break
			}
		}
		if found == nil {
			c.Warnings = append(c.Warnings, fmt.Sprintf("repeat run %d (%s): its run report was not found in %s; its stalls and errors are not counted", row.Run, row.RunID, dir))
			continue
		}
		c.RunReports = append(c.RunReports, found)
		c.Inputs = append(c.Inputs, inputFile{foundPath, fmt.Sprintf("run (repeat %d/%d)", row.Run, c.Summary.Planned), "generator", found.Run.Host.Hostname, found.Run.StartedAt})
	}
}

// reports are the run reports behind the result: the run, or the found
// per-run reports of a --repeat summary.
func (c *combined) reports() []*Report {
	if c.Run != nil {
		return []*Report{c.Run}
	}
	return c.RunReports
}

func (c *combined) addInspect(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var h InspectHeader
	if err := json.Unmarshal(b, &h); err != nil || h.SchemaVersion == 0 {
		return fmt.Errorf("%s: not an inspect JSON file", path)
	}
	if h.SchemaVersion != inspectSchemaVersion {
		return fmt.Errorf("%s: inspect schema %d, this tool reads schema %d", path, h.SchemaVersion, inspectSchemaVersion)
	}
	srv := c.server(h.Role, h.Hostname)
	switch h.Kind {
	case "static":
		var s StaticSnapshot
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		srv.statics = append(srv.statics, &s)
	case "dynamic":
		var s DynamicSnapshot
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		srv.dynamics = append(srv.dynamics, &s)
	case "diff":
		var d DiffReport
		if err := json.Unmarshal(b, &d); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		srv.diffs = append(srv.diffs, &d)
	default:
		return fmt.Errorf("%s: unknown inspect kind %q", path, h.Kind)
	}
	c.Inputs = append(c.Inputs, inputFile{path, h.Kind, h.Role, h.Hostname, h.Timestamp})
	return nil
}

func (c *combined) server(role, host string) *server {
	for _, s := range c.Servers {
		if s.Role == role && s.Host == host {
			return s
		}
	}
	s := &server{Role: role, Host: host}
	c.Servers = append(c.Servers, s)
	return s
}

func ts(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

var roleOrder = map[string]int{"worker": 0, "exit": 1, "other": 2, "generator": 3}

// pair chooses, per server, the latest static, the last dynamic before the
// run and the first after it, and diffs them (a given diff JSON wins). It
// records a warning for everything missing or out of order.
func (c *combined) pair() {
	sort.SliceStable(c.Servers, func(i, j int) bool {
		a, b := c.Servers[i], c.Servers[j]
		if roleOrder[a.Role] != roleOrder[b.Role] {
			return roleOrder[a.Role] < roleOrder[b.Role]
		}
		return a.Host < b.Host
	})
	warn := func(s *server, format string, a ...any) {
		c.Warnings = append(c.Warnings, fmt.Sprintf("%s (%s): ", s.Host, s.Role)+fmt.Sprintf(format, a...))
	}
	for _, s := range c.Servers {
		for _, st := range s.statics {
			if s.Static == nil || ts(st.Timestamp).After(ts(s.Static.Timestamp)) {
				s.Static = st
			}
		}
		if s.Static == nil {
			warn(s, "no static snapshot: limits at a glance and limit-based hints are not available")
		}
		sort.SliceStable(s.dynamics, func(i, j int) bool { return ts(s.dynamics[i].Timestamp).Before(ts(s.dynamics[j].Timestamp)) })
		switch n := len(s.dynamics); {
		case n == 1:
			warn(s, "only one dynamic snapshot (%s): nothing to compare; take one before and one after the run", s.dynamics[0].Timestamp)
		case n >= 2:
			for _, d := range s.dynamics {
				if !ts(d.Timestamp).After(c.Start) {
					s.Before = d
				}
			}
			for i := len(s.dynamics) - 1; i >= 0; i-- {
				if !ts(s.dynamics[i].Timestamp).Before(c.End) {
					s.After = s.dynamics[i]
				}
			}
			if s.Before == nil {
				s.Before = s.dynamics[0]
				warn(s, "the before snapshot (%s) was taken after the run started (%s)", s.Before.Timestamp, c.Start.UTC().Format(time.RFC3339))
			}
			if s.After == nil {
				s.After = s.dynamics[n-1]
				warn(s, "the after snapshot (%s) was taken before the run ended (%s)", s.After.Timestamp, c.End.UTC().Format(time.RFC3339))
			}
			if s.Before == s.After {
				warn(s, "before and after are the same snapshot: nothing to compare")
				s.Before, s.After = nil, nil
			} else if d, err := diffDynamic(s.Before, s.After, s.After.timestamp()); err == nil {
				s.Diff = d
			} else {
				warn(s, "%v", err)
			}
		case n == 0 && len(s.diffs) == 0:
			warn(s, "no dynamic snapshots and no diff: what grew during the run is unknown")
		}
		if len(s.diffs) > 0 { // a diff JSON given directly is used as is
			s.Diff = s.diffs[len(s.diffs)-1]
		}
	}
}

func (s *DynamicSnapshot) timestamp() time.Time { return ts(s.Timestamp) }

// ---- possible bottlenecks: rules in one table ----

type bottleneckRule struct {
	ID    string
	Check func(c *combined) []string // one line per finding
}

const (
	bnLinkSaturation = 0.80 // interface average above this share of its speed
	bnNearLimit      = 0.90 // a gauge at or above this share of its limit
)

// genErrors sums generator error categories over the run, or over every
// found run of a --repeat summary.
func (c *combined) genErrors(cats ...string) int64 {
	var n int64
	for _, r := range c.reports() {
		for _, k := range cats {
			n += r.Steady.Errors[k] + r.Startup.Errors[k]
		}
	}
	return n
}

func (s *server) grew(names ...string) []CounterDelta {
	var out []CounterDelta
	if s.Diff == nil {
		return nil
	}
	for _, d := range s.Diff.Counters {
		for _, n := range names {
			if d.Name == n && d.Delta > 0 {
				out = append(out, d)
			}
		}
	}
	return out
}

func deltaText(ds []CounterDelta) string {
	var parts []string
	for _, d := range ds {
		parts = append(parts, fmt.Sprintf("%s +%d in %s", d.Name[strings.LastIndex(d.Name, ".")+1:], d.Delta, d.Scope))
	}
	return strings.Join(parts, ", ")
}

func (c *combined) peakTunnels() int64 {
	var peak int64
	for _, r := range c.reports() {
		if r.Rate != nil {
			peak = max(peak, r.Rate.Steady.InflightMax)
		} else {
			peak = max(peak, int64(max(r.Steady.LiveTunnelsMax, r.Workload.TotalTunnels)))
		}
	}
	return peak
}

var bottleneckRules = []bottleneckRule{
	{"generator_invalid", func(c *combined) []string {
		if c.status() != statusInvalid {
			return nil
		}
		var reasons []string
		for _, r := range c.reports() {
			if r.Status == statusInvalid || c.Run != nil {
				reasons = append(reasons, r.GenHealth.Reasons...)
			}
		}
		why := ""
		if len(reasons) > 0 {
			why = ": " + strings.Join(reasons, "; ")
		}
		return []string{"results describe the test bench, not the proxy: the generator self-check was SUSPECT" + why}
	}},
	{"tcp_memory", func(c *combined) []string {
		stalls := c.genErrors("body_stall_timeout", "body_truncated", "http_response_truncated")
		if stalls == 0 {
			return nil
		}
		var out []string
		for _, s := range c.Servers {
			if g := s.grew("TcpExt.TCPRcvQDrop", "TcpExt.TCPMemoryPressures"); len(g) > 0 {
				out = append(out, fmt.Sprintf("possible: stalls likely caused by TCP memory pressure on %s (%s): the generator saw %d body stalls or truncations; %s",
					s.Host, s.Role, stalls, deltaText(g)))
			}
		}
		return out
	}},
	{"link_saturation", func(c *combined) []string {
		symptoms := c.genErrors("proxy_connect_status_504", "proxy_connect_timeout", "socks_connect_timeout")
		if symptoms == 0 {
			return nil
		}
		var out []string
		for _, s := range c.Servers {
			if s.Diff == nil || s.Static == nil || s.Diff.Seconds <= 0 {
				continue
			}
			for _, iface := range s.Static.Interfaces {
				speed, ok := parseInt64(iface.SpeedMbps.Value)
				if !iface.SpeedMbps.ok() || !ok || speed <= 0 {
					continue
				}
				for _, d := range s.Diff.Counters {
					if d.Scope != "interface "+iface.Name || (d.Name != "rx_bytes" && d.Name != "tx_bytes") {
						continue
					}
					mbps := float64(d.Delta) * 8 / s.Diff.Seconds / 1e6
					if mbps > bnLinkSaturation*float64(speed) {
						out = append(out, fmt.Sprintf("possible: link of %s (%s) near saturation: %s %s averaged %.0f Mbit/s of %d Mbit/s (%.0f%%) while the generator saw %d connect timeouts or 504s",
							s.Host, s.Role, iface.Name, strings.TrimSuffix(d.Name, "_bytes"), mbps, speed, mbps/float64(speed)*100, symptoms))
					}
				}
			}
		}
		return out
	}},
	{"restart_or_oom", func(c *combined) []string {
		var out []string
		for _, s := range c.Servers {
			if s.Diff == nil {
				continue
			}
			var what []string
			for _, p := range s.Diff.Processes {
				if p.Status == "restarted" || p.Status == "gone" {
					what = append(what, fmt.Sprintf("%s %s (pid %d -> %d)", p.Name, p.Status, p.PIDBefore, p.PIDAfter))
				}
			}
			if g := s.grew("oom_kill"); len(g) > 0 {
				what = append(what, deltaText(g))
			}
			if len(what) > 0 {
				out = append(out, fmt.Sprintf("possible: a process on %s (%s) was killed or restarted during the test: %s", s.Host, s.Role, strings.Join(what, "; ")))
			}
		}
		return out
	}},
	{"accept_queue", func(c *combined) []string {
		var out []string
		for _, s := range c.Servers {
			if g := s.grew("TcpExt.ListenOverflows", "TcpExt.ListenDrops"); len(g) > 0 {
				out = append(out, fmt.Sprintf("possible: accept queue overflow on %s (%s): %s", s.Host, s.Role, deltaText(g)))
			}
		}
		return out
	}},
	{"conntrack_full", func(c *combined) []string {
		var out []string
		for _, s := range c.Servers {
			if s.Static == nil || s.After == nil || s.After.Conntrack.Status != readOK {
				continue
			}
			limit, ok := parseInt64(s.Static.sysctl("net.netfilter.nf_conntrack_max").Value)
			if ok && limit > 0 && float64(s.After.Conntrack.Value) >= bnNearLimit*float64(limit) {
				out = append(out, fmt.Sprintf("possible: connection-tracking table nearly full on %s (%s): %d of %d entries (%.0f%%)",
					s.Host, s.Role, s.After.Conntrack.Value, limit, float64(s.After.Conntrack.Value)/float64(limit)*100))
			}
		}
		return out
	}},
	{"open_files", func(c *combined) []string {
		var out []string
		for _, s := range c.Servers {
			if s.Static == nil || s.After == nil {
				continue
			}
			for _, p := range s.After.Processes {
				for _, sp := range s.Static.Processes {
					soft, ok := parseInt64(sp.OpenFilesSoft.Value)
					if sp.PID != p.PID || sp.Name != p.Name || !ok || soft <= 0 || p.OpenFDs.Status != readOK {
						continue
					}
					if float64(p.OpenFDs.Value) >= bnNearLimit*float64(soft) {
						out = append(out, fmt.Sprintf("possible: %s (pid %d) on %s (%s) near the open-files limit: %d of %d open (%.0f%%)",
							p.Name, p.PID, s.Host, s.Role, p.OpenFDs.Value, soft, float64(p.OpenFDs.Value)/float64(soft)*100))
					}
				}
			}
		}
		return out
	}},
	{"configured_limit", func(c *combined) []string {
		peak := c.peakTunnels()
		if peak == 0 {
			return nil
		}
		var out []string
		check := func(s *server, what string, limit int64) {
			if limit > 0 && float64(peak) >= bnNearLimit*float64(limit) {
				out = append(out, fmt.Sprintf("possible: near a configured limit on %s (%s): %d tunnels at the peak vs %s %d (%.0f%%)",
					s.Host, s.Role, peak, what, limit, float64(peak)/float64(limit)*100))
			}
		}
		for _, s := range c.Servers {
			if s.Static == nil {
				continue
			}
			if v := s.Static.pair("net.ipv4.ip_local_port_range"); v != nil {
				check(s, "ip_local_port_range ports", v[1]-v[0]+1)
			}
			for _, p := range s.Static.Processes {
				for _, e := range p.AppLimits {
					if e.Name == "PROXY_MAX_GLOBAL_CONNS" {
						if n, ok := parseInt64(e.Value); ok {
							check(s, fmt.Sprintf("%s (pid %d) PROXY_MAX_GLOBAL_CONNS", p.Name, p.PID), n)
						}
					}
				}
			}
		}
		return out
	}},
}

func (c *combined) evaluate() {
	for _, r := range bottleneckRules {
		c.Bottlenecks = append(c.Bottlenecks, r.Check(c)...)
	}
}

// ---- rendering ----

func (c *combined) resultLine() string {
	r := c.Run
	if r == nil {
		var parts []string
		for _, m := range c.Summary.Metrics {
			parts = append(parts, fmt.Sprintf("%s median %s", m.Name, fmtMetric(keyMetric{Unit: m.Unit, Value: m.Median})))
		}
		return strings.Join(parts, ", ")
	}
	switch {
	case r.Knee != nil:
		return "capacity: " + kneeLine(*r.Knee)
	case r.Throughput != nil:
		return r.Throughput.ResultLine
	case r.Rate != nil:
		return r.Rate.ResultLine
	case r.Hold != nil:
		return fmt.Sprintf("hold: %.1f of %d tunnels live on average, probe p95 %.0f ms, error rate %.2f%%",
			r.Hold.Steady.LiveTunnelsAvg, r.Workload.TotalTunnels, r.Hold.Steady.ProbeLatencyMs.P95, r.Criteria.ErrorRate*100)
	}
	return fmt.Sprintf("achieved %.3f of %.3f Mbit/s, error rate %.2f%%", r.Steady.AvgMbps, r.Workload.TotalMbps, r.Criteria.ErrorRate*100)
}

func renderCombined(c *combined) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	workload, mode := "", ""
	if c.Run != nil {
		workload, mode = c.Run.Run.Workload, c.Run.Run.Mode
	} else {
		workload, mode = c.Summary.Workload, c.Summary.Mode
	}
	if workload == "" {
		workload = workloadSlow // reports written before --workload existed
	}
	p("# tunnelbench report — %s", c.id())
	p("")
	p("## Summary")
	p("")
	crit, warn, top := c.serverEvents(3)
	status := c.status()
	if crit > 0 {
		status += fmt.Sprintf(" — but %d critical server event%s (%s)", crit, plural(crit), top)
	}
	p("- **status: %s** — workload %s, mode %s", status, workload, mode)
	p("- server events: %d critical, %d warning", crit, warn)
	p("- %s", c.resultLine())
	reasons := []string{}
	if c.Run != nil {
		reasons = c.Run.Reasons
		p("- run id %s", c.Run.Run.ID)
	} else {
		reasons = c.Summary.Reasons
		p("- group id %s (%d of %d runs)", c.Summary.GroupID, c.Summary.Finished, c.Summary.Planned)
	}
	for _, r := range reasons {
		p("- reason: %s", r)
	}
	p("- time span (UTC): %s -> %s (%s)", c.Start.UTC().Format(time.RFC3339), c.End.UTC().Format(time.RFC3339), c.End.Sub(c.Start).Round(time.Second))
	p("")
	p("## Possible bottlenecks")
	p("")
	if len(c.Bottlenecks) == 0 {
		p("- no server-side bottleneck detected in the collected data")
	}
	for _, x := range c.Bottlenecks {
		p("- %s", x)
	}
	p("")
	p("## Test setup")
	p("")
	var tool ToolInfo
	var host HostInfo
	var params []Param
	var labels map[string]string
	if c.Run != nil {
		tool, host, params, labels = c.Run.Run.Tool, c.Run.Run.Host, c.Run.Run.Parameters, c.Run.Run.Labels
	} else {
		tool, host, params, labels = c.Summary.ToolVersion, c.Summary.Host, c.Summary.Parameters, c.Summary.Labels
	}
	p("- tool: tunnelbench %s", toolVersionLine(tool))
	unknown := func(s string) string {
		if s == "" {
			return "unknown"
		}
		return s
	}
	ram := "unknown"
	if host.MemTotalBytes >= 0 {
		ram = fmtBytes(host.MemTotalBytes)
	}
	p("- generator: %s, %s/%s, kernel %s, %d CPUs, %s RAM", unknown(host.Hostname), host.OS, host.Arch, unknown(host.KernelRelease), host.LogicalCPUs, ram)
	if len(labels) > 0 {
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, k+"="+labels[k])
		}
		p("- labels: %s", strings.Join(parts, " "))
	}
	p("")
	pt := newMDTable("parameter", "value", "source")
	for _, x := range params {
		if x.Source == sourceNotUsed {
			continue
		}
		pt.row(x.Name, fmt.Sprintf("%v", x.Value), x.Source)
	}
	pt.write(p)
	if c.Run != nil {
		g := c.Run.GenHealth
		p("")
		p("## Generator health")
		p("")
		switch {
		case !g.Evaluated:
			p("- not evaluated (steady state never reached)")
		case g.Suspect:
			p("- **SUSPECT**")
		default:
			p("- ok")
		}
		for _, r := range g.Reasons {
			p("- %s", r)
		}
		if !g.Available {
			p("- kernel TCP counters: not available (%s)", g.UnavailableReason)
		} else {
			p("- steady: TCPRcvQDrop %d, memory pressures %d, retransmits %d; peak TCP memory %d pages", g.Steady.RcvQDrop, g.Steady.MemoryPressures, g.Steady.RetransSegs, g.PeakTCPMemPagesSteady)
		}
		if c.Run.Generator.HostCPUBusyPctAvg >= 0 {
			p("- host CPU busy %.0f%% (steady average), steal %.0f%%", c.Run.Generator.HostCPUBusyPctAvg, c.Run.Generator.StealPctAvg)
		}
	}
	for _, s := range c.Servers {
		p("")
		p("## Server %s (%s)", s.Host, s.Role)
		p("")
		p("### Limits at a glance")
		p("")
		if s.Static == nil {
			p("- no static snapshot")
		} else {
			for _, h := range s.Static.Hints {
				p("- %s", h.Text)
			}
		}
		p("")
		p("### What grew")
		p("")
		switch {
		case s.Diff == nil:
			p("- no before/after pair")
		case len(s.Diff.WhatGrew) == 0:
			p("- nothing: no problem counter increased, no process restarted (%s -> %s)", s.Diff.Before, s.Diff.After)
		default:
			p("%s -> %s (%.0f s)", s.Diff.Before, s.Diff.After, s.Diff.Seconds)
			p("")
			for _, w := range s.Diff.WhatGrew {
				p("- %s", w)
			}
		}
		if s.Diff != nil && len(s.Diff.Gauges) > 0 {
			p("")
			p("### Key gauges")
			p("")
			gt := newMDTable("scope", "gauge", "before", "after")
			for _, g := range s.Diff.Gauges {
				if g.Before == g.After {
					continue
				}
				gt.row(g.Scope, g.Name, g.Before, g.After)
			}
			gt.write(p)
		}
	}
	p("")
	p("## Results detail")
	p("")
	p("```")
	if c.Run != nil {
		var d strings.Builder
		q := func(format string, a ...any) { fmt.Fprintf(&d, format+"\n", a...) }
		renderCriteria(q, c.Run)
		renderSteps(q, c.Run)
		renderThroughput(q, c.Run.Throughput)
		renderRate(q, c.Run.Rate)
		renderHold(q, c.Run.Hold)
		b.WriteString(strings.TrimLeft(d.String(), "\n"))
	} else {
		b.WriteString(renderSummary(c.Summary))
	}
	p("```")
	p("")
	p("## Data sources")
	p("")
	ft := newMDTable("file", "kind", "role", "host", "timestamp")
	for _, f := range c.Inputs {
		ft.row(filepath.Base(f.Path), f.Kind, f.Role, f.Host, f.Timestamp)
	}
	ft.write(p)
	if len(c.Warnings) > 0 {
		p("")
		for _, w := range c.Warnings {
			p("- warning: %s", w)
		}
	}
	return b.String()
}

const reportUsage = `usage: tunnelbench report --run FILE [--inspect FILE ...] [--out FILE.md]

Combines a load-test run report (or a --repeat summary) with inspect
snapshots of the servers into one Markdown report: summary, possible
bottlenecks, test setup, generator health, per-server limits and what grew,
results detail and data sources. Reads JSON only; works on any OS.

  --run FILE      run report JSON or --repeat summary JSON from the generator
  --inspect FILE  inspect static, dynamic or diff JSON (repeatable, any order)
  --out FILE.md   output (default report-<run id or group id>.md next to the run file)
`

func runReport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var runPath, out string
	var inspects stringList
	fs.StringVar(&runPath, "run", "", "")
	fs.Var(&inspects, "inspect", "")
	fs.StringVar(&out, "out", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, reportUsage)
			return exitPass
		}
		fmt.Fprintf(stderr, "error: %v\n\n%s", err, reportUsage)
		return exitUsage
	}
	if runPath == "" || fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: --run is required\n\n%s", reportUsage)
		return exitUsage
	}
	c, err := loadRun(runPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	for _, f := range inspects {
		if err := c.addInspect(f); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return exitUsage
		}
	}
	c.pair()
	c.evaluate()
	c.sortInputs()
	md := renderCombined(c)
	if out == "" {
		out = filepath.Join(filepath.Dir(runPath), "report-"+unsafeFileChars.ReplaceAllString(c.id(), "_")+".md")
	}
	fmt.Fprint(stdout, md)
	if err := os.WriteFile(out, []byte(md), 0o644); err != nil {
		fmt.Fprintf(stderr, "error: writing report: %v\n", err)
		return exitFail
	}
	fmt.Fprintf(stdout, "\nreport saved: %s\n", out)
	return exitPass
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// serverEvents counts critical and warning "what grew" entries over all
// servers and names up to n critical ones, grouped by server, e.g.
// "worker-nl-1: oom_kill +1, gost restarted".
func (c *combined) serverEvents(n int) (crit, warn int, top string) {
	var groups []string
	listed := 0
	for _, s := range c.Servers {
		if s.Diff == nil {
			continue
		}
		var names []string
		for _, w := range s.Diff.WhatGrew {
			switch {
			case strings.HasPrefix(w, "critical: "):
				crit++
				if listed < n {
					names = append(names, shortEvent(strings.TrimPrefix(w, "critical: ")))
					listed++
				}
			case strings.HasPrefix(w, "warning: "):
				warn++
			}
		}
		if len(names) > 0 {
			groups = append(groups, s.Host+": "+strings.Join(names, ", "))
		}
	}
	return crit, warn, strings.Join(groups, "; ")
}

// shortEvent: "oom_kill +1 in gost cgroup — ..." -> "oom_kill +1";
// "gost restarted: pid 5678 -> 6000 — ..." -> "gost restarted".
func shortEvent(w string) string {
	w, _, _ = strings.Cut(w, " — ")
	if head, _, ok := strings.Cut(w, " in "); ok {
		return head
	}
	if head, _, ok := strings.Cut(w, ":"); ok {
		return head
	}
	return w
}

// sortInputs: the run (and per-run reports) first, then by role, host and
// timestamp.
func (c *combined) sortInputs() {
	rank := func(f inputFile) int {
		if strings.HasPrefix(f.Kind, "run") || f.Kind == "repeat-summary" {
			return -1
		}
		return roleOrder[f.Role]
	}
	sort.SliceStable(c.Inputs, func(i, j int) bool {
		a, b := c.Inputs[i], c.Inputs[j]
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra < rb
		}
		if a.Host != b.Host {
			return a.Host < b.Host
		}
		return ts(a.Timestamp).Before(ts(b.Timestamp))
	})
}
