package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// fdOverhead covers stdio, the poller, DNS sockets during ramp-up, preflight
// and report files.
const fdOverhead = 128

func checkFDLimit(tunnels int) error {
	cur, max, err := fdLimit()
	if err != nil {
		return fmt.Errorf("cannot read the open-files limit: %w", err)
	}
	need := uint64(tunnels) + canaryTunnels + fdOverhead
	if cur >= need {
		return nil
	}
	return fmt.Errorf("open-files limit too low: %d tunnels plus %d latency-canary tunnel need at least %d file descriptors, "+
		"current soft limit is %d (hard %d). Raise it in this shell and rerun, e.g.\n"+
		"  ulimit -n %d\n"+
		"If the hard limit is lower, raise it as root first (ulimit -Hn %d, or LimitNOFILE= for a systemd unit, "+
		"or /etc/security/limits.conf). This tool does not change system limits",
		tunnels, canaryTunnels, need, cur, max, need, need)
}

// checkTCPMemory reports (as a warning) when the estimated receive memory of
// the workload exceeds this host's TCP memory pressure threshold. Off Linux
// (no /proc/sys) it checks nothing.
func checkTCPMemory(tunnels int) error {
	mem, err1 := os.ReadFile("/proc/sys/net/ipv4/tcp_mem")
	rmem, err2 := os.ReadFile("/proc/sys/net/ipv4/tcp_rmem")
	if err1 != nil || err2 != nil {
		return nil
	}
	return checkTCPMemoryBudget(tunnels, string(mem), string(rmem), os.Getpagesize())
}

// checkTCPMemoryBudget compares an ESTIMATE of the tunnels' receive memory
// with net.ipv4.tcp_mem. tcp_rmem[1] is only each socket's initial receive
// buffer; autotuning may grow it (up to tcp_rmem[2]), so this is not a bound.
// Tunnels are read slowly by design and, in a local reproduction (kernel 6.8,
// 2,500 paced tunnels), every receive buffer stayed at tcp_rmem[1] and held
// 122-128 KiB of allocation when full. tcp_mem is one host-wide budget: above
// its pressure value (tcp_mem[1]) Linux charges each socket only a fair share
// and drops segments that arrive inside the window it already advertised; the
// proxy then retransmits them. In that reproduction the generator's own budget
// (29,300 pages) caused ~214k receive-queue drops and ~30% retransmitted bytes
// on the proxy side, which contaminates loss and latency observations, yet the
// run still passed with no stalls. So this is a warning, not a refusal, and a
// passing check does not prove the host has enough memory.
func checkTCPMemoryBudget(tunnels int, tcpMem, tcpRmem string, pageSize int) error {
	pages := strings.Fields(tcpMem)
	rmem := strings.Fields(tcpRmem)
	if len(pages) != 3 || len(rmem) != 3 {
		return fmt.Errorf("cannot parse net.ipv4.tcp_mem %q / tcp_rmem %q", strings.TrimSpace(tcpMem), strings.TrimSpace(tcpRmem))
	}
	pressure, err := strconv.ParseUint(pages[1], 10, 64)
	if err != nil {
		return fmt.Errorf("cannot parse net.ipv4.tcp_mem %q: %w", strings.TrimSpace(tcpMem), err)
	}
	rcvbuf, err := strconv.ParseUint(rmem[1], 10, 64)
	if err != nil {
		return fmt.Errorf("cannot parse net.ipv4.tcp_rmem %q: %w", strings.TrimSpace(tcpRmem), err)
	}
	ps := uint64(pageSize)
	needBytes := uint64(tunnels+canaryTunnels) * rcvbuf
	needPages := (needBytes + ps - 1) / ps
	if needPages <= pressure {
		return nil
	}
	return fmt.Errorf("TCP memory budget likely too small for this workload: %d tunnels plus %d latency-canary tunnel, "+
		"each read slowly with a full %d-byte initial receive buffer (net.ipv4.tcp_rmem; autotuning can grow it), "+
		"are estimated to need %d pages (%s), but net.ipv4.tcp_mem enters memory pressure at %d pages (%s). "+
		"Under pressure this host's kernel drops received data and the proxy retransmits it, so loss, retransmission "+
		"and latency seen during the run may come from this host, not the proxy. For a clean measurement use a host "+
		"whose tcp_mem middle value is at least %d pages (with that much RAM to spare), or split the tunnels across "+
		"generator hosts. This tool does not change system limits",
		tunnels, canaryTunnels, rcvbuf, needPages, fmtBytes(int64(needBytes)), pressure, fmtBytes(int64(pressure*ps)), needPages)
}

