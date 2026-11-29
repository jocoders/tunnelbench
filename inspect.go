package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// tunnelbench inspect: read-only snapshots of a server's capacity-relevant
// state. static (settings, once before a test series) is implemented here;
// dynamic (counters before/after each test) and diff follow. Every inspect
// file carries the same header so a later combined report can merge the
// generator's run report with the worker's and exit's snapshots.
//
// Rules: Linux only; never changes anything; no network; standard library
// only; works as a normal user (unreadable values are marked, never fatal);
// every reader takes a root path so tests can use a fake /proc and /sys.

const inspectSchemaVersion = 1

// Reading statuses.
const (
	readOK         = "ok"
	readNotPresent = "not present"
	readNeedsRoot  = "needs root"
	readUnreadable = "unreadable"
	readUnknown    = "unknown"
)

var inspectRoles = map[string]bool{"generator": true, "worker": true, "exit": true, "other": true}

// Reading is one value read from the host, with how the read went.
type Reading struct {
	Value  string `json:"value"`
	Status string `json:"status"`
}

func (r Reading) ok() bool { return r.Status == readOK }

// inspector reads below root ("/" on a real host).
type inspector struct {
	root string
	// netnsRead reads sysctls inside the network namespace of a process.
	netnsRead netnsReader
}

// netnsReader returns one reading per name, in order, as seen from inside the
// network namespace of pid. /proc/sys/net/* answers for the namespace of the
// READING thread, so the live reader joins the namespace (setns) instead of
// reading /proc/PID/root/proc/sys, which shows the host's values.
type netnsReader func(pid int, names []string) []SysctlReading

// newInspector: a nil reader means setns on the live host (root "/") and the
// fixture tree for any other root.
func newInspector(root string, read netnsReader) inspector {
	in := inspector{root: root, netnsRead: read}
	if in.netnsRead == nil {
		in.netnsRead = in.fileNetnsReader
		if root == "/" {
			in.netnsRead = setnsSysctls
		}
	}
	return in
}

// fileNetnsReader reads a fixture tree laid out as <root>/proc/PID/root/proc/sys/...
func (in inspector) fileNetnsReader(pid int, names []string) []SysctlReading {
	out := make([]SysctlReading, 0, len(names))
	for _, name := range names {
		r := in.read(fmt.Sprintf("/proc/%d/root", pid) + sysctlPath(name))
		out = append(out, SysctlReading{Name: name, Value: r.Value, Status: r.Status})
	}
	return out
}

// netnsStatusAll gives every name the same status (namespace not joinable).
func netnsStatusAll(names []string, status string) []SysctlReading {
	out := make([]SysctlReading, 0, len(names))
	for _, name := range names {
		out = append(out, SysctlReading{Name: name, Status: status})
	}
	return out
}

func (in inspector) path(p string) string {
	return filepath.Join(in.root, filepath.FromSlash(strings.TrimPrefix(p, "/")))
}

func classifyReadErr(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return readNotPresent
	case errors.Is(err, fs.ErrPermission):
		return readNeedsRoot
	}
	return readUnreadable
}

func (in inspector) read(p string) Reading {
	b, err := os.ReadFile(in.path(p))
	if err != nil {
		return Reading{Status: classifyReadErr(err)}
	}
	return Reading{Value: strings.TrimSpace(string(b)), Status: readOK}
}

func (in inspector) readlink(p string) Reading {
	v, err := os.Readlink(in.path(p))
	if err != nil {
		return Reading{Status: classifyReadErr(err)}
	}
	return Reading{Value: v, Status: readOK}
}

// ---- the one table of sysctls, their meaning and their hints ----

type sysctlDef struct {
	Name    string // dotted name; the /proc/sys path follows from it
	Meaning string
}

var staticSysctls = []sysctlDef{
	{"net.ipv4.tcp_mem", "host-wide TCP memory in pages: min, pressure (kernel starts trimming buffers), max (new data dropped)"},
	{"net.ipv4.tcp_rmem", "per-connection receive buffer bytes: min, default, max (autotuning grows up to max)"},
	{"net.ipv4.tcp_wmem", "per-connection send buffer bytes: min, default, max"},
	{"net.ipv4.tcp_notsent_lowat", "unsent bytes a socket may queue before it is not writable (4294967295 = no limit)"},
	{"net.ipv4.tcp_congestion_control", "TCP congestion control algorithm"},
	{"net.ipv4.tcp_slow_start_after_idle", "1 = a connection idle for one RTO restarts slow start (long-lived idle tunnels slow down)"},
	{"net.ipv4.tcp_tw_reuse", "reuse TIME_WAIT sockets for new outbound connections (0 off, 1 on, 2 loopback only)"},
	{"net.ipv4.tcp_fin_timeout", "seconds an orphaned connection stays in FIN-WAIT-2"},
	{"net.ipv4.tcp_max_syn_backlog", "half-open (SYN received) connections queued per listener"},
	{"net.ipv4.ip_local_port_range", "ephemeral source ports for outbound connections"},
	{"net.core.rmem_max", "max receive buffer an application may request with SO_RCVBUF"},
	{"net.core.wmem_max", "max send buffer an application may request with SO_SNDBUF"},
	{"net.core.somaxconn", "max accept queue per listening socket (caps listen backlog)"},
	{"net.core.netdev_max_backlog", "packets queued per CPU when the interface receives faster than the kernel processes"},
	{"net.core.default_qdisc", "default queueing discipline of new interfaces"},
	{"fs.file-max", "host-wide max open files"},
	{"fs.nr_open", "max open-files limit any single process may be given"},
	{"net.netfilter.nf_conntrack_max", "max connections the connection tracker can track (absent = conntrack not loaded)"},
	{"net.netfilter.nf_conntrack_tcp_timeout_established", "seconds an idle established connection stays tracked"},
}

