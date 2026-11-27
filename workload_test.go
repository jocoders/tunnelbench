package main

import (
	"context"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runWorkload(t *testing.T, ctx context.Context, p *testProxy, fileURL string, cfg Config) *Report {
	return runWorkloadWith(t, ctx, p, fileURL, cfg, nil)
}

func runWorkloadWith(t *testing.T, ctx context.Context, p *testProxy, fileURL string, cfg Config, adjust func(*Runner)) *Report {
	t.Helper()
	d, err := newDialer(testInputs(t, p, fileURL, testUser, testPass), cfg.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProgressInterval == 0 {
		cfg.ProgressInterval = 500 * time.Millisecond
	}
	r := newRunner(cfg, d, io.Discard)
	r.kernel = newHealthyKernel() // never depend on this host's TCP counters or CPU
	if adjust != nil {
		adjust(r)
	}
	return r.Run(ctx, nil)
}

func TestWorkloadDetectsStalledTunnelsAndReplacesThem(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 1<<20, false)
	cfg := Config{Clients: 2, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 500 * time.Millisecond, Duration: 4 * time.Second}
	go func() {
		time.Sleep(1500 * time.Millisecond)
		p.Freeze() // existing tunnels stay open but deliver nothing
	}()
	rep := runWorkloadWith(t, context.Background(), p, fs.url("/slow.bin"), cfg, func(r *Runner) { r.stallTimeout = time.Second })

	st := rep.Steady
	if st.Errors["body_stall_timeout"] != 4 || st.Drops != 4 || st.Reconnects != 4 {
		t.Errorf("errors %v drops %d reconnects %d, want 4 stall timeouts replaced", st.Errors, st.Drops, st.Reconnects)
	}
	if _, peak, _, _ := p.stats(); peak > 4+canaryTunnels {
		t.Errorf("proxy peak %d, configured 4 + canary", peak)
	}
	if st.AchievedRatio >= 0.95 {
		t.Errorf("ratio %.3f: the stall should show up as a payload shortfall", st.AchievedRatio)
	}
}

// The verdict samples run on their own 1 s ticker: with a 1 h progress
// interval a short stall must still show up in the worst-window criterion.
func TestWorkloadWindowCriterionIndependentOfProgressInterval(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 1<<20, false)
	cfg := Config{Clients: 2, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 500 * time.Millisecond,
		Duration: 4 * time.Second, ProgressInterval: time.Hour}
	go func() {
		time.Sleep(1500 * time.Millisecond) // ~1 s into steady state
		p.Freeze()
	}()
	rep := runWorkloadWith(t, context.Background(), p, fs.url("/slow.bin"), cfg, func(r *Runner) {
		r.stallTimeout = 1500 * time.Millisecond
		r.window = time.Second
	})
	if len(rep.Timeline) > 2 {
		t.Fatalf("%d progress intervals: the 1 h progress interval fired", len(rep.Timeline))
	}
	if !rep.Criteria.WindowEvaluated || rep.Criteria.SamplingResolutionS != 1 {
		t.Fatalf("criteria %+v", rep.Criteria)
	}
	v := violations(rep, critWindowRate)
	if len(v) == 0 || rep.Status != statusFail {
		t.Fatalf("status %s, window violations %+v: the stall was not detected", rep.Status, v)
	}
	for _, x := range v {
		if at := deref(x.AtSteadyS); at < 0.5 || at > 2.5 {
			t.Errorf("worst window for customer %d starts at %.1f s, want around the freeze at ~1 s", x.Customer, at)
		}
	}
}