// hostWarnings returns non-fatal Linux host observations relevant to the
// requested concurrency.
func hostWarnings(tunnels int) []string {
	var out []string
	if b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range"); err == nil {
		f := strings.Fields(string(b))
		if len(f) == 2 {
			lo, _ := strconv.Atoi(f[0])
			hi, _ := strconv.Atoi(f[1])
			if hi-lo+1 < tunnels+1000 {
				out = append(out, fmt.Sprintf("ephemeral port range %d-%d is small for %d tunnels to one gateway", lo, hi, tunnels))
			}
		}
	}
	// tcp_mem is host-global and Linux shows it only in the initial network
	// namespace: inside a container checkTCPMemory cannot see it.
	if _, err := os.Stat("/proc/sys/net/ipv4/tcp_rmem"); err == nil {
		if _, err := os.Stat("/proc/sys/net/ipv4/tcp_mem"); err != nil {
			out = append(out, "net.ipv4.tcp_mem is not visible in this network namespace; the host's TCP memory budget was not checked against the tunnel count")
		}
	}
	return out
}

type sysSample struct {
	ProcCPUPct float64 // process CPU, percent of one core
	SysBusyPct float64 // host-wide, Linux only (-1 otherwise)
	StealPct   float64 // host-wide, Linux only (-1 otherwise)
	RSSBytes   int64
	HeapInuse  uint64
	Goroutines int
}

type sysSampler struct {
	lastWall time.Time
	lastCPU  time.Duration
	cpuOK    bool
	lastStat []uint64
	readStat func() []uint64 // host CPU counters (kernelProbe.cpuStat)
}

func newSysSampler(readStat func() []uint64) *sysSampler {
	s := &sysSampler{lastWall: time.Now(), readStat: readStat}
	s.lastCPU, s.cpuOK = processCPUTime()
	s.lastStat = readStat()
	return s
}

func (s *sysSampler) sample() sysSample {
	now := time.Now()
	out := sysSample{SysBusyPct: -1, StealPct: -1, Goroutines: runtime.NumGoroutine()}
	if cpu, ok := processCPUTime(); ok && s.cpuOK {
		if wall := now.Sub(s.lastWall); wall > 0 {
			out.ProcCPUPct = float64(cpu-s.lastCPU) / float64(wall) * 100
		}
		s.lastCPU = cpu
	}
	s.lastWall = now
	if st := s.readStat(); st != nil && s.lastStat != nil {
		var total, idle, steal uint64
		for i := range st {
			total += st[i] - s.lastStat[i]
		}
		idle = (st[3] - s.lastStat[3]) + (st[4] - s.lastStat[4])
		if len(st) > 7 {
			steal = st[7] - s.lastStat[7]
		}
		if total > 0 {
			out.SysBusyPct = float64(total-idle) / float64(total) * 100
			out.StealPct = float64(steal) / float64(total) * 100
		}
		s.lastStat = st
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	out.HeapInuse = ms.HeapInuse
	out.RSSBytes = currentRSS()
	return out
}

// readProcStat returns the aggregate "cpu" counters from /proc/stat
// (user nice system idle iowait irq softirq steal), or nil off Linux.
func readProcStat() []uint64 {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil
	}
	return parseProcStat(string(b))
}

