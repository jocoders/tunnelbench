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

func TestSteppedLoadRun(t *testing.T) {
	t.Run("flags", func(t *testing.T) {
		cfg, set, err := parseFlagsSet([]string{"--steps", "2,4", "--step-ramp", "1s", "--step-duration", "90s"}, io.Discard)
		if err != nil || cfg.Clients != 4 || !set[fieldClients] || cfg.Steps.String() != "2,4" || cfg.StepRamp != time.Second || cfg.StepDuration != 90*time.Second {
			t.Fatalf("parsed %+v %v", cfg, err)
		}
		if cfg, err := parseFlags([]string{"--steps", "10,20,30,40,50"}, io.Discard); err != nil || cfg.StepRamp != 30*time.Second || cfg.StepDuration != 3*time.Minute || cfg.Clients != 50 {
			t.Fatalf("defaults %+v %v", cfg, err)
		}
		twentyOne := make([]string, 21)
		for i := range twentyOne {
			twentyOne[i] = itoa(i + 1)
		}
		for name, args := range map[string][]string{
			"with --clients":     {"--steps", "2,4", "--clients", "4"},
			"with --duration":    {"--steps", "2,4", "--duration", "1m"},
			"with --startup":     {"--steps", "2,4", "--startup", "10s"},
			"one step":           {"--steps", "5"},
			"not increasing":     {"--steps", "2,2"},
			"decreasing":         {"--steps", "4,2"},
			"zero":               {"--steps", "0,2"},
			"not a number":       {"--steps", "2,x"},
			"21 steps":           {"--steps", strings.Join(twentyOne, ",")},
			"ramp without steps": {"--clients", "2", "--step-ramp", "5s"},
			"zero step duration": {"--steps", "2,4", "--step-duration", "0s"},
			"too many tunnels":   {"--steps", "2,100000", "--connections-per-client", "50", "--mbps-per-client", "3"},
		} {
			if _, err := parseFlags(args, io.Discard); err == nil {
				t.Errorf("%s: %v accepted", name, args)
			}
		}
	})

	t.Run("short run: two steps, cumulative clients", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		fs := newFileServer(t, 1<<20, false)
		cfg, set, err := parseFlagsSet([]string{"--steps", "2,4", "--connections-per-client", "2", "--mbps-per-client", "0.16",
			"--step-ramp", "1s", "--step-duration", "1500ms", "--progress-interval", "400ms",
			// Structure only: every step must run whatever its result. The knee
			// rules are covered by TestKneeDetection on synthetic data.
			"--stop-at-knee=false"}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		d, err := newDialer(testInputs(t, p, fs.url("/slow.bin"), testUser, testPass), "")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		r := newRunner(cfg, d, &out)
		r.kernel = newHealthyKernel()
		r.meta = &RunMeta{Flags: set, Asked: map[string]bool{}, Host: hostInfo(), Tool: toolInfo()}
		withCanary(300*time.Millisecond, 2*time.Second)(r)
		if len(r.slots) != 8 || r.slots[0].startOffset != 0 || r.slots[4].startOffset < 2500*time.Millisecond {
			t.Fatalf("slots %d; step-2 slots must start after step 1 (ramp + measure = 2.5 s): %s", len(r.slots), r.slots[4].startOffset)
		}
		rep := r.Run(context.Background(), nil)

		if len(rep.Steps) != 2 {
			t.Fatalf("%d step entries, want 2\n%s", len(rep.Steps), out.String())
		}
		for i, want := range []struct{ step, clients, newc, tunnels int }{{1, 2, 2, 4}, {2, 4, 2, 8}} {
			s := rep.Steps[i]
			if s.Step != want.step || s.Clients != want.clients || s.NewClients != want.newc || s.Tunnels != want.tunnels || !s.Complete {
				t.Errorf("step %d: %+v, want %+v", i+1, s, want)
			}
			// Both windows ran in full, so each step has a judged result.
			if s.Result != stepOK && s.Result != stepFail && s.Result != stepInvalid {
				t.Errorf("step %d result %q, want ok, fail or invalid", s.Step, s.Result)
			}
			if s.Result != stepOK && len(s.ResultReasons) == 0 {
				t.Errorf("step %d is %s without reasons", s.Step, s.Result)
			}
			if s.MeasureSeconds < 1.4 || s.TargetMbps != 0.16*float64(want.clients) || s.ErrorRate.Max != cfg.MaxErrorRate {
				t.Errorf("step %d window %.3f s, target %.3f, error-rate limit %v", s.Step, s.MeasureSeconds, s.TargetMbps, s.ErrorRate.Max)
			}
			if s.IsVerdictWindow != (i == 1) {
				t.Errorf("step %d verdict window %v", s.Step, s.IsVerdictWindow)
			}
		}
		k := rep.Knee
		if k == nil || k.StopAtKnee || k.StoppedAtKnee {
			t.Fatalf("knee %+v: --stop-at-knee=false must run every step", k)
		}
		// The status follows the knee, whatever the step results were.
		switch {
		case !k.Found && rep.Status != statusPass,
			k.Found && k.KneeResult == stepFail && rep.Status != statusFail,
			k.Found && k.KneeResult == stepInvalid && rep.Status != statusInvalid:
			t.Errorf("status %s does not match knee %+v", rep.Status, k)
		}
		// The last planned step ran: the informational criteria cover all 4 clients.
		if len(rep.Steady.Customers) != 4 || rep.Workload.SteadySecondsPlanned != 1.5 || rep.Workload.StartupSeconds != 3.5 {
			t.Errorf("steady customers %d, planned %.1f/%.1f", len(rep.Steady.Customers),
				rep.Workload.StartupSeconds, rep.Workload.SteadySecondsPlanned)
		}
		// Every workload slot opened at least once; never more tunnels than
		// configured plus the canary (reconnects are allowed here).
		_, peak, connects, _ := p.stats()
		if peak > 8+canaryTunnels || connects < 8 {
			t.Errorf("proxy peak %d (max %d), connects %d (want >= 8)", peak, 8+canaryTunnels, connects)
		}
		progress := out.String()
		for _, w := range []string{"--- step 1/2: ramping 2 new clients (0 -> 2, 4 tunnels)", "--- step 2/2: measuring 4 clients", "step 1/2 ", "step 2/2 "} {
			if !strings.Contains(progress, w) {
				t.Errorf("progress output lacks %q:\n%s", w, progress)
			}
		}
		steps := map[int]bool{}
		for _, tp := range rep.Timeline {
			steps[tp.Step] = true
		}
		if !steps[1] || !steps[2] || steps[0] {
			t.Errorf("timeline steps %v", steps)
		}
		text := renderText(rep)
		if !strings.Contains(text, "stepped load (measurement windows only") || strings.Count(text, "\n     1        2        4") != 1 || strings.Count(text, "\n     2        4        8") != 1 {
			t.Errorf("step table:\n%s", text)
		}
		b, _ := json.Marshal(rep)
		for _, w := range []string{`"steps":[{"step":1,"clients":2,"new_clients":2,"tunnels":4`, `{"step":2,"clients":4,"new_clients":2,"tunnels":8`,
			`{"name":"clients","value":4,"source":"steps"}`, `{"name":"steps","value":"2,4","source":"flag"}`} {
			if !bytes.Contains(b, []byte(w)) {
				t.Errorf("JSON lacks %s", w)
			}
		}
		p.waitLive(t, 0, 2*time.Second)
	})

	t.Run("normal run JSON has no step fields", func(t *testing.T) {
		rep := synthReport(t, 1, 2*time.Minute, healthy)
		b, _ := json.Marshal(rep)
		if bytes.Contains(b, []byte(`"steps":[`)) || bytes.Contains(b, []byte(`"step":`)) || rep.Steps != nil {
			t.Fatal("normal run carries stepped-load fields")
		}
		if rep.Workload.StartupSeconds != 30 || rep.Workload.SteadySecondsPlanned != 120 || rep.Workload.RampSeconds != 25 {
			t.Fatalf("planned times changed: %+v", rep.Workload)
		}
	})
}
