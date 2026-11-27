package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lags(d time.Duration, n int) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = d
	}
	return out
}

func TestRateSchedulingLagRule(t *testing.T) {
	t.Run("rule above and below the limit", func(t *testing.T) {
		h := GeneratorHealth{Evaluated: true, Reasons: []string{}}
		applySchedLagRule(&h, lags(180*time.Millisecond, 100), 50*time.Millisecond)
		want := "scheduler fell behind: lag p99 180 ms > 50 ms — the generator could not keep the schedule"
		if !h.Suspect || len(h.Reasons) != 1 || h.Reasons[0] != want || *h.SchedLagP99Ms != 180 || *h.Thresholds.SchedLagMaxMs != 50 {
			t.Fatalf("above: %+v", h)
		}
		h = GeneratorHealth{Evaluated: true, Reasons: []string{}}
		applySchedLagRule(&h, lags(49*time.Millisecond, 100), 50*time.Millisecond)
		if h.Suspect || len(h.Reasons) != 0 || *h.SchedLagP99Ms != 49 {
			t.Fatalf("below: %+v", h)
		}
		h = GeneratorHealth{Evaluated: false, Reasons: []string{}} // no steady state: not judged
		applySchedLagRule(&h, lags(time.Second, 100), 50*time.Millisecond)
		if h.Suspect {
			t.Fatal("judged without steady state")
		}
	})

	t.Run("rate run: SUSPECT makes it INVALID; other workloads unaffected", func(t *testing.T) {
		cfg, err := parseFlags([]string{"--workload", "rate", "--rate", "100", "--gen-max-sched-lag", "50ms"}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		r := newRunner(cfg, &Dialer{red: newRedactor("u", "p")}, io.Discard)
		r.rate.stats[len(r.sched)-1].lag = lags(180*time.Millisecond, 100)
		h := r.generatorHealth(true, GeneratorReport{HostCPUBusyPctAvg: -1, StealPctAvg: -1})
		if !h.Suspect || !strings.HasPrefix(h.Reasons[0], "scheduler fell behind: lag p99 180 ms > 50 ms") {
			t.Fatalf("health %+v", h)
		}
		rep := &Report{Status: statusPass, GenHealth: h}
		applyGeneratorVerdict(rep)
		if rep.Status != statusInvalid || !strings.Contains(rep.Reasons[0], "scheduler fell behind") {
			t.Fatalf("status %s %q", rep.Status, rep.Reasons)
		}
		b, _ := json.Marshal(h)
		if !bytes.Contains(b, []byte(`"sched_lag_p99_ms":180`)) || !bytes.Contains(b, []byte(`"sched_lag_p99_max_ms":50`)) {
			t.Errorf("JSON %s", b)
		}
		// Below the limit: no reason.
		r.rate.stats[len(r.sched)-1].lag = lags(10*time.Millisecond, 100)
		if h := r.generatorHealth(true, GeneratorReport{HostCPUBusyPctAvg: -1, StealPctAvg: -1}); h.Suspect {
			t.Fatalf("below the limit: %+v", h)
		}
		// A slow run never carries the rule or its fields.
		slow, _ := parseFlags([]string{"--clients", "1"}, io.Discard)
		sr := newRunner(slow, &Dialer{red: newRedactor("u", "p")}, io.Discard)
		sh := sr.generatorHealth(true, GeneratorReport{HostCPUBusyPctAvg: -1, StealPctAvg: -1})
		if sh.SchedLagP99Ms != nil || sh.Thresholds.SchedLagMaxMs != nil {
			t.Fatalf("slow run has scheduling-lag fields: %+v", sh)
		}
		if b, _ := json.Marshal(sh); bytes.Contains(b, []byte("sched_lag")) {
			t.Errorf("slow JSON changed: %s", b)
		}
		for name, args := range map[string][]string{
			"zero":      {"--workload", "rate", "--rate", "5", "--gen-max-sched-lag", "0s"},
			"too large": {"--workload", "rate", "--rate", "5", "--gen-max-sched-lag", "2m"},
			"with slow": {"--clients", "1", "--workload", "slow", "--gen-max-sched-lag", "10ms"},
		} {
			if _, err := parseFlags(args, io.Discard); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
	})

	t.Run("stepped rate: the lagging step is invalid", func(t *testing.T) {
		cfg, err := parseFlags([]string{"--workload", "rate", "--steps", "50,100,200", "--step-ramp", "1s", "--step-duration", "2s"}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		r := newRunner(cfg, &Dialer{red: newRedactor("u", "p")}, io.Discard)
		t0 := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
		r.t0 = t0
		for i, w := range r.sched {
			ws := &r.wins[i]
			ws.reached, ws.complete = true, true
			ws.start = t0.Add(time.Duration(i) * 1500 * time.Millisecond)
			ws.end = ws.start.Add(w.dur)
			st := &r.rate.stats[i]
			n := int64(cfg.Steps.Counts[w.step]) * 2
			st.scheduled, st.started, st.completed = n, n, n
			st.total = lags(40*time.Millisecond, int(n))
			st.lag = lags(5*time.Millisecond, int(n))
			if w.kind == windowMeasure && w.step == 1 {
				st.lag = lags(120*time.Millisecond, int(n)) // step 2 falls behind
			}
		}
		r.mu.Lock()
		steps := r.stepReports(make([][]interval, len(r.slots)))
		r.mu.Unlock()
		k := evaluateSteps(steps, kneeThresholds(cfg))
		if steps[0].Result != stepOK || steps[1].Result != stepInvalid || k.KneeStep != 2 || k.KneeResult != stepInvalid {
			t.Fatalf("results %s,%s knee %+v", steps[0].Result, steps[1].Result, k)
		}
		if !strings.Contains(joinReasons(steps[1].ResultReasons), "generator suspect: scheduler fell behind: lag p99 120 ms > 50 ms") {
			t.Fatalf("reasons %q", steps[1].ResultReasons)
		}
		if st, _ := steppedStatus(k, false); st != statusInvalid {
			t.Fatalf("status %s", st)
		}
	})
}

func TestRepeatSeries(t *testing.T) {
	t.Run("real --repeat 3 run", func(t *testing.T) {
		old := defaultKernel
		defaultKernel = newHealthyKernel() // never depend on the host's TCP counters
		t.Cleanup(func() { defaultKernel = old })
		p := newTestProxy(t, testUser, testPass)
		fs := newFileServer(t, 1<<20, false)
		host, port := p.hostPort()
		dir := t.TempDir()
		stdin, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, strings.Join([]string{host, itoa(port), testUser, testPass, fs.url("/file.bin")}, "\n")+"\n")
		w.Close()
		var out, errOut bytes.Buffer
		code := run([]string{"--clients", "1", "--connections-per-client", "2", "--mbps-per-client", "0.16", "--startup", "500ms",
			"--duration", "2s", "--progress-interval", "400ms", "--results-dir", dir, "--repeat", "3", "--repeat-pause", "1s",
			"--label", "exit=nl"}, stdin, &out, &errOut)
		stdin.Close()
		if code != exitPass {
			t.Fatalf("exit %d\n%s\n%s", code, out.String(), errOut.String())
		}
		files, _ := filepath.Glob(filepath.Join(dir, "*"))
		var runs, summaries []string
		for _, f := range files {
			switch {
			case strings.HasSuffix(f, "-summary.json"):
				summaries = append(summaries, f)
			case strings.HasSuffix(f, ".json"):
				runs = append(runs, f)
			}
		}
		if len(runs) != 3 || len(summaries) != 1 || len(files) != 8 {
			t.Fatalf("files %v", files)
		}
		var s SummaryReport
		b, _ := os.ReadFile(summaries[0])
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		if s.Status != statusPass || s.Finished != 3 || s.Planned != 3 || len(s.Runs) != 3 || s.Labels["exit"] != "nl" || s.ToolVersion.GoVersion == "" {
			t.Fatalf("summary %+v", s)
		}
		ids := map[string]bool{}
		var achieved []float64
		for i, f := range runs {
			var rep Report
			b, _ := os.ReadFile(f)
			if err := json.Unmarshal(b, &rep); err != nil {
				t.Fatal(err)
			}
			if rep.Run.GroupID != s.GroupID || rep.Status != statusPass || !strings.HasSuffix(rep.Run.Repeat, "/3") {
				t.Errorf("run %d: group %q repeat %q status %s", i, rep.Run.GroupID, rep.Run.Repeat, rep.Status)
			}
			ids[rep.Run.ID] = true
			achieved = append(achieved, rep.Steady.AvgMbps)
		}
		if len(ids) != 3 || !strings.HasPrefix(filepath.Base(summaries[0]), "proxy-capacity-"+s.GroupID+"-summary") {
			t.Fatalf("run ids %v, summary %s", ids, summaries[0])
		}
		var am *MetricSummary
		for i := range s.Metrics {
			if s.Metrics[i].Name == "achieved_mbps" {
				am = &s.Metrics[i]
			}
		}
		if am == nil || am.Runs != 3 || am.Median != round3(median(achieved)) || am.Min > am.Median || am.Max < am.Median {
			t.Fatalf("achieved_mbps %+v vs runs %v", am, achieved)
		}
		for _, w := range []string{"repeat 2/3 ", "=== repeat 1/3: PASS; achieved_mbps ", "--- repeat 3/3: pausing 1s", "proxy-capacity repeat summary", "summary saved: "} {
			if !strings.Contains(out.String(), w) {
				t.Errorf("output lacks %q", w)
			}
		}
		assertNoSecrets(t, "summary", b)
		assertNoSecrets(t, "output", out.Bytes())
	})

	t.Run("summary status rules", func(t *testing.T) {
		row := func(st string) RepeatRow { return RepeatRow{Status: st} }
		cases := []struct {
			rows        []RepeatRow
			planned     int
			interrupted bool
			want        string
		}{
			{[]RepeatRow{row(statusPass), row(statusPass), row(statusPass)}, 3, false, statusPass},
			{[]RepeatRow{row(statusPass), row(statusFail), row(statusPass)}, 3, false, statusFail},
			{[]RepeatRow{row(statusFail), row(statusInvalid), row(statusPass)}, 3, false, statusInvalid},
			{[]RepeatRow{row(statusPass), row(statusInvalid)}, 3, true, statusIncomplete},
			{[]RepeatRow{row(statusPass), row(statusIncomplete), row(statusPass)}, 3, false, statusIncomplete},
			{[]RepeatRow{{Status: statusFail, Error: "preflight failed: dial_refused"}, row(statusPass)}, 2, false, statusFail},
		}
		for i, c := range cases {
			if st, reasons := summaryStatus(c.rows, c.planned, c.interrupted); st != c.want || len(reasons) == 0 {
				t.Errorf("case %d: %s, want %s (%v)", i, st, c.want, reasons)
			}
		}
	})

	t.Run("medians, spread and the unstable note", func(t *testing.T) {
		mk := func(mbps, er float64) RepeatRow {
			return RepeatRow{Status: statusPass, metrics: []keyMetric{{"achieved_mbps", "Mbit/s", mbps}, {"error_rate", "fraction", er}}}
		}
		ms, notes := summarizeMetrics([]RepeatRow{mk(100, 0), mk(80, 0), mk(110, 0)}, 0.2, 100)
		if ms[0].Median != 100 || ms[0].Min != 80 || ms[0].Max != 110 || *ms[0].Spread != 0.3 || ms[0].Floor != 1 || !ms[0].Unstable {
			t.Fatalf("achieved %+v", ms[0])
		}
		if ms[1].Unstable || ms[1].Spread != nil { // median 0: spread n/a, and 0 - 0 is within the floor
			t.Fatalf("error rate %+v", ms[1])
		}
		want := "unstable: achieved_mbps spread 30% exceeds --repeat-max-spread 20% and max - min 30.0 Mbit/s exceeds the 1.000 Mbit/s floor, over 3 runs (min 80.0 Mbit/s, median 100.0 Mbit/s, max 110.0 Mbit/s)"
		if len(notes) != 1 || notes[0] != want {
			t.Fatalf("notes %q", notes)
		}
		// Within the relative limit: no note. A note never changes the status.
		if _, notes := summarizeMetrics([]RepeatRow{mk(100, 0), mk(95, 0), mk(105, 0)}, 0.2, 100); len(notes) != 0 {
			t.Errorf("stable run noted: %q", notes)
		}
		// Noise: a large relative spread on small values stays below the floor.
		noise := func(v ...float64) []RepeatRow {
			var rows []RepeatRow
			for _, x := range v {
				rows = append(rows, RepeatRow{metrics: []keyMetric{{"canary_p95", "ms", x}, {"achieved_mbps", "Mbit/s", x / 10},
					{"body_stalls", "stalls", x / 2}, {"avg_live_tunnels", "tunnels", 1000 - x}, {"completed_per_s", "1/s", 100 + x/10}}})
			}
			return rows
		}
		if ms, notes := summarizeMetrics(noise(2, 5, 2), 0.2, 1000); len(notes) != 0 || ms[0].Unstable || *ms[0].Spread != 1.5 {
			t.Errorf("noise flagged: %q %+v", notes, ms[0])
		}
		// Floors per unit: just above each one, with a large relative spread, is unstable.
		floors := map[string]struct {
			unit string
			want float64
		}{"latency": {"ms", 20}, "error rate": {"fraction", 0.001}, "stalls": {"stalls", 3}, "drops": {"drops", 3},
			"mbit": {"Mbit/s", 1}, "tunnels": {"tunnels", 10}, "rate": {"1/s", 1}, "tunnels/s": {"tunnels/s", 1}, "clients": {"clients", 0}}
		for name, f := range floors {
			if got := unstableFloor(f.unit, 1000); got != f.want {
				t.Errorf("%s floor %v, want %v", name, got, f.want)
			}
			at := []RepeatRow{{metrics: []keyMetric{{"m", f.unit, 1}}}, {metrics: []keyMetric{{"m", f.unit, 1 + f.want}}}}
			if ms, _ := summarizeMetrics(at, 0.0001, 1000); ms[0].Unstable && f.want > 0 {
				t.Errorf("%s: a difference equal to the floor was flagged", name)
			}
			above := []RepeatRow{{metrics: []keyMetric{{"m", f.unit, 1}}}, {metrics: []keyMetric{{"m", f.unit, 1 + f.want*1.5 + 0.001}}}}
			if ms, _ := summarizeMetrics(above, 0.0001, 1000); !ms[0].Unstable {
				t.Errorf("%s: above the floor not flagged", name)
			}
		}
		cfg, _ := parseFlags([]string{"--clients", "1", "--repeat", "3"}, io.Discard)
		s := buildSummary(cfg, "20261127T143000Z-a3f9c1", []RepeatRow{mk(100, 0), mk(80, 0), mk(110, 0)}, nil, false, time.Now(), time.Now())
		if s.Status != statusPass || len(s.Notes) != 1 {
			t.Fatalf("summary %+v", s)
		}
		text := renderSummary(s)
		if !strings.Contains(text, "UNSTABLE") || !strings.Contains(text, "note: unstable: achieved_mbps") || strings.Count(text, "STATUS: ") != 1 ||
			!strings.HasPrefix(strings.SplitN(text, "\n", 3)[1], "STATUS: PASS") {
			t.Errorf("text:\n%s", text)
		}
		// Median 0: no division; the absolute rule alone decides, spread n/a.
		if median([]float64{1, 3, 2, 4}) != 2.5 {
			t.Error("even median")
		}
		z, notes := summarizeMetrics([]RepeatRow{mk(1, 0), mk(1, 0.01), mk(1, 0)}, 0.2, 100)
		if z[1].Spread != nil || !z[1].Unstable || len(notes) != 1 || !strings.Contains(notes[0], "error_rate spread n/a (median 0) and max - min 1.00% exceeds the 0.10% floor") {
			t.Errorf("zero median %+v %q", z[1], notes)
		}
		if z, _ := summarizeMetrics([]RepeatRow{mk(1, 0), mk(1, 0.0005), mk(1, 0)}, 0.2, 100); z[1].Unstable {
			t.Errorf("zero median below the floor flagged: %+v", z[1])
		}
		if text := renderSummary(buildSummary(cfg, "g", []RepeatRow{mk(1, 0), mk(1, 0.01), mk(1, 0)}, nil, false, time.Now(), time.Now())); !strings.Contains(text, "     n/a ") {
			t.Errorf("spread n/a not printed:\n%s", text)
		}
		for name, args := range map[string][]string{
			"repeat 0": {"--clients", "1", "--repeat", "0"}, "repeat 11": {"--clients", "1", "--repeat", "11"},
			"pause 31m": {"--clients", "1", "--repeat-pause", "31m"}, "spread NaN": {"--clients", "1", "--repeat-max-spread", "NaN"},
		} {
			if _, err := parseFlags(args, io.Discard); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
	})
}
