package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

// synthStep is a complete, healthy step with 50 connections per client at
// 3 Mbit/s per client; the knobs below break one rule at a time.
type synthStep struct {
	errRate, achievedFrac, liveFrac float64
	probes, okProbes                int64
	p95                             float64 // 0: no successful probe
	suspect                         bool
}

func healthyStep() synthStep {
	return synthStep{achievedFrac: 1, liveFrac: 1, probes: 30, okProbes: 30, p95: 80}
}

func mkSteps(specs ...synthStep) []StepReport {
	var out []StepReport
	for i, sp := range specs {
		clients := 10 * (i + 1)
		tunnels := clients * 50
		target := 3.0 * float64(clients)
		s := StepReport{Step: i + 1, Clients: clients, NewClients: 10, Tunnels: tunnels, Complete: true,
			TargetMbps: target, AchievedMbps: target * sp.achievedFrac, LiveTunnelsAvg: float64(tunnels) * sp.liveFrac,
			ErrorRate: StepErrorRate{Rate: sp.errRate}, Errors: map[string]int64{},
			Canary: StepCanary{Attempted: sp.probes, Succeeded: sp.okProbes, Failed: sp.probes - sp.okProbes}}
		if sp.p95 > 0 {
			s.Canary.Latency = &LatencyStats{N: int(sp.okProbes), P50: sp.p95 / 2, P95: sp.p95, P99: sp.p95 * 1.2}
		}
		if sp.suspect {
			s.Generator = StepGenerator{Available: true, Suspect: true, Reasons: []string{"kernel dropped 900 of 90000 received segments"}}
		}
		out = append(out, s)
	}
	return out
}

