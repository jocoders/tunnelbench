package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// throttledServer serves /file.bin (4 MB) at about 2 MB/s per connection,
// so a throughput run has a known, finite rate on loopback.
func throttledServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	const size = 4 << 20
	chunk := bytes.Repeat([]byte("x"), 64<<10)
	var written atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(size))
		for sent := 0; sent < size; sent += len(chunk) {
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-time.After(32 * time.Millisecond): // 64 KiB / 32 ms ~ 2 MB/s
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &written
}

func throughputRun(t *testing.T, p *testProxy, url string, args ...string) (*Report, Config) {
	t.Helper()
	cfg, set, err := parseFlagsSet(append([]string{"--workload", "throughput", "--progress-interval", "400ms"}, args...), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDialer(testInputs(t, p, url, testUser, testPass), "")
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner(cfg, d, io.Discard)
	r.kernel = newHealthyKernel()
	r.meta = &RunMeta{Flags: set, Asked: map[string]bool{}, Host: hostInfo(), Tool: toolInfo()}
	withCanary(time.Hour, 2*time.Second)(r)
	return r.Run(context.Background(), nil), cfg
}

func TestThroughputWorkload(t *testing.T) {
	t.Run("short run: unpaced, measured Mbit/s", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		srv, _ := throttledServer(t)
		rep, cfg := throughputRun(t, p, srv.URL+"/file.bin", "--clients", "1", "--connections-per-client", "4",
			"--startup", "500ms", "--duration", "2s", "--max-bytes", "1GB")
		tp := rep.Throughput
		if tp == nil || rep.Workload.Kind != workloadThroughput || rep.Run.Workload != workloadThroughput {
			t.Fatalf("throughput section %v", tp)
		}
		if rep.Status != statusPass {
			t.Fatalf("status %s: %v", rep.Status, rep.Reasons)
		}
		// Four tunnels at ~2 MB/s each: ~64 Mbit/s aggregate, ~16 per tunnel.
		if tp.Steady.Samples < 1 || tp.Steady.P50 < 20 || tp.Steady.Max < tp.Steady.P50 || tp.Steady.Mean <= 0 {
			t.Errorf("aggregate %+v", tp.Steady)
		}
		if tp.PerTunnel.Tunnels != 4 || tp.PerTunnel.P50 < 5 || tp.PerTunnel.P10 <= 0 {
			t.Errorf("per tunnel %+v", tp.PerTunnel)
		}
		// No pacing: far above what the slow workload would read at
		// --mbps-per-client (3 Mbit/s = 375 kB/s for this client).
		paced := cfg.TotalBytesPerSec() * 2
		if float64(rep.Steady.PayloadBytes) < 10*paced {
			t.Errorf("steady payload %d bytes, slow would read ~%.0f: still paced?", rep.Steady.PayloadBytes, paced)
		}
		if tp.TotalPayload < rep.Steady.PayloadBytes || tp.ByteLimitHit || tp.MaxBytes != 1e9 || tp.TTFBMs.N == 0 {
			t.Errorf("payload %d, guard %v/%d, ttfb %+v", tp.TotalPayload, tp.ByteLimitHit, tp.MaxBytes, tp.TTFBMs)
		}
		if _, peak, _, _ := p.stats(); peak > 4+canaryTunnels {
			t.Errorf("proxy peak %d", peak)
		}
		c := rep.Criteria
		if c.CustomerCriteriaApplicable || c.ThroughputApplicable || len(c.Violations) != 0 ||
			!strings.Contains(strings.Join(c.NotEvaluated, "\n"), "not applicable to the throughput workload") {
			t.Errorf("criteria %+v", c)
		}
		want := "throughput: p50 "
		if !strings.HasPrefix(tp.ResultLine, want) || !strings.HasSuffix(tp.ResultLine, " over 4 tunnels") {
			t.Errorf("result line %q", tp.ResultLine)
		}
		text := renderText(rep)
		for _, w := range []string{"STATUS: PASS\n" + tp.ResultLine, "throughput workload (unpaced downloads; steady state)", "aggregate Mbit/s per ~1 s: p50",
			"per tunnel Mbit/s:", "byte guard 1.00 GB"} {
			if !strings.Contains(text, w) {
				t.Errorf("text lacks %q", w)
			}
		}
		b, _ := json.Marshal(rep)
		for _, w := range []string{`"throughput":{"steady_aggregate_mbps":{"samples":`, `"customer_criteria_applicable":false`,
			`{"name":"mbps-per-client","value":3,"source":"not used"}`, `{"name":"max-bytes","value":1000000000,"source":"flag"}`} {
			if !bytes.Contains(b, []byte(w)) {
				t.Errorf("JSON lacks %s", w)
			}
		}
		var plan bytes.Buffer
		printSummary(&plan, cfg, &Dialer{ep: Endpoint{ProxyHost: "gw", ProxyPort: 1, DisplayURL: "http://f/f"}})
		if !strings.Contains(plan.String(), "data-volume guard          1.00 GB of payload") || !strings.Contains(plan.String(), "counts twice") {
			t.Errorf("test plan:\n%s", plan.String())
		}
		p.waitLive(t, 0, 2*time.Second)
	})

	t.Run("--max-bytes stops the run", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		srv, written := throttledServer(t)
		rep, _ := throughputRun(t, p, srv.URL+"/file.bin", "--clients", "1", "--connections-per-client", "4",
			"--startup", "3s", "--duration", "5s", "--max-bytes", "3MB")
		tp := rep.Throughput
		if !tp.ByteLimitHit || rep.Status != statusIncomplete || !strings.Contains(rep.Reasons[0], "stopped: byte limit reached (3.0 MB) before steady state began") {
			t.Fatalf("status %s reasons %v guard %v", rep.Status, rep.Reasons, tp.ByteLimitHit)
		}
		// Stopped within ~one guard tick of reaching the limit (8 MB/s x 0.1 s + buffers).
		if tp.TotalPayload < 3e6 || tp.TotalPayload > 5e6 || written.Load() > 8e6 {
			t.Errorf("payload %d, server wrote %d", tp.TotalPayload, written.Load())
		}
		if el := rep.FinishedAt.Sub(rep.StartedAt); el > 2*time.Second {
			t.Errorf("run lasted %s: the guard did not stop it", el)
		}
	})

	t.Run("status rules", func(t *testing.T) {
		mk := func(p50 float64, payload int64) *Report {
			rep := &Report{Throughput: &ThroughputReport{Steady: MbpsStats{P50: p50, P10: p50 * 0.9, Max: p50 * 1.1}, MaxBytes: 10e9, ResultLine: throughputResultLine(MbpsStats{P50: p50}, 8)}}
			rep.Steady.PayloadBytes = payload
			rep.Criteria.ErrorRateEvaluated = true
			return rep
		}
		// Byte limit after >= 30 s of steady state: a normal verdict.
		if st, _ := throughputStatus(mk(187.4, 1), false, true, true, 31, 0); st != statusPass {
			t.Errorf("byte limit after 31 s: %s", st)
		}
		if st, r := throughputStatus(mk(187.4, 1), false, true, true, 20, 0); st != statusIncomplete || !strings.Contains(r[0], "after 20 s of steady state") {
			t.Errorf("byte limit after 20 s: %s %v", st, r)
		}
		if st, r := throughputStatus(mk(150, 1), false, true, false, 60, 180); st != statusFail || !strings.Contains(r[0], "steady p50 aggregate 150.0 Mbit/s < --min-mbps 180.0") ||
			r[len(r)-1] != "throughput: p50 150.0 Mbit/s (p10 0.0, max 0.0) over 8 tunnels" {
			t.Errorf("min-mbps: %s %q", st, r)
		}
		er := mk(190, 1)
		er.Criteria.ErrorRateExceeded, er.Criteria.ErrorRate, er.Criteria.MaxErrorRate = true, 0.02, 0.005
		if st, _ := throughputStatus(er, false, true, false, 60, 0); st != statusFail {
			t.Errorf("error rate: %s", st)
		}
		if st, _ := throughputStatus(mk(190, 1), true, true, false, 60, 0); st != statusIncomplete {
			t.Errorf("interrupted: %s", st)
		}
		for v, ok := range map[string]bool{"10GB": true, "500MB": true, "1.5GiB": true, "0": true, "123": true, "-1GB": false, "ten": false} {
			if _, err := parseByteSize(v); (err == nil) != ok {
				t.Errorf("parseByteSize(%q): %v", v, err)
			}
		}
		if n, _ := parseByteSize("1.5GiB"); n != 3<<29 {
			t.Errorf("1.5GiB = %d", n)
		}
		for name, args := range map[string][]string{
			"max-bytes with slow": {"--clients", "1", "--workload", "slow", "--max-bytes", "1GB"},
			"min-mbps negative":   {"--clients", "1", "--workload", "throughput", "--min-mbps", "-1"},
			"gain NaN":            {"--clients", "1", "--workload", "throughput", "--saturation-gain", "NaN"},
		} {
			if _, err := parseFlags(args, io.Discard); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
		if cfg, err := parseFlags([]string{"--clients", "1", "--workload", "throughput", "--mbps-per-client", "0.0001", "--connections-per-client", "8"}, io.Discard); err != nil || cfg.MaxBytes != 10e9 {
			t.Errorf("throughput ignores the pacing limit, default 10 GB: %+v %v", cfg, err)
		}
	})

	t.Run("stepped: saturation marked, not a failure", func(t *testing.T) {
		th := kneeThresholds(Config{Workload: workloadThroughput, SaturationGain: 0.10, MaxErrorRate: 0.005, KneeLatencyFactor: 2})
		withTP := func(steps []StepReport, p50s ...float64) []StepReport {
			for i := range steps {
				steps[i].Throughput = &StepThroughput{Aggregate: MbpsStats{Samples: 10, P50: p50s[i], P10: p50s[i] * 0.9, Max: p50s[i] * 1.05}}
				steps[i].AchievedMbps, steps[i].LiveTunnelsAvg = 1, 1 // slow-only rules must not apply
			}
			return steps
		}
		steps := withTP(mkSteps(healthyStep(), healthyStep(), healthyStep(), healthyStep()), 100, 180, 190, 192)
		k := evaluateSteps(steps, th)
		got := []string{steps[0].Result, steps[1].Result, steps[2].Result, steps[3].Result}
		if strings.Join(got, ",") != "ok,ok,saturated,saturated" || k.Found || !k.Complete {
			t.Fatalf("results %v knee %+v", got, k)
		}
		sat := k.Saturation
		if sat == nil || !sat.Found || sat.Step != 3 || sat.FromTunnels != 1000 || sat.ApproxMbps != 190 ||
			sat.Text != "throughput saturates at ≈ 190.0 Mbit/s from 1000 tunnels (step 3 grew less than 10%)" {
			t.Fatalf("saturation %+v", sat)
		}
		if g := steps[1].Throughput.GainVsPrevious; g == nil || *g != 0.8 || steps[0].Throughput.GainVsPrevious != nil {
			t.Errorf("gains %v %v", g, steps[0].Throughput.GainVsPrevious)
		}
		if st, _ := steppedStatus(k, false); st != statusPass || k.Capacity.Step != 4 {
			t.Errorf("status %s capacity %+v", st, k.Capacity)
		}
		// Fail and invalid keep the knee rules: an error-rate step is the knee.
		bad := healthyStep()
		bad.errRate = 0.05
		steps = withTP(mkSteps(healthyStep(), healthyStep(), healthyStep(), bad), 100, 180, 190, 400)
		k = evaluateSteps(steps, th)
		if !k.Found || k.KneeStep != 4 || steps[3].Result != stepFail || steps[2].Result != stepSaturated || k.Capacity.Step != 3 {
			t.Fatalf("knee %+v results %s,%s", k, steps[2].Result, steps[3].Result)
		}
		if st, _ := steppedStatus(k, false); st != statusFail {
			t.Errorf("status %s", st)
		}
		// No saturation when every step grows enough.
		steps = withTP(mkSteps(healthyStep(), healthyStep()), 100, 150)
		if k := evaluateSteps(steps, th); k.Saturation.Found || steps[1].Result != stepOK {
			t.Errorf("no saturation expected: %+v", k.Saturation)
		}
	})
}
