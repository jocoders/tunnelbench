package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

func rateRun(t *testing.T, p *testProxy, url string, args ...string) (*Report, *bytes.Buffer) {
	t.Helper()
	cfg, set, err := parseFlagsSet(append([]string{"--workload", "rate", "--progress-interval", "400ms"}, args...), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	d, err := newDialer(testInputs(t, p, url, testUser, testPass), "")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := newRunner(cfg, d, &out)
	r.kernel = newHealthyKernel()
	r.meta = &RunMeta{Flags: set, Asked: map[string]bool{}, Host: hostInfo(), Tool: toolInfo()}
	return r.Run(context.Background(), nil), &out
}

func mkRateSteps(rates []int, p95s []float64, backlogs []int64) []StepReport {
	var out []StepReport
	for i, rate := range rates {
		w := RateWindowReport{RatePerSec: float64(rate), Seconds: 60, Scheduled: int64(rate * 60), Started: int64(rate*60) - backlogs[i],
			Completed: int64(rate*60) - backlogs[i], Failed: backlogs[i], Backlog: backlogs[i], Errors: map[string]int64{}}
		w.CompletedPerS.P50, w.CompletedPerS.Mean = float64(rate), float64(rate)
		w.LatencyMs.Total = LatencyStats{N: 100, P50: p95s[i] / 2, P95: p95s[i], P99: p95s[i] * 1.5}
		if w.Scheduled > 0 {
			w.ErrorRate = float64(w.Failed) / float64(w.Scheduled)
		}
		out = append(out, StepReport{Step: i + 1, Clients: rate, Complete: true, Rate: &w, Errors: map[string]int64{},
			ErrorRate: StepErrorRate{Rate: w.ErrorRate, Errors: w.Failed, Units: w.Scheduled}})
	}
	return out
}

func TestRateWorkload(t *testing.T) {
	t.Run("short run: achieved = scheduled", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		fs := newFileServer(t, 64<<10, false)
		before := fs.requests.Load()
		rep, out := rateRun(t, p, fs.url("/file.bin"), "--rate", "40", "--startup", "500ms", "--duration", "2s")
		rt := rep.Rate
		if rt == nil || rep.Run.Workload != workloadRate {
			t.Fatalf("rate section %v", rt)
		}
		if rep.Status != statusPass {
			t.Fatalf("status %s: %v\n%s", rep.Status, rep.Reasons, out.String())
		}
		s := rt.Steady
		// 40/s for 2 s: exactly 80 scheduled starts, all completed.
		if s.Scheduled != 80 || s.Started != 80 || s.Completed != 80 || s.Failed != 0 || s.Backlog != 0 || s.ErrorRate != 0 {
			t.Errorf("steady %+v", s)
		}
		if rt.Startup.Scheduled != 20 || rt.Startup.Completed != 20 {
			t.Errorf("startup warm-up %+v", rt.Startup)
		}
		if s.CompletedPerS.Mean < 35 || s.CompletedPerS.Mean > 45 || s.CompletedPerS.P50 < 30 {
			t.Errorf("completed per second %+v", s.CompletedPerS)
		}
		l := s.LatencyMs
		if l.Total.N != 80 || l.FirstByte.N != 80 || l.TCPConnect.N != 80 || l.ProxyHandshake.N != 80 || l.Total.P50 <= 0 || l.Total.P50 < l.TCPConnect.P50 {
			t.Errorf("latency %+v", l)
		}
		if s.InflightMax < 0 || s.InflightAvg < 0 || !strings.HasPrefix(s.LittlesLaw, "avg in-flight ") || !strings.Contains(s.LittlesLaw, "≈ rate 40/s × avg total latency") {
			t.Errorf("in flight %d/%.1f/%d, %q", s.InflightMin, s.InflightAvg, s.InflightMax, s.LittlesLaw)
		}
		// Every scheduled tunnel was a fresh proxy tunnel with one Range GET; no canary.
		if _, _, connects, _ := p.stats(); connects != 100 || fs.requests.Load()-before != 100 {
			t.Errorf("proxy tunnels %d, file requests %d, want 100", connects, fs.requests.Load()-before)
		}
		if rep.Canary.Attempted != 0 || !strings.HasPrefix(rep.Canary.Description, "not run") {
			t.Errorf("canary ran: %+v", rep.Canary)
		}
		c := rep.Criteria
		if c.CustomerCriteriaApplicable || c.ErrorRateUnits != 80 || c.ErrorRateErrors != 0 || len(c.Violations) != 0 {
			t.Errorf("criteria %+v", c)
		}
		want := "rate: 40/s scheduled, "
		if !strings.HasPrefix(rt.ResultLine, want) || !strings.Contains(rt.ResultLine, "/s completed, total latency p50 ") || !strings.HasSuffix(rt.ResultLine, "errors 0.00%") {
			t.Errorf("result line %q", rt.ResultLine)
		}
		text := renderText(rep)
		for _, w := range []string{"STATUS: PASS\n" + rt.ResultLine, "rate workload (open loop", "total (from schedule)", "Little's law: avg in-flight"} {
			if !strings.Contains(text, w) {
				t.Errorf("text lacks %q", w)
			}
		}
		if !strings.Contains(out.String(), "rate 40/s | in flight") {
			t.Errorf("progress output:\n%s", out.String())
		}
		b, _ := json.Marshal(rep)
		for _, w := range []string{`"rate":{"range_bytes":1024,"max_in_flight":10000`, `"first_byte_from_schedule"`,
			`{"name":"clients","value":0,"source":"not used"}`, `{"name":"rate","value":40,"source":"flag"}`} {
			if !bytes.Contains(b, []byte(w)) {
				t.Errorf("JSON lacks %s", w)
			}
		}
		p.waitLive(t, 0, 2*time.Second)
	})

	t.Run("slow handshakes: generator_backlog and latency from schedule", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		p.connectDelay.Store(int64(300 * time.Millisecond))
		fs := newFileServer(t, 64<<10, false)
		// 100/s x 0.3 s needs ~30 in flight; the cap of 10 forces backlog.
		rep, _ := rateRun(t, p, fs.url("/file.bin"), "--rate", "100", "--rate-max-inflight", "10", "--startup", "300ms", "--duration", "1s")
		s := rep.Rate.Steady
		if s.Backlog == 0 || s.Errors[catBacklog] != s.Backlog || s.Scheduled != 100 || s.Started+s.Backlog != s.Scheduled {
			t.Fatalf("steady %+v", s)
		}
		if s.InflightMax != 10 {
			t.Errorf("in flight max %d, want the cap 10", s.InflightMax)
		}
		// Latency counts from the scheduled start, so it includes the 300 ms handshake.
		if s.LatencyMs.Total.P50 < 300 || s.LatencyMs.FirstByte.P50 < 300 || s.LatencyMs.ProxyHandshake.P50 < 290 {
			t.Errorf("latency %+v", s.LatencyMs)
		}
		if rep.Status != statusFail || !strings.Contains(rep.Reasons[0], "generator_backlog") || !strings.Contains(rep.Reasons[0], "of 100 scheduled") {
			t.Fatalf("status %s %q", rep.Status, rep.Reasons)
		}
	})

	t.Run("stepped: knee by backlog, latency and generator", func(t *testing.T) {
		th := kneeThresholds(Config{Workload: workloadRate, MaxErrorRate: 0.005, KneeLatencyFactor: 2, KneeLatencyFloor: 100 * time.Millisecond})
		steps := mkRateSteps([]int{50, 100, 200, 400}, []float64{40, 60, 90, 120}, []int64{0, 0, 5, 0})
		k := evaluateSteps(steps, th)
		if !k.Found || k.KneeStep != 3 || k.KneeClients != 200 || k.Capacity.Step != 2 || k.Capacity.Clients != 100 {
			t.Fatalf("knee %+v", k)
		}
		want := "100 tunnels/s (100.0/s completed, total latency p95 60 ms) (step 2) — knee at step 3 (200 tunnels/s, fail): generator_backlog 5 > 0"
		if !strings.HasPrefix(kneeLine(k), want) {
			t.Fatalf("knee line\n%q\nwant prefix\n%q", kneeLine(k), want)
		}
		if c := k.Capacity.CanaryP95Ms; c == nil || *c != 60 {
			t.Errorf("capacity p95 %v", c)
		}
		// Total-latency p95 against step 1: limit max(40 x 2, 40 + 100) = 140 ms.
		steps = mkRateSteps([]int{50, 100, 200}, []float64{40, 140, 141}, []int64{0, 0, 0})
		if k := evaluateSteps(steps, th); k.KneeStep != 3 || !strings.Contains(k.Reasons[0], "total latency p95 141 ms > 140 ms") {
			t.Fatalf("latency knee %+v", k)
		}
		// Error rate and generator keep their rules; slow-only rules never apply.
		steps = mkRateSteps([]int{50, 100}, []float64{40, 50}, []int64{0, 0})
		steps[1].ErrorRate.Rate = 0.02
		if k := evaluateSteps(steps, th); k.KneeStep != 2 || !strings.Contains(k.Reasons[0], "error rate 2.00% > 0.50%") || len(k.Reasons) != 1 {
			t.Fatalf("error-rate knee %+v", k)
		}
		steps = mkRateSteps([]int{50, 100}, []float64{40, 50}, []int64{0, 0})
		steps[1].Generator = StepGenerator{Suspect: true, Reasons: []string{"host CPU was 97.0% busy"}}
		if k := evaluateSteps(steps, th); k.KneeResult != stepInvalid {
			t.Fatalf("generator %+v", k)
		}
		steps = mkRateSteps([]int{50, 100, 200}, []float64{40, 50, 60}, []int64{0, 0, 0})
		if k := evaluateSteps(steps, th); k.Found || k.Capacity.Summary != "no knee found; capacity is at least the last step: 200 tunnels/s (200.0/s completed, total latency p95 60 ms) (step 3)" {
			t.Fatalf("all ok %+v", k.Capacity)
		}
	})

	t.Run("stepped real run: drains, per-step results, stop at the knee", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		p.connectDelay.Store(int64(200 * time.Millisecond))
		fs := newFileServer(t, 64<<10, false)
		// 20/s x 0.2 s = 4 in flight fits the cap of 15; 60/s needs 12 (fits);
		// 200/s needs 40 and hits the cap: generator_backlog, the knee.
		rep, out := rateRun(t, p, fs.url("/file.bin"), "--steps", "20,60,200,400", "--step-ramp", "300ms", "--step-duration", "1s",
			"--rate-max-inflight", "15")
		if len(rep.Steps) != 4 || rep.Knee == nil {
			t.Fatalf("steps %d knee %v\n%s", len(rep.Steps), rep.Knee, out.String())
		}
		got := []string{rep.Steps[0].Result, rep.Steps[1].Result, rep.Steps[2].Result, rep.Steps[3].Result}
		if strings.Join(got, ",") != "ok,ok,fail,not run" || rep.Knee.KneeStep != 3 || !rep.Knee.StoppedAtKnee {
			t.Fatalf("results %v knee %+v\n%s", got, rep.Knee, out.String())
		}
		if s := rep.Steps[2]; s.Rate == nil || s.Rate.Backlog == 0 || s.Clients != 200 || s.Rate.Scheduled != 200 {
			t.Fatalf("knee step %+v", s.Rate)
		}
		if rep.Status != statusFail || !strings.HasPrefix(rep.Reasons[0], "capacity: 60 tunnels/s (") {
			t.Fatalf("status %s %q", rep.Status, rep.Reasons)
		}
		if !strings.Contains(renderText(rep), "  step   rate/s   scheduled") {
			t.Error("text lacks the rate step table")
		}
	})

	t.Run("selection and questions", func(t *testing.T) {
		for name, args := range map[string][]string{
			"rate missing":     {"--workload", "rate"},
			"rate zero":        {"--workload", "rate", "--rate", "0"},
			"rate too high":    {"--workload", "rate", "--rate", "100001"},
			"rate with slow":   {"--clients", "1", "--workload", "slow", "--rate", "5"},
			"inflight zero":    {"--workload", "rate", "--rate", "5", "--rate-max-inflight", "0"},
			"rate-bytes zero":  {"--workload", "rate", "--rate", "5", "--rate-bytes", "0"},
			"negative max-p99": {"--workload", "rate", "--rate", "5", "--max-p99", "-1s"},
		} {
			if _, err := parseFlags(args, io.Discard); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
		cfg, err := parseFlags([]string{"--workload", "rate", "--rate", "200"}, io.Discard)
		if err != nil || cfg.TotalTunnels() != defaultRateMaxInflight || cfg.RateBytes != 1024 {
			t.Fatalf("rate flags %+v %v", cfg, err)
		}
		if cfg, err := parseFlags([]string{"--workload", "rate", "--steps", "50,100,200,400,800"}, io.Discard); err != nil || cfg.Steps.Max() != 800 {
			t.Fatalf("stepped rate %+v %v", cfg, err)
		}
		// Terminal: one rate question replaces clients, connections and Mbit/s.
		cfg, set, _ := parseFlagsSet([]string{"--workload", "rate"}, io.Discard)
		pr, out := ttyPrompter("250", "", "", "")
		if err := pr.collectWorkload(&cfg, set); err != nil || cfg.Rate != 250 {
			t.Fatalf("questions %q %+v %v", out.String(), cfg, err)
		}
		want := "New tunnels per second: Steady-state duration (default 20m): Startup period (default 30s): Max steady-state error rate (fraction) (default 0.005): "
		if out.String() != want {
			t.Fatalf("questions\n%q\nwant\n%q", out.String(), want)
		}
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate %v", err)
		}
		if _, err := parseWorkload("rate"); err != nil {
			t.Error(err)
		}
	})
}