// Sysctls also read inside a process's own network namespace.
var netnsSysctls = []string{
	"net.ipv4.tcp_rmem", "net.ipv4.tcp_wmem", "net.ipv4.tcp_notsent_lowat", "net.ipv4.tcp_slow_start_after_idle",
	"net.ipv4.ip_local_port_range", "net.ipv4.ip_local_reserved_ports", "net.ipv4.tcp_max_syn_backlog", "net.core.somaxconn",
}

func sysctlPath(name string) string { return "/proc/sys/" + strings.ReplaceAll(name, ".", "/") }

// Hint thresholds and wording, all in one place.
const (
	hintSlowConnections = 1000 // "rough worst-case TCP memory for N slow connections"
	hintTCPMemHighPct   = 25   // tcp_mem max above this % of RAM is worth a remark
	// hintSocketsPerTunnel: on a worker or exit, one proxied tunnel holds a
	// client-side and an upstream socket.
	hintSocketsPerTunnel = 2
)

type hintRule struct {
	ID      string
	Explain func(s *StaticSnapshot) []string // one line per finding; none = nothing to say
}

var staticHints = []hintRule{
	{"tcp_mem", func(s *StaticSnapshot) []string {
		v := s.triple("net.ipv4.tcp_mem")
		if v == nil {
			return nil
		}
		ps := float64(s.PageSizeBytes)
		pressure, maxMB := float64(v[1])*ps/1e6, float64(v[2])*ps/1e6
		line := fmt.Sprintf("TCP may use up to %.0f MB in total; pressure (buffer trimming) starts at %.0f MB", maxMB, pressure)
		if s.Host.MemTotalBytes > 0 {
			pct := maxMB * 1e6 / float64(s.Host.MemTotalBytes) * 100
			line = fmt.Sprintf("TCP may use up to %.0f MB (%.0f%% of RAM); pressure (buffer trimming) starts at %.0f MB", maxMB, pct, pressure)
			if pct > hintTCPMemHighPct {
				line += fmt.Sprintf(" — more than %d%% of RAM can go to socket buffers", hintTCPMemHighPct)
			}
		}
		return []string{line + fmt.Sprintf(" (tcp_mem in %d-byte pages)", s.PageSizeBytes)}
	}},
	{"tcp_rmem_wmem", func(s *StaticSnapshot) []string {
		r, w := s.triple("net.ipv4.tcp_rmem"), s.triple("net.ipv4.tcp_wmem")
		if r == nil || w == nil {
			return nil
		}
		worst := float64(hintSlowConnections) * float64(r[2]+w[2]) / 1e6
		line := fmt.Sprintf("one connection may buffer up to %d KB received and %d KB to send; %d slow connections could need up to %.0f MB in the worst case",
			r[2]/1024, w[2]/1024, hintSlowConnections, worst)
		if s.Role == "worker" || s.Role == "exit" {
			// A proxied tunnel holds two sockets: client side and upstream.
			perTunnel := hintSocketsPerTunnel * (r[2] + w[2])
			line = fmt.Sprintf("one connection may buffer up to %d KB received and %d KB to send; a proxied tunnel uses %d sockets (client side and upstream), so one tunnel may buffer up to %d KB and %d tunnels could need up to %.0f MB in the worst case",
				r[2]/1024, w[2]/1024, hintSocketsPerTunnel, perTunnel/1024, hintSlowConnections, float64(hintSlowConnections)*float64(perTunnel)/1e6)
		}
		if m := s.triple("net.ipv4.tcp_mem"); m != nil {
			line += fmt.Sprintf(" (tcp_mem max is %.0f MB)", float64(m[2])*float64(s.PageSizeBytes)/1e6)
		}
		return []string{line}
	}},
	{"ip_local_port_range", func(s *StaticSnapshot) []string {
		v := s.pair("net.ipv4.ip_local_port_range")
		if v == nil {
			return nil
		}
		return []string{fmt.Sprintf("%d local ports (%d-%d) = at most %d concurrent outbound connections from one source IP to one destination IP:port",
			v[1]-v[0]+1, v[0], v[1], v[1]-v[0]+1)}
	}},
	{"process_local_ports", func(s *StaticSnapshot) []string {
		var out []string
		for _, p := range s.Processes {
			if p.NetNS.Value != "own" || len(p.NetNSSysctls) == 0 {
				continue
			}
			rng, res := p.netnsSysctl("net.ipv4.ip_local_port_range"), p.netnsSysctl("net.ipv4.ip_local_reserved_ports")
			v := parsePortRange(rng)
			if v == nil {
				out = append(out, fmt.Sprintf("%s (pid %d) has its own network namespace; its local ports: %s", p.Name, p.PID, rng.Status))
				continue
			}
			total := v[1] - v[0] + 1
			if !res.ok() {
				out = append(out, fmt.Sprintf("%s (pid %d) has its own network namespace: %d local ports (%d-%d), reserved ports %s = at most %d concurrent outbound connections from one source IP to one destination IP:port",
					p.Name, p.PID, total, v[0], v[1], res.Status, total))
				continue
			}
			reserved := countReservedPorts(res.Value, v[0], v[1])
			out = append(out, fmt.Sprintf("%s (pid %d) has its own network namespace: %d local ports (%d-%d) minus %d reserved = at most %d concurrent outbound connections from one source IP to one destination IP:port",
				p.Name, p.PID, total, v[0], v[1], reserved, total-reserved))
		}
		return out
	}},
	{"process_open_files", func(s *StaticSnapshot) []string {
		var out []string
		for _, p := range s.Processes {
			switch {
			case p.OpenFilesSoft.ok():
				out = append(out, fmt.Sprintf("%s (pid %d) may open %s files = at most about %s sockets (hard limit %s)",
					p.Name, p.PID, p.OpenFilesSoft.Value, p.OpenFilesSoft.Value, p.OpenFilesHard.Value))
			default:
				out = append(out, fmt.Sprintf("%s (pid %d) open-files limit: %s", p.Name, p.PID, p.OpenFilesSoft.Status))
			}
		}
		return out
	}},
	{"process_memory", func(s *StaticSnapshot) []string {
		var out []string
		for _, p := range s.Processes {
			switch m := p.MemoryMax; {
			case m.ok() && m.Value == "max":
				out = append(out, fmt.Sprintf("%s (pid %d) container memory: unlimited (memory.max = max)", p.Name, p.PID))
			case m.ok():
				if b, err := strconv.ParseInt(m.Value, 10, 64); err == nil {
					out = append(out, fmt.Sprintf("%s (pid %d) container memory limit: %.0f MB (memory.max)", p.Name, p.PID, float64(b)/1e6))
				}
			case m.Status == readNotPresent:
				out = append(out, fmt.Sprintf("%s (pid %d) container memory: unlimited (no memory.max in its cgroup)", p.Name, p.PID))
			default:
				out = append(out, fmt.Sprintf("%s (pid %d) container memory limit: %s", p.Name, p.PID, m.Status))
			}
		}
		return out
	}},
	{"conntrack", func(s *StaticSnapshot) []string {
		r := s.sysctl("net.netfilter.nf_conntrack_max")
		switch {
		case r.ok():
			return []string{fmt.Sprintf("the connection tracker can track at most %s connections at once (beyond that new connections are dropped)", r.Value)}
		case r.Status == readNotPresent:
			return []string{"conntrack is not loaded: no connection-tracking limit"}
		}
		return []string{"nf_conntrack_max: " + r.Status}
	}},
	{"accept_backlog", func(s *StaticSnapshot) []string {
		so, syn := s.sysctl("net.core.somaxconn"), s.sysctl("net.ipv4.tcp_max_syn_backlog")
		if !so.ok() || !syn.ok() {
			return nil
		}
		return []string{fmt.Sprintf("a listener can queue at most %s accepted and %s half-open connections in a burst (somaxconn, tcp_max_syn_backlog)", so.Value, syn.Value)}
	}},
	{"slow_start_after_idle", func(s *StaticSnapshot) []string {
		if r := s.sysctl("net.ipv4.tcp_slow_start_after_idle"); r.ok() && r.Value == "1" {
			return []string{"tcp_slow_start_after_idle = 1: long-lived connections that pause (idle tunnels, paced downloads) restart slow start and are slower right after the pause"}
		}
		return nil
	}},
	{"interfaces", func(s *StaticSnapshot) []string {
		var out []string
		for _, i := range s.Interfaces {
			speed := "speed unknown"
			if i.SpeedMbps.ok() {
				speed = i.SpeedMbps.Value + " Mbit/s"
			}
			out = append(out, fmt.Sprintf("%s: %s, MTU %s, %d rx / %d tx queues", i.Name, speed, i.MTU.Value, i.RxQueues, i.TxQueues))
		}
		return out
	}},
}