// parseProcStat parses the aggregate "cpu" line of /proc/stat text.
func parseProcStat(text string) []uint64 {
	line, _, _ := strings.Cut(text, "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return nil
	}
	out := make([]uint64, 0, 8)
	for _, x := range f[1:9] {
		v, err := strconv.ParseUint(x, 10, 64)
		if err != nil {
			return nil
		}
		out = append(out, v)
	}
	return out
}

func currentRSS() int64 {
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 1 {
			if pages, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				return pages * int64(os.Getpagesize())
			}
		}
	}
	return peakRSSBytes()
}

// ---- generator self-check: kernel TCP counters (Linux only) ----

// Generator suspect thresholds (steady state only). Any one rule marks the
// generator SUSPECT: the measurement may reflect this host, not the proxy.
// The drop-ratio and pressure limits come from --gen-max-drop-ratio and
// --gen-max-pressures (defaults below); the TCP memory rule uses the host's
// own net.ipv4.tcp_mem[1].
const (
	defaultGenMaxDropRatio   = 0.0001 // steady TCPRcvQDrop / steady InSegs above this
	defaultGenMaxPressures   = 0      // steady TCPMemoryPressures above this
	suspectHostCPUBusyPctMax = 85     // average host CPU busy above this (percent)
	suspectStealPctMax       = 10     // average CPU steal above this (percent)
)

// Kernel files read by the self-check. Variables so tests can point them at
// fixtures.
var (
	procNetNetstat  = "/proc/net/netstat"
	procNetSNMP     = "/proc/net/snmp"
	procNetSockstat = "/proc/net/sockstat"
	procSysIPv4     = "/proc/sys/net/ipv4/"
)

// tcpCounters holds the cumulative kernel counters, or per-phase deltas.
type tcpCounters struct {
	RcvQDrop        uint64 `json:"tcp_rcvq_drop"`
	MemoryPressures uint64 `json:"tcp_memory_pressures"`
	RcvPruned       uint64 `json:"tcp_rcv_pruned"`
	OFODrop         uint64 `json:"tcp_ofo_drop"`
	Timeouts        uint64 `json:"tcp_timeouts"`
	RetransSegs     uint64 `json:"retrans_segs"`
	OutSegs         uint64 `json:"out_segs"`
	InSegs          uint64 `json:"in_segs"`
}

// sub returns c - base per counter (0 where a counter went backwards).
func (c tcpCounters) sub(base tcpCounters) tcpCounters {
	d := func(a, b uint64) uint64 {
		if a < b {
			return 0
		}
		return a - b
	}
	return tcpCounters{
		RcvQDrop: d(c.RcvQDrop, base.RcvQDrop), MemoryPressures: d(c.MemoryPressures, base.MemoryPressures),
		RcvPruned: d(c.RcvPruned, base.RcvPruned), OFODrop: d(c.OFODrop, base.OFODrop), Timeouts: d(c.Timeouts, base.Timeouts),
		RetransSegs: d(c.RetransSegs, base.RetransSegs), OutSegs: d(c.OutSegs, base.OutSegs), InSegs: d(c.InSegs, base.InSegs),
	}
}

// tcpSnapshot is one reading of the kernel TCP state. ok is false when any
// source could not be read or parsed (always off Linux).
type tcpSnapshot struct {
	ok       bool
	counters tcpCounters
	memPages int64 // sockstat "TCP: ... mem N" (pages)
	inUse    int64 // sockstat "TCP: inuse N"
	// failure says why ok is false (the file or the field), for the report;
	// empty when the files do not exist on this OS.
	failure string
}

