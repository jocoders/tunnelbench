package main

import (
	"encoding/json"
	"io"
	"math"
	"strings"
	"testing"
	"time"
)

// outage takes `tunnels` of one customer's 50 tunnels down over [from, to),
// offsets relative to the start of steady state (negative = startup, beyond
// the steady duration = after the end).
type outage struct {
	customer, tunnels int
	from, to          time.Duration
}

// synthReport builds the state of a finished run without running it: a 30 s
// startup, then `steady` of measurement, customers x 50 tunnels at 3 Mbit/s.
// rate(c, s) is the fraction of customer c's target delivered during steady
// second s. Byte samples are taken every second, as Run does.
func synthReport(t *testing.T, customers int, steady time.Duration, rate func(c, s int) float64, outages ...outage) *Report {
	t.Helper()
	return synthReportWith(t, customers, steady, rate, nil, outages...)
}

// synthReportWith is synthReport with a hook that may adjust the runner
// (counters, config) just before the report is built.
func synthReportWith(t *testing.T, customers int, steady time.Duration, rate func(c, s int) float64, adjust func(*Runner), outages ...outage) *Report {
	t.Helper()
	cfg := Config{Clients: customers, ConnsPerClient: 50, MbpsPerClient: 3, Startup: 30 * time.Second,
		Duration: steady, ProgressInterval: 5 * time.Second}
	d := &Dialer{ep: Endpoint{ProxyHost: "gw.test", ProxyPort: 3128, DisplayURL: "http://file.test/f.bin"}, red: newRedactor("u", "p")}
	r := newRunner(cfg, d, io.Discard)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.t0, r.steadyStart = t0, t0.Add(cfg.Startup)
	end := r.steadyStart.Add(steady)
	for _, s := range r.slots {
		s.downs = []interval{{t0, t0.Add(s.startOffset)}} // ramp-up
		s.up, s.everUp = true, true
	}
	for _, o := range outages {
		n := 0
		for _, s := range r.slots {
			if s.customer == o.customer && n < o.tunnels {
				s.downs = append(s.downs, interval{r.steadyStart.Add(o.from), r.steadyStart.Add(o.to)})
				s.drops++
				n++
			}
		}
	}
	perSec := cfg.BytesPerSecPerClient()
	cum := make([]float64, customers)
	snap := func(at time.Time) {
		b := make([]int64, customers)
		for i := range b {
			b[i] = int64(cum[i])
		}
		r.samples = append(r.samples, byteSample{t: at, bytes: b})
	}
	snap(r.steadyStart)
	for s := 0; time.Duration(s)*time.Second < steady; s++ {
		frac := math.Min(1, (steady - time.Duration(s)*time.Second).Seconds())
		for c := range cum {
			cum[c] += rate(c, s) * perSec * frac
		}
		snap(r.steadyStart.Add(min(time.Duration(s+1)*time.Second, steady)))
	}
	if adjust != nil {
		adjust(r)
	}
	return r.buildReport(end, false, true, nil)
}

func healthy(c, s int) float64 { return 1 }

func violations(rep *Report, criterion string) []Violation {
	var out []Violation
	for _, v := range rep.Criteria.Violations {
		if v.Criterion == criterion {
			out = append(out, v)
		}
	}
	return out
}

