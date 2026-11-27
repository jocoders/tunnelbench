package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// selfCheckCfg carries the default --gen-max-* limits.
var selfCheckCfg = Config{GenMaxDropRatio: defaultGenMaxDropRatio, GenMaxPressures: defaultGenMaxPressures}

// Fixture texts in the exact layout of Linux /proc files (trimmed TcpExt
// and Tcp name lists; the parser must find the names wherever they sit).
func netstatFixture(rcvqDrop, pressures uint64) string {
	return "TcpExt: SyncookiesSent SyncookiesRecv TCPRcvPruned TCPOFODrop TCPTimeouts TCPMemoryPressures TCPRcvQDrop TCPOFOQueue\n" +
		fmt.Sprintf("TcpExt: 0 0 7 3 41 %d %d 1200\n", pressures, rcvqDrop) +
		"IpExt: InNoRoutes InTruncatedPkts InMcastPkts\n" +
		"IpExt: 0 0 12\n"
}

func snmpFixture(retrans, out, in uint64) string {
	return "Ip: Forwarding DefaultTTL InReceives\n" +
		"Ip: 2 64 987654\n" +
		"Tcp: RtoAlgorithm RtoMin RtoMax MaxConn ActiveOpens PassiveOpens AttemptFails EstabResets CurrEstab InSegs OutSegs RetransSegs InErrs OutRsts InCsumErrors\n" +
		fmt.Sprintf("Tcp: 1 200 120000 -1 2600 3 12 40 2501 %d %d %d 0 17 0\n", in, out, retrans) +
		"Udp: InDatagrams NoPorts\n" +
		"Udp: 10 0\n"
}

func sockstatFixture(mem int64) string {
	return "sockets: used 2650\n" +
		fmt.Sprintf("TCP: inuse 2503 orphan 0 tw 4 alloc 2510 mem %d\n", mem) +
		"UDP: inuse 3 mem 2\n" +
		"UDPLITE: inuse 0\n"
}

