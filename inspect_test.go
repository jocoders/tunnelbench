package main

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// copyTree copies testdata (keeping symlinks) so the test can make files
// unreadable without touching the repository.
func copyTree(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(target, to)
		case d.IsDir():
			return os.MkdirAll(to, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(to, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestInspectStatic(t *testing.T) {
	root := copyTree(t, filepath.Join("testdata", "inspect"))
	asRoot := os.Geteuid() == 0
	if !asRoot { // what a normal user cannot read on a real host
		for _, f := range []string{"proc/1234/root/proc/sys/net/ipv4/tcp_wmem", "proc/5678/limits"} {
			if err := os.Chmod(filepath.Join(root, f), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	labels := &LabelSet{}
	labels.add("exit=nl")
	at := time.Date(2026, 11, 27, 14, 30, 0, 0, time.UTC)
	s := collectStatic(staticOptions{Root: root, Role: "worker", Processes: []string{"gost"}, Labels: labels, PageSize: 4096, Now: at})

	t.Run("header and host", func(t *testing.T) {
		if s.SchemaVersion != 1 || s.Kind != "static" || s.Role != "worker" || s.Hostname != "worker-nl-1" || s.Timestamp != "2026-11-27T14:30:00Z" ||
			s.Labels["exit"] != "nl" || s.Tool.GoVersion == "" {
			t.Fatalf("header %+v", s.InspectHeader)
		}
		h := s.Host
		if h.Kernel.Value != "6.8.0-48-generic" || h.CPUs != 2 || h.CPUModel != "AMD EPYC 7B13 64-Core Processor" || h.MemTotalBytes != 4096000000 ||
			h.SwapTotalBytes != 0 || !h.CPUHypervisorFlag || h.HypervisorType.Status != readNotPresent || h.ProductName.Value != "KVM" ||
			h.Virtualization != "virtual machine likely: CPU reports a hypervisor, product KVM" {
			t.Fatalf("host %+v", h)
		}
	})

	t.Run("sysctl parsing and missing conntrack", func(t *testing.T) {
		if len(s.Sysctls) != len(staticSysctls) {
			t.Fatalf("%d sysctls", len(s.Sysctls))
		}
		want := map[string]string{"net.ipv4.tcp_mem": "93750\t125000\t375000", "net.ipv4.tcp_congestion_control": "bbr",
			"net.ipv4.ip_local_port_range": "32768\t60999", "net.core.somaxconn": "4096", "fs.nr_open": "1048576"}
		for name, v := range want {
			if r := s.sysctl(name); r.Status != readOK || r.Value != v || r.Meaning == "" {
				t.Errorf("%s = %+v, want %q", name, r, v)
			}
		}
		for _, name := range []string{"net.netfilter.nf_conntrack_max", "net.netfilter.nf_conntrack_tcp_timeout_established"} {
			if r := s.sysctl(name); r.Status != readNotPresent || r.Value != "" {
				t.Errorf("%s = %+v, want not present", name, r)
			}
		}
		if v := s.triple("net.ipv4.tcp_rmem"); len(v) != 3 || v[2] != 6291456 {
			t.Errorf("tcp_rmem %v", v)
		}
	})

	t.Run("interfaces", func(t *testing.T) {
		if len(s.Interfaces) != 2 {
			t.Fatalf("interfaces %+v", s.Interfaces)
		}
		eth, lo := s.Interfaces[0], s.Interfaces[1]
		if eth.Name != "eth0" || eth.SpeedMbps.Value != "10000" || eth.MTU.Value != "1500" || eth.RxQueues != 2 || eth.TxQueues != 2 || eth.TxQueueLen.Value != "1000" {
			t.Errorf("eth0 %+v", eth)
		}
		if lo.Name != "lo" || lo.SpeedMbps.Status != readUnknown || lo.MTU.Value != "65536" || lo.RxQueues != 1 {
			t.Errorf("lo %+v (speed -1 must be unknown)", lo)
		}
		only := collectStatic(staticOptions{Root: root, Role: "worker", Interfaces: []string{"eth0"}, PageSize: 4096, Now: at})
		if len(only.Interfaces) != 1 || only.Interfaces[0].Name != "eth0" {
			t.Errorf("--interface eth0: %+v", only.Interfaces)
		}
	})

	t.Run("processes: own netns, host netns, needs root", func(t *testing.T) {
		if len(s.Processes) != 2 {
			t.Fatalf("processes %+v (sshd must not match)", s.Processes)
		}
		own, host := s.Processes[0], s.Processes[1]
		if own.PID != 1234 || own.NetNS.Value != "own" || own.OpenFilesSoft.Value != "65536" || own.OpenFilesHard.Value != "1048576" ||
			own.Cgroup.Value != "/system.slice/docker-abc123.scope" || own.MemoryMax.Value != "1073741824" || own.CPUMax.Value != "200000 100000" {
			t.Fatalf("pid 1234 %+v", own)
		}
		if len(own.NetNSSysctls) != 3 || own.NetNSSysctls[0].Value != "4096\t87380\t2097152" || own.NetNSSysctls[2].Value != "131072" {
			t.Fatalf("own netns sysctls %+v", own.NetNSSysctls)
		}
		if host.PID != 5678 || host.NetNS.Value != "host" || len(host.NetNSSysctls) != 0 || host.MemoryMax.Status != readNotPresent {
			t.Fatalf("pid 5678 %+v", host)
		}
		if asRoot {
			t.Skip("running as root: the needs-root cases cannot be reproduced")
		}
		if own.NetNSSysctls[1].Status != readNeedsRoot || host.OpenFilesSoft.Status != readNeedsRoot || host.OpenFilesHard.Status != readNeedsRoot {
			t.Errorf("needs root: wmem %+v, limits %+v", own.NetNSSysctls[1], host.OpenFilesSoft)
		}
	})

	t.Run("IPVS", func(t *testing.T) {
		if !s.IPVS.Present || s.IPVS.VirtualServices != 2 {
			t.Errorf("ipvs %+v", s.IPVS)
		}
		empty := collectStatic(staticOptions{Root: t.TempDir(), Role: "exit", PageSize: 4096, Now: at})
		if empty.IPVS.Present || empty.IPVS.Status != "not present (IPVS not loaded)" || empty.Host.MemTotalBytes != -1 || len(empty.Interfaces) != 0 {
			t.Errorf("empty root %+v %+v", empty.IPVS, empty.Host)
		}
	})

	t.Run("hint numbers", func(t *testing.T) {
		hints := map[string][]string{}
		for _, h := range s.Hints {
			hints[h.ID] = append(hints[h.ID], h.Text)
		}
		want := map[string][]string{
			"tcp_mem":               {"TCP may use up to 1536 MB (38% of RAM); pressure (buffer trimming) starts at 512 MB — more than 25% of RAM can go to socket buffers (tcp_mem in 4096-byte pages)"},
			"tcp_rmem_wmem":         {"one connection may buffer up to 6144 KB received and 4096 KB to send; a proxied tunnel uses 2 sockets (client side and upstream), so one tunnel may buffer up to 20480 KB and 1000 tunnels could need up to 20972 MB in the worst case (tcp_mem max is 1536 MB)"},
			"ip_local_port_range":   {"28232 local ports (32768-60999) = at most 28232 concurrent outbound connections from one source IP to one destination IP:port"},
			"conntrack":             {"conntrack is not loaded: no connection-tracking limit"},
			"accept_backlog":        {"a listener can queue at most 4096 accepted and 1024 half-open connections in a burst (somaxconn, tcp_max_syn_backlog)"},
			"slow_start_after_idle": {"tcp_slow_start_after_idle = 1: long-lived connections that pause (idle tunnels, paced downloads) restart slow start and are slower right after the pause"},
			"interfaces":            {"eth0: 10000 Mbit/s, MTU 1500, 2 rx / 2 tx queues", "lo: speed unknown, MTU 65536, 1 rx / 1 tx queues"},
			"process_memory":        {"gost (pid 1234) container memory limit: 1074 MB (memory.max)", "gost (pid 5678) container memory: unlimited (no memory.max in its cgroup)"},
		}
		if !asRoot {
			want["process_open_files"] = []string{"gost (pid 1234) may open 65536 files = at most about 65536 sockets (hard limit 1048576)", "gost (pid 5678) open-files limit: needs root"}
		}
		for id, lines := range want {
			if strings.Join(hints[id], "\n") != strings.Join(lines, "\n") {
				t.Errorf("hint %s:\n got %q\nwant %q", id, hints[id], lines)
			}
		}
		// A conntrack value is explained with its number.
		os.MkdirAll(filepath.Join(root, "proc/sys/net/netfilter"), 0o755)
		os.WriteFile(filepath.Join(root, "proc/sys/net/netfilter/nf_conntrack_max"), []byte("262144\n"), 0o644)
		ct := collectStatic(staticOptions{Root: root, Role: "worker", PageSize: 4096, Now: at})
		if r := ct.sysctl("net.netfilter.nf_conntrack_max"); r.Value != "262144" {
			t.Errorf("conntrack %+v", r)
		}
		for _, h := range ct.Hints {
			if h.ID == "conntrack" && h.Text != "the connection tracker can track at most 262144 connections at once (beyond that new connections are dropped)" {
				t.Errorf("conntrack hint %q", h.Text)
			}
		}
	})

	t.Run("files and Markdown", func(t *testing.T) {
		dir := t.TempDir()
		jp, mp, err := writeStatic(dir, s, at)
		if err != nil || filepath.Base(jp) != "inspect-static-worker-worker-nl-1-20261127T143000Z.json" || filepath.Base(mp) != "inspect-static-worker-worker-nl-1-20261127T143000Z.md" {
			t.Fatalf("files %s %s %v", jp, mp, err)
		}
		b, _ := os.ReadFile(jp)
		var back StaticSnapshot
		if err := json.Unmarshal(b, &back); err != nil || back.SchemaVersion != 1 || back.Kind != "static" || back.Role != "worker" || back.Hostname != "worker-nl-1" {
			t.Fatalf("JSON %v %+v", err, back.InspectHeader)
		}
		md, _ := os.ReadFile(mp)
		for _, w := range []string{"# inspect static — worker-nl-1 (worker)", "## Host", "## Limits at a glance", "## Sysctls", "| name | value | meaning |",
			"| net.netfilter.nf_conntrack_max | _not present_ |", "## Interfaces", "| eth0 | 10000 | 1500 | 1000 | 2/2 |", "## Processes", "| gost | 1234 |", "## IPVS",
			"- present: 2 virtual services"} {
			if !strings.Contains(string(md), w) {
				t.Errorf("Markdown lacks %q", w)
			}
		}
	})

	t.Run("command line", func(t *testing.T) {
		if code := runInspect([]string{"static"}, io.Discard, io.Discard); code != exitUsage {
			t.Errorf("missing --role: exit %d", code)
		}
		if code := runInspect([]string{"static", "--role", "boss"}, io.Discard, io.Discard); code != exitUsage {
			t.Errorf("bad role: exit %d", code)
		}
		if code := runInspect([]string{"dynamic", "--role", "worker"}, io.Discard, io.Discard); code != exitUsage {
			t.Errorf("unimplemented subcommand: exit %d", code)
		}
		var errOut strings.Builder
		code := runInspect([]string{"static", "--role", "worker", "--root", root, "--results-dir", t.TempDir()}, io.Discard, &errOut)
		if runtime.GOOS == "linux" {
			if code != exitPass {
				t.Errorf("linux: exit %d: %s", code, errOut.String())
			}
		} else if code != exitUsage || !strings.Contains(errOut.String(), "works only on Linux") {
			t.Errorf("non-Linux: exit %d %q", code, errOut.String())
		}
	})
}