// ---- snapshot ----

type InspectHeader struct {
	SchemaVersion int               `json:"schema_version"`
	Kind          string            `json:"kind"` // static or dynamic
	Role          string            `json:"role"` // generator, worker, exit or other
	Hostname      string            `json:"hostname"`
	Timestamp     string            `json:"timestamp"` // UTC, RFC 3339
	Tool          ToolInfo          `json:"tool"`
	Labels        map[string]string `json:"labels"`
}

type StaticHost struct {
	Hostname          Reading `json:"hostname"`
	Kernel            Reading `json:"kernel"`
	HypervisorType    Reading `json:"hypervisor_type"`     // /sys/hypervisor/type
	CPUHypervisorFlag bool    `json:"cpu_hypervisor_flag"` // "hypervisor" in /proc/cpuinfo flags
	ProductName       Reading `json:"dmi_product_name"`
	Virtualization    string  `json:"virtualization"` // summary
	CPUs              int     `json:"cpus"`
	CPUModel          string  `json:"cpu_model"`
	MemTotalBytes     int64   `json:"mem_total_bytes"`  // -1: unknown
	SwapTotalBytes    int64   `json:"swap_total_bytes"` // -1: unknown
}

type SysctlReading struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Status  string `json:"status"`
	Meaning string `json:"meaning,omitempty"`
}

