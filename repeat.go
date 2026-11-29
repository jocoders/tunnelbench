package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Absolute floors of the unstable note: a metric is unstable only when its
// relative spread exceeds --repeat-max-spread AND max - min exceeds its
// floor, so noise on small values is not flagged.
const (
	unstableFloorLatencyMs   = 20    // ms
	unstableFloorErrorRate   = 0.001 // 0.1 percentage points
	unstableFloorCount       = 3     // stalls, drops
	unstableFloorMbps        = 1     // Mbit/s
	unstableFloorTunnelsFrac = 0.01  // 1% of the planned tunnels
	unstableFloorRate        = 1     // per second
)

// unstableFloor is the absolute floor for a metric unit (0: no floor).
func unstableFloor(unit string, plannedTunnels int) float64 {
	switch unit {
	case "ms":
		return unstableFloorLatencyMs
	case "fraction":
		return unstableFloorErrorRate
	case "stalls", "drops":
		return unstableFloorCount
	case "Mbit/s":
		return unstableFloorMbps
	case "tunnels":
		return unstableFloorTunnelsFrac * float64(plannedTunnels)
	case "1/s", "tunnels/s":
		return unstableFloorRate
	}
	return 0
}

const (
	maxRepeat              = 10
	defaultRepeatPause     = 60 * time.Second
	defaultRepeatMaxSpread = 0.2
)

// keyMetric is one summarised number of a run.
type keyMetric struct {
	Name  string
	Unit  string
	Value float64
}

// runKeyMetrics extracts the workload's key metrics from a run report. A
// stepped run of any workload is summarised by its capacity and knee step.
func runKeyMetrics(rep *Report) []keyMetric {
	if rep.Knee != nil {
		unit := "clients"
		if rep.Workload.Kind == workloadRate {
			unit = "tunnels/s"
		}
		capacity := 0.0
		if rep.Knee.Capacity.Known {
			capacity = float64(rep.Knee.Capacity.Clients)
		}
		return []keyMetric{{"capacity", unit, capacity}, {"knee_step", "step", float64(rep.Knee.KneeStep)}}
	}
	var out []keyMetric
	add := func(name, unit string, v float64) { out = append(out, keyMetric{name, unit, v}) }
	switch rep.Workload.Kind {
	case workloadHold:
		if h := rep.Hold; h != nil {
			add("avg_live_tunnels", "tunnels", h.Steady.LiveTunnelsAvg)
			if h.Steady.ProbeLatencyMs.N > 0 {
				add("probe_p95", "ms", h.Steady.ProbeLatencyMs.P95)
			}
			add("error_rate", "fraction", rep.Criteria.ErrorRate)
			add("abnormal_drops", "drops", float64(h.Steady.AbnormalDrops))
		}
	case workloadThroughput:
		if t := rep.Throughput; t != nil {
			add("aggregate_p50", "Mbit/s", t.Steady.P50)
		}
	case workloadRate:
		if rt := rep.Rate; rt != nil {
			add("completed_per_s", "1/s", rt.Steady.CompletedPerS.Mean)
			if rt.Steady.LatencyMs.Total.N > 0 {
				add("total_latency_p99", "ms", rt.Steady.LatencyMs.Total.P99)
			}
			add("error_rate", "fraction", rt.Steady.ErrorRate)
		}
	default: // slow
		add("achieved_mbps", "Mbit/s", rep.Steady.AvgMbps)
		add("error_rate", "fraction", rep.Criteria.ErrorRate)
		add("body_stalls", "stalls", float64(rep.Steady.Errors["body_stall_timeout"]))
		if l := rep.Canary.Latency.Total; l != nil && l.N > 0 {
			add("canary_p95", "ms", l.P95)
		}
	}
	return out
}

// keyMetricLine is the short line printed after each run.
func keyMetricLine(rep *Report) string {
	var parts []string
	for _, m := range runKeyMetrics(rep) {
		parts = append(parts, fmt.Sprintf("%s %s", m.Name, fmtMetric(m)))
	}
	return strings.Join(parts, ", ")
}

func fmtMetric(m keyMetric) string {
	switch m.Unit {
	case "fraction":
		return fmt.Sprintf("%.2f%%", m.Value*100)
	case "ms":
		return fmt.Sprintf("%.0f ms", m.Value)
	case "Mbit/s":
		if m.Value < 10 {
			return fmt.Sprintf("%.3f Mbit/s", m.Value)
		}
		return fmt.Sprintf("%.1f Mbit/s", m.Value)
	case "1/s", "tunnels/s":
		return fmt.Sprintf("%.1f %s", m.Value, m.Unit)
	}
	return fmt.Sprintf("%g %s", m.Value, m.Unit)
}

