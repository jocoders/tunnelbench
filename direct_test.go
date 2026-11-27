package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDirectControlRun(t *testing.T) {
	t.Run("questions: no proxy question in direct mode", func(t *testing.T) {
		// Terminal, no --direct: Mode, then Workload (Enter = slow), then only
		// the file URL; no proxy question.
		cfg, set, err := parseFlagsSet([]string{"--clients", "3"}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		p := &prompter{in: bufio.NewReader(strings.NewReader("direct\n\nhttp://203.0.113.10:8080/f.bin\n\n\n\n\n\n")), out: &out, tty: true}
		in, err := p.collect()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.collectWorkload(&cfg, set); err != nil {
			t.Fatal(err)
		}
		want := "Mode [proxy/direct] (default proxy): Workload [slow/hold/throughput/rate] (default slow): Test file URL: " +
			"Connections per client (default 50): Mbit/s per client (default 3): Steady-state duration (default 20m): " +
			"Startup period (default 30s): Max steady-state error rate (fraction) (default 0.005): "
		if out.String() != want {
			t.Fatalf("questions\n%q\nwant\n%q", out.String(), want)
		}
		for _, q := range []string{"Protocol", "Proxy host", "Proxy port", "username", "password"} {
			if strings.Contains(out.String(), q) {
				t.Errorf("direct mode asked %q", q)
			}
		}
		if in.Protocol != protoDirect || in.ProxyHost != "" || in.Username != "" || in.Password != "" || !p.asked[fieldDirect] ||
			in.Workload != workloadSlow || !p.asked[fieldWorkload] {
			t.Fatalf("inputs %+v asked %v", in, p.asked)
		}

		// --direct skips the Mode question, on a terminal and with piped input.
		// A terminal still gets the Workload question (no --workload); piped
		// input reads only the URL line.
		for _, tty := range []bool{true, false} {
			var out bytes.Buffer
			input, wantOut := "http://203.0.113.10/f.bin\nLEFTOVER\n", "Test file URL: "
			if tty {
				input, wantOut = "hold\n"+input, "Workload [slow/hold/throughput/rate] (default slow): Test file URL: "
			}
			p := &prompter{in: bufio.NewReader(strings.NewReader(input)), out: &out, tty: tty, directSet: true, direct: true}
			in, err := p.collect()
			if err != nil || in.Protocol != protoDirect || out.String() != wantOut {
				t.Fatalf("tty=%v --direct: %q %+v %v", tty, out.String(), in, err)
			}
			if rest, _ := io.ReadAll(p.in); string(rest) != "LEFTOVER\n" {
				t.Fatalf("tty=%v: read %q too much", tty, rest)
			}
			if wantWorkload := map[bool]string{true: workloadHold, false: workloadSlow}[tty]; in.Workload != wantWorkload {
				t.Fatalf("tty=%v: workload %q, want %q", tty, in.Workload, wantWorkload)
			}
			for _, q := range []string{"Mode", "Protocol", "Proxy host", "Proxy port", "username", "password"} {
				if strings.Contains(out.String(), q) {
					t.Errorf("tty=%v --direct asked %q", tty, q)
				}
			}
		}
		// Piped input without --direct: proxy mode, the five original lines, no Mode question.
		out.Reset()
		p = &prompter{in: bufio.NewReader(strings.NewReader("gw.example.net\n20000\nuser\npass\nhttp://203.0.113.10/f.bin\n")), out: &out}
		if in, err := p.collect(); err != nil || in.Protocol != protoHTTP || strings.Contains(out.String(), "Mode") {
			t.Fatalf("piped proxy mode: %q %+v %v", out.String(), in, err)
		}
		// Terminal, Enter at Mode: proxy (the default).
		if m, err := parseMode(""); err != nil || m != modeProxy {
			t.Fatalf("default mode %q %v", m, err)
		}
		if _, err := parseMode("socks5"); err == nil {
			t.Error("invalid mode accepted")
		}
		if _, err := parseFlags([]string{"--clients", "1", "--direct", "--protocol", "socks5"}, io.Discard); err == nil {
			t.Error("--direct with --protocol accepted")
		}
		if cfg, err := parseFlags([]string{"--clients", "1", "--direct"}, io.Discard); err != nil || !cfg.Direct {
			t.Fatalf("--direct: %+v %v", cfg, err)
		}
	})

	t.Run("opener: plain TCP, tunnel == tcp, TLS for https, dial categories", func(t *testing.T) {
		fs := newFileServer(t, 256<<10, true)
		u, _ := url.Parse(fs.url("/file.bin"))
		d, err := newDialer(Inputs{Protocol: protoDirect, FileURL: u}, fs.caFile)
		if err != nil {
			t.Fatal(err)
		}
		if !d.direct || d.proxyAddr != u.Host || d.authHeader != "" || d.socksAuth != nil || d.protocol() != protoDirect {
			t.Fatalf("dialer %+v", d)
		}
		conn, tm, err := d.Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if tm.tcp <= 0 || tm.tunnel != tm.tcp || tm.tls <= 0 {
			t.Fatalf("timings %+v: want tunnel == tcp and a TLS handshake", tm)
		}
		pf, err := preflight(context.Background(), d)
		if err != nil || pf.TLSVersion == "" || pf.BytesReceived == 0 || len(pf.ProxyAddresses) != 0 {
			t.Fatalf("https preflight %+v %v", pf, err)
		}
		// Nothing listening: a dial category, and the hint names the file server.
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		dead := ln.Addr().String()
		ln.Close()
		du, _ := url.Parse("http://" + dead + "/f.bin")
		dd, _ := newDialer(Inputs{Protocol: protoDirect, FileURL: du}, "")
		_, _, err = dd.Open(context.Background())
		var be *benchError
		if !errors.As(err, &be) || !strings.HasPrefix(be.Category, "dial_") {
			t.Fatalf("dead target: %v", err)
		}
		if _, err := preflight(context.Background(), dd); err == nil || !strings.Contains(err.Error(), "could not connect directly to the file server at "+dead) {
			t.Fatalf("preflight hint: %v", err)
		}
	})

	t.Run("short direct run passes and reports a control run", func(t *testing.T) {
		fs := newFileServer(t, 1<<20, false)
		u, _ := url.Parse(fs.url("/file.bin")) // tool-paced: no near-threshold server rate
		d, err := newDialer(Inputs{Protocol: protoDirect, FileURL: u}, "")
		if err != nil {
			t.Fatal(err)
		}
		pf, err := preflight(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		cfg, set, err := parseFlagsSet([]string{"--clients", "3", "--connections-per-client", "2", "--mbps-per-client", "0.16",
			"--startup", "500ms", "--duration", "2s", "--progress-interval", "500ms", "--direct"}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		var plan bytes.Buffer
		printSummary(&plan, cfg, d)
		if !strings.Contains(plan.String(), "direct to "+u.Host+", no proxy") || !strings.Contains(plan.String(), "CONTROL RUN (direct, no proxy)") {
			t.Fatalf("test plan:\n%s", plan.String())
		}
		before := fs.requests.Load()
		r := newRunner(cfg, d, io.Discard)
		r.kernel = newHealthyKernel()
		r.meta = &RunMeta{Labels: cfg.Labels, Flags: set, Asked: map[string]bool{}, Host: hostInfo(), Tool: toolInfo()}
		withCanary(300*time.Millisecond, 2*time.Second)(r)
		rep := r.Run(context.Background(), pf)

		if rep.Status != statusPass {
			t.Fatalf("status %s: %v", rep.Status, rep.Reasons)
		}
		if rep.Canary.Latency.ProxyConnect != nil {
			t.Errorf("direct run reports a proxy handshake latency: %+v", rep.Canary.Latency.ProxyConnect)
		}
		if fs.requests.Load()-before < 6 || rep.Canary.Succeeded == 0 || rep.Steady.LiveTunnelsMin != 6 {
			t.Fatalf("file server requests %d, canary ok %d, live min %d", fs.requests.Load()-before, rep.Canary.Succeeded, rep.Steady.LiveTunnelsMin)
		}
		c := rep.Criteria
		if !c.ErrorRateEvaluated || c.ErrorRateExceeded || !rep.GenHealth.Available || rep.GenHealth.Suspect {
			t.Fatalf("criteria %+v generator %+v", c, rep.GenHealth)
		}
		if rep.Run.Mode != modeDirect || rep.Target.Protocol != protoDirect || rep.Target.ProxyHost != "" || rep.Target.ProxyPort != 0 ||
			!strings.HasPrefix(rep.Target.ProxyProtocol, "direct to the file server") {
			t.Fatalf("run mode %q target %+v", rep.Run.Mode, rep.Target)
		}
		params := map[string]Param{}
		for _, p := range rep.Run.Parameters {
			params[p.Name] = p
		}
		if p := params["direct"]; p.Value != true || p.Source != sourceFlag {
			t.Errorf("direct param %+v", p)
		}
		if p := params["protocol"]; p.Value != protoDirect || p.Source != sourceFlag {
			t.Errorf("protocol param %+v", p)
		}
		if p := params["proxy_host"]; p.Value != "" || p.Source != sourceNotUsed {
			t.Errorf("proxy_host param %+v", p)
		}

		b, _ := json.Marshal(rep)
		for _, w := range []string{`"mode":"direct"`, `"protocol":"direct"`, `"proxy_host":""`, `"proxy_port":0`} {
			if !bytes.Contains(b, []byte(w)) {
				t.Errorf("JSON lacks %s", w)
			}
		}
		text := renderText(rep)
		lines := strings.SplitN(text, "\n", 3)
		if lines[1] != "CONTROL RUN (direct, no proxy) — compare with a proxy run of the same parameters" {
			t.Errorf("first lines %q", lines[:2])
		}
		for _, w := range []string{"proxy   none (direct control run to the file server)", "connection establishment (TCP only)",
			"proxy reply (none: direct)", "one fresh direct connection to the file server", "STATUS: PASS"} {
			if !strings.Contains(text, w) {
				t.Errorf("text lacks %q", w)
			}
		}
		jp, tp, err := writeReports(t.TempDir(), rep)
		if err != nil || !strings.HasSuffix(jp, "-3c-direct.json") || !strings.HasSuffix(tp, "-3c-direct.txt") {
			t.Fatalf("report names %s %s %v", jp, tp, err)
		}
	})
}