func TestWorkloadSustainsAggregateRateWithExactTunnelCount(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 10<<20, false)
	// 0.32 Mbit/s per customer = 40,000 B/s = 10,000 B/s per tunnel.
	cfg := Config{Clients: 3, ConnsPerClient: 4, MbpsPerClient: 0.32, Startup: time.Second, Duration: 4 * time.Second}
	rep := runWorkload(t, context.Background(), p, fs.url("/file.bin"), cfg)

	if rep.Status != statusPass {
		t.Fatalf("status %s: %v", rep.Status, rep.Reasons)
	}
	if r := rep.Steady.AchievedRatio; r < 0.9 || r > 1.1 {
		t.Errorf("aggregate ratio %.3f, want ~1.0 (%.3f Mbit/s of 0.96)", r, rep.Steady.AvgMbps)
	}
	for _, c := range rep.Steady.Customers {
		if c.AchievedRatio < 0.9 || c.AchievedRatio > 1.1 {
			t.Errorf("customer %d ratio %.3f, want ~1.0", c.ID, c.AchievedRatio)
		}
		if c.PeakLiveTunnels != 4 {
			t.Errorf("customer %d peak tunnels %d, want 4", c.ID, c.PeakLiveTunnels)
		}
	}
	_, peak, connects, _ := p.stats()
	if peak > 12+canaryTunnels || connects != 12+int(rep.Canary.Attempted) {
		t.Errorf("proxy saw peak %d / %d CONNECTs, want 12 workload (+%d canary)", peak, connects, rep.Canary.Attempted)
	}
	if rep.Steady.LiveTunnelsMin != 12 || rep.Tunnels.NeverEstablished != 0 || rep.Steady.Drops != 0 {
		t.Errorf("tunnel stability: min %d never %d drops %d", rep.Steady.LiveTunnelsMin, rep.Tunnels.NeverEstablished, rep.Steady.Drops)
	}
	if rep.Latency.TunnelEstablishment.All.N != 12 {
		t.Errorf("latency samples %d, want 12", rep.Latency.TunnelEstablishment.All.N)
	}
	p.waitLive(t, 0, 2*time.Second)
}

func TestWorkloadReusesTunnelAfterCompletedDownload(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 20000, false) // 2 s per download at 10,000 B/s
	cfg := Config{Clients: 2, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 500 * time.Millisecond, Duration: 3 * time.Second}
	rep := runWorkload(t, context.Background(), p, fs.url("/file.bin"), cfg)

	completed := rep.Startup.DownloadsCompleted + rep.Steady.DownloadsCompleted
	if completed < 4 {
		t.Errorf("completed downloads %d, want >= 4", completed)
	}
	if _, _, connects, _ := p.stats(); connects != 4+int(rep.Canary.Attempted) {
		t.Errorf("proxy saw %d CONNECTs, want 4 + %d canary (repeat downloads must reuse the tunnel)", connects, rep.Canary.Attempted)
	}
	if fs.requests.Load()-rep.Canary.Attempted < 8 {
		t.Errorf("file server saw %d requests, want >= 8", fs.requests.Load())
	}
	if rep.Status != statusPass {
		t.Errorf("status %s: %v", rep.Status, rep.Reasons)
	}
}

func TestWorkloadRecoversFromDisconnectsWithoutExceedingTunnelCount(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 1<<20, false)
	// 0.24 Mbit/s per customer over 3 tunnels = 10,000 B/s per tunnel.
	cfg := Config{Clients: 2, ConnsPerClient: 3, MbpsPerClient: 0.24, Startup: 500 * time.Millisecond, Duration: 4 * time.Second}
	go func() {
		time.Sleep(1500 * time.Millisecond) // ~1 s into steady state
		p.KillAll()
	}()
	rep := runWorkload(t, context.Background(), p, fs.url("/slow.bin"), cfg)

	st := rep.Steady
	if st.Drops != 6 || st.Reconnects != 6 {
		t.Errorf("drops %d reconnects %d, want 6 / 6", st.Drops, st.Reconnects)
	}
	if rep.Tunnels.RecoveryMs.N != 6 || rep.Tunnels.RecoveryMs.Max > 2000 {
		t.Errorf("recovery %+v, want 6 recoveries within the first backoff step", rep.Tunnels.RecoveryMs)
	}
	if rep.Tunnels.DownAtEnd != 0 || rep.Tunnels.MaxPeakPerCustomer > 3 {
		t.Errorf("down at end %d, peak per customer %d", rep.Tunnels.DownAtEnd, rep.Tunnels.MaxPeakPerCustomer)
	}
	if _, peak, _, _ := p.stats(); peak > 6+canaryTunnels {
		t.Errorf("proxy peak %d live tunnels, configured 6 + canary: replacements exceeded the limit", peak)
	}
	if st.MissingTunnelSeconds <= 0 || st.LiveTunnelsMin >= 6 && st.TunnelAvailabilityPct >= 100 {
		t.Errorf("outage not accounted: missing %.3f s, availability %.3f%%", st.MissingTunnelSeconds, st.TunnelAvailabilityPct)
	}
	if sumErrors(st.Errors) < 6 {
		t.Errorf("steady errors %v, want the 6 broken downloads recorded", st.Errors)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "6 tunnel drops") {
		t.Errorf("warnings do not surface the drops: %v", rep.Warnings)
	}
}