// RepeatRow is one run of the series in the summary.
type RepeatRow struct {
	Run     int                `json:"run"` // 1-based
	RunID   string             `json:"run_id"`
	Status  string             `json:"status"`
	Error   string             `json:"error,omitempty"` // e.g. a failed preflight (no per-run report)
	Report  string             `json:"report,omitempty"`
	Metrics map[string]float64 `json:"metrics"`
	metrics []keyMetric
}

// MetricSummary is median/min/max/spread of one key metric over the runs.
type MetricSummary struct {
	Name     string   `json:"name"`
	Unit     string   `json:"unit"`
	Runs     int      `json:"runs"` // runs that reported it
	Median   float64  `json:"median"`
	Min      float64  `json:"min"`
	Max      float64  `json:"max"`
	Spread   *float64 `json:"spread"`         // (max - min) / median; null when the median is 0
	Floor    float64  `json:"unstable_floor"` // max - min must also exceed this to be unstable
	Unstable bool     `json:"unstable"`
}

// SummaryReport is tunnelbench-<group_id>-summary.json.
type SummaryReport struct {
	Tool        string            `json:"tool"`
	GroupID     string            `json:"group_id"`
	Status      string            `json:"status"`
	Reasons     []string          `json:"status_reasons"`
	Notes       []string          `json:"notes"`
	Workload    string            `json:"workload"`
	Stepped     bool              `json:"stepped"`
	Mode        string            `json:"mode"`
	Planned     int               `json:"planned_runs"`
	Finished    int               `json:"finished_runs"`
	Interrupted bool              `json:"interrupted"`
	PauseS      float64           `json:"repeat_pause_seconds"`
	MaxSpread   float64           `json:"repeat_max_spread"`
	StartedAt   time.Time         `json:"started_at"`
	FinishedAt  time.Time         `json:"finished_at"`
	Labels      map[string]string `json:"labels"`
	ToolVersion ToolInfo          `json:"tool_version"`
	Host        HostInfo          `json:"generator_host"`
	Parameters  []Param           `json:"parameters"`
	Runs        []RepeatRow       `json:"runs"`
	Metrics     []MetricSummary   `json:"metrics"`
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// summarizeMetrics computes the per-metric statistics, in first-seen order.
// A metric is unstable when max - min exceeds its floor and, unless the
// median is 0 (absolute rule only), the spread exceeds maxSpread.
func summarizeMetrics(rows []RepeatRow, maxSpread float64, plannedTunnels int) ([]MetricSummary, []string) {
	var order []string
	units := map[string]string{}
	vals := map[string][]float64{}
	for _, r := range rows {
		for _, m := range r.metrics {
			if _, ok := vals[m.Name]; !ok {
				order = append(order, m.Name)
				units[m.Name] = m.Unit
			}
			vals[m.Name] = append(vals[m.Name], m.Value)
		}
	}
	var out []MetricSummary
	var notes []string
	for _, name := range order {
		v := vals[name]
		ms := MetricSummary{Name: name, Unit: units[name], Runs: len(v), Median: round3(median(v)), Min: v[0], Max: v[0]}
		for _, x := range v {
			ms.Min, ms.Max = math.Min(ms.Min, x), math.Max(ms.Max, x)
		}
		ms.Min, ms.Max = round3(ms.Min), round3(ms.Max)
		ms.Floor = round3(unstableFloor(ms.Unit, plannedTunnels))
		if ms.Median != 0 {
			sp := round3((ms.Max - ms.Min) / math.Abs(ms.Median))
			ms.Spread = &sp
		}
		diff := ms.Max - ms.Min
		if len(v) >= 2 && diff > ms.Floor && (ms.Spread == nil || *ms.Spread > maxSpread) {
			ms.Unstable = true
			f := func(x float64) string { return fmtMetric(keyMetric{Unit: ms.Unit, Value: x}) }
			rule := "spread n/a (median 0)"
			if ms.Spread != nil {
				rule = fmt.Sprintf("spread %.0f%% exceeds --repeat-max-spread %.0f%%", *ms.Spread*100, maxSpread*100)
			}
			notes = append(notes, fmt.Sprintf("unstable: %s %s and max - min %s exceeds the %s floor, over %d runs (min %s, median %s, max %s)",
				name, rule, f(diff), f(ms.Floor), len(v), f(ms.Min), f(ms.Median), f(ms.Max)))
		}
		out = append(out, ms)
	}
	return out, notes
}

// summaryStatus: INCOMPLETE if interrupted; INVALID if any run is INVALID;
// FAIL if any run FAILs; INCOMPLETE if any run is INCOMPLETE (it cannot
// pass); PASS only if every planned run ran and passed.
func summaryStatus(rows []RepeatRow, planned int, interrupted bool) (string, []string) {
	count := map[string]int{}
	for _, r := range rows {
		count[r.Status]++
	}
	tally := fmt.Sprintf("%d of %d planned runs finished: %d PASS, %d FAIL, %d INVALID, %d INCOMPLETE",
		len(rows), planned, count[statusPass], count[statusFail], count[statusInvalid], count[statusIncomplete])
	switch {
	case interrupted:
		return statusIncomplete, []string{"interrupted: the remaining runs were skipped; the summary covers the finished runs", tally}
	case count[statusInvalid] > 0:
		return statusInvalid, []string{"at least one run is INVALID (the generator was suspect): rerun on a better bench", tally}
	case count[statusFail] > 0:
		return statusFail, []string{"at least one run FAILed", tally}
	case count[statusIncomplete] > 0 || len(rows) < planned:
		return statusIncomplete, []string{"at least one run is INCOMPLETE", tally}
	}
	return statusPass, []string{tally}
}

// buildSummary assembles the summary from the rows and the first report.
func buildSummary(cfg Config, groupID string, rows []RepeatRow, first *Report, interrupted bool, started, finished time.Time) *SummaryReport {
	s := &SummaryReport{Tool: toolName, GroupID: groupID, Workload: cfg.Workload, Stepped: cfg.Steps != nil, Planned: cfg.Repeat,
		Finished: len(rows), Interrupted: interrupted, PauseS: cfg.RepeatPause.Seconds(), MaxSpread: cfg.RepeatMaxSpread,
		StartedAt: started, FinishedAt: finished, Labels: cfg.Labels.Map(), Runs: rows, Notes: []string{}}
	if first != nil { // labels, tool version and generator host once
		s.Mode, s.ToolVersion, s.Host, s.Parameters = first.Run.Mode, first.Run.Tool, first.Run.Host, first.Run.Parameters
	}
	for i := range s.Runs {
		s.Runs[i].Metrics = map[string]float64{}
		for _, m := range s.Runs[i].metrics {
			s.Runs[i].Metrics[m.Name] = m.Value
		}
	}
	s.Metrics, s.Notes = summarizeMetrics(rows, cfg.RepeatMaxSpread, cfg.TotalTunnels())
	if s.Notes == nil {
		s.Notes = []string{}
	}
	s.Status, s.Reasons = summaryStatus(rows, cfg.Repeat, interrupted)
	return s
}

func renderSummary(s *SummaryReport) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	p("================ tunnelbench repeat summary ================")
	p("STATUS: %s", s.Status)
	for _, r := range s.Reasons {
		p("  - %s", r)
	}
	kind := s.Workload
	if s.Stepped {
		kind += ", stepped"
	}
	p("group id %s; workload %s; mode %s; %d of %d runs; pause %s", s.GroupID, kind, s.Mode, s.Finished, s.Planned,
		fmtDurationShort(time.Duration(s.PauseS*float64(time.Second))))
	p("tool     tunnelbench %s; host %s (%s/%s)", toolVersionLine(s.ToolVersion), s.Host.Hostname, s.Host.OS, s.Host.Arch)
	if len(s.Labels) > 0 {
		keys := make([]string, 0, len(s.Labels))
		for k := range s.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, k+"="+s.Labels[k])
		}
		p("labels   %s", strings.Join(parts, "  "))
	}
	p("")
	header := fmt.Sprintf("  %-4s %-24s %-10s", "run", "run id", "status")
	for _, m := range s.Metrics {
		header += fmt.Sprintf(" %18s", m.Name)
	}
	p("%s", header)
	for _, r := range s.Runs {
		line := fmt.Sprintf("  %-4d %-24s %-10s", r.Run, r.RunID, r.Status)
		for _, m := range s.Metrics {
			v, ok := r.Metrics[m.Name]
			cell := "-"
			if ok {
				cell = fmtMetric(keyMetric{Unit: m.Unit, Value: v})
			}
			line += fmt.Sprintf(" %18s", cell)
		}
		if r.Error != "" {
			line += "  " + r.Error
		}
		p("%s", line)
	}
	p("")
	p("  %-20s %5s %14s %14s %14s %8s %14s", "metric", "runs", "median", "min", "max", "spread", "floor")
	for _, m := range s.Metrics {
		sp := "n/a"
		if m.Spread != nil {
			sp = fmt.Sprintf("%.0f%%", *m.Spread*100)
		}
		mark := ""
		if m.Unstable {
			mark = "  UNSTABLE"
		}
		f := func(v float64) string { return fmtMetric(keyMetric{Unit: m.Unit, Value: v}) }
		p("  %-20s %5d %14s %14s %14s %8s %14s%s", m.Name, m.Runs, f(m.Median), f(m.Min), f(m.Max), sp, f(m.Floor), mark)
	}
	for _, n := range s.Notes {
		p("  note: %s", n)
	}
	return b.String()
}

