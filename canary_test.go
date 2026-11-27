package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func withCanary(interval, timeout time.Duration) func(*Runner) {
	return func(r *Runner) { r.canary.interval, r.canary.timeout = interval, timeout }
}

// Bulk downloads of a large file never finish within the run, so the
// workload alone produces no steady-state request latency. The canary must.
func TestCanaryMeasuresFreshRequestsDuringLongDownloads(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 1<<20, false) // ~100 s per download at 10,000 B/s
	cfg := Config{Clients: 2, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 500 * time.Millisecond, Duration: 3 * time.Second}
	// /file.bin is paced by the tool itself (1 MiB at 10,000 B/s outlasts the
	// run); /slow.bin's own send rate is only just above the target.
	rep := runWorkloadWith(t, context.Background(), p, fs.url("/file.bin"), cfg, withCanary(400*time.Millisecond, 2*time.Second))

	if rep.Status != statusPass {
		t.Fatalf("workload status %s: %v", rep.Status, rep.Reasons)
	}
	if rep.Steady.Requests != 0 || rep.Latency.FirstByte.Steady.N != 0 {
		t.Fatalf("workload made %d steady requests; this test needs downloads that outlast the run", rep.Steady.Requests)
	}
	c := rep.Canary
	if c.Succeeded < 5 || c.Failed != 0 || c.Skipped != 0 {
		t.Fatalf("canary %+v, want >= 5 successful probes", c)
	}
	if c.Latency.ResponseHeaders == nil || c.Latency.ResponseHeaders.N != int(c.Succeeded) ||
		c.Latency.TCPConnect == nil || c.Latency.ProxyConnect == nil || c.Latency.Total == nil {
		t.Errorf("canary latency not measured: %+v", c.Latency)
	}
	if c.Latency.TLSHandshake != nil {
		t.Error("TLS latency reported for an http:// target")
	}
	// The probe reads exactly 1 KiB (the Range-ignored case is covered below).
	if c.PayloadBytes != c.Succeeded*canaryBytes {
		t.Errorf("canary payload %d bytes for %d probes, want exactly %d each", c.PayloadBytes, c.Succeeded, canaryBytes)
	}
	// No contamination of workload counters.
	if rep.Steady.ConnectAttempts != 0 || rep.Steady.Establishments != 0 || sumErrors(rep.Steady.Errors) != 0 {
		t.Errorf("canary leaked into workload counters: attempts %d establishments %d errors %v",
			rep.Steady.ConnectAttempts, rep.Steady.Establishments, rep.Steady.Errors)
	}
	if rep.Tunnels.MaxPeakPerCustomer != 2 || rep.Steady.LiveTunnelsMax != 4 {
		t.Errorf("workload tunnel counts include the canary: peak/customer %d, live max %d", rep.Tunnels.MaxPeakPerCustomer, rep.Steady.LiveTunnelsMax)
	}
	if r := rep.Steady.AchievedRatio; r > 1.1 {
		t.Errorf("steady ratio %.3f: canary bytes counted as workload payload?", r)
	}
	_, peak, connects, _ := p.stats()
	if connects != 4+int(c.Attempted) || peak > 4+canaryTunnels {
		t.Errorf("proxy saw %d CONNECTs (want 4 + %d canary), peak %d (max %d)", connects, c.Attempted, peak, 4+canaryTunnels)
	}
	if !strings.Contains(renderText(rep), "latency canary (separate from the workload") {
		t.Error("text report lacks the canary section")
	}
	p.waitLive(t, 0, 2*time.Second)
}

func TestCanaryFailuresAreReportedSeparately(t *testing.T) {
	cfg := Config{Clients: 2, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 500 * time.Millisecond, Duration: 2500 * time.Millisecond}

	t.Run("error status", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		fs := newFileServer(t, 10<<20, false)
		fs.rangeStatus.Store(503)
		rep := runWorkloadWith(t, context.Background(), p, fs.url("/file.bin"), cfg, withCanary(300*time.Millisecond, 2*time.Second))
		c := rep.Canary
		if c.Failed < 4 || c.Succeeded != 0 || c.Errors["http_status_503"] != c.Failed {
			t.Fatalf("canary %+v", c)
		}
		if c.Latency.ResponseHeaders == nil || c.Latency.Total != nil {
			t.Errorf("failed probes: header latency should be measured, total should be null: %+v", c.Latency)
		}
		assertWorkloadUntouched(t, rep, "http_status_503")
	})

	t.Run("delayed probes time out and later ones are skipped, never queued", func(t *testing.T) {
		p := newTestProxy(t, testUser, testPass)
		fs := newFileServer(t, 10<<20, false)
		fs.rangeDelay.Store(int64(1500 * time.Millisecond))
		rep := runWorkloadWith(t, context.Background(), p, fs.url("/file.bin"), cfg, withCanary(250*time.Millisecond, 700*time.Millisecond))
		c := rep.Canary
		if c.Errors["probe_timeout"] < 2 || c.Succeeded != 0 || c.Skipped == 0 {
			t.Fatalf("canary %+v", c)
		}
		if c.Scheduled != c.Attempted+c.Skipped {
			t.Errorf("scheduled %d != attempted %d + skipped %d", c.Scheduled, c.Attempted, c.Skipped)
		}
		if !strings.Contains(c.ErrorSamples["probe_timeout"][0], "request -> response headers") {
			t.Errorf("timeout sample does not name the stage: %v", c.ErrorSamples)
		}
		if _, peak, _, _ := p.stats(); peak > 4+canaryTunnels {
			t.Errorf("proxy peak %d: more than one probe in flight", peak)
		}
		assertWorkloadUntouched(t, rep, "probe_timeout")
		if !strings.Contains(strings.Join(rep.Warnings, "\n"), "scheduled probes skipped") {
			t.Errorf("warnings lack skipped probes: %v", rep.Warnings)
		}
	})
}