func TestWorkloadInterruptClosesAllTunnelsAndIsIncomplete(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 10<<20, false)
	baseline := runtime.NumGoroutine()
	cfg := Config{Clients: 2, ConnsPerClient: 5, MbpsPerClient: 0.4, Startup: 500 * time.Millisecond, Duration: time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(1200 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	rep := runWorkload(t, ctx, p, fs.url("/file.bin"), cfg)
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("Run took %s after a 1.2 s interrupt", took)
	}
	if rep.Status != statusIncomplete || !rep.Interrupted {
		t.Errorf("status %s interrupted=%v, want INCOMPLETE", rep.Status, rep.Interrupted)
	}
	if !rep.Generator.WorkersStoppedCleanly {
		t.Error("workers did not stop")
	}
	p.waitLive(t, 0, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline+5 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > baseline+5 {
		t.Errorf("goroutines %d after shutdown, baseline %d", n, baseline)
	}
}

func TestPreflight(t *testing.T) {
	plain := newFileServer(t, 1<<20, false)
	secure := newFileServer(t, 1<<20, true)

	t.Run("http ok", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		d, _ := newDialer(testInputs(t, p, plain.url("/file.bin"), testUser, testPass), "")
		info, err := preflight(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		if info.HTTPStatus != 206 || info.FileSizeBytes != 1<<20 || info.BytesReceived != preflightBytes || info.KeepAliveReuse != "yes" {
			t.Errorf("info %+v", info)
		}
	})
	t.Run("https ok with ca file", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		d, err := newDialer(testInputs(t, p, secure.url("/file.bin"), testUser, testPass), secure.caFile)
		if err != nil {
			t.Fatal(err)
		}
		info, err := preflight(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		if info.TLSVersion == "" || info.BytesReceived != preflightBytes {
			t.Errorf("info %+v", info)
		}
	})

	fails := []struct {
		name, url, pass, ca, want string
		proxyDown                 bool
	}{
		{name: "untrusted certificate is rejected", url: secure.url("/file.bin"), want: "tls_certificate_invalid"},
		{name: "wrong password", url: plain.url("/file.bin"), pass: "wrong-" + testPass, want: "proxy_auth_rejected_407"},
		{name: "redirect not followed", url: plain.url("/redirect"), want: "redirects are not followed"},
		{name: "compressed body rejected", url: plain.url("/gzip"), want: "compressed"},
		{name: "missing file", url: plain.url("/nope"), want: "404"},
		{name: "proxy down: no direct fallback", url: plain.url("/file.bin"), want: "dial_refused", proxyDown: true},
	}
	for _, tc := range fails {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestProxy(t, testUser, testPass)
			pass := testPass
			if tc.pass != "" {
				pass = tc.pass
			}
			in := testInputs(t, p, tc.url, testUser, pass)
			if tc.proxyDown {
				p.ln.Close()
			}
			before := plain.requests.Load() + secure.requests.Load()
			d, _ := newDialer(in, tc.ca)
			_, err := preflight(context.Background(), d)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			for _, s := range append(secretVariants(), pass) {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error leaks credential variant %q: %v", s, err)
				}
			}
			if (tc.proxyDown || strings.HasPrefix(tc.name, "wrong")) && plain.requests.Load()+secure.requests.Load() != before {
				t.Error("file server was contacted although the proxy step failed")
			}
		})
	}
}
