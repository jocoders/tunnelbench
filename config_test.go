package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"io"
	"strings"
	"testing"
	"time"
)

func TestRateConversionUsesDecimalUnitsAndSplitsAcrossTunnels(t *testing.T) {
	cases := []struct {
		clients                    int
		tunnels                    int
		perClientBps, perTunnelBps float64
		totalMbps, totalBps        float64
	}{
		// 3 Mbit/s = 3,000,000 / 8 = 375,000 B/s; / 50 tunnels = 7,500 B/s.
		{30, 1500, 375000, 7500, 90, 11250000},
		{40, 2000, 375000, 7500, 120, 15000000},
		{50, 2500, 375000, 7500, 150, 18750000},
	}
	for _, tc := range cases {
		cfg := Config{Clients: tc.clients, ConnsPerClient: 50, MbpsPerClient: 3}
		if got := cfg.TotalTunnels(); got != tc.tunnels {
			t.Errorf("clients=%d tunnels=%d want %d", tc.clients, got, tc.tunnels)
		}
		if got := cfg.BytesPerSecPerClient(); got != tc.perClientBps {
			t.Errorf("per-client B/s=%v want %v", got, tc.perClientBps)
		}
		if got := cfg.BytesPerSecPerTunnel(); got != tc.perTunnelBps {
			t.Errorf("per-tunnel B/s=%v want %v (the 3 Mbit/s must not apply to every tunnel)", got, tc.perTunnelBps)
		}
		if got := cfg.TotalMbps(); got != tc.totalMbps {
			t.Errorf("total Mbit/s=%v want %v", got, tc.totalMbps)
		}
		if got := cfg.TotalBytesPerSec(); got != tc.totalBps {
			t.Errorf("total B/s=%v want %v", got, tc.totalBps)
		}
	}
}

func TestParseFlags(t *testing.T) {
	ok := []struct {
		args []string
		want Config
	}{
		{[]string{"--clients", "30"}, Config{Clients: 30, ConnsPerClient: 50, MbpsPerClient: 3, Duration: 20 * time.Minute, Startup: 30 * time.Second, ProgressInterval: 5 * time.Second, MaxErrorRate: defaultMaxErrorRate, GenMaxDropRatio: defaultGenMaxDropRatio, GenMaxPressures: defaultGenMaxPressures, StepRamp: defaultStepRamp, StepDuration: defaultStepDuration, KneeLatencyFactor: defaultKneeLatencyFactor, KneeLatencyFloor: defaultKneeLatencyFloor, StopAtKnee: true, Workload: workloadSlow, HoldProbeInterval: defaultHoldProbeInterval, MaxBytes: defaultMaxBytes, SaturationGain: defaultSaturationGain, RateBytes: defaultRateBytes, RateMaxInflight: defaultRateMaxInflight, GenMaxSchedLag: defaultGenMaxSchedLag, Repeat: 1, RepeatPause: defaultRepeatPause, RepeatMaxSpread: defaultRepeatMaxSpread}},
		{[]string{"--clients=50", "--connections-per-client", "10", "--mbps-per-client", "1.5", "--duration", "90s"},
			Config{Clients: 50, ConnsPerClient: 10, MbpsPerClient: 1.5, Duration: 90 * time.Second, Startup: 30 * time.Second, ProgressInterval: 5 * time.Second, MaxErrorRate: defaultMaxErrorRate, GenMaxDropRatio: defaultGenMaxDropRatio, GenMaxPressures: defaultGenMaxPressures, StepRamp: defaultStepRamp, StepDuration: defaultStepDuration, KneeLatencyFactor: defaultKneeLatencyFactor, KneeLatencyFloor: defaultKneeLatencyFloor, StopAtKnee: true, Workload: workloadSlow, HoldProbeInterval: defaultHoldProbeInterval, MaxBytes: defaultMaxBytes, SaturationGain: defaultSaturationGain, RateBytes: defaultRateBytes, RateMaxInflight: defaultRateMaxInflight, GenMaxSchedLag: defaultGenMaxSchedLag, Repeat: 1, RepeatPause: defaultRepeatPause, RepeatMaxSpread: defaultRepeatMaxSpread}},
	}
	for _, tc := range ok {
		got, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got != tc.want {
			t.Errorf("%v: got %+v want %+v", tc.args, got, tc.want)
		}
	}

	bad := map[string][]string{
		"missing clients":   {},
		"zero clients":      {"--clients", "0"},
		"negative clients":  {"--clients", "-5"},
		"malformed clients": {"--clients", "abc"},
		"fraction clients":  {"--clients", "1.5"},
		"zero conns":        {"--clients", "1", "--connections-per-client", "0"},
		"zero mbps":         {"--clients", "1", "--mbps-per-client", "0"},
		"negative mbps":     {"--clients", "1", "--mbps-per-client", "-3"},
		"NaN mbps":          {"--clients", "1", "--mbps-per-client", "NaN"},
		"Inf mbps":          {"--clients", "1", "--mbps-per-client", "Inf"},
		"zero duration":     {"--clients", "1", "--duration", "0"},
		"negative duration": {"--clients", "1", "--duration", "-5m"},
		"bad duration":      {"--clients", "1", "--duration", "20"},
		"unknown flag":      {"--clients", "1", "--password", "x"},
		"positional":        {"--clients", "1", "hunter2secret"},
	}
	for name, args := range bad {
		_, err := parseFlags(args, io.Discard)
		if err == nil {
			t.Errorf("%s: expected an error for %v", name, args)
			continue
		}
		if strings.Contains(err.Error(), "hunter2secret") || strings.Contains(err.Error(), "abc") {
			t.Errorf("%s: error echoes the offending value: %v", name, err)
		}
	}

	var out bytes.Buffer
	if _, err := parseFlags([]string{"-h"}, &out); !errors.Is(err, flag.ErrHelp) || !strings.Contains(out.String(), "--clients") {
		t.Errorf("-h: err=%v usage=%q", err, out.String())
	}
}