// parseProcPairs parses the header/value line pairs of /proc/net/netstat or
// /proc/net/snmp for one prefix (e.g. "TcpExt:" or "Tcp:").
func parseProcPairs(text, prefix string) (map[string]string, error) {
	var header []string
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != prefix {
			continue
		}
		if header == nil {
			header = f[1:]
			continue
		}
		if len(f)-1 != len(header) {
			return nil, fmt.Errorf("%s: %d values for %d names", prefix, len(f)-1, len(header))
		}
		m := make(map[string]string, len(header))
		for i, name := range header {
			m[name] = f[i+1]
		}
		return m, nil
	}
	return nil, fmt.Errorf("%s section not found", prefix)
}

func pickUint(m map[string]string, name string) (uint64, error) {
	s, ok := m[name]
	if !ok {
		return 0, fmt.Errorf("%s missing", name)
	}
	return strconv.ParseUint(s, 10, 64)
}

// parseTCPSnapshot builds a snapshot from the texts of /proc/net/netstat,
// /proc/net/snmp and /proc/net/sockstat.
func parseTCPSnapshot(netstat, snmp, sockstat string) (tcpSnapshot, error) {
	var s tcpSnapshot
	ext, err := parseProcPairs(netstat, "TcpExt:")
	if err != nil {
		return s, err
	}
	tcp, err := parseProcPairs(snmp, "Tcp:")
	if err != nil {
		return s, err
	}
	fields := []struct {
		m    map[string]string
		name string
		dst  *uint64
	}{
		{ext, "TCPRcvQDrop", &s.counters.RcvQDrop}, {ext, "TCPMemoryPressures", &s.counters.MemoryPressures},
		{ext, "RcvPruned", &s.counters.RcvPruned}, {ext, "TCPOFODrop", &s.counters.OFODrop},
		{ext, "TCPTimeouts", &s.counters.Timeouts},
		{tcp, "RetransSegs", &s.counters.RetransSegs}, {tcp, "OutSegs", &s.counters.OutSegs}, {tcp, "InSegs", &s.counters.InSegs},
	}
	for _, f := range fields {
		v, err := pickUint(f.m, f.name)
		if err != nil {
			return s, fmt.Errorf("field %s: %w", f.name, err)
		}
		*f.dst = v
	}
	s.memPages, s.inUse = -1, -1
	for _, line := range strings.Split(sockstat, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "TCP:" {
			continue
		}
		for i := 1; i+1 < len(f); i += 2 {
			v, err := strconv.ParseInt(f[i+1], 10, 64)
			if err != nil {
				return s, fmt.Errorf("sockstat TCP %s: %w", f[i], err)
			}
			switch f[i] {
			case "mem":
				s.memPages = v
			case "inuse":
				s.inUse = v
			}
		}
	}
	if s.memPages < 0 || s.inUse < 0 {
		return s, errors.New("sockstat TCP line lacks mem or inuse")
	}
	s.ok = true
	return s, nil
}

// readTCPSnapshot reads the live kernel state; ok is false if unavailable.
func readTCPSnapshot() tcpSnapshot {
	var texts [3]string
	for i, path := range []string{procNetNetstat, procNetSNMP, procNetSockstat} {
		b, err := os.ReadFile(path)
		if err != nil {
			if runtime.GOOS != "linux" && errors.Is(err, fs.ErrNotExist) {
				return tcpSnapshot{} // no /proc here: the generic "not available on <GOOS>"
			}
			return tcpSnapshot{failure: err.Error()}
		}
		texts[i] = string(b)
	}
	s, err := parseTCPSnapshot(texts[0], texts[1], texts[2])
	if err != nil {
		return tcpSnapshot{failure: "parsing /proc/net/netstat, /proc/net/snmp, /proc/net/sockstat: " + err.Error()}
	}
	return s
}

// readSockstatMem reads only the TCP memory in pages (-1 if unavailable);
// cheap enough for every sample tick.
func readSockstatMem() int64 {
	b, err := os.ReadFile(procNetSockstat)
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "TCP:" {
			continue
		}
		for i := 1; i+1 < len(f); i += 2 {
			if f[i] == "mem" {
				if v, err := strconv.ParseInt(f[i+1], 10, 64); err == nil {
					return v
				}
			}
		}
	}
	return -1
}