func TestVerdictFailsOnSixtySecondOutageDespiteGoodAverages(t *testing.T) {
	// The review reproduction: 20 min, one 60 s total outage at steady+10:00.
	down := func(s int) bool { return s >= 600 && s < 660 }
	rep := synthReport(t, 1, 20*time.Minute, func(c, s int) float64 {
		if down(s) {
			return 0
		}
		return 1
	}, outage{0, 50, 600 * time.Second, 660 * time.Second})

	c := rep.Steady.Customers[0]
	if c.AvgMbps != 2.85 || c.AvgLiveTunnels != 47.5 {
		t.Fatalf("averages %.3f Mbit/s, %.2f tunnels; want the review's 2.85 / 47.5", c.AvgMbps, c.AvgLiveTunnels)
	}
	if rep.Status != statusFail {
		t.Fatalf("status %s, want FAIL: %v", rep.Status, rep.Reasons)
	}
	if c.WorstWindowMbps == nil || *c.WorstWindowMbps != 0 || *c.WorstWindowStartS != 600 || *c.WorstWindowSeconds != 60 {
		t.Errorf("worst window %v at %v over %v s, want exactly 0 Mbit/s at 600 s over 60 s (no dilution)",
			deref(c.WorstWindowMbps), deref(c.WorstWindowStartS), deref(c.WorstWindowSeconds))
	}
	if c.LongestDeficitS != 60 || c.MinLiveTunnels != 0 {
		t.Errorf("deficit %.1f s, min live %d; want 60 s and 0", c.LongestDeficitS, c.MinLiveTunnels)
	}
	if got := strings.Join(c.FailedCriteria, ","); got != critWindowRate+","+critDeficit {
		t.Errorf("failed criteria %q", got)
	}
	w := violations(rep, critWindowRate)
	if len(w) != 1 || w[0].Customer != 1 || w[0].Measured != 0 || w[0].Threshold != 2.7 || deref(w[0].AtSteadyS) != 600 {
		t.Errorf("window violation %+v", w)
	}
	dv := violations(rep, critDeficit)
	if len(dv) != 1 || dv[0].Measured != 60 || dv[0].Threshold != 30 {
		t.Errorf("deficit violation %+v", dv)
	}

	reasons := strings.Join(rep.Reasons, "\n")
	for _, want := range []string{"customer 1, 0.000 Mbit/s from steady+10:00; threshold 2.700 Mbit/s", "customer 1, 60.0 s from steady+10:00", "45.0 of 50 tunnels"} {
		if !strings.Contains(reasons, want) {
			t.Errorf("reasons lack %q:\n%s", want, reasons)
		}
	}
	text := renderText(rep)
	for _, want := range []string{"customer 1: worst_window_payload_rate 0.000 Mbit/s at steady+10:00 (below 2.700)",
		"customer 1: tunnel_deficit_duration 60.000 seconds at steady+10:00 (reached limit 30.000)", "STATUS: FAIL"} {
		if !strings.Contains(text, want) {
			t.Errorf("text report lacks %q", want)
		}
	}
	b, _ := json.Marshal(rep)
	for _, want := range []string{`"criterion":"worst_window_payload_rate","measured":0,"threshold":2.7`, `"failed_criteria":["worst_window_payload_rate","tunnel_deficit_duration"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("JSON lacks %s", want)
		}
	}
}

func TestVerdictHealthyTimelinePasses(t *testing.T) {
	rep := synthReport(t, 3, 20*time.Minute, healthy)
	if rep.Status != statusPass || len(rep.Criteria.Violations) != 0 {
		t.Fatalf("status %s, violations %+v, reasons %v", rep.Status, rep.Criteria.Violations, rep.Reasons)
	}
	if !rep.Criteria.WindowEvaluated || !rep.Criteria.DeficitEvaluated || len(rep.Criteria.NotEvaluated) != 0 {
		t.Errorf("criteria %+v", rep.Criteria)
	}
	for _, c := range rep.Steady.Customers {
		if deref(c.WorstWindowMbps) != 3 || c.LongestDeficitS != 0 || c.LongestDeficitStartS != nil || c.MinLiveTunnels != 50 {
			t.Errorf("customer %+v", c)
		}
	}
}

func TestVerdictBriefIsolatedInterruptionsPass(t *testing.T) {
	rep := synthReport(t, 2, 20*time.Minute, func(c, s int) float64 {
		switch {
		case c == 0 && s >= 300 && s < 305: // every tunnel down for 5 s
			return 0
		case c == 0 && s >= 700 && s < 720: // 10 tunnels down for 20 s
			return 0.8
		}
		return 1
	},
		outage{0, 50, 300 * time.Second, 305 * time.Second},
		outage{0, 10, 700 * time.Second, 720 * time.Second},
		outage{1, 50, 900 * time.Second, 929 * time.Second}, // 29 s: just under the limit, bytes unaffected
	)
	if rep.Status != statusPass {
		t.Fatalf("status %s: %v", rep.Status, rep.Reasons)
	}
	c0, c1 := rep.Steady.Customers[0], rep.Steady.Customers[1]
	if w := deref(c0.WorstWindowMbps); w < 2.74 || w > 2.76 { // 55 s of 60 at full rate
		t.Errorf("customer 1 worst window %.3f, want 2.75", w)
	}
	if c0.LongestDeficitS != 20 || c1.LongestDeficitS != 29 {
		t.Errorf("deficits %.1f / %.1f s, want 20 / 29", c0.LongestDeficitS, c1.LongestDeficitS)
	}
	if rep.Steady.Drops == 0 && len(rep.Warnings) == 0 {
		t.Log("no warnings expected from synthetic data")
	}
}

func TestVerdictSustainedPartialTunnelDeficitFails(t *testing.T) {
	cases := []struct {
		name    string
		tunnels int
		dur     time.Duration
		fail    bool
	}{
		{"10 of 50 down for 45 s", 10, 45 * time.Second, true},
		{"6 of 50 down for exactly 30 s", 6, 30 * time.Second, true},
		{"6 of 50 down for 29.5 s", 6, 29500 * time.Millisecond, false},
		{"5 of 50 down for 10 min (45 live is not below 90%)", 5, 10 * time.Minute, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Throughput stays at target throughout: only the tunnel count is short.
			rep := synthReport(t, 1, 20*time.Minute, healthy, outage{0, tc.tunnels, 400 * time.Second, 400*time.Second + tc.dur})
			if rep.Steady.Customers[0].AchievedRatio != 1 {
				t.Fatalf("ratio %.3f, want full throughput", rep.Steady.Customers[0].AchievedRatio)
			}
			v := violations(rep, critDeficit)
			if !tc.fail {
				if rep.Status != statusPass || len(rep.Criteria.Violations) != 0 {
					t.Errorf("status %s, violations %+v", rep.Status, rep.Criteria.Violations)
				}
				return
			}
			if rep.Status != statusFail || len(rep.Criteria.Violations) != 1 || len(v) != 1 {
				t.Fatalf("status %s, violations %+v", rep.Status, rep.Criteria.Violations)
			}
			if v[0].Measured != round3(tc.dur.Seconds()) || deref(v[0].AtSteadyS) != 400 {
				t.Errorf("violation %+v, want %.1f s at 400 s", v[0], tc.dur.Seconds())
			}
		})
	}
}

func TestVerdictShortSteadyStateSkipsOnlyTheFullWindow(t *testing.T) {
	t.Run("45 s healthy passes, window not evaluated", func(t *testing.T) {
		rep := synthReport(t, 1, 45*time.Second, healthy)
		if rep.Status != statusPass {
			t.Fatalf("status %s: %v", rep.Status, rep.Reasons)
		}
		cr := rep.Criteria
		if cr.WindowEvaluated || !cr.DeficitEvaluated || len(cr.NotEvaluated) != 1 {
			t.Errorf("criteria %+v", cr)
		}
		c := rep.Steady.Customers[0]
		if c.WorstWindowMbps != nil || c.WorstWindowStartS != nil || c.WorstWindowSeconds != nil {
			t.Errorf("a partial window was reported: %v", deref(c.WorstWindowMbps))
		}
		if !strings.Contains(strings.Join(rep.Warnings, "\n"), "shorter than the 1m0s window; not evaluated") {
			t.Errorf("warnings do not say the window criterion was skipped: %v", rep.Warnings)
		}
		if !strings.Contains(renderText(rep), "NOT EVALUATED") {
			t.Error("text report does not mark the window criterion as not evaluated")
		}
		b, _ := json.Marshal(rep)
		if !strings.Contains(string(b), `"worst_window_mbps":null`) || !strings.Contains(string(b), `"throughput_window_evaluated":false`) {
			t.Error("JSON does not show the window as null / not evaluated")
		}
	})
	t.Run("45 s with a 35 s tunnel outage fails on the deficit", func(t *testing.T) {
		rep := synthReport(t, 1, 45*time.Second, healthy, outage{0, 50, 5 * time.Second, 40 * time.Second})
		if rep.Status != statusFail || len(violations(rep, critDeficit)) != 1 {
			t.Errorf("status %s violations %+v", rep.Status, rep.Criteria.Violations)
		}
		if len(violations(rep, critWindowRate)) != 0 {
			t.Error("window criterion evaluated on a 45 s steady state")
		}
	})
	t.Run("20 s marks the deficit criterion as not evaluable", func(t *testing.T) {
		rep := synthReport(t, 1, 20*time.Second, healthy)
		if rep.Criteria.DeficitEvaluated || len(rep.Criteria.NotEvaluated) != 2 || rep.Status != statusPass {
			t.Errorf("status %s criteria %+v", rep.Status, rep.Criteria)
		}
	})
	t.Run("averages still apply", func(t *testing.T) {
		rep := synthReport(t, 1, 45*time.Second, func(c, s int) float64 { return 0.5 })
		if rep.Status != statusFail || len(violations(rep, critAvgRate)) != 1 {
			t.Errorf("status %s violations %+v", rep.Status, rep.Criteria.Violations)
		}
	})
}

func TestVerdictIgnoresStartupAndShutdown(t *testing.T) {
	steady := 5 * time.Minute
	rep := synthReport(t, 2, steady, func(c, s int) float64 {
		if c == 0 && s < 25 {
			return 0 // still recovering from a startup outage
		}
		return 1
	},
		// Customer 1: down from 50 s before steady state to 25 s into it.
		outage{0, 50, -50 * time.Second, 25 * time.Second},
		// Customer 2: down for the last 20 s and on into shutdown.
		outage{1, 50, steady - 20*time.Second, steady + time.Minute},
	)
	c0, c1 := rep.Steady.Customers[0], rep.Steady.Customers[1]
	if c0.LongestDeficitS != 25 || deref(c0.LongestDeficitStartS) != 0 {
		t.Errorf("customer 1 deficit %.1f s from %v, want 25 s from 0 (startup part excluded)", c0.LongestDeficitS, deref(c0.LongestDeficitStartS))
	}
	if c1.LongestDeficitS != 20 || deref(c1.LongestDeficitStartS) != 280 {
		t.Errorf("customer 2 deficit %.1f s from %v, want 20 s from 280 (shutdown part excluded)", c1.LongestDeficitS, deref(c1.LongestDeficitStartS))
	}
	if len(violations(rep, critDeficit)) != 0 {
		t.Errorf("deficits spilling into startup/shutdown were counted: %+v", violations(rep, critDeficit))
	}
	// The first full window starts at steady state, never in startup.
	if deref(c0.WorstWindowStartS) != 0 || deref(c0.WorstWindowMbps) != 1.75 {
		t.Errorf("customer 1 worst window %v at %v, want 1.75 at 0", deref(c0.WorstWindowMbps), deref(c0.WorstWindowStartS))
	}
	if deref(c1.WorstWindowMbps) != 3 {
		t.Errorf("customer 2 worst window %v: no bytes after the end may be included", deref(c1.WorstWindowMbps))
	}
	if rep.Tunnels.DownAtEnd != 50 {
		t.Errorf("down at end %d, want 50", rep.Tunnels.DownAtEnd)
	}
}

func TestWorstWindowUsesSamplesClosestToTheWindow(t *testing.T) {
	// Samples arrive a few ms early or late; the window must stay ~60 s, not
	// jump to the next sample (61 s) and dilute a 60 s outage.
	t0 := time.Unix(0, 0)
	var samples []byteSample
	var cum int64
	for s := 0; s <= 180; s++ {
		jitter := time.Duration((s%3)-1) * 3 * time.Millisecond
		samples = append(samples, byteSample{t: t0.Add(time.Duration(s)*time.Second + jitter), bytes: []int64{cum}})
		if s < 60 || s >= 120 {
			cum += 375000
		}
	}
	w, ok := worstWindow(samples, 0, time.Minute, time.Second)
	if !ok || w.mbps > 0.001 || w.span < 59900*time.Millisecond || w.span > 60100*time.Millisecond {
		t.Errorf("worst %+v ok=%v, want ~0 Mbit/s over ~60 s", w, ok)
	}
	if _, ok := worstWindow(samples[:50], 0, time.Minute, time.Second); ok {
		t.Error("a full window was reported from 49 s of samples")
	}
}

func deref(p *float64) float64 {
	if p == nil {
		return math.NaN()
	}
	return *p
}
