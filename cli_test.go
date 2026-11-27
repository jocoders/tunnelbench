package main

import (
	"bufio"
	"bytes"
	"io"
	"math"
	"strings"
	"testing"
	"time"
)

func TestMaxErrorRateFlagBounds(t *testing.T) {
	cases := map[string]bool{
		"0": true, "0.005": true, "0.5": true, "0.999999": true,
		"1": false, "1.0": false, "1.5": false, "-0": true, "-0.001": false,
		"NaN": false, "nan": false, "Inf": false, "+Inf": false, "-Inf": false, "1e309": false,
		"2,5": false, "abc": false,
	}
	for v, ok := range cases {
		_, err := parseFlags([]string{"--clients", "1", "--max-error-rate", v}, io.Discard)
		if (err == nil) != ok {
			t.Errorf("--max-error-rate %s: err=%v, want ok=%v", v, err, ok)
		}
		if err != nil && v != "0" && strings.Contains(err.Error(), v) && len(v) > 2 {
			t.Errorf("--max-error-rate %s: error echoes the value: %v", v, err)
		}
	}
}

func TestFlagBoundsAndHugeValues(t *testing.T) {
	bad := map[string][]string{
		"clients above max":    {"--clients", "100001"},
		"conns above max":      {"--clients", "1", "--connections-per-client", "100001"},
		"mbps above max":       {"--clients", "1", "--mbps-per-client", "100001"},
		"mbps NaN":             {"--clients", "1", "--mbps-per-client", "NaN"},
		"mbps negative":        {"--clients", "1", "--mbps-per-client", "-3"},
		"mbps comma":           {"--clients", "1", "--mbps-per-client", "2,5"},
		"duration above max":   {"--clients", "1", "--duration", "169h"},
		"duration overflowing": {"--clients", "1", "--duration", "9999999999h"},
		"startup above max":    {"--clients", "1", "--startup", "61m"},
		"protocol unknown":     {"--clients", "1", "--protocol", "socks4"},
		"too many tunnels":     {"--clients", "100000", "--connections-per-client", "11"},
	}
	for name, args := range bad {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("%s: %v accepted", name, args)
		}
	}
	good := map[string][]string{
		"100000 x 10":      {"--clients", "100000", "--connections-per-client", "10"},
		"limits exactly":   {"--clients", "1", "--duration", "168h", "--startup", "1h"},
		"mbps decimal":     {"--clients", "1", "--mbps-per-client", "2.5"},
		"protocol upper":   {"--clients", "1", "--protocol", "SOCKS5"},
		"max error rate 0": {"--clients", "1", "--max-error-rate", "0"},
	}
	for name, args := range good {
		if _, err := parseFlags(args, io.Discard); err != nil {
			t.Errorf("%s: %v rejected: %v", name, args, err)
		}
	}
	// --clients 100000 alone is fine at parse time: connections per client
	// may still be answered interactively, so the tunnel cap waits.
	cfg, set, err := parseFlagsSet([]string{"--clients", "100000"}, io.Discard)
	if err != nil || !set[fieldClients] || set[fieldConns] || cfg.Clients != 100000 {
		t.Fatalf("parseFlagsSet --clients 100000: %+v %v %v", cfg, set, err)
	}
	// ... but once all three cross-field flags are given, it is checked now.
	if _, _, err := parseFlagsSet([]string{"--clients", "100000", "--connections-per-client", "50", "--mbps-per-client", "3"}, io.Discard); err == nil {
		t.Error("5,000,000 tunnels from flags accepted")
	}
	// A missing --clients is not an error before the questions.
	if _, _, err := parseFlagsSet(nil, io.Discard); err != nil {
		t.Errorf("no flags: %v", err)
	}
}

func TestRampSpreadCannotOverflow(t *testing.T) {
	for _, d := range []time.Duration{30 * time.Second, maxStartup, math.MaxInt64, math.MaxInt64 - 1, 7, 1} {
		got := Config{Startup: d}.rampSpread()
		lo, hi := float64(d)*5/6-1, float64(d)*5/6+1
		if got < 0 || float64(got) < lo || float64(got) > hi {
			t.Errorf("rampSpread(%d) = %d, want about %.0f", d, got, float64(d)*5/6)
		}
	}
	if got := (Config{Startup: 30 * time.Second}).rampSpread(); got != 25*time.Second {
		t.Errorf("default spread %s, want 25s", got)
	}
}