type StaticInterface struct {
	Name       string  `json:"name"`
	MTU        Reading `json:"mtu"`
	SpeedMbps  Reading `json:"speed_mbps"` // "unknown" for -1 or unreadable speed
	TxQueueLen Reading `json:"tx_queue_len"`
	RxQueues   int     `json:"rx_queues"`
	TxQueues   int     `json:"tx_queues"`
}

type StaticProcess struct {
	Name          string          `json:"name"`
	PID           int             `json:"pid"`
	OpenFilesSoft Reading         `json:"open_files_soft"`
	OpenFilesHard Reading         `json:"open_files_hard"`
	Cgroup        Reading         `json:"cgroup"`
	MemoryMax     Reading         `json:"memory_max"`
	CPUMax        Reading         `json:"cpu_max"`
	NetNS         Reading         `json:"netns"` // "host" or "own"
	NetNSSysctls  []SysctlReading `json:"netns_sysctls,omitempty"`
	// AppLimits are the allowlisted application-limit variables from the
	// process environment (see envAllowed); EnvStatus says how reading went.
	// No other variable is ever kept: environments contain secrets.
	AppLimits []EnvVar `json:"app_limits_from_environment"`
	EnvStatus string   `json:"environment_status"`
}

type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Environment allowlist: exact names, plus names with an allowed prefix.
var (
	envAllowNames    = map[string]bool{"GOMAXPROCS": true, "GOMEMLIMIT": true, "GOGC": true}
	envAllowPrefixes = []string{"PROXY_MAX_"} // includes PROXY_MAX_GLOBAL_CONNS
	envValueMaxLen   = 64
)

func envAllowed(name string) bool {
	if envAllowNames[name] {
		return true
	}
	for _, p := range envAllowPrefixes {
		if strings.HasPrefix(name, p) && len(name) > len(p) {
			return true
		}
	}
	return false
}