func TestKneeDetection(t *testing.T) {
	th := kneeThresholds(Config{MaxErrorRate: 0.005, KneeLatencyFactor: 2, KneeLatencyFloor: 100 * time.Millisecond})
	results := func(steps []StepReport) string {
		var r []string
		for _, s := range steps {
			r = append(r, s.Result)
		}
		return strings.Join(r, ",")
	}

	t.Run("all steps ok", func(t *testing.T) {
		steps := mkSteps(healthyStep(), healthyStep(), healthyStep())
		k := evaluateSteps(steps, th)
		if k.Found || !k.Complete || !k.Capacity.Known || !k.Capacity.AtLeast || k.Capacity.Step != 3 || k.Capacity.Clients != 30 || k.Capacity.Tunnels != 1500 {
			t.Fatalf("knee %+v", k)
		}
		if results(steps) != "ok,ok,ok" || kneeLine(k) != "no knee found; capacity is at least the last step: 30 clients, 1500 tunnels, 90.0 Mbit/s achieved (step 3)" {
			t.Fatalf("results %s, line %q", results(steps), kneeLine(k))
		}
		if st, reasons := steppedStatus(k, false); st != statusPass || len(reasons) != 0 {
			t.Fatalf("status %s %v", st, reasons)
		}
	})

	t.Run("knee at step 3 by error rate", func(t *testing.T) {
		bad := healthyStep()
		bad.errRate = 0.012
		steps := mkSteps(healthyStep(), healthyStep(), bad, healthyStep())
		k := evaluateSteps(steps, th)
		if !k.Found || k.KneeStep != 3 || k.KneeClients != 30 || k.KneeResult != stepFail || k.Capacity.Step != 2 || k.Capacity.Clients != 20 || k.Capacity.AtLeast {
			t.Fatalf("knee %+v", k)
		}
		if results(steps) != "ok,ok,fail,ok" { // later steps are still evaluated and reported
			t.Fatalf("results %s", results(steps))
		}
		want := "20 clients, 1000 tunnels, 60.0 Mbit/s achieved (step 2) — knee at step 3 (30 clients, fail): error rate 1.20% > 0.50%"
		if kneeLine(k) != want {
			t.Fatalf("line\n%q\nwant\n%q", kneeLine(k), want)
		}
		if st, reasons := steppedStatus(k, false); st != statusFail || len(reasons) != 1 || reasons[0] != "capacity: "+want {
			t.Fatalf("status %s %q", st, reasons)
		}
		if c := k.Capacity.CanaryP95Ms; c == nil || *c != 80 {
			t.Fatalf("capacity p95 %v", c)
		}
	})

	t.Run("knee by canary latency", func(t *testing.T) {
		// Step 1 p95 80 ms: limit max(160, 180) = 180 ms. 180 passes, 181 fails.
		edge, slow := healthyStep(), healthyStep()
		edge.p95, slow.p95 = 180, 181
		steps := mkSteps(healthyStep(), edge, slow)
		k := evaluateSteps(steps, th)
		if k.KneeStep != 3 || len(k.Reasons) != 1 || k.Reasons[0] != "canary p95 181 ms > 180 ms (max of step 1 p95 80 ms x 2 and + 100 ms)" {
			t.Fatalf("knee %+v", k)
		}
		// With a slow baseline the factor dominates: 300 ms x 2 = 600 > 300 + 100.
		base, ok, fail := healthyStep(), healthyStep(), healthyStep()
		base.p95, ok.p95, fail.p95 = 300, 600, 601
		k = evaluateSteps(mkSteps(base, ok, fail), th)
		if k.KneeStep != 3 || !strings.Contains(k.Reasons[0], "601 ms > 600 ms") {
			t.Fatalf("factor rule: %+v", k)
		}
		// Step 1 is the baseline and never checked against itself; a step
		// without successful probes has no p95 and is not latency-checked.
		none := healthyStep()
		none.p95, none.okProbes, none.probes = 0, 0, 5
		if k := evaluateSteps(mkSteps(healthyStep(), none), th); k.Found {
			t.Fatalf("no p95: %+v", k)
		}
	})

	t.Run("each fail rule with value and threshold", func(t *testing.T) {
		cases := []struct {
			mut  func(*synthStep)
			want string
		}{
			{func(s *synthStep) { s.achievedFrac = 0.89 }, "achieved 80.100 Mbit/s < 90% of the 90.000 Mbit/s target (81.000)"},
			{func(s *synthStep) { s.liveFrac = 0.8 }, "average live tunnels 1200.00 < 90% of 1500 (1350.00)"},
			{func(s *synthStep) { s.probes, s.okProbes = 100, 98 }, "canary success 98.0% (98 of 100 probes) < 99%"},
		}
		for _, tc := range cases {
			bad := healthyStep()
			tc.mut(&bad)
			k := evaluateSteps(mkSteps(healthyStep(), healthyStep(), bad), th)
			if k.KneeStep != 3 || len(k.Reasons) != 1 || k.Reasons[0] != tc.want {
				t.Errorf("reasons %q, want %q", k.Reasons, tc.want)
			}
		}
		// Under 10 probes the success rate is not checked.
		few := healthyStep()
		few.probes, few.okProbes = 9, 5
		if k := evaluateSteps(mkSteps(healthyStep(), few), th); k.Found {
			t.Errorf("9 probes checked: %+v", k)
		}
		// Every triggered reason is listed.
		all := healthyStep()
		all.errRate, all.achievedFrac, all.liveFrac = 0.5, 0.1, 0.1
		if k := evaluateSteps(mkSteps(healthyStep(), all), th); len(k.Reasons) != 3 {
			t.Errorf("all reasons: %q", k.Reasons)
		}
	})

	t.Run("step 1 fails", func(t *testing.T) {
		bad := healthyStep()
		bad.errRate = 0.2
		k := evaluateSteps(mkSteps(bad, healthyStep()), th)
		if !k.Found || k.KneeStep != 1 || k.Capacity.Known || !k.Capacity.BelowFirstStep || k.Capacity.Summary != "below the first step (10 clients)" {
			t.Fatalf("knee %+v", k)
		}
		if st, _ := steppedStatus(k, false); st != statusFail {
			t.Fatalf("status %s", st)
		}
	})

	t.Run("invalid before the knee", func(t *testing.T) {
		gen, bad := healthyStep(), healthyStep()
		gen.suspect, bad.errRate = true, 0.3
		steps := mkSteps(healthyStep(), gen, bad)
		k := evaluateSteps(steps, th)
		if k.KneeStep != 2 || k.KneeResult != stepInvalid || k.Capacity.Step != 1 || results(steps) != "ok,invalid,fail" {
			t.Fatalf("knee %+v results %s", k, results(steps))
		}
		if !strings.HasPrefix(k.Reasons[0], "generator suspect: kernel dropped 900") {
			t.Fatalf("reasons %q", k.Reasons)
		}
		st, reasons := steppedStatus(k, false)
		if st != statusInvalid || !strings.Contains(reasons[0], "generator SUSPECT at the knee step") {
			t.Fatalf("status %s %q", st, reasons)
		}
		// INCOMPLETE keeps priority over everything.
		if st, _ := steppedStatus(k, true); st != statusIncomplete {
			t.Fatalf("interrupted: %s", st)
		}
	})

	t.Run("stop-at-knee leaves later steps not run", func(t *testing.T) {
		cfg, _, err := parseFlagsSet([]string{"--steps", "2,4,6,8", "--connections-per-client", "2", "--mbps-per-client", "0.16",
			"--step-ramp", "1s", "--step-duration", "2s"}, io.Discard)
		if err != nil || !cfg.StopAtKnee {
			t.Fatalf("%+v %v", cfg, err)
		}
		d := &Dialer{ep: Endpoint{ProxyHost: "gw.test", ProxyPort: 1, DisplayURL: "http://f.test/f"}, red: newRedactor("u", "p")}
		r := newRunner(cfg, d, io.Discard)
		t0 := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
		r.t0 = t0
		// Steps 1 and 2 ran (windows 0-3); step 2 has steady-state errors;
		// the run stopped right after step 2's window.
		bps := cfg.BytesPerSecPerClient()
		for i := 0; i <= 3; i++ {
			ws := &r.wins[i]
			ws.reached, ws.complete = true, true
			ws.start = t0.Add(time.Duration(i) * 1500 * time.Millisecond)
			ws.end = ws.start.Add(r.sched[i].dur)
			if r.sched[i].kind == windowMeasure {
				ws.bytesStart, ws.bytesE = make([]int64, 8), make([]int64, 8)
				for c := 0; c < r.sched[i].clients; c++ {
					ws.bytesE[c] = int64(bps * r.sched[i].dur.Seconds())
				}
				ws.carried = int64(r.sched[i].clients * 2)
			}
		}
		r.wm[3].drops = 4 // 4 abnormal drops over 8 carried tunnels: 50%
		r.stoppedAtKnee = true
		downs := make([][]interval, len(r.slots))
		r.mu.Lock()
		rep := &Report{Steps: r.stepReports(downs)}
		r.mu.Unlock()
		r.applySteppedVerdict(rep, false, false)

		if len(rep.Steps) != 4 || results(rep.Steps) != "ok,fail,not run,not run" {
			t.Fatalf("steps %d: %s", len(rep.Steps), results(rep.Steps))
		}
		if s := rep.Steps[3]; s.Clients != 8 || s.Tunnels != 16 || s.Complete || s.MeasureSeconds != 0 {
			t.Fatalf("not-run step %+v", s)
		}
		k := rep.Knee
		if k == nil || !k.Found || k.KneeStep != 2 || !k.StoppedAtKnee || !k.StopAtKnee || k.Capacity.Step != 1 || k.Capacity.Clients != 2 {
			t.Fatalf("knee %+v", k)
		}
		if rep.Status != statusFail || !strings.HasPrefix(rep.Reasons[0], "capacity: 2 clients, 4 tunnels, 0.3 Mbit/s achieved (step 1) — knee at step 2 (4 clients, fail): error rate 50.00% > 0.50%") {
			t.Fatalf("status %s %q", rep.Status, rep.Reasons)
		}
		if !strings.Contains(strings.Join(rep.Criteria.NotEvaluated, "\n"), "the run stopped at the knee (step 2)") {
			t.Fatalf("criteria note %q", rep.Criteria.NotEvaluated)
		}
		b, _ := json.Marshal(rep)
		for _, w := range []string{`"knee":{"found":true,"knee_step":2,"knee_clients":4,"knee_result":"fail"`, `"stopped_at_knee":true`,
			`"result":"not run"`, `"result":"fail","result_reasons":["error rate 50.00% `, `"canary_p95_factor_vs_step1":2`, `"canary_p95_floor_ms_vs_step1":100`} {
			if !strings.Contains(string(b), w) {
				t.Errorf("JSON lacks %s\n%s", w, b)
			}
		}
		// Flags.
		for name, args := range map[string][]string{
			"factor below 1":     {"--steps", "2,4", "--knee-latency-factor", "0.5"},
			"factor NaN":         {"--steps", "2,4", "--knee-latency-factor", "NaN"},
			"factor huge":        {"--steps", "2,4", "--knee-latency-factor", "101"},
			"negative floor":     {"--steps", "2,4", "--knee-latency-floor", "-1ms"},
			"floor above 1m":     {"--steps", "2,4", "--knee-latency-floor", "61s"},
			"knee without steps": {"--clients", "2", "--stop-at-knee=false"},
		} {
			if _, err := parseFlags(args, io.Discard); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		if cfg, err := parseFlags([]string{"--steps", "2,4", "--stop-at-knee=false", "--knee-latency-factor", "1.5", "--knee-latency-floor", "50ms"}, io.Discard); err != nil ||
			cfg.StopAtKnee || cfg.KneeLatencyFactor != 1.5 || cfg.KneeLatencyFloor != 50*time.Millisecond {
			t.Fatalf("knee flags %+v %v", cfg, err)
		}
	})
}