func writeSummary(dir string, s *SummaryReport) (jsonPath, txtPath string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	base := filepath.Join(dir, "tunnelbench-"+s.GroupID+"-summary")
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "", "", err
	}
	jsonPath, txtPath = base+".json", base+".txt"
	if err := os.WriteFile(jsonPath, append(b, '\n'), 0o644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(txtPath, []byte(renderSummary(s)), 0o644); err != nil {
		return jsonPath, "", err
	}
	return jsonPath, txtPath, nil
}

// runRepeat runs the series: the same answers and credentials (held in d)
// for every run, each a complete normal run with its own preflight, run ID,
// generator self-check and report files; then the summary. A failed
// preflight gives that run a FAIL row and the series continues.
func runRepeat(ctx context.Context, cfg Config, d *Dialer, meta RunMeta, stdout, stderr io.Writer) int {
	groupID := newRunID(time.Now())
	started := time.Now()
	var rows []RepeatRow
	var first *Report
	interrupted := false
	fmt.Fprintf(stdout, "repeat: %d runs, group %s, %s pause between runs\n", cfg.Repeat, groupID, fmtDurationShort(cfg.RepeatPause))
	for i := 1; i <= cfg.Repeat; i++ {
		if i > 1 && cfg.RepeatPause > 0 {
			fmt.Fprintf(stdout, "--- repeat %d/%d: pausing %s so the servers recover ---\n", i, cfg.Repeat, fmtDurationShort(cfg.RepeatPause))
			select {
			case <-ctx.Done():
			case <-time.After(cfg.RepeatPause):
			}
		}
		if ctx.Err() != nil {
			interrupted = true
			break
		}
		fmt.Fprintf(stdout, "--- repeat %d/%d: preflight ---\n", i, cfg.Repeat)
		pf, err := preflight(ctx, d)
		if err != nil {
			if ctx.Err() != nil {
				interrupted = true
				break
			}
			msg := "preflight failed: " + d.red.clean(err.Error())
			fmt.Fprintf(stderr, "repeat %d/%d: %s; no workload was started for this run\n", i, cfg.Repeat, msg)
			rows = append(rows, RepeatRow{Run: i, Status: statusFail, Error: msg})
			continue
		}
		printPreflight(stdout, pf)
		m := meta
		m.GroupID, m.RepeatIndex, m.RepeatOf = groupID, i, cfg.Repeat
		runner := newRunner(cfg, d, stdout)
		runner.meta = &m
		rep := runner.Run(ctx, pf)
		if first == nil {
			first = rep
		}
		fmt.Fprint(stdout, "\n"+renderText(rep))
		row := RepeatRow{Run: i, RunID: rep.Run.ID, Status: rep.Status, metrics: runKeyMetrics(rep)}
		if jsonPath, txtPath, werr := writeWithFallback(cfg.ResultsDir, "report", stderr, func(dir string) (string, string, error) { return writeReports(dir, rep) }); werr != nil {
			fmt.Fprintf(stderr, "error: writing report: %v\n", werr)
			row.Error = "report not written: " + werr.Error()
		} else {
			row.Report = filepath.Base(jsonPath)
			if filepath.Dir(jsonPath) != filepath.Clean(cfg.ResultsDir) {
				row.Report = jsonPath // written to the fallback directory: keep where it is
			}
			fmt.Fprintf(stdout, "report saved: %s\n              %s\n", txtPath, jsonPath)
		}
		rows = append(rows, row)
		fmt.Fprintf(stdout, "=== repeat %d/%d: %s; %s ===\n", i, cfg.Repeat, rep.Status, keyMetricLine(rep))
		if rep.Interrupted {
			interrupted = true
			break
		}
	}
	s := buildSummary(cfg, groupID, rows, first, interrupted, started, time.Now())
	fmt.Fprint(stdout, "\n"+renderSummary(s))
	jsonPath, txtPath, werr := writeWithFallback(cfg.ResultsDir, "summary", stderr, func(dir string) (string, string, error) { return writeSummary(dir, s) })
	if werr != nil {
		fmt.Fprintf(stderr, "error: writing summary: %v\n", werr)
	} else {
		fmt.Fprintf(stdout, "summary saved: %s\n               %s\n", txtPath, jsonPath)
	}
	switch {
	case s.Status == statusIncomplete:
		return exitInterrupted
	case s.Status == statusInvalid:
		return exitInvalid
	case s.Status != statusPass || werr != nil:
		return exitFail
	}
	return exitPass
}