// allowedEnv keeps only allowlisted variables from a NUL-separated
// /proc/PID/environ; everything else is dropped right here.
func allowedEnv(environ []byte) []EnvVar {
	out := []EnvVar{}
	for _, kv := range strings.Split(string(environ), "\x00") {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !envAllowed(name) {
			continue
		}
		if len(value) > envValueMaxLen {
			value = value[:envValueMaxLen]
		}
		out = append(out, EnvVar{name, value})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

type StaticIPVS struct {
	Present         bool   `json:"present"`
	Status          string `json:"status"`
	VirtualServices int    `json:"virtual_services"`
}

type Hint struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// StaticSnapshot is inspect-static-<role>-<host>-<UTC>.json.
type StaticSnapshot struct {
	InspectHeader
	Root          string            `json:"root,omitempty"` // only when not "/" (fixtures, offline copies)
	PageSizeBytes int               `json:"page_size_bytes"`
	Host          StaticHost        `json:"host"`
	Sysctls       []SysctlReading   `json:"sysctls"`
	Interfaces    []StaticInterface `json:"interfaces"`
	Processes     []StaticProcess   `json:"processes"`
	IPVS          StaticIPVS        `json:"ipvs"`
	Hints         []Hint            `json:"limits_at_a_glance"`
}

func (s *StaticSnapshot) sysctl(name string) SysctlReading {
	for _, r := range s.Sysctls {
		if r.Name == name {
			return r
		}
	}
	return SysctlReading{Name: name, Status: readNotPresent}
}

func (r SysctlReading) ok() bool { return r.Status == readOK }

func (s *StaticSnapshot) triple(name string) []uint64 {
	if r := s.sysctl(name); r.ok() {
		return parseTriple(r.Value)
	}
	return nil
}

func (p StaticProcess) netnsSysctl(name string) SysctlReading {
	for _, r := range p.NetNSSysctls {
		if r.Name == name {
			return r
		}
	}
	return SysctlReading{Name: name, Status: readNotPresent}
}

func parsePortRange(r SysctlReading) []int64 {
	f := strings.Fields(r.Value)
	if !r.ok() || len(f) != 2 {
		return nil
	}
	a, e1 := strconv.ParseInt(f[0], 10, 64)
	b, e2 := strconv.ParseInt(f[1], 10, 64)
	if e1 != nil || e2 != nil || b < a {
		return nil
	}
	return []int64{a, b}
}

// countReservedPorts counts the distinct ports of an ip_local_reserved_ports
// list ("80,443,10000-10009") that fall inside lo..hi.
func countReservedPorts(list string, lo, hi int64) int64 {
	seen := map[int64]bool{}
	for _, item := range strings.Split(strings.TrimSpace(list), ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		a, b, isRange := strings.Cut(item, "-")
		from, err1 := strconv.ParseInt(a, 10, 64)
		to, err2 := from, error(nil)
		if isRange {
			to, err2 = strconv.ParseInt(b, 10, 64)
		}
		if err1 != nil || err2 != nil || to < from {
			continue
		}
		for port := max(from, lo); port <= min(to, hi); port++ {
			seen[port] = true
		}
	}
	return int64(len(seen))
}

func (s *StaticSnapshot) pair(name string) []int64 {
	r := s.sysctl(name)
	f := strings.Fields(r.Value)
	if !r.ok() || len(f) != 2 {
		return nil
	}
	a, e1 := strconv.ParseInt(f[0], 10, 64)
	b, e2 := strconv.ParseInt(f[1], 10, 64)
	if e1 != nil || e2 != nil || b < a {
		return nil
	}
	return []int64{a, b}
}

// staticOptions select what to collect.
type staticOptions struct {
	Root       string
	Role       string
	Interfaces []string // empty: all
	Processes  []string // names matched by /proc/*/comm
	Labels     *LabelSet
	PageSize   int // bytes; 0 = this host's when root is "/", else 4096
	Now        time.Time
	// NetnsReader reads sysctls inside a process's network namespace. nil:
	// setns on the live host (root "/"), the fixture tree otherwise.
	NetnsReader netnsReader
}

func collectStatic(o staticOptions) *StaticSnapshot {
	in := newInspector(o.Root, o.NetnsReader)
	s := &StaticSnapshot{Sysctls: []SysctlReading{}, Interfaces: []StaticInterface{}, Processes: []StaticProcess{}, Hints: []Hint{}}
	s.SchemaVersion, s.Kind, s.Role = inspectSchemaVersion, "static", o.Role
	s.Timestamp = o.Now.UTC().Format(time.RFC3339)
	s.Tool, s.Labels = toolInfo(), o.Labels.Map()
	if o.Root != "/" {
		s.Root = o.Root
	}
	s.PageSizeBytes = o.PageSize
	if s.PageSizeBytes == 0 {
		s.PageSizeBytes = 4096
		if o.Root == "/" {
			s.PageSizeBytes = os.Getpagesize()
		}
	}
	s.Host = in.host()
	s.Hostname = s.Host.Hostname.Value
	for _, d := range staticSysctls {
		r := in.read(sysctlPath(d.Name))
		s.Sysctls = append(s.Sysctls, SysctlReading{Name: d.Name, Value: r.Value, Status: r.Status, Meaning: d.Meaning})
	}
	s.Interfaces = in.interfaces(o.Interfaces)
	s.Processes = in.processes(o.Processes)
	s.IPVS = in.ipvs()
	for _, h := range staticHints {
		for _, line := range h.Explain(s) {
			s.Hints = append(s.Hints, Hint{h.ID, line})
		}
	}
	return s
}

func (in inspector) host() StaticHost {
	h := StaticHost{Hostname: in.read("/proc/sys/kernel/hostname"), Kernel: in.read("/proc/sys/kernel/osrelease"),
		HypervisorType: in.read("/sys/hypervisor/type"), ProductName: in.read("/sys/class/dmi/id/product_name"),
		MemTotalBytes: -1, SwapTotalBytes: -1}
	if r := in.read("/proc/cpuinfo"); r.ok() {
		h.CPUModel = parseCPUModel(r.Value)
		for _, line := range strings.Split(r.Value, "\n") {
			k, v, _ := strings.Cut(line, ":")
			switch strings.TrimSpace(k) {
			case "processor":
				h.CPUs++
			case "flags":
				for _, f := range strings.Fields(v) {
					if f == "hypervisor" {
						h.CPUHypervisorFlag = true
					}
				}
			}
		}
	}
	if r := in.read("/proc/meminfo"); r.ok() {
		h.MemTotalBytes = parseMemTotal(r.Value)
		h.SwapTotalBytes = parseMeminfoKB(r.Value, "SwapTotal:")
	}
	var v []string
	if h.HypervisorType.ok() && h.HypervisorType.Value != "" {
		v = append(v, "hypervisor "+h.HypervisorType.Value)
	}
	if h.CPUHypervisorFlag {
		v = append(v, "CPU reports a hypervisor")
	}
	if h.ProductName.ok() && h.ProductName.Value != "" {
		v = append(v, "product "+h.ProductName.Value)
	}
	h.Virtualization = "no virtualization detected"
	if len(v) > 0 {
		h.Virtualization = "virtual machine likely: " + strings.Join(v, ", ")
	}
	return h
}

func parseMeminfoKB(meminfo, key string) int64 {
	for _, line := range strings.Split(meminfo, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == key {
			if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				return kb * 1024
			}
		}
	}
	return -1
}

func (in inspector) interfaces(only []string) []StaticInterface {
	want := map[string]bool{}
	for _, n := range only {
		want[n] = true
	}
	entries, err := os.ReadDir(in.path("/sys/class/net"))
	if err != nil {
		return []StaticInterface{}
	}
	var out []StaticInterface
	for _, e := range entries {
		name := e.Name()
		if len(want) > 0 && !want[name] {
			continue
		}
		base := "/sys/class/net/" + name + "/"
		i := StaticInterface{Name: name, MTU: in.read(base + "mtu"), TxQueueLen: in.read(base + "tx_queue_len")}
		i.SpeedMbps = in.read(base + "speed")
		if !i.SpeedMbps.ok() || strings.HasPrefix(i.SpeedMbps.Value, "-") {
			i.SpeedMbps = Reading{Status: readUnknown}
		}
		if qs, err := os.ReadDir(in.path(base + "queues")); err == nil {
			for _, q := range qs {
				switch {
				case strings.HasPrefix(q.Name(), "rx-"):
					i.RxQueues++
				case strings.HasPrefix(q.Name(), "tx-"):
					i.TxQueues++
				}
			}
		}
		out = append(out, i)
	}
	if out == nil {
		out = []StaticInterface{}
	}
	return out
}

var maxOpenFilesRe = regexp.MustCompile(`(?m)^Max open files\s+(\S+)\s+(\S+)`)

func (in inspector) processes(names []string) []StaticProcess {
	out := []StaticProcess{}
	if len(names) == 0 {
		return out
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	entries, err := os.ReadDir(in.path("/proc"))
	if err != nil {
		return out
	}
	hostNS := in.readlink("/proc/1/ns/net")
	if !hostNS.ok() {
		hostNS = in.readlink("/proc/self/ns/net")
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		base := "/proc/" + e.Name() + "/"
		comm := in.read(base + "comm")
		if !comm.ok() || !want[comm.Value] {
			continue
		}
		p := StaticProcess{Name: comm.Value, PID: pid}
		p.OpenFilesSoft, p.OpenFilesHard = Reading{Status: readNotPresent}, Reading{Status: readNotPresent}
		if r := in.read(base + "limits"); r.ok() {
			if m := maxOpenFilesRe.FindStringSubmatch(r.Value); m != nil {
				p.OpenFilesSoft, p.OpenFilesHard = Reading{m[1], readOK}, Reading{m[2], readOK}
			}
		} else {
			p.OpenFilesSoft, p.OpenFilesHard = Reading{Status: r.Status}, Reading{Status: r.Status}
		}
		p.Cgroup = in.read(base + "cgroup")
		p.MemoryMax, p.CPUMax = Reading{Status: readNotPresent}, Reading{Status: readNotPresent}
		if p.Cgroup.ok() {
			for _, line := range strings.Split(p.Cgroup.Value, "\n") {
				if rest, ok := strings.CutPrefix(line, "0::"); ok { // cgroup v2
					p.Cgroup.Value = rest
					dir := "/sys/fs/cgroup/" + strings.TrimPrefix(rest, "/")
					p.MemoryMax, p.CPUMax = in.read(dir+"/memory.max"), in.read(dir+"/cpu.max")
				}
			}
		}
		p.AppLimits, p.EnvStatus = []EnvVar{}, readOK
		if b, err := os.ReadFile(in.path(base + "environ")); err != nil {
			p.EnvStatus = classifyReadErr(err)
		} else {
			p.AppLimits = allowedEnv(b)
		}
		ns := in.readlink(base + "ns/net")
		switch {
		case !ns.ok():
			p.NetNS = Reading{Status: ns.Status}
		case !hostNS.ok():
			p.NetNS = Reading{Value: ns.Value, Status: readUnknown}
		case ns.Value == hostNS.Value:
			p.NetNS = Reading{Value: "host", Status: readOK}
		default:
			p.NetNS = Reading{Value: "own", Status: readOK}
			p.NetNSSysctls = in.netnsRead(pid, netnsSysctls)
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}

func (in inspector) ipvs() StaticIPVS {
	r := in.read("/proc/net/ip_vs")
	v := StaticIPVS{Status: r.Status}
	if r.Status == readNotPresent {
		v.Status = "not present (IPVS not loaded)"
	}
	if !r.ok() {
		return v
	}
	v.Present, v.Status = true, readOK
	for _, line := range strings.Split(r.Value, "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && (f[0] == "TCP" || f[0] == "UDP" || f[0] == "FWM" || f[0] == "SCTP") {
			v.VirtualServices++
		}
	}
	return v
}

// ---- output ----

func readingText(r Reading) string {
	if r.ok() {
		return r.Value
	}
	return "(" + r.Status + ")"
}

func mdEscape(s string) string { return strings.ReplaceAll(s, "|", `\|`) }

func renderStaticMarkdown(s *StaticSnapshot) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	p("# inspect static — %s (%s)", s.Hostname, s.Role)
	p("")
	p("schema %d · %s · tunnelbench %s", s.SchemaVersion, s.Timestamp, toolVersionLine(s.Tool))
	if len(s.Labels) > 0 {
		keys := make([]string, 0, len(s.Labels))
		for k := range s.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, k+"="+s.Labels[k])
		}
		p("labels: %s", strings.Join(parts, " "))
	}
	h := s.Host
	p("")
	p("## Host")
	p("")
	p("- hostname: %s", readingText(h.Hostname))
	p("- kernel: %s", readingText(h.Kernel))
	p("- virtualization: %s", h.Virtualization)
	p("- CPUs: %d (%s)", h.CPUs, h.CPUModel)
	mem := "unknown"
	if h.MemTotalBytes >= 0 {
		mem = fmtBytes(h.MemTotalBytes)
	}
	swap := "unknown"
	if h.SwapTotalBytes >= 0 {
		swap = fmtBytes(h.SwapTotalBytes)
	}
	p("- memory: %s, swap %s", mem, swap)
	p("")
	p("## Limits at a glance")
	p("")
	for _, x := range s.Hints {
		p("- %s", x.Text)
	}
	p("")
	p("## Sysctls")
	p("")
	st := newMDTable("name", "value", "meaning")
	for _, r := range s.Sysctls {
		v := strings.ReplaceAll(r.Value, "\t", " ") // a tab cannot be aligned in a terminal
		if !r.ok() {
			v = "_" + r.Status + "_"
		}
		st.row(r.Name, mdEscape(v), mdEscape(r.Meaning))
	}
	st.write(p)
	p("")
	p("## Interfaces")
	p("")
	it := newMDTable("interface", "speed (Mbit/s)", "MTU", "tx_queue_len", "rx/tx queues")
	for _, i := range s.Interfaces {
		it.row(i.Name, readingText(i.SpeedMbps), readingText(i.MTU), readingText(i.TxQueueLen), fmt.Sprintf("%d/%d", i.RxQueues, i.TxQueues))
	}
	it.write(p)
	p("")
	p("## Processes")
	p("")
	if len(s.Processes) == 0 {
		p("none requested (use --process name1,name2) or none found")
	} else {
		pt := newMDTable("process", "pid", "open files soft/hard", "cgroup", "memory.max", "cpu.max", "netns")
		for _, x := range s.Processes {
			pt.row(x.Name, fmt.Sprint(x.PID), readingText(x.OpenFilesSoft)+"/"+readingText(x.OpenFilesHard),
				mdEscape(readingText(x.Cgroup)), readingText(x.MemoryMax), readingText(x.CPUMax), readingText(x.NetNS))
		}
		pt.write(p)
		for _, x := range s.Processes {
			if len(x.NetNSSysctls) == 0 {
				continue
			}
			p("")
			p("Sysctls inside the network namespace of %s (pid %d):", x.Name, x.PID)
			p("")
			nt := newMDTable("sysctl", "value")
			for _, r := range x.NetNSSysctls {
				v := r.Value
				if !r.ok() {
					v = r.Status
				}
				nt.row(r.Name, mdEscape(strings.ReplaceAll(v, "\t", " ")))
			}
			nt.write(p)
		}
	}
	for _, x := range s.Processes {
		switch {
		case x.EnvStatus != readOK:
			p("- %s (pid %d) application limits from the environment: %s", x.Name, x.PID, x.EnvStatus)
		case len(x.AppLimits) == 0:
			p("- %s (pid %d) application limits from the environment: none set", x.Name, x.PID)
		default:
			var parts []string
			for _, e := range x.AppLimits {
				parts = append(parts, e.Name+"="+e.Value)
			}
			p("- %s (pid %d) application limits from the environment: %s", x.Name, x.PID, strings.Join(parts, " "))
		}
	}
	p("")
	p("## IPVS")
	p("")
	if s.IPVS.Present {
		p("- present: %d virtual services", s.IPVS.VirtualServices)
	} else {
		p("- %s", s.IPVS.Status)
	}
	return b.String()
}

var unsafeFileChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func writeStatic(dir string, s *StaticSnapshot, at time.Time) (jsonPath, mdPath string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	host := unsafeFileChars.ReplaceAllString(s.Hostname, "_")
	if host == "" {
		host = "unknown-host"
	}
	base := filepath.Join(dir, fmt.Sprintf("inspect-static-%s-%s-%s", s.Role, host, at.UTC().Format("20060102T150405Z")))
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "", "", err
	}
	jsonPath, mdPath = base+".json", base+".md"
	if err := os.WriteFile(jsonPath, append(b, '\n'), 0o644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(mdPath, []byte(renderStaticMarkdown(s)), 0o644); err != nil {
		return jsonPath, "", err
	}
	return jsonPath, mdPath, nil
}

// ---- command line ----

const inspectUsage = `usage: tunnelbench inspect static  --role generator|worker|exit|other [options]
       tunnelbench inspect dynamic --role generator|worker|exit|other [options]
       tunnelbench inspect diff [--results-dir DIR] BEFORE.json AFTER.json

static takes a read-only snapshot of this Linux host's capacity-relevant
settings (no counters) and explains them. dynamic takes state and counters
(CPU, memory, TCP, interfaces, processes) — run it before and after each
test; diff compares two dynamic snapshots of the same host (deltas, resets,
restarted processes, and on top what grew). static and dynamic are Linux only. Never changes anything, opens no network
connections, and works as a normal user: values it cannot read are marked
"needs root" or "not present". Writes inspect-static-<role>-<host>-<UTC>.json
and .md and prints the Markdown.

options:
  --role R           what this host is in the test (required): generator, worker, exit or other
  --interface a,b    interfaces to report (default: all)
  --process a,b      processes to report, matched by /proc/*/comm (e.g. the worker's binary name)
  --label key=value  tag the snapshot (repeatable); written in plain text, never put credentials there
  --results-dir DIR  where to write the files (default results)
`