func TestPromptsReadFieldsInOrderAndKeepSpecialCharacters(t *testing.T) {
	input := strings.Join([]string{" gw.example.net ", "20000", testUser, testPass, "https://de.example.net:8443/proxy-bench/test-100MiB.bin?x=1#frag"}, "\n") + "\n"
	var out bytes.Buffer
	p := &prompter{in: bufio.NewReader(strings.NewReader(input)), out: &out}
	in, err := p.collect()
	if err != nil {
		t.Fatal(err)
	}
	if in.ProxyHost != "gw.example.net" || in.ProxyPort != 20000 || in.Username != testUser || in.Password != testPass {
		t.Fatalf("parsed %q %d %q %q", in.ProxyHost, in.ProxyPort, in.Username, in.Password)
	}
	if in.FileURL.Host != "de.example.net:8443" || in.FileURL.Fragment != "" || in.FileURL.RequestURI() != "/proxy-bench/test-100MiB.bin?x=1" {
		t.Fatalf("url parsed as %v", in.FileURL)
	}
	wantOrder := "Proxy host: Proxy port for the selected protocol: Proxy username: Proxy password (hidden): Test file URL: "
	if out.String() != wantOrder {
		t.Fatalf("prompt output %q, want %q", out.String(), wantOrder)
	}
	if strings.Contains(out.String(), testPass) {
		t.Fatal("password echoed by prompter")
	}
	if got := displayURL(in.FileURL); strings.Contains(got, "x=1") || strings.Contains(got, "frag") {
		t.Fatalf("display URL leaks query/fragment: %s", got)
	}
}

func TestPromptsRejectMalformedInput(t *testing.T) {
	valid := []string{"gw.example.net", "20000", "user", "pass", "http://203.0.113.10/f.bin"}
	bad := []struct {
		field int
		value string
	}{
		{0, ""}, {0, "http://gw.example.net"}, {0, "gw.example.net:20000"}, {0, "user@gw"},
		{1, "0"}, {1, "70000"}, {1, "abc"}, {1, ""},
		{2, ""}, {2, "us:er"},
		{3, ""},
		{4, "ftp://host/f"}, {4, "http://"}, {4, "http://u:secretpw@host/f"}, {4, "host/f.bin"}, {4, "http://host:99999/f"},
	}
	for _, tc := range bad {
		fields := append([]string(nil), valid...)
		fields[tc.field] = tc.value
		p := &prompter{in: bufio.NewReader(strings.NewReader(strings.Join(fields, "\n") + "\n")), out: io.Discard}
		_, err := p.collect()
		if err == nil {
			t.Errorf("field %d value %q accepted", tc.field, tc.value)
			continue
		}
		if strings.Contains(err.Error(), "secretpw") {
			t.Errorf("error echoes credentials: %v", err)
		}
	}
	// Input ending early is an error, not a hang or a partial run.
	p := &prompter{in: bufio.NewReader(strings.NewReader("gw\n20000\n")), out: io.Discard}
	if _, err := p.collect(); !errors.Is(err, errInputEnded) {
		t.Errorf("truncated input: %v", err)
	}
}

func TestRedactorRemovesEveryCredentialEncoding(t *testing.T) {
	red := newRedactor(testUser, testPass)
	var msg strings.Builder
	for _, s := range secretVariants() {
		msg.WriteString("x " + s + " y\n")
	}
	got := red.clean(msg.String())
	for _, s := range secretVariants() {
		if strings.Contains(got, s) {
			t.Errorf("secret variant %q survived: %q", s, got)
		}
	}
}
