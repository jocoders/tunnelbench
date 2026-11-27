package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// holdFileServer serves /file.bin (Range-capable) and counts every body
// byte it writes, so a test can prove nothing beyond probe bytes was read.
// idle > 0 makes the server close connections idle for that long.
func holdFileServer(t *testing.T, idle time.Duration) (*httptest.Server, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	data := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	var written, requests atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.ServeContent(countingWriter{w, &written}, r, "file.bin", time.Time{}, bytes.NewReader(data))
	}))
	if idle > 0 {
		srv.Config.IdleTimeout, srv.Config.ReadHeaderTimeout = idle, idle
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &written, &requests
}

type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n.Add(int64(n))
	return n, err
}

func holdRun(t *testing.T, p *testProxy, url string, args ...string) *Report {
	t.Helper()
	cfg, set, err := parseFlagsSet(append([]string{"--workload", "hold", "--progress-interval", "400ms"}, args...), io.Discard)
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
	withCanary(time.Hour, 2*time.Second)(r) // one canary probe at steady start, then none
	return r.Run(context.Background(), nil)
}

func TestHoldWorkload(t *testing.T) {
	t.Run("short hold run: idle tunnels, probes only", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		srv, written, requests := holdFileServer(t, 0)
		rep := holdRun(t, p, srv.URL+"/file.bin", "--clients", "2", "--connections-per-client", "3",
			"--startup", "600ms", "--duration", "2s", "--hold-probe-interval", "300ms")

		h := rep.Hold
		if h == nil || rep.Run.Workload != workloadHold || rep.Workload.Kind != workloadHold {
			t.Fatalf("hold section %v, run.workload %q", h, rep.Run.Workload)
		}
		if rep.Status != statusPass {
			t.Fatalf("status %s: %v", rep.Status, rep.Reasons)
		}
		// Live tunnels: all 6 up the whole steady state, never more.
		if rep.Steady.LiveTunnelsMin != 6 || h.Steady.LiveTunnelsMin != 6 || h.Steady.LiveTunnelsMax != 6 || h.Steady.LiveTunnelsAvg != 6 {
			t.Errorf("live tunnels steady %+v / hold %+v", rep.Steady.LiveTunnelsMin, h.Steady)
		}
		canary := int(rep.Canary.Attempted)
		if _, peak, connects, _ := p.stats(); peak > 6+canaryTunnels || connects != 6+canary {
			t.Errorf("proxy peak %d connects %d, want 6 workload tunnels opened once + %d canary", peak, connects, canary)
		}
		// Probes recorded: about 2 s / 300 ms per tunnel, all successful, latency measured.
		if h.Steady.Probes < 6*4 || h.Steady.ProbeFailures != 0 || h.Steady.ProbeLatencyMs.N != int(h.Steady.Probes) || h.Steady.ProbeLatencyMs.P95 <= 0 {
			t.Errorf("steady probes %+v", h.Steady)
		}
		// No file body beyond the probe bytes: 1 byte per probe, server side too
		// (the canary's own Range GETs are accounted separately).
		probes := h.Startup.Probes + h.Steady.Probes
		body := h.Startup.ProbeBodyBytes + h.Steady.ProbeBodyBytes
		if body != probes || written.Load() != body+rep.Canary.PayloadBytes || requests.Load() != probes+int64(canary) {
			t.Errorf("probe body %d bytes for %d probes; server wrote %d bytes for %d requests (canary %d bytes, %d probes)",
				body, probes, written.Load(), requests.Load(), rep.Canary.PayloadBytes, canary)
		}
		if rep.Startup.PayloadBytes != 0 || rep.Steady.PayloadBytes != 0 {
			t.Errorf("payload counted in hold: %d / %d", rep.Startup.PayloadBytes, rep.Steady.PayloadBytes)
		}
		// Criteria: throughput not applicable; error rate counts the probes.
		c := rep.Criteria
		if c.ThroughputApplicable || c.WindowEvaluated || len(violations(rep, critAvgRate)) != 0 ||
			!strings.Contains(strings.Join(c.NotEvaluated, "\n"), "not applicable to the hold workload") {
			t.Errorf("criteria %+v", c)
		}
		if !c.ErrorRateEvaluated || c.ErrorRateErrors != 0 || c.ErrorRateProbes != h.Steady.Probes || c.ErrorRateUnits != h.Steady.Probes+6 {
			t.Errorf("error rate %+v", c)
		}
		if h.LifetimeDrops != 0 || h.IdleTimeout != nil {
			t.Errorf("lifetimes %d, hint %v", h.LifetimeDrops, h.IdleTimeout)
		}
		text := renderText(rep)
		for _, w := range []string{"hold workload (tunnels kept open; keep-alive probe Range: bytes=0-0", "NOT APPLICABLE (hold)",
			"tunnel lifetime at drop: no abnormal drops", "  workload    hold"} {
			if !strings.Contains(text, w) {
				t.Errorf("text lacks %q", w)
			}
		}
		b, _ := json.Marshal(rep)
		for _, w := range []string{`"workload":"hold"`, `"hold":{"probe_interval_seconds":0.3`, `"throughput_criteria_applicable":false`,
			`{"name":"mbps-per-client","value":3,"source":"not used"}`, `{"name":"hold-probe-interval","value":"300ms","source":"flag"}`} {
			if !bytes.Contains(b, []byte(w)) {
				t.Errorf("JSON lacks %s", w)
			}
		}
		p.waitLive(t, 0, 2*time.Second)
	})

	t.Run("server closes idle tunnels: idle-timeout hint", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		srv, written, _ := holdFileServer(t, 700*time.Millisecond)
		// Probes far apart: every tunnel sits idle until the server closes it.
		rep := holdRun(t, p, srv.URL+"/file.bin", "--clients", "2", "--connections-per-client", "3",
			"--startup", "500ms", "--duration", "3s", "--hold-probe-interval", "1h")
		h := rep.Hold
		if h == nil || h.IdleTimeout == nil {
			t.Fatalf("no idle-timeout hint; hold %+v", h)
		}
		hint := h.IdleTimeout
		if hint.Drops < holdIdleMinDrops || hint.ApproxSeconds < 0.6 || hint.ApproxSeconds > 0.8 ||
			!strings.HasPrefix(hint.Text, "possible idle timeout ≈ 0.") {
			t.Fatalf("hint %+v", hint)
		}
		errs := rep.Steady.Errors["hold_idle_closed"] + rep.Startup.Errors["hold_idle_closed"]
		if errs < int64(hint.Drops) || h.LifetimeDrops < hint.Drops || written.Load() != rep.Canary.PayloadBytes {
			t.Errorf("idle closes %d, lifetimes %d, server body bytes %d", errs, h.LifetimeDrops, written.Load())
		}
		var inBucket int
		for _, b := range h.LifetimeHistogram {
			if b.Label == "<1s" {
				inBucket = b.Count
			}
		}
		if inBucket != h.LifetimeDrops {
			t.Errorf("histogram %+v: all lifetimes should be < 1 s", h.LifetimeHistogram)
		}
		if !rep.Criteria.ErrorRateExceeded || rep.Status != statusFail {
			t.Errorf("status %s, criteria %+v", rep.Status, rep.Criteria)
		}
		if text := renderText(rep); !strings.Contains(text, hint.Text) || !strings.Contains(text, "tunnel lifetime at drop (") {
			t.Errorf("text lacks the hint or the lifetimes:\n%s", text)
		}
	})

	t.Run("idle-timeout signature rules", func(t *testing.T) {
		secs := func(v ...float64) []time.Duration {
			out := make([]time.Duration, len(v))
			for i, x := range v {
				out[i] = time.Duration(x * float64(time.Second))
			}
			return out
		}
		h := idleTimeoutHint(secs(893, 899, 900, 901, 905, 12, 3400))
		if h == nil || h.Drops != 5 || h.MinSeconds != 893 || h.MaxSeconds != 905 || h.Text != "possible idle timeout ≈ 899 s (5 tunnels dropped at 893–905 s)" {
			t.Fatalf("hint %+v", h)
		}
		if idleTimeoutHint(secs(893, 899, 900, 901)) != nil {
			t.Error("4 drops make a signature")
		}
		if idleTimeoutHint(secs(100, 200, 300, 400, 500, 600)) != nil {
			t.Error("spread lifetimes make a signature")
		}
		hist := lifetimeHistogram(secs(0.5, 5, 900, 4000))
		if hist[0].Count != 1 || hist[1].Count != 1 || hist[6].Count != 1 || hist[8].Count != 1 {
			t.Errorf("histogram %+v", hist)
		}
	})

	t.Run("selection", func(t *testing.T) {
		if cfg, err := parseFlags([]string{"--clients", "1"}, io.Discard); err != nil || cfg.Workload != workloadSlow {
			t.Fatalf("default workload %+v %v", cfg, err)
		}
		for name, args := range map[string][]string{
			"unknown workload":   {"--clients", "1", "--workload", "burst"},
			"interval with slow": {"--clients", "1", "--workload", "slow", "--hold-probe-interval", "5s"},
			"interval too short": {"--clients", "1", "--workload", "hold", "--hold-probe-interval", "50ms"},
		} {
			if _, err := parseFlags(args, io.Discard); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
		// Hold ignores the per-tunnel rate limit (no payload).
		if _, err := parseFlags([]string{"--clients", "1", "--connections-per-client", "1000", "--mbps-per-client", "0.001", "--workload", "hold"}, io.Discard); err != nil {
			t.Errorf("hold with a tiny rate: %v", err)
		}
		// Terminal: Workload right after Mode; piped input keeps five lines.
		var out bytes.Buffer
		pr := &prompter{in: bufioReader("proxy\nhold\n\ngw.example.net\n20000\nuser\npass\nhttp://203.0.113.10/f.bin\n"), out: &out, tty: true}
		// collect stops at the hidden password prompt (no real terminal in a
		// test); everything before it is what this checks.
		in, _ := pr.collect()
		wantOrder := "Mode [proxy/direct] (default proxy): Workload [slow/hold/throughput/rate] (default slow): Protocol [http/socks5] (default http): Proxy host: "
		if in.Workload != workloadHold || !strings.HasPrefix(out.String(), wantOrder) || !pr.asked[fieldWorkload] {
			t.Fatalf("workload %q, prompts %q", in.Workload, out.String())
		}
		out.Reset()
		pr = &prompter{in: bufioReader("gw.example.net\n20000\nuser\npass\nhttp://203.0.113.10/f.bin\n"), out: &out}
		if in, err := pr.collect(); err != nil || in.Workload != workloadSlow || strings.Contains(out.String(), "Workload") {
			t.Fatalf("piped: %q %+v %v", out.String(), in, err)
		}
		// Hold skips the Mbit/s question.
		cfg, set, _ := parseFlagsSet([]string{"--clients", "3", "--workload", "hold"}, io.Discard)
		out.Reset()
		pr = &prompter{in: bufioReader("\n\n\n\n"), out: &out, tty: true}
		if err := pr.collectWorkload(&cfg, set); err != nil || strings.Contains(out.String(), "Mbit/s") {
			t.Fatalf("hold questions %q %v", out.String(), err)
		}
	})
}

func bufioReader(s string) *bufio.Reader { return bufio.NewReader(strings.NewReader(s)) }