func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// runInspect is "tunnelbench inspect ...".
func runInspect(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "dynamic" {
		return runInspectDynamic(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "diff" {
		return runInspectDiff(args[1:], stdout, stderr)
	}
	if len(args) == 0 || (args[0] != "static" && args[0] != "-h" && args[0] != "--help" && args[0] != "help") {
		fmt.Fprint(stderr, "error: inspect needs a subcommand: static, dynamic or diff\n\n"+inspectUsage)
		return exitUsage
	}
	if args[0] != "static" {
		fmt.Fprint(stdout, inspectUsage)
		return exitPass
	}
	fs := flag.NewFlagSet("inspect static", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var role, ifaces, procs, root string
	var labels *LabelSet
	resultsDir := "results"
	fs.StringVar(&role, "role", "", "")
	fs.StringVar(&ifaces, "interface", "", "")
	fs.StringVar(&procs, "process", "", "")
	fs.StringVar(&resultsDir, "results-dir", resultsDir, "")
	fs.StringVar(&root, "root", "/", "") // undocumented: a copied /proc and /sys tree
	fs.Var(labelFlag{&labels}, "label", "")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, inspectUsage)
			return exitPass
		}
		if m := flagValueErr.FindStringSubmatch(err.Error()); m != nil {
			err = fmt.Errorf("invalid value for -%s: %s", m[1], m[2])
		}
		fmt.Fprintf(stderr, "error: %v\n\n%s", err, inspectUsage)
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected argument(s)\n\n%s", inspectUsage)
		return exitUsage
	}
	if !inspectRoles[role] {
		fmt.Fprintf(stderr, "error: --role is required: generator, worker, exit or other\n\n%s", inspectUsage)
		return exitUsage
	}
	if runtime.GOOS != "linux" {
		fmt.Fprintf(stderr, "error: inspect reads Linux /proc and /sys and works only on Linux (this is %s); run it on the generator, worker and exit hosts\n", runtime.GOOS)
		return exitUsage
	}
	now := time.Now()
	s := collectStatic(staticOptions{Root: root, Role: role, Interfaces: splitList(ifaces), Processes: splitList(procs), Labels: labels, Now: now})
	md := renderStaticMarkdown(s)
	fmt.Fprint(stdout, md)
	jsonPath, mdPath, err := writeStatic(resultsDir, s, now)
	if err != nil {
		fmt.Fprintf(stderr, "error: writing snapshot: %v\n", err)
		return exitFail
	}
	fmt.Fprintf(stdout, "\nsnapshot saved: %s\n                %s\n", mdPath, jsonPath)
	return exitPass
}
