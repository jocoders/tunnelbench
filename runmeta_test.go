package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestRunMetadataLabelsAndRunObject(t *testing.T) {
	t.Run("labels: valid, ordered, flag only", func(t *testing.T) {
		cfg, err := parseFlags([]string{"--clients", "1",
			"--label", "worker=sha256:7ddd0f3e", "--label", "exit=nl", "--label", "note=after tcp tuning (rmem 4096)",
			"--label", "a.b_c-9=", "--label", strings.Repeat("k", 32) + "=" + strings.Repeat("ü", 200)}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		got := cfg.Labels.List
		if len(got) != 5 || got[0] != (Label{"worker", "sha256:7ddd0f3e"}) || got[1].Key != "exit" || got[2].Value != "after tcp tuning (rmem 4096)" || got[3].Value != "" {
			t.Fatalf("labels %+v", got)
		}
		if m := cfg.Labels.Map(); m["exit"] != "nl" || len(m) != 5 {
			t.Fatalf("map %v", m)
		}
		// No --label keeps Config comparable to a literal (nil set).
		if cfg, _ := parseFlags([]string{"--clients", "1"}, io.Discard); cfg.Labels != nil || len(cfg.Labels.Map()) != 0 {
			t.Fatalf("no labels: %+v", cfg.Labels)
		}
	})

	t.Run("labels: rejected without echoing the value", func(t *testing.T) {
		const secret = "Sup3rS3cretValue"
		many := []string{"--clients", "1"}
		for i := 0; i <= maxLabels; i++ {
			many = append(many, "--label", fmt.Sprintf("k%d=%s", i, secret))
		}
		bad := map[string][]string{
			"no equals":       {"--label", secret},
			"empty key":       {"--label", "=" + secret},
			"upper-case key":  {"--label", "Exit=" + secret},
			"space in key":    {"--label", "my key=" + secret},
			"33-char key":     {"--label", strings.Repeat("k", 33) + "=" + secret},
			"201-char value":  {"--label", "k=" + secret + strings.Repeat("x", 201-len(secret))},
			"newline":         {"--label", "k=" + secret + "\nsecond line"},
			"carriage return": {"--label", "k=" + secret + "\r"},
			"tab":             {"--label", "k=" + secret + "\tx"},
			"invalid UTF-8":   {"--label", "k=" + secret + "\xff"},
			"duplicate key":   {"--label", "k=1", "--label", "k=" + secret},
			"21 labels":       many[2:],
		}
		for name, args := range bad {
			_, err := parseFlags(append([]string{"--clients", "1"}, args...), io.Discard)
			if err == nil {
				t.Errorf("%s: accepted", name)
				continue
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error echoes the value: %v", name, err)
			}
		}
		var out strings.Builder
		parseFlags([]string{"-h"}, &out)
		if !strings.Contains(out.String(), "--label key=value") || !strings.Contains(out.String(), "never put credentials there") {
			t.Error("help text lacks --label or its credential warning")
		}
	})

	t.Run("run id, version and host parsing", func(t *testing.T) {
		at := time.Date(2026, 11, 27, 15, 30, 0, 0, time.FixedZone("CET", 3600))
		id := newRunID(at)
		if !regexp.MustCompile(`^20261127T143000Z-[0-9a-f]{6}$`).MatchString(id) || id == newRunID(at) {
			t.Fatalf("run id %q (must be UTC + 6 random hex, unique)", id)
		}
		ti := toolInfo()
		if ti.Version != "dev" || !strings.HasPrefix(ti.GoVersion, "go") {
			t.Fatalf("tool info %+v", ti)
		}
		dirty, clean := true, false
		if got := toolVersionLine(ToolInfo{Version: "v1.4.0", VCSRevision: "0123456789abcdef0123", VCSModified: &dirty, GoVersion: "go1.21.4"}); got != "v1.4.0 (commit 0123456789ab, dirty) go1.21.4" {
			t.Errorf("version line %q", got)
		}
		if got := toolVersionLine(ToolInfo{Version: "dev", VCSModified: &clean, GoVersion: "go1.21.4"}); got != "dev (commit unknown, clean) go1.21.4" {
			t.Errorf("version line %q", got)
		}
		cpuinfo := "processor\t: 0\nvendor_id\t: AuthenticAMD\nmodel name\t: AMD EPYC 7B13 64-Core Processor\nflags\t\t: fpu\n\nprocessor\t: 1\nmodel name\t: other\n"
		if got := parseCPUModel(cpuinfo); got != "AMD EPYC 7B13 64-Core Processor" {
			t.Errorf("cpu model %q", got)
		}
		if got := parseCPUModel("processor\t: 0\nBogoMIPS\t: 50.00\nModel\t\t: Raspberry Pi 4 Model B\n"); got != "Raspberry Pi 4 Model B" {
			t.Errorf("ARM cpu model %q", got)
		}
		if got := parseMemTotal("MemTotal:        2014412 kB\nMemFree:          112000 kB\n"); got != 2014412*1024 {
			t.Errorf("MemTotal %d", got)
		}
		if parseMemTotal("MemFree: 1 kB\n") != -1 || parseCPUModel("") != "" {
			t.Error("missing values must be unknown")
		}
		h := hostInfo() // this host: must never fail, whatever is available
		if h.OS == "" || h.Arch == "" || h.LogicalCPUs < 1 {
			t.Fatalf("host info %+v", h)
		}
	})

	t.Run("run object: every parameter with its source, no credentials", func(t *testing.T) {
		u, _ := url.Parse("https://files.example.net:8443/test-100MiB.bin?token=abc")
		d, err := newDialer(Inputs{Protocol: protoSOCKS5, ProxyHost: "gw.example.net", ProxyPort: 1080, Username: testUser, Password: testPass, FileURL: u}, "")
		if err != nil {
			t.Fatal(err)
		}
		cfg, set, err := parseFlagsSet([]string{"--clients", "30", "--duration", "90s", "--gen-max-pressures", "2", "--label", "exit=nl", "--label", "worker=sha256:7ddd"}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnsPerClient, cfg.MaxErrorRate = 10, 0.01 // as if answered at the prompts
		asked := map[string]bool{fieldProtocol: true, fieldConns: true, fieldMaxErrorRate: true}
		r := newRunner(cfg, d, io.Discard)
		r.kernel = newHealthyKernel()
		r.meta = &RunMeta{Labels: cfg.Labels, Flags: set, Asked: asked, Host: hostInfo(), Tool: toolInfo()}
		r.t0 = time.Date(2026, 11, 27, 14, 30, 0, 0, time.UTC)
		r.runID = newRunID(r.t0)
		r.tcpSysctls = r.kernel.tcpSysctls()
		run := r.runInfo(r.t0.Add(91 * time.Second))

		if run.ID != r.runID || run.StartedAt != "2026-11-27T14:30:00Z" || run.EndedAt != "2026-11-27T14:31:31Z" {
			t.Fatalf("identity %+v", run)
		}
		if run.Host.TCPSysctls.TCPMemPages[1] != 39068 {
			t.Errorf("host does not reuse the self-check sysctls: %+v", run.Host.TCPSysctls)
		}
		want := map[string]struct {
			v   string
			src string
		}{
			"direct": {"false", sourceDefault}, "protocol": {"socks5", sourcePrompt}, "proxy_host": {"gw.example.net", sourcePrompt}, "proxy_port": {"1080", sourcePrompt},
			"file_url": {"https://files.example.net:8443/test-100MiB.bin?QUERY-REDACTED", sourcePrompt},
			"clients":  {"30", sourceFlag}, "connections-per-client": {"10", sourcePrompt}, "mbps-per-client": {"3", sourceDefault},
			"duration": {"1m30s", sourceFlag}, "startup": {"30s", sourceDefault}, "progress-interval": {"5s", sourceDefault},
			"max-error-rate": {"0.01", sourcePrompt}, "gen-max-drop-ratio": {"0.0001", sourceDefault}, "gen-max-pressures": {"2", sourceFlag},
			"steps": {"", sourceNotUsed}, "step-ramp": {"30s", sourceNotUsed}, "step-duration": {"3m", sourceNotUsed},
			"workload": {"slow", sourceDefault}, "hold-probe-interval": {"30s", sourceNotUsed},
			"rate": {"0", sourceNotUsed}, "gen-max-sched-lag": {"50ms", sourceNotUsed},
			"repeat": {"1", sourceDefault}, "repeat-pause": {"1m", sourceNotUsed}, "repeat-max-spread": {"0.2", sourceNotUsed}, "rate-bytes": {"1024", sourceNotUsed}, "rate-max-inflight": {"10000", sourceNotUsed}, "max-p99": {"0s", sourceNotUsed},
			"max-bytes": {"10000000000", sourceNotUsed}, "min-mbps": {"0", sourceNotUsed}, "saturation-gain": {"0.1", sourceNotUsed},
			"knee-latency-factor": {"2", sourceNotUsed}, "knee-latency-floor": {"100ms", sourceNotUsed}, "stop-at-knee": {"true", sourceNotUsed},
			"results-dir": {"", sourceDefault}, "ca-file": {"", sourceDefault},
		}
		if len(run.Parameters) != len(want) {
			t.Errorf("%d parameters, want %d: %+v", len(run.Parameters), len(want), run.Parameters)
		}
		for _, p := range run.Parameters {
			w, ok := want[p.Name]
			if !ok || fmt.Sprint(p.Value) != w.v || p.Source != w.src {
				t.Errorf("parameter %s = %v [%s], want %v [%s]", p.Name, p.Value, p.Source, w.v, w.src)
			}
		}
		b, _ := json.Marshal(struct {
			Run RunInfo `json:"run"`
		}{run})
		for _, w := range []string{`"run":{"run_id":"2026112`, `"started_at":"2026-11-27T14:30:00Z"`, `"labels":{"exit":"nl","worker":"sha256:7ddd"}`,
			`"tool":{"version":"dev"`, `"generator_host":{"hostname":`, `"open_files_soft_limit":`, `"tcp_sysctls":{"tcp_mem_pages":[29301,39068,58602]`,
			`{"name":"clients","value":30,"source":"flag"}`} {
			if !strings.Contains(string(b), w) {
				t.Errorf("JSON lacks %s\n%s", w, b)
			}
		}
		assertNoSecrets(t, "run object", b)
		if strings.Contains(string(b), "token=abc") {
			t.Error("file URL query leaked")
		}

		var text strings.Builder
		renderRunInfo(func(f string, a ...any) { fmt.Fprintf(&text, f+"\n", a...) }, run)
		for _, w := range []string{"run info", "  run id      " + run.ID, "  tool        proxy-capacity dev (", "  labels      exit=nl  worker=sha256:7ddd",
			"parameters  direct=false[default]  protocol=socks5[prompt]", "clients=30[flag]", "mbps-per-client=3[default]", "  tcp sysctl  tcp_mem 29301 39068 58602 pages"} {
			if !strings.Contains(text.String(), w) {
				t.Errorf("run info lacks %q:\n%s", w, text.String())
			}
		}
		assertNoSecrets(t, "run info text", []byte(text.String()))
	})

	t.Run("report: run info below banner, run id in file names", func(t *testing.T) {
		rep := synthReport(t, 1, 2*time.Minute, healthy)
		if rep.Run.ID == "" || rep.Run.Parameters == nil || rep.Run.Labels == nil {
			t.Fatalf("report run object %+v", rep.Run)
		}
		rep.GenHealth.Suspect, rep.GenHealth.Reasons = true, []string{"test reason"}
		text := renderText(rep)
		banner, info, status := strings.Index(text, "GENERATOR SUSPECT"), strings.Index(text, "run info"), strings.Index(text, "STATUS:")
		if !(banner >= 0 && banner < info && info < status) {
			t.Fatalf("order banner %d, run info %d, status %d:\n%s", banner, info, status, text[:min(len(text), 1500)])
		}
		dir := t.TempDir()
		jp, tp, err := writeReports(dir, rep)
		if err != nil {
			t.Fatal(err)
		}
		wantBase := filepath.Join(dir, "proxy-capacity-"+rep.Run.ID+"-1c")
		if jp != wantBase+".json" || tp != wantBase+".txt" {
			t.Fatalf("report files %s %s, want %s.{json,txt}", jp, tp, wantBase)
		}
		b, _ := os.ReadFile(jp)
		var back Report
		if err := json.Unmarshal(b, &back); err != nil || back.Run.ID != rep.Run.ID || back.Status == "" || back.Tool != "proxy-capacity" {
			t.Fatalf("JSON round trip: %v %+v", err, back.Run)
		}
	})
}
