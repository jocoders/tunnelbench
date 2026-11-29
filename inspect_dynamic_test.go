package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var dynAt = time.Date(2026, 11, 27, 14, 30, 0, 0, time.UTC)

func writeFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// laterStat is a second /proc/stat sample: +100 user, +50 system, +300 idle,
// +20 steal = 470 jiffies, 170 busy.
const laterStat = "cpu  1100 0 550 8300 100 0 0 70 0 0\n"

func dynamicOf(t *testing.T, root string, at time.Time) *DynamicSnapshot {
	t.Helper()
	return collectDynamic(dynamicOptions{Root: root, Role: "worker", Processes: []string{"gost"}, Now: at, CPUSample: time.Second,
		Sleep: func(time.Duration) { writeFixture(t, root, "proc/stat", laterStat) }})
}

func TestInspectDynamic(t *testing.T) {
	root := copyTree(t, filepath.Join("testdata", "inspect"))
	s := dynamicOf(t, root, dynAt)
	if s.Kind != "dynamic" || s.SchemaVersion != 1 || s.Role != "worker" || s.Hostname != "worker-nl-1" || s.Timestamp != "2026-11-27T14:30:00Z" {
		t.Fatalf("header %+v", s.InspectHeader)
	}
	h := s.Host
	if h.CPUBusyPct != 36.17 || h.CPUStealPct != 4.255 || h.MemAvailableBytes != 2560000000 || h.SwapUsedBytes != 0 || h.LoadAvg.Value != "0.52 0.41 0.30" {
		t.Fatalf("host %+v", h)
	}
	c, g := s.TCP.Counters, s.TCP.Gauges
	if s.TCP.Status != readOK || c["TcpExt.TCPTimeouts"] != 41 || c["TcpExt.TCPRcvPruned"] != 7 || c["Tcp.RetransSegs"] != 55 || c["Tcp.InSegs"] != 900000 ||
		c["Tcp.EstabResets"] != 40 || c["softnet.dropped"] != 3 || c["softnet.time_squeeze"] != 5 || g["Tcp.CurrEstab"] != 2501 ||
		g["sockstat.inuse"] != 2503 || g["sockstat.tw"] != 4 || g["sockstat.mem"] != 31000 {
		t.Fatalf("host TCP %+v", s.TCP)
	}
	if s.Conntrack.Status != "not present (conntrack not loaded)" || s.IPVSConns.Status != readOK || s.IPVSConns.Value != 2 {
		t.Fatalf("conntrack %+v ipvs %+v", s.Conntrack, s.IPVSConns)
	}
	if len(s.Interfaces) != 2 || s.Interfaces[0].Name != "eth0" || s.Interfaces[0].Counters["rx_bytes"] != 9000000 || s.Interfaces[0].Counters["rx_dropped"] != 2 {
		t.Fatalf("interfaces %+v", s.Interfaces)
	}
	if len(s.Processes) != 2 {
		t.Fatalf("processes %+v", s.Processes)
	}
	own, host := s.Processes[0], s.Processes[1]
	if own.PID != 1234 || own.RSSBytes.Value != 524288000 || own.Threads.Value != 12 || own.OpenFDs.Value != 4 || own.MemoryCurrent.Value != 734003200 ||
		own.CgroupEvents.Status != readOK || own.CgroupEvents.Counters["oom_kill"] != 0 || own.NetNS.Value != "own" || own.NetNSCounters == nil ||
		own.NetNSCounters.Counters["TcpExt.TCPRcvQDrop"] != 100 || own.NetNSCounters.Gauges["sockstat.mem"] != 98000 {
		t.Fatalf("pid 1234 %+v %+v", own, own.NetNSCounters)
	}
	if host.PID != 5678 || host.NetNS.Value != "host" || host.NetNSCounters != nil || host.OpenFDs.Value != 2 || host.MemoryCurrent.Status != readNotPresent {
		t.Fatalf("pid 5678 %+v", host)
	}
	md := mdUnpad(renderDynamicMarkdown(s))
	for _, w := range []string{"# inspect dynamic — worker-nl-1 (worker)", "- CPU: 36.2% busy, 4.3% steal over 1 s", "| TcpExt.TCPTimeouts | 41 |",
		"| sockstat.mem (gauge) | 31000 |", "### gost (pid 1234)", "conntrack entries: (not present (conntrack not loaded)); IPVS connections: 2"} {
		if !strings.Contains(md, w) {
			t.Errorf("Markdown lacks %q", w)
		}
	}
	// Empty root: nothing readable, nothing fails.
	e := collectDynamic(dynamicOptions{Root: t.TempDir(), Role: "exit", Now: dynAt, Sleep: func(time.Duration) {}})
	if e.Host.CPUBusyPct != -1 || e.TCP.Status != readNotPresent || len(e.Interfaces) != 0 {
		t.Fatalf("empty root %+v %+v", e.Host, e.TCP)
	}
	if code := runInspect([]string{"dynamic"}, io.Discard, io.Discard); code != exitUsage {
		t.Errorf("dynamic without --role: exit %d", code)
	}
}