func TestGeneratorSelfCheckParsesProcAndAppliesSuspectRules(t *testing.T) {
	t.Run("parse", func(t *testing.T) {
		s, err := parseTCPSnapshot(netstatFixture(214000, 9), snmpFixture(55000, 180000, 900000), sockstatFixture(31000))
		if err != nil || !s.ok {
			t.Fatalf("parse: %v", err)
		}
		want := tcpCounters{RcvQDrop: 214000, MemoryPressures: 9, RcvPruned: 7, OFODrop: 3, Timeouts: 41, RetransSegs: 55000, OutSegs: 180000, InSegs: 900000}
		if s.counters != want || s.memPages != 31000 || s.inUse != 2503 {
			t.Fatalf("snapshot %+v mem %d inuse %d", s.counters, s.memPages, s.inUse)
		}
		// Missing sections, missing names and malformed values are errors
		// (the snapshot is then "not available", never a crash).
		for name, in := range map[string][3]string{
			"no TcpExt":      {"IpExt: a\nIpExt: 1\n", snmpFixture(1, 1, 1), sockstatFixture(1)},
			"no Tcp":         {netstatFixture(0, 0), "Ip: a\nIp: 1\n", sockstatFixture(1)},
			"missing name":   {"TcpExt: TCPRcvQDrop\nTcpExt: 5\n", snmpFixture(1, 1, 1), sockstatFixture(1)},
			"value mismatch": {"TcpExt: TCPRcvQDrop TCPOFODrop\nTcpExt: 5\n", snmpFixture(1, 1, 1), sockstatFixture(1)},
			"bad number":     {strings.Replace(netstatFixture(0, 0), " 41 ", " x ", 1), snmpFixture(1, 1, 1), sockstatFixture(1)},
			"no TCP mem":     {netstatFixture(0, 0), snmpFixture(1, 1, 1), "TCP: inuse 3 orphan 0\n"},
			"empty":          {"", "", ""},
		} {
			if s, err := parseTCPSnapshot(in[0], in[1], in[2]); err == nil || s.ok {
				t.Errorf("%s: accepted", name)
			}
		}
		if got := parseTriple("29301\t39068\t58602\n"); len(got) != 3 || got[1] != 39068 {
			t.Errorf("tcp_mem triple %v", got)
		}
		if parseTriple("4096 131072") != nil || parseTriple("a b c") != nil {
			t.Error("malformed triple accepted")
		}
		// Deltas never go negative (counter reset).
		if d := (tcpCounters{RcvQDrop: 5}).sub(tcpCounters{RcvQDrop: 9, OutSegs: 1}); d.RcvQDrop != 0 || d.OutSegs != 0 {
			t.Errorf("negative delta %+v", d)
		}
	})

	// Steady InSegs in these fixtures: 99000 - 9000 = 90000, so the default
	// drop-ratio limit 0.0001 allows up to 9 steady drops.
	mkWith := func(t *testing.T, cfg Config, steadyDrops, steadyPressures uint64, peakSteady int64, busy, steal float64) GeneratorHealth {
		t.Helper()
		start, _ := parseTCPSnapshot(netstatFixture(100, 1), snmpFixture(10, 1000, 2000), sockstatFixture(5000))
		steady, _ := parseTCPSnapshot(netstatFixture(150, 2), snmpFixture(20, 5000, 9000), sockstatFixture(20000))
		end, _ := parseTCPSnapshot(netstatFixture(150+steadyDrops, 2+steadyPressures), snmpFixture(320, 25000, 99000), sockstatFixture(21000))
		r := &Runner{cfg: cfg, tcpSysctls: TCPSysctls{TCPMemPages: parseTriple("29301 39068 58602")},
			tcpStart: start, tcpSteady: steady, tcpEnd: end, tcpPeakPages: max(peakSteady, 25000), tcpPeakPagesStdy: peakSteady}
		return r.generatorHealth(true, GeneratorReport{HostCPUBusyPctAvg: busy, StealPctAvg: steal})
	}
	mk := func(t *testing.T, steadyDrops, steadyPressures uint64, peakSteady int64, busy, steal float64) GeneratorHealth {
		t.Helper()
		return mkWith(t, selfCheckCfg, steadyDrops, steadyPressures, peakSteady, busy, steal)
	}

	t.Run("healthy generator", func(t *testing.T) {
		g := mk(t, 9, 0, 39067, 85, 10) // every value exactly at its limit: 9/90000 = 0.0001, not suspect
		if !g.Available || !g.Evaluated || g.Suspect || len(g.Reasons) != 0 || g.SteadyDropRatio != 0.0001 {
			t.Fatalf("healthy: %+v", g)
		}
		if g.Thresholds.DropRatioMax != 0.0001 || g.Thresholds.MemPressuresMax != 0 {
			t.Fatalf("thresholds %+v", g.Thresholds)
		}
		// Startup drops (50) and pressure (1) are reported but never count.
		if g.Startup.RcvQDrop != 50 || g.Startup.MemoryPressures != 1 || g.Steady.RcvQDrop != 9 ||
			g.Steady.RetransSegs != 300 || g.Steady.OutSegs != 20000 || g.Steady.InSegs != 90000 {
			t.Fatalf("deltas startup %+v steady %+v", g.Startup, g.Steady)
		}
		if g.TCPInUseAtEnd != 2503 || g.Thresholds.TCPMemPressurePgs != 39068 {
			t.Fatalf("inuse %d pressure %d", g.TCPInUseAtEnd, g.Thresholds.TCPMemPressurePgs)
		}
	})

	rules := []struct {
		name        string
		drops, pres uint64
		peak        int64
		busy, steal float64
		want        string
	}{
		{"receive-queue drop ratio", 10, 0, 1000, 10, 0, "kernel dropped 10 of 90000 received segments for lack of TCP memory during steady state: ratio 0.000111 above the limit 0.000100"},
		{"memory pressure", 0, 3, 1000, 10, 0, "entered TCP memory pressure 3 times during steady state, above the limit 0"},
		{"peak at pressure value", 0, 0, 39068, 10, 0, "TCP memory peaked at 39068 pages during steady state, at or above the net.ipv4.tcp_mem pressure value of 39068 pages"},
		{"host CPU busy", 0, 0, 1000, 85.1, 0, "host CPU was 85.1% busy"},
		{"CPU steal", 0, 0, 1000, 10, 10.5, "CPU steal was 10.5%"},
	}
	for _, rc := range rules {
		t.Run("suspect: "+rc.name, func(t *testing.T) {
			g := mk(t, rc.drops, rc.pres, rc.peak, rc.busy, rc.steal)
			if !g.Suspect || len(g.Reasons) != 1 || !strings.Contains(g.Reasons[0], rc.want) {
				t.Fatalf("reasons %q, want one containing %q", g.Reasons, rc.want)
			}
		})
	}
	t.Run("limits from the flags", func(t *testing.T) {
		loose := Config{GenMaxDropRatio: 0.01, GenMaxPressures: 5}
		if g := mkWith(t, loose, 900, 5, 1000, 10, 0); g.Suspect { // 900/90000 = 0.01, 5 pressures: at the limits
			t.Fatalf("at configured limits: %q", g.Reasons)
		}
		g := mkWith(t, loose, 901, 6, 1000, 10, 0)
		if len(g.Reasons) != 2 || !strings.Contains(g.Reasons[0], "above the limit 0.010000") || !strings.Contains(g.Reasons[1], "above the limit 5") {
			t.Fatalf("above configured limits: %q", g.Reasons)
		}
		strict := Config{GenMaxDropRatio: 0, GenMaxPressures: 0}
		if g := mkWith(t, strict, 1, 0, 1000, 10, 0); !g.Suspect {
			t.Fatal("ratio 0: a single drop must be suspect")
		}
		// Drops with no segments counted: ratio 1, always suspect.
		start, _ := parseTCPSnapshot(netstatFixture(0, 0), snmpFixture(0, 0, 500), sockstatFixture(1))
		end, _ := parseTCPSnapshot(netstatFixture(3, 0), snmpFixture(0, 0, 500), sockstatFixture(1))
		r := &Runner{cfg: selfCheckCfg, tcpStart: start, tcpSteady: start, tcpEnd: end, tcpPeakPages: 1, tcpPeakPagesStdy: 1}
		if g := r.generatorHealth(true, GeneratorReport{HostCPUBusyPctAvg: -1, StealPctAvg: -1}); g.SteadyDropRatio != 1 || !g.Suspect {
			t.Fatalf("drops without InSegs: %+v", g)
		}
		for v, ok := range map[string]bool{"0": true, "0.0001": true, "0.999": true, "1": false, "-0.1": false, "NaN": false, "Inf": false} {
			if _, err := parseFlags([]string{"--clients", "1", "--gen-max-drop-ratio", v}, io.Discard); (err == nil) != ok {
				t.Errorf("--gen-max-drop-ratio %s: %v", v, err)
			}
		}
		for v, ok := range map[string]bool{"0": true, "7": true, "-1": false, "1.5": false} {
			if _, err := parseFlags([]string{"--clients", "1", "--gen-max-pressures", v}, io.Discard); (err == nil) != ok {
				t.Errorf("--gen-max-pressures %s: %v", v, err)
			}
		}
		cfg, err := parseFlags([]string{"--clients", "1"}, io.Discard)
		if err != nil || cfg.GenMaxDropRatio != 0.0001 || cfg.GenMaxPressures != 0 {
			t.Fatalf("defaults %+v %v", cfg, err)
		}
	})

	t.Run("injected kernel probe", func(t *testing.T) {
		if _, ok := defaultKernel.(procKernel); !ok {
			t.Fatalf("default kernel probe is %T, want the real /proc reader", defaultKernel)
		}
		d := &Dialer{ep: Endpoint{ProxyHost: "gw.test", ProxyPort: 1, DisplayURL: "http://f.test/f"}, red: newRedactor("u", "p")}
		r := newRunner(Config{Clients: 1, ConnsPerClient: 1, MbpsPerClient: 0.08, Startup: time.Second, Duration: time.Second,
			ProgressInterval: time.Second, GenMaxDropRatio: defaultGenMaxDropRatio}, d, io.Discard)
		if _, ok := r.kernel.(procKernel); !ok {
			t.Fatalf("newRunner installed %T", r.kernel)
		}
		k := newHealthyKernel()
		r.kernel = k
		// What Run does at start, steady start and end, plus two CPU samples.
		r.tcpSysctls = r.kernel.tcpSysctls()
		r.tcpStart = r.kernel.tcpSnapshot()
		r.tcpSteady = r.kernel.tcpSnapshot()
		r.notePeak(r.kernel.tcpMemPages(), true)
		r.tcpEnd = r.kernel.tcpSnapshot()
		sys := newSysSampler(r.kernel.cpuStat)
		smp := sys.sample()
		if smp.SysBusyPct < 9.99 || smp.SysBusyPct > 10.01 || smp.StealPct != 0 {
			t.Fatalf("stub CPU sample %+v, want 10%% busy, 0 steal", smp)
		}
		g := r.generatorHealth(true, GeneratorReport{HostCPUBusyPctAvg: smp.SysBusyPct, StealPctAvg: smp.StealPct})
		if !g.Available || g.Suspect || g.Steady.InSegs == 0 || g.Steady.RcvQDrop != 0 || g.PeakTCPMemPagesSteady != 100 {
			t.Fatalf("healthy stub judged %+v", g)
		}
	})

	t.Run("all reasons listed", func(t *testing.T) {
		g := mk(t, 214000, 9, 41000, 97, 22)
		if len(g.Reasons) != 5 || g.SteadyDropRatio < 2.37 || g.SteadyDropRatio > 2.38 {
			t.Fatalf("%d reasons: %q", len(g.Reasons), g.Reasons)
		}
	})

	t.Run("not available", func(t *testing.T) {
		r := &Runner{cfg: selfCheckCfg, tcpPeakPages: -1, tcpPeakPagesStdy: -1} // zero snapshots: off Linux
		g := r.generatorHealth(true, GeneratorReport{HostCPUBusyPctAvg: -1, StealPctAvg: -1})
		if g.Available || g.UnavailableReason == "" || g.Suspect || g.PeakTCPMemPages != -1 || g.SteadyDropRatio != -1 {
			t.Fatalf("unavailable: %+v", g)
		}
		// CPU rules still apply when only the CPU figures exist.
		g = r.generatorHealth(true, GeneratorReport{HostCPUBusyPctAvg: 99, StealPctAvg: -1})
		if !g.Suspect || len(g.Reasons) != 1 {
			t.Fatalf("CPU rule without TCP counters: %+v", g)
		}
		// Steady state never reached: nothing evaluated.
		r2 := &Runner{cfg: selfCheckCfg, tcpStart: tcpSnapshot{ok: true}, tcpEnd: tcpSnapshot{ok: true}, tcpPeakPages: 10, tcpPeakPagesStdy: -1}
		g = r2.generatorHealth(false, GeneratorReport{HostCPUBusyPctAvg: 99})
		if g.Evaluated || g.Suspect {
			t.Fatalf("no steady state: %+v", g)
		}
	})

	t.Run("verdict, JSON and banner", func(t *testing.T) {
		rep := &Report{Status: statusPass, GenHealth: mk(t, 214000, 0, 1000, 10, 0)}
		applyGeneratorVerdict(rep)
		if rep.Status != statusInvalid || rep.GenHealth.StatusWithoutCheck != statusPass ||
			len(rep.Reasons) != 1 || !strings.HasPrefix(rep.Reasons[0], "generator SUSPECT (the proxy criteria alone gave PASS)") {
			t.Fatalf("status %s reasons %q", rep.Status, rep.Reasons)
		}
		inc := &Report{Status: statusIncomplete, Reasons: []string{"interrupted"}, GenHealth: mk(t, 5, 0, 1000, 10, 0)}
		applyGeneratorVerdict(inc)
		if inc.Status != statusIncomplete || len(inc.Reasons) != 1 {
			t.Fatalf("INCOMPLETE overridden: %s %q", inc.Status, inc.Reasons)
		}
		b, _ := json.Marshal(rep.GenHealth)
		for _, want := range []string{`"available":true`, `"suspect":true`, `"reasons":["kernel dropped 214000 of 90000`, `"steady":{"tcp_rcvq_drop":214000`,
			`"steady_rcvq_drop_ratio":2.37`, `"tcp_rcvq_drop_ratio_max":0.0001`, `"tcp_memory_pressures_max":0`,
			`"startup":{"tcp_rcvq_drop":50`, `"peak_tcp_mem_pages_steady":1000`, `"tcp_mem_pages":[29301,39068,58602]`,
			`"tcp_mem_pressure_pages":39068`, `"status_without_generator_check":"PASS"`} {
			if !strings.Contains(string(b), want) {
				t.Errorf("JSON lacks %s\n%s", want, b)
			}
		}
		text := renderText(rep)
		head := text[:strings.Index(text, "STATUS: INVALID")]
		for _, want := range []string{"GENERATOR SUSPECT — results may reflect the generator, not the proxy",
			"kernel dropped 214000 of 90000 received segments", "above the limit 0.000100", "hint: raise net.ipv4.tcp_mem"} {
			if !strings.Contains(head, want) {
				t.Errorf("banner above STATUS lacks %q:\n%s", want, head)
			}
		}
		if !strings.Contains(text, "generator self-check: SUSPECT") {
			t.Error("text lacks the self-check section")
		}
		if !strings.Contains(text, "steady receive-queue drop ratio 2.377778 (limit 0.000100); memory pressures 0 (limit 0)") {
			t.Errorf("text lacks the measured ratio and limits:\n%s", text)
		}
		ok := &Report{Status: statusFail, GenHealth: mk(t, 0, 0, 1000, 10, 0)}
		applyGeneratorVerdict(ok)
		if ok.Status != statusFail || strings.Contains(renderText(ok), "GENERATOR SUSPECT") {
			t.Fatalf("healthy generator changed the run: %s", ok.Status)
		}
	})
}