// ttyPrompter answers questions from lines as if typed on a terminal (no
// secret prompts are involved in the workload questions).
func ttyPrompter(lines ...string) (*prompter, *bytes.Buffer) {
	var out bytes.Buffer
	in := strings.Join(lines, "\n")
	if len(lines) > 0 {
		in += "\n"
	}
	return &prompter{in: bufio.NewReader(strings.NewReader(in)), out: &out, tty: true}, &out
}

func defaultCfg(t *testing.T, args ...string) (Config, map[string]bool) {
	t.Helper()
	cfg, set, err := parseFlagsSet(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, set
}

func TestWorkloadQuestionsOrderDefaultsAndSkips(t *testing.T) {
	cfg, set := defaultCfg(t)
	p, out := ttyPrompter("30", "", "2.5", "", "", "")
	if err := p.collectWorkload(&cfg, set); err != nil {
		t.Fatal(err)
	}
	want := "Virtual customers (clients): " +
		"Connections per client (default 50): " +
		"Mbit/s per client (default 3): " +
		"Steady-state duration (default 20m): " +
		"Startup period (default 30s): " +
		"Max steady-state error rate (fraction) (default 0.005): "
	if out.String() != want {
		t.Fatalf("questions\n%q\nwant\n%q", out.String(), want)
	}
	if cfg.Clients != 30 || cfg.ConnsPerClient != 50 || cfg.MbpsPerClient != 2.5 || cfg.Duration != 20*time.Minute ||
		cfg.Startup != 30*time.Second || cfg.MaxErrorRate != 0.005 || cfg.validate() != nil {
		t.Fatalf("config %+v", cfg)
	}

	// Flags skip their questions.
	cfg, set = defaultCfg(t, "--clients", "5", "--duration", "90s", "--max-error-rate", "0.01")
	p, out = ttyPrompter("", "", "")
	if err := p.collectWorkload(&cfg, set); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "Virtual customers") || strings.Contains(got, "duration") || strings.Contains(got, "error rate") ||
		strings.Count(got, "(default") != 3 {
		t.Fatalf("flag-given questions asked: %q", got)
	}
	if cfg.Clients != 5 || cfg.Duration != 90*time.Second || cfg.MaxErrorRate != 0.01 {
		t.Fatalf("flags overridden: %+v", cfg)
	}
}

// 100000 clients from the flag, then 10 connections answered: the tunnel
// cap is checked with the final values (exactly 1,000,000) and passes.
func TestWorkloadQuestionsCrossFieldCheckedAfterAllAnswers(t *testing.T) {
	cfg, set := defaultCfg(t, "--clients", "100000")
	p, _ := ttyPrompter("10", "", "", "", "")
	if err := p.collectWorkload(&cfg, set); err != nil {
		t.Fatalf("100000 x 10 rejected during questions: %v", err)
	}
	if cfg.TotalTunnels() != maxTotalTunnels || cfg.validate() != nil {
		t.Fatalf("final config %+v: %v", cfg, cfg.validate())
	}
	// Keeping the default 50 gives 5,000,000: accepted per field, rejected by
	// the final cross-field check (run by main before any connection).
	cfg, set = defaultCfg(t, "--clients", "100000")
	p, _ = ttyPrompter("", "", "", "", "")
	if err := p.collectWorkload(&cfg, set); err != nil {
		t.Fatal(err)
	}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "total tunnels") {
		t.Fatalf("5,000,000 tunnels: %v", err)
	}
}