// TCPSysctls are read once at run start. A missing value is nil (tcp_mem is
// not visible inside a container's network namespace).
type TCPSysctls struct {
	TCPMemPages  []uint64 `json:"tcp_mem_pages"`  // min pressure max
	TCPRmemBytes []uint64 `json:"tcp_rmem_bytes"` // min default max
	TCPWmemBytes []uint64 `json:"tcp_wmem_bytes"` // min default max
	PageSize     int      `json:"page_size_bytes"`
}

func parseTriple(s string) []uint64 {
	f := strings.Fields(s)
	if len(f) != 3 {
		return nil
	}
	out := make([]uint64, 3)
	for i, x := range f {
		v, err := strconv.ParseUint(x, 10, 64)
		if err != nil {
			return nil
		}
		out[i] = v
	}
	return out
}

func readTCPSysctls() TCPSysctls {
	read := func(name string) []uint64 {
		b, err := os.ReadFile(procSysIPv4 + name)
		if err != nil {
			return nil
		}
		return parseTriple(string(b))
	}
	return TCPSysctls{TCPMemPages: read("tcp_mem"), TCPRmemBytes: read("tcp_rmem"), TCPWmemBytes: read("tcp_wmem"), PageSize: os.Getpagesize()}
}

// GeneratorHealth is the generator self-check (JSON "generator_health").
type GeneratorHealth struct {
	// Available is true when the kernel TCP counters could be read at run
	// start, steady start and end (Linux only). CPU rules apply regardless.
	Available         bool        `json:"available"`
	UnavailableReason string      `json:"unavailable_reason,omitempty"`
	Sysctls           TCPSysctls  `json:"sysctls"`
	Startup           tcpCounters `json:"startup"`
	Steady            tcpCounters `json:"steady"`
	// Peak sockstat TCP memory (pages) over the whole run and during steady
	// state, sampled every throughput sample and progress interval; -1 if
	// unavailable.
	PeakTCPMemPages       int64 `json:"peak_tcp_mem_pages"`
	PeakTCPMemPagesSteady int64 `json:"peak_tcp_mem_pages_steady"`
	TCPInUseAtEnd         int64 `json:"tcp_sockets_inuse_at_end"`
	// HostCPUBusyPctAvg and StealPctAvg repeat the steady averages from
	// "generator" (-1: unavailable).
	HostCPUBusyPctAvg float64 `json:"host_cpu_busy_pct_avg_steady"`
	StealPctAvg       float64 `json:"cpu_steal_pct_avg_steady"`
	// SchedLagP99Ms is the rate scheduler's steady lag p99 (rate only).
	SchedLagP99Ms *float64 `json:"sched_lag_p99_ms,omitempty"`
	// SteadyDropRatio is steady TCPRcvQDrop / steady InSegs (1 when drops
	// occurred with no segments counted; -1 when not available).
	SteadyDropRatio float64 `json:"steady_rcvq_drop_ratio"`
	Thresholds      struct {
		DropRatioMax      float64 `json:"tcp_rcvq_drop_ratio_max"`
		MemPressuresMax   uint64  `json:"tcp_memory_pressures_max"`
		TCPMemPressurePgs int64   `json:"tcp_mem_pressure_pages"` // tcp_mem[1]; -1 if not visible
		// SchedLagMaxMs is --gen-max-sched-lag; rate workload only.
		SchedLagMaxMs     *float64 `json:"sched_lag_p99_max_ms,omitempty"`
		HostCPUBusyPctMax float64  `json:"host_cpu_busy_pct_max"`
		StealPctMax       float64  `json:"cpu_steal_pct_max"`
	} `json:"thresholds"`
	Evaluated bool     `json:"evaluated"` // false when steady state was never reached
	Suspect   bool     `json:"suspect"`
	Reasons   []string `json:"reasons"`
	// StatusWithoutCheck is the PASS/FAIL the proxy criteria alone gave
	// when the status became INVALID; empty otherwise.
	StatusWithoutCheck string `json:"status_without_generator_check,omitempty"`
}