func TestInspectDiff(t *testing.T) {
	root := copyTree(t, filepath.Join("testdata", "inspect"))
	before := dynamicOf(t, root, dynAt)
	// Between the snapshots: the worker's netns drops packets for lack of TCP
	// memory, its cgroup OOM-kills a process, retransmits grow, a host
	// counter goes down (reset), and the second gost restarts as pid 6000.
	netstat := "TcpExt: TCPRcvPruned TCPOFODrop TCPTimeouts TCPMemoryPressures TCPMemoryPressuresChrono TCPRcvQDrop ListenOverflows ListenDrops\n" +
		"TcpExt: 0 3 %d %d 40 %d 0 0\n"
	writeFixture(t, root, "proc/1234/net/netstat", sprintf(netstat, 3, 4, 88728))
	writeFixture(t, root, "proc/net/netstat", sprintf(netstat, 5, 0, 0)) // TCPTimeouts 41 -> 5: reset
	writeFixture(t, root, "sys/fs/cgroup/system.slice/docker-abc123.scope/memory.events", "oom 1\noom_kill 1\n")
	writeFixture(t, root, "sys/fs/cgroup/system.slice/docker-abc123.scope/memory.current", "1073000000\n")
	writeFixture(t, root, "sys/class/net/eth0/statistics/rx_bytes", "19000000\n")
	snmp, _ := os.ReadFile(filepath.Join(root, "proc/net/snmp"))
	writeFixture(t, root, "proc/net/snmp", strings.Replace(string(snmp), " 900000 180000 55 ", " 950000 190000 80 ", 1))
	if err := os.Rename(filepath.Join(root, "proc/5678"), filepath.Join(root, "proc/6000")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "proc/stat", "cpu  1000 0 500 8000 100 0 0 50 0 0\n")
	after := dynamicOf(t, root, dynAt.Add(10*time.Minute))

	d, err := diffDynamic(before, after, dynAt.Add(11*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if d.Kind != "diff" || d.Seconds != 600 || d.Role != "worker" || d.Hostname != "worker-nl-1" {
		t.Fatalf("header %+v %v", d.InspectHeader, d.Seconds)
	}
	grew := strings.Join(d.WhatGrew, "\n")
	for _, w := range []string{
		"TCPRcvQDrop +88628 in netns of gost (pid 1234) — packets dropped for lack of TCP memory",
		"oom_kill +1 in gost cgroup — a process was killed by the memory limit",
		"oom +1 in gost cgroup — the cgroup reached its memory limit",
		"gost restarted: pid 5678 -> 6000 — the process was replaced during the test (crash, OOM kill or redeploy)",
		"TCPTimeouts reset in host (41 -> 5) — the counter restarted: reboot or process restart",
		"RetransSegs +25 in host — segments retransmitted",
		"TCPMemoryPressures +3 in netns of gost (pid 1234) — TCP entered memory pressure",
	} {
		if !strings.Contains(grew, w) {
			t.Errorf("what grew lacks %q\n%s", w, grew)
		}
	}
	for _, not := range []string{"InSegs", "OutSegs", "rx_bytes"} { // grew, but not problem counters
		if strings.Contains(grew, not) {
			t.Errorf("what grew lists %s", not)
		}
	}
	var reset, rx *CounterDelta
	for i := range d.Counters {
		switch c := &d.Counters[i]; {
		case c.Scope == "host" && c.Name == "TcpExt.TCPTimeouts":
			reset = c
		case c.Scope == "interface eth0" && c.Name == "rx_bytes":
			rx = c
		}
	}
	if reset == nil || !reset.Reset || reset.Delta != 0 || rx == nil || rx.Delta != 10000000 {
		t.Fatalf("reset %+v rx %+v", reset, rx)
	}
	statuses := map[string]string{}
	for _, p := range d.Processes {
		statuses[itoa(p.PIDBefore)+">"+itoa(p.PIDAfter)] = p.Status
	}
	if statuses["1234>1234"] != "same" || statuses["5678>6000"] != "restarted" || len(d.Processes) != 2 {
		t.Fatalf("processes %+v", d.Processes)
	}
	md := mdUnpad(renderDiffMarkdown(d))
	if i, j := strings.Index(md, "## What grew"), strings.Index(md, "## Counters"); i < 0 || j < i ||
		!strings.Contains(md, "| host | TcpExt.TCPTimeouts | 41 | 5 | reset |") || !strings.Contains(md, "| gost (pid 1234) | memory.current | 734.0 MB | 1.07 GB |") {
		t.Fatalf("Markdown:\n%s", md)
	}

	// Files and the command: same host and role only, dynamic only.
	dir := t.TempDir()
	save := func(name string, v any) string {
		b, _ := json.Marshal(v)
		p := filepath.Join(dir, name)
		os.WriteFile(p, b, 0o644)
		return p
	}
	bp, ap := save("before.json", before), save("after.json", after)
	if code := runInspect([]string{"diff", "--results-dir", dir, bp, ap}, io.Discard, io.Discard); code != exitPass {
		t.Fatalf("diff exit %d", code)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "inspect-diff-worker-worker-nl-1-*.md")); len(m) != 1 {
		t.Fatalf("diff files %v", m)
	}
	other := *after
	other.Hostname = "egress-1"
	var errOut strings.Builder
	if code := runInspect([]string{"diff", bp, save("other.json", &other)}, io.Discard, &errOut); code != exitUsage || !strings.Contains(errOut.String(), "different hosts or roles") {
		t.Errorf("different host: exit %d %q", code, errOut.String())
	}
	static := collectStatic(staticOptions{Root: root, Role: "worker", PageSize: 4096, Now: dynAt})
	errOut.Reset()
	if code := runInspect([]string{"diff", bp, save("static.json", static)}, io.Discard, &errOut); code != exitUsage || !strings.Contains(errOut.String(), `kind "static"`) {
		t.Errorf("static file: exit %d %q", code, errOut.String())
	}
}

func TestInspectEnvironmentAllowlist(t *testing.T) {
	root := copyTree(t, filepath.Join("testdata", "inspect"))
	s := collectStatic(staticOptions{Root: root, Role: "worker", Processes: []string{"gost"}, PageSize: 4096, Now: dynAt})
	own := s.Processes[0]
	want := []EnvVar{{"GOGC", "100"}, {"GOMAXPROCS", "2"}, {"GOMEMLIMIT", "900MiB"}, {"PROXY_MAX_CONNS_PER_USER", "500"}, {"PROXY_MAX_GLOBAL_CONNS", "20000"}}
	if own.EnvStatus != readOK || len(own.AppLimits) != len(want) {
		t.Fatalf("app limits %+v (%s)", own.AppLimits, own.EnvStatus)
	}
	for i := range want {
		if own.AppLimits[i] != want[i] {
			t.Errorf("app limit %d = %+v, want %+v", i, own.AppLimits[i], want[i])
		}
	}
	jb, _ := json.Marshal(s)
	md := renderStaticMarkdown(s)
	dyn := dynamicOf(t, root, dynAt)
	db, _ := json.Marshal(dyn)
	dmd := renderDynamicMarkdown(dyn)
	for _, secret := range []string{"hunter2SecretXYZ", "AKIAsuperSecretKey123", "pw-DbSecret9", "tok-SecretABC", "PROXY_PASSWORD", "AWS_SECRET_ACCESS_KEY",
		"DATABASE_URL", "API_TOKEN", "/usr/bin", "notAllowedBarePrefix", "notAllowedLookalike", "HOME="} {
		for where, out := range map[string]string{"static JSON": string(jb), "static Markdown": md, "dynamic JSON": string(db), "dynamic Markdown": dmd} {
			if strings.Contains(out, secret) {
				t.Errorf("%s contains %q", where, secret)
			}
		}
	}
	if !strings.Contains(md, "gost (pid 1234) application limits from the environment: GOGC=100 GOMAXPROCS=2 GOMEMLIMIT=900MiB PROXY_MAX_CONNS_PER_USER=500 PROXY_MAX_GLOBAL_CONNS=20000") ||
		!strings.Contains(md, "gost (pid 5678) application limits from the environment: GOMAXPROCS=1") {
		t.Errorf("Markdown app limits:\n%s", md)
	}
	if os.Geteuid() != 0 {
		os.Chmod(filepath.Join(root, "proc/1234/environ"), 0)
		if s := collectStatic(staticOptions{Root: root, Role: "worker", Processes: []string{"gost"}, PageSize: 4096, Now: dynAt}); s.Processes[0].EnvStatus != readNeedsRoot || len(s.Processes[0].AppLimits) != 0 {
			t.Errorf("unreadable environ %+v", s.Processes[0])
		}
	}
	// Per-tunnel worst case only for worker and exit.
	gen := collectStatic(staticOptions{Root: root, Role: "generator", PageSize: 4096, Now: dynAt})
	for _, h := range gen.Hints {
		if h.ID == "tcp_rmem_wmem" && h.Text != "one connection may buffer up to 6144 KB received and 4096 KB to send; 1000 slow connections could need up to 10486 MB in the worst case (tcp_mem max is 1536 MB)" {
			t.Errorf("generator hint %q", h.Text)
		}
	}
	ex := collectStatic(staticOptions{Root: root, Role: "exit", PageSize: 4096, Now: dynAt})
	for _, h := range ex.Hints {
		if h.ID == "tcp_rmem_wmem" && !strings.Contains(h.Text, "a proxied tunnel uses 2 sockets (client side and upstream), so one tunnel may buffer up to 20480 KB and 1000 tunnels could need up to 20972 MB") {
			t.Errorf("exit hint %q", h.Text)
		}
	}
}

func sprintf(format string, a ...any) string { return fmt.Sprintf(format, a...) }