func TestWorkloadQuestionsThreeAttemptsNoEcho(t *testing.T) {
	secrets := []string{"s3cr3t-value", "2,5", "-77"}
	cfg, set := defaultCfg(t)
	p, out := ttyPrompter(secrets...)
	err := p.collectWorkload(&cfg, set)
	if err == nil {
		t.Fatal("three invalid answers accepted")
	}
	if n := strings.Count(out.String(), "Virtual customers (clients): "); n != maxPromptAttempts {
		t.Errorf("asked %d times, want %d", n, maxPromptAttempts)
	}
	for _, s := range secrets {
		if strings.Contains(out.String(), s) || strings.Contains(err.Error(), s) {
			t.Errorf("entered value %q echoed: out=%q err=%v", s, out.String(), err)
		}
	}

	// Invalid then valid: re-asked, and the second answer is taken.
	answers := []struct {
		field  int // index of the question being retried
		bad    []string
		good   string
		verify func(Config) bool
	}{
		{1, []string{"0", "abc"}, "10", func(c Config) bool { return c.ConnsPerClient == 10 }},
		{2, []string{"2,5", "NaN"}, "2.5", func(c Config) bool { return c.MbpsPerClient == 2.5 }},
		{2, []string{"-1", "Inf"}, "0.5", func(c Config) bool { return c.MbpsPerClient == 0.5 }},
		{3, []string{"20", "169h"}, "1h30m", func(c Config) bool { return c.Duration == 90*time.Minute }},
		{3, []string{"9999999999h", "-5m"}, "168h", func(c Config) bool { return c.Duration == 168*time.Hour }},
		{4, []string{"2h", "0s"}, "45s", func(c Config) bool { return c.Startup == 45*time.Second }},
		{5, []string{"1", "NaN"}, "0.999", func(c Config) bool { return c.MaxErrorRate == 0.999 }},
		{5, []string{"-0.1", "Inf"}, "0", func(c Config) bool { return c.MaxErrorRate == 0 }},
		{0, []string{"100001", ""}, "7", func(c Config) bool { return c.Clients == 7 }},
	}
	for _, tc := range answers {
		lines := []string{"3", "", "", "", "", ""}
		seq := append(append(append([]string(nil), lines[:tc.field]...), tc.bad...), tc.good)
		seq = append(seq, lines[tc.field+1:]...)
		cfg, set := defaultCfg(t)
		p, out := ttyPrompter(seq...)
		if err := p.collectWorkload(&cfg, set); err != nil {
			t.Errorf("field %d %v then %q: %v", tc.field, tc.bad, tc.good, err)
			continue
		}
		if !tc.verify(cfg) {
			t.Errorf("field %d: answer %q not applied: %+v", tc.field, tc.good, cfg)
		}
		if n := strings.Count(out.String(), "invalid:"); n != len(tc.bad) {
			t.Errorf("field %d: %d invalid notices, want %d", tc.field, n, len(tc.bad))
		}
	}
}

// Piped input: exactly the five connection lines are read; no protocol or
// workload question is asked and nothing beyond line five is consumed.
func TestPipedInputIsExactlyFiveLines(t *testing.T) {
	five := strings.Join([]string{"gw.example.net", "20000", "user", "pass", "http://203.0.113.10/f.bin"}, "\n") + "\n"
	src := strings.NewReader(five + "EXTRA-LINE\n")
	var out bytes.Buffer
	p := &prompter{in: bufio.NewReader(src), out: &out}
	in, err := p.collect()
	if err != nil {
		t.Fatal(err)
	}
	cfg, set := defaultCfg(t, "--clients", "3")
	if err := p.collectWorkload(&cfg, set); err != nil {
		t.Fatal(err)
	}
	if in.Protocol != protoHTTP || in.ProxyHost != "gw.example.net" || in.FileURL.Host != "203.0.113.10" {
		t.Fatalf("inputs %+v", in)
	}
	want := "Proxy host: Proxy port for the selected protocol: Proxy username: Proxy password (hidden): Test file URL: "
	if out.String() != want {
		t.Fatalf("piped prompts %q, want %q", out.String(), want)
	}
	rest, _ := io.ReadAll(p.in)
	if string(rest) != "EXTRA-LINE\n" {
		t.Fatalf("read past line five; left %q", rest)
	}
	if cfg.Clients != 3 || cfg.ConnsPerClient != defaultConnsPerClient {
		t.Fatalf("piped config %+v", cfg)
	}
	// Without --clients, piped input still asks nothing and the final
	// validation rejects the run.
	cfg, set = defaultCfg(t)
	p = &prompter{in: bufio.NewReader(strings.NewReader("")), out: &out}
	if err := p.collectWorkload(&cfg, set); err != nil {
		t.Fatal(err)
	}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "--clients is required") {
		t.Fatalf("piped without --clients: %v", err)
	}
	// --protocol skips the protocol question even on a terminal-less run.
	p = &prompter{in: bufio.NewReader(strings.NewReader(five)), out: io.Discard, protocol: protoSOCKS5}
	in, err = p.collect()
	if err != nil || in.Protocol != protoSOCKS5 {
		t.Fatalf("--protocol socks5: %+v %v", in, err)
	}
}

func TestProtocolAnswers(t *testing.T) {
	for in, want := range map[string]string{"": protoHTTP, "http": protoHTTP, " HTTP ": protoHTTP, "socks5": protoSOCKS5, "SOCKS5": protoSOCKS5} {
		if got, err := parseProtocol(in); err != nil || got != want {
			t.Errorf("parseProtocol(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"socks4x", "https-q", "xsockz"} {
		if _, err := parseProtocol(in); err == nil || strings.Contains(err.Error(), in) {
			t.Errorf("parseProtocol(%q): %v", in, err)
		}
	}
}