// evaluateGenerator applies the suspect rules to the steady-state figures,
// with the drop-ratio and pressure limits from the flags.
func evaluateGenerator(g *GeneratorHealth, maxDropRatio float64, maxPressures uint64) {
	g.Reasons = []string{}
	g.SteadyDropRatio = -1
	g.Thresholds.DropRatioMax, g.Thresholds.MemPressuresMax = maxDropRatio, maxPressures
	g.Thresholds.HostCPUBusyPctMax, g.Thresholds.StealPctMax = suspectHostCPUBusyPctMax, suspectStealPctMax
	g.Thresholds.TCPMemPressurePgs = -1
	if len(g.Sysctls.TCPMemPages) == 3 {
		g.Thresholds.TCPMemPressurePgs = int64(g.Sysctls.TCPMemPages[1])
	}
	if !g.Evaluated {
		return
	}
	add := func(format string, a ...any) { g.Reasons = append(g.Reasons, fmt.Sprintf(format, a...)) }
	if g.Available {
		switch {
		case g.Steady.InSegs > 0:
			g.SteadyDropRatio = float64(g.Steady.RcvQDrop) / float64(g.Steady.InSegs)
		case g.Steady.RcvQDrop > 0:
			g.SteadyDropRatio = 1
		default:
			g.SteadyDropRatio = 0
		}
		if g.SteadyDropRatio > maxDropRatio {
			add("kernel dropped %d of %d received segments for lack of TCP memory during steady state: ratio %.6f above the limit %.6f (TcpExt TCPRcvQDrop / Tcp InSegs)",
				g.Steady.RcvQDrop, g.Steady.InSegs, g.SteadyDropRatio, maxDropRatio)
		}
		if g.Steady.MemoryPressures > maxPressures {
			add("kernel entered TCP memory pressure %d times during steady state, above the limit %d (TcpExt TCPMemoryPressures)",
				g.Steady.MemoryPressures, maxPressures)
		}
		if p := g.Thresholds.TCPMemPressurePgs; p >= 0 && g.PeakTCPMemPagesSteady >= p {
			add("TCP memory peaked at %d pages during steady state, at or above the net.ipv4.tcp_mem pressure value of %d pages",
				g.PeakTCPMemPagesSteady, p)
		}
	}
	if g.HostCPUBusyPctAvg > suspectHostCPUBusyPctMax {
		add("host CPU was %.1f%% busy on average during steady state (limit %d%%)", g.HostCPUBusyPctAvg, suspectHostCPUBusyPctMax)
	}
	if g.StealPctAvg > suspectStealPctMax {
		add("CPU steal was %.1f%% on average during steady state (limit %d%%)", g.StealPctAvg, suspectStealPctMax)
	}
	g.Suspect = len(g.Reasons) > 0
}

const generatorSuspectHint = "raise net.ipv4.tcp_mem (with RAM to back it), use a larger generator host, or split the clients across several generators"

// applySchedLagRule (rate workload) marks the generator SUSPECT when the
// scheduler's lag p99 exceeds the limit: the generator could not keep the
// schedule, so later starts were not open loop any more.
func applySchedLagRule(h *GeneratorHealth, lag []time.Duration, limit time.Duration) {
	lim := float64(limit) / float64(time.Millisecond)
	h.Thresholds.SchedLagMaxMs = &lim
	if len(lag) == 0 {
		return
	}
	p99 := latencyStats(lag).P99
	h.SchedLagP99Ms = &p99
	if h.Evaluated && p99 > lim {
		h.Reasons = append(h.Reasons, fmt.Sprintf("scheduler fell behind: lag p99 %.0f ms > %.0f ms — the generator could not keep the schedule", p99, lim))
		h.Suspect = true
	}
}