func assertWorkloadUntouched(t *testing.T, rep *Report, canaryCat string) {
	t.Helper()
	if rep.Status != statusPass {
		t.Errorf("workload status %s (canary trouble must not change the verdict): %v", rep.Status, rep.Reasons)
	}
	if sumErrors(rep.Steady.Errors) != 0 || len(rep.ErrorSamples[canaryCat]) != 0 {
		t.Errorf("canary errors leaked into workload: %v", rep.Steady.Errors)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "latency canary:") {
		t.Errorf("warnings lack the canary diagnostic: %v", rep.Warnings)
	}
}

func TestCanaryProbeOutcomes(t *testing.T) {
	plain := newFileServer(t, 1<<20, false)
	secure := newFileServer(t, 1<<20, true)
	cases := []struct {
		name, url, pass, ca string
		proxyDown           bool
		wantCat             string // "" = success
		wantBytes           int64
	}{
		{name: "range honoured", url: plain.url("/file.bin"), wantBytes: canaryBytes},
		{name: "range ignored: bounded read", url: plain.url("/slow.bin"), wantBytes: canaryBytes},
		{name: "https with validated certificate", url: secure.url("/file.bin"), ca: secure.caFile, wantBytes: canaryBytes},
		{name: "untrusted certificate", url: secure.url("/file.bin"), wantCat: "tls_certificate_invalid"},
		{name: "redirect not followed", url: plain.url("/redirect"), wantCat: "http_redirect_302"},
		{name: "compressed payload", url: plain.url("/gzip"), wantCat: "http_compressed_response"},
		{name: "wrong password", url: plain.url("/file.bin"), pass: "x" + testPass, wantCat: "proxy_auth_rejected_407"},
		{name: "proxy down: no direct fallback", url: plain.url("/file.bin"), proxyDown: true, wantCat: "dial_refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestProxy(t, testUser, testPass)
			pass := testPass
			if tc.pass != "" {
				pass = tc.pass
			}
			d, err := newDialer(testInputs(t, p, tc.url, testUser, pass), tc.ca)
			if err != nil {
				t.Fatal(err)
			}
			if tc.proxyDown {
				p.ln.Close()
			}
			before := plain.requests.Load() + secure.requests.Load()
			c := newCanary(d)
			c.probe(context.Background())
			rep := c.report()

			if tc.wantCat == "" {
				if rep.Succeeded != 1 || rep.PayloadBytes != tc.wantBytes {
					t.Fatalf("report %+v", rep)
				}
				if strings.HasPrefix(tc.url, "https") && rep.Latency.TLSHandshake == nil {
					t.Error("TLS handshake latency not measured")
				}
			} else if rep.Failed != 1 || rep.Errors[tc.wantCat] != 1 {
				t.Fatalf("errors %v, want %s", rep.Errors, tc.wantCat)
			}
			if (tc.proxyDown || tc.pass != "") && plain.requests.Load()+secure.requests.Load() != before {
				t.Error("file server was contacted although the proxy step failed")
			}
			for _, samples := range rep.ErrorSamples {
				for _, s := range samples {
					for _, secret := range append(secretVariants(), pass) {
						if strings.Contains(s, secret) {
							t.Errorf("error sample leaks a credential variant: %q", s)
						}
					}
				}
			}
			p.waitLive(t, 0, 2*time.Second)
		})
	}
}

func TestCanaryStopClosesInFlightProbe(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 1<<20, false)
	fs.rangeDelay.Store(int64(time.Minute))
	d, err := newDialer(testInputs(t, p, fs.url("/file.bin"), testUser, testPass), "")
	if err != nil {
		t.Fatal(err)
	}
	c := newCanary(d)
	c.timeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.run(ctx); close(done) }()
	p.waitLive(t, 1, 2*time.Second)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("canary did not stop after cancellation")
	}
	p.waitLive(t, 0, 2*time.Second)
	if rep := c.report(); rep.AbortedAtStop != 1 || rep.Failed != 0 || rep.Succeeded != 0 {
		t.Errorf("report %+v, want one aborted probe and no failure", rep)
	}
}
