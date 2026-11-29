package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---- inspect dynamic: state and counters (no settings) ----

// Counters read from /proc/net, by "Section.Name". Monotonic counters are
// diffed as deltas, gauges as before -> after.
var (
	netstatCounters = []string{"TCPRcvQDrop", "TCPMemoryPressures", "TCPMemoryPressuresChrono", "TCPRcvPruned", "TCPOFODrop",
		"TCPTimeouts", "ListenOverflows", "ListenDrops"}
	snmpCounters    = []string{"RetransSegs", "InSegs", "OutSegs", "AttemptFails", "EstabResets"}
	snmpGauges      = []string{"CurrEstab"}
	sockstatGauges  = []string{"inuse", "orphan", "tw", "alloc", "mem"}
	ifaceCounters   = []string{"rx_bytes", "tx_bytes", "rx_packets", "tx_packets", "rx_errors", "tx_errors", "rx_dropped", "tx_dropped"}
	cgroupEventKeys = []string{"oom", "oom_kill"}
)

// NetCounters are one network namespace's TCP counters and gauges.
type NetCounters struct {
	Status   string           `json:"status"` // ok, or why nothing could be read
	Counters map[string]int64 `json:"counters"`
	Gauges   map[string]int64 `json:"gauges"`
}

type DynHost struct {
	CPUBusyPct        float64 `json:"cpu_busy_pct"`  // over the sample; -1 unknown
	CPUStealPct       float64 `json:"cpu_steal_pct"` // -1 unknown
	SampleSeconds     float64 `json:"cpu_sample_seconds"`
	MemAvailableBytes int64   `json:"mem_available_bytes"` // -1 unknown
	SwapUsedBytes     int64   `json:"swap_used_bytes"`     // -1 unknown
	LoadAvg           Reading `json:"load_average"`        // 1, 5, 15 minutes
}

type DynCount struct {
	Status string `json:"status"`
	Value  int64  `json:"value"`
}

type DynInterface struct {
	Name     string           `json:"name"`
	Status   string           `json:"status"`
	Counters map[string]int64 `json:"counters"`
}

type DynProcess struct {
	Name          string       `json:"name"`
	PID           int          `json:"pid"`
	RSSBytes      DynCount     `json:"rss_bytes"`
	Threads       DynCount     `json:"threads"`
	OpenFDs       DynCount     `json:"open_fds"`
	MemoryCurrent DynCount     `json:"memory_current_bytes"`
	CgroupEvents  NetCounters  `json:"cgroup_memory_events"` // counters oom, oom_kill
	NetNS         Reading      `json:"netns"`                // host or own
	NetNSCounters *NetCounters `json:"netns_tcp,omitempty"`  // only when the netns is its own
}

// DynamicSnapshot is inspect-dynamic-<role>-<host>-<UTC>.json.
type DynamicSnapshot struct {
	InspectHeader
	Root       string         `json:"root,omitempty"`
	Host       DynHost        `json:"host"`
	TCP        NetCounters    `json:"host_tcp"`
	Conntrack  DynCount       `json:"conntrack_count"`
	IPVSConns  DynCount       `json:"ipvs_connections"`
	Interfaces []DynInterface `json:"interfaces"`
	Processes  []DynProcess   `json:"processes"`
}

type dynamicOptions struct {
	Root       string
	Role       string
	Interfaces []string
	Processes  []string
	Labels     *LabelSet
	CPUSample  time.Duration       // default 1s
	Sleep      func(time.Duration) // default time.Sleep (tests replace it)
	Now        time.Time
}

func parseInt64(s string) (int64, bool) {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return v, err == nil
}

// netCounters reads netstat, snmp, sockstat and (host only) softnet_stat
// under dir ("/proc/net" or "/proc/PID/net").
func (in inspector) netCounters(dir string, withSoftnet bool) NetCounters {
	nc := NetCounters{Status: readOK, Counters: map[string]int64{}, Gauges: map[string]int64{}}
	ns := in.read(dir + "/netstat")
	sn := in.read(dir + "/snmp")
	ss := in.read(dir + "/sockstat")
	if !ns.ok() && !sn.ok() && !ss.ok() {
		nc.Status = ns.Status
		return nc
	}
	if ns.ok() {
		if m, err := parseProcPairs(ns.Value, "TcpExt:"); err == nil {
			for _, k := range netstatCounters {
				if v, ok := parseInt64(m[k]); ok {
					nc.Counters["TcpExt."+k] = v
				}
			}
		}
	}
	if sn.ok() {
		if m, err := parseProcPairs(sn.Value, "Tcp:"); err == nil {
			for _, k := range snmpCounters {
				if v, ok := parseInt64(m[k]); ok {
					nc.Counters["Tcp."+k] = v
				}
			}
			for _, k := range snmpGauges {
				if v, ok := parseInt64(m[k]); ok {
					nc.Gauges["Tcp."+k] = v
				}
			}
		}
	}
	if ss.ok() {
		for k, v := range sockstatTCP(ss.Value) {
			nc.Gauges["sockstat."+k] = v
		}
	}
	if withSoftnet {
		if r := in.read(dir + "/softnet_stat"); r.ok() {
			var dropped, squeeze int64
			for _, line := range strings.Split(r.Value, "\n") {
				f := strings.Fields(line)
				if len(f) >= 3 {
					d, e1 := strconv.ParseInt(f[1], 16, 64)
					q, e2 := strconv.ParseInt(f[2], 16, 64)
					if e1 == nil && e2 == nil {
						dropped, squeeze = dropped+d, squeeze+q
					}
				}
			}
			nc.Counters["softnet.dropped"], nc.Counters["softnet.time_squeeze"] = dropped, squeeze
		}
	}
	return nc
}

// sockstatTCP returns the "TCP:" line of /proc/net/sockstat as key/value.
func sockstatTCP(text string) map[string]int64 {
	out := map[string]int64{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "TCP:" {
			continue
		}
		for i := 1; i+1 < len(f); i += 2 {
			if v, ok := parseInt64(f[i+1]); ok {
				for _, k := range sockstatGauges {
					if f[i] == k {
						out[k] = v
					}
				}
			}
		}
	}
	return out
}

func (in inspector) count(p string) DynCount {
	r := in.read(p)
	if !r.ok() {
		return DynCount{Status: r.Status}
	}
	if v, ok := parseInt64(r.Value); ok {
		return DynCount{Status: readOK, Value: v}
	}
	return DynCount{Status: readUnreadable}
}

func collectDynamic(o dynamicOptions) *DynamicSnapshot {
	in := newInspector(o.Root, nil)
	if o.CPUSample == 0 {
		o.CPUSample = time.Second
	}
	if o.Sleep == nil {
		o.Sleep = time.Sleep
	}
	s := &DynamicSnapshot{Interfaces: []DynInterface{}, Processes: []DynProcess{}}
	s.SchemaVersion, s.Kind, s.Role = inspectSchemaVersion, "dynamic", o.Role
	s.Timestamp, s.Tool, s.Labels = o.Now.UTC().Format(time.RFC3339), toolInfo(), o.Labels.Map()
	s.Hostname = in.read("/proc/sys/kernel/hostname").Value
	if o.Root != "/" {
		s.Root = o.Root
	}

	// CPU busy and steal over a short sample.
	h := DynHost{CPUBusyPct: -1, CPUStealPct: -1, MemAvailableBytes: -1, SwapUsedBytes: -1, SampleSeconds: o.CPUSample.Seconds()}
	a := in.read("/proc/stat")
	o.Sleep(o.CPUSample)
	b := in.read("/proc/stat")
	if a.ok() && b.ok() {
		x, y := parseProcStat(a.Value), parseProcStat(b.Value)
		if x != nil && y != nil {
			var total uint64
			for i := range y {
				total += y[i] - x[i]
			}
			idle := (y[3] - x[3]) + (y[4] - x[4])
			if total > 0 {
				h.CPUBusyPct = round3(float64(total-idle) / float64(total) * 100)
				h.CPUStealPct = round3(float64(y[7]-x[7]) / float64(total) * 100)
			}
		}
	}
	if r := in.read("/proc/meminfo"); r.ok() {
		h.MemAvailableBytes = parseMeminfoKB(r.Value, "MemAvailable:")
		if t, f := parseMeminfoKB(r.Value, "SwapTotal:"), parseMeminfoKB(r.Value, "SwapFree:"); t >= 0 && f >= 0 {
			h.SwapUsedBytes = t - f
		}
	}
	h.LoadAvg = in.read("/proc/loadavg")
	if h.LoadAvg.ok() {
		if f := strings.Fields(h.LoadAvg.Value); len(f) >= 3 {
			h.LoadAvg.Value = strings.Join(f[:3], " ")
		}
	}
	s.Host = h

	s.TCP = in.netCounters("/proc/net", true)
	s.Conntrack = in.count("/proc/sys/net/netfilter/nf_conntrack_count")
	if s.Conntrack.Status == readNotPresent {
		s.Conntrack.Status = "not present (conntrack not loaded)"
	}
	if r := in.read("/proc/net/ip_vs_conn"); r.ok() {
		n := int64(0)
		for i, line := range strings.Split(r.Value, "\n") {
			if i > 0 && strings.TrimSpace(line) != "" { // first line is the header
				n++
			}
		}
		s.IPVSConns = DynCount{Status: readOK, Value: n}
	} else {
		s.IPVSConns = DynCount{Status: r.Status}
		if r.Status == readNotPresent {
			s.IPVSConns.Status = "not present (IPVS not loaded)"
		}
	}

	want := map[string]bool{}
	for _, n := range o.Interfaces {
		want[n] = true
	}
	if entries, err := os.ReadDir(in.path("/sys/class/net")); err == nil {
		for _, e := range entries {
			if len(want) > 0 && !want[e.Name()] {
				continue
			}
			i := DynInterface{Name: e.Name(), Status: readOK, Counters: map[string]int64{}}
			for _, k := range ifaceCounters {
				if c := in.count("/sys/class/net/" + e.Name() + "/statistics/" + k); c.Status == readOK {
					i.Counters[k] = c.Value
				} else if len(i.Counters) == 0 {
					i.Status = c.Status
				}
			}
			if len(i.Counters) > 0 {
				i.Status = readOK
			}
			s.Interfaces = append(s.Interfaces, i)
		}
	}

	// Processes: the static reader finds them (comm, cgroup, netns).
	for _, sp := range in.processes(o.Processes) {
		base := "/proc/" + strconv.Itoa(sp.PID) + "/"
		p := DynProcess{Name: sp.Name, PID: sp.PID, NetNS: sp.NetNS,
			RSSBytes: DynCount{Status: readNotPresent}, Threads: DynCount{Status: readNotPresent},
			MemoryCurrent: DynCount{Status: readNotPresent}, CgroupEvents: NetCounters{Status: readNotPresent, Counters: map[string]int64{}, Gauges: map[string]int64{}}}
		if r := in.read(base + "status"); r.ok() {
			if v := parseMeminfoKB(r.Value, "VmRSS:"); v >= 0 {
				p.RSSBytes = DynCount{Status: readOK, Value: v}
			}
			for _, line := range strings.Split(r.Value, "\n") {
				if f := strings.Fields(line); len(f) == 2 && f[0] == "Threads:" {
					if v, ok := parseInt64(f[1]); ok {
						p.Threads = DynCount{Status: readOK, Value: v}
					}
				}
			}
		} else {
			p.RSSBytes, p.Threads = DynCount{Status: r.Status}, DynCount{Status: r.Status}
		}
		if fds, err := os.ReadDir(in.path(base + "fd")); err == nil {
			p.OpenFDs = DynCount{Status: readOK, Value: int64(len(fds))}
		} else {
			p.OpenFDs = DynCount{Status: classifyReadErr(err)}
		}
		if sp.Cgroup.ok() {
			dir := "/sys/fs/cgroup/" + strings.TrimPrefix(sp.Cgroup.Value, "/")
			p.MemoryCurrent = in.count(dir + "/memory.current")
			if r := in.read(dir + "/memory.events"); r.ok() {
				p.CgroupEvents.Status = readOK
				for _, line := range strings.Split(r.Value, "\n") {
					f := strings.Fields(line)
					for _, k := range cgroupEventKeys {
						if len(f) == 2 && f[0] == k {
							if v, ok := parseInt64(f[1]); ok {
								p.CgroupEvents.Counters[k] = v
							}
						}
					}
				}
			} else {
				p.CgroupEvents.Status = r.Status
			}
		}
		if sp.NetNS.Value == "own" {
			nc := in.netCounters("/proc/"+strconv.Itoa(sp.PID)+"/net", false)
			p.NetNSCounters = &nc
		}
		s.Processes = append(s.Processes, p)
	}
	return s
}

func countText(c DynCount) string {
	if c.Status != readOK {
		return "(" + c.Status + ")"
	}
	return strconv.FormatInt(c.Value, 10)
}

func bytesText(c DynCount) string {
	if c.Status != readOK {
		return "(" + c.Status + ")"
	}
	return fmtBytes(c.Value)
}

func sortedKeys(m map[string]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func renderNetCounters(p func(string, ...any), nc NetCounters) {
	if nc.Status != readOK {
		p("- %s", nc.Status)
		return
	}
	t := newMDTable("counter", "value")
	for _, k := range sortedKeys(nc.Counters) {
		t.row(k, fmt.Sprint(nc.Counters[k]))
	}
	for _, k := range sortedKeys(nc.Gauges) {
		t.row(k+" (gauge)", fmt.Sprint(nc.Gauges[k]))
	}
	t.write(p)
}

func renderDynamicMarkdown(s *DynamicSnapshot) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	p("# inspect dynamic — %s (%s)", s.Hostname, s.Role)
	p("")
	p("schema %d · %s · tunnelbench %s", s.SchemaVersion, s.Timestamp, toolVersionLine(s.Tool))
	p("")
	p("## Host")
	p("")
	cpu := "unknown"
	if s.Host.CPUBusyPct >= 0 {
		cpu = fmt.Sprintf("%.1f%% busy, %.1f%% steal over %.0f s", s.Host.CPUBusyPct, s.Host.CPUStealPct, s.Host.SampleSeconds)
	}
	p("- CPU: %s", cpu)
	p("- memory available: %s; swap used: %s", bytesText(DynCount{readOK, s.Host.MemAvailableBytes}), bytesText(DynCount{readOK, s.Host.SwapUsedBytes}))
	p("- load average: %s", readingText(s.Host.LoadAvg))
	p("- conntrack entries: %s; IPVS connections: %s", countText(s.Conntrack), countText(s.IPVSConns))
	p("")
	p("## Host TCP")
	p("")
	renderNetCounters(p, s.TCP)
	p("")
	p("## Interfaces")
	p("")
	it := newMDTable("interface", "rx bytes", "tx bytes", "rx packets", "tx packets", "rx errors", "tx errors", "rx dropped", "tx dropped")
	for _, i := range s.Interfaces {
		c := i.Counters
		it.row(i.Name, fmt.Sprint(c["rx_bytes"]), fmt.Sprint(c["tx_bytes"]), fmt.Sprint(c["rx_packets"]), fmt.Sprint(c["tx_packets"]),
			fmt.Sprint(c["rx_errors"]), fmt.Sprint(c["tx_errors"]), fmt.Sprint(c["rx_dropped"]), fmt.Sprint(c["tx_dropped"]))
	}
	it.write(p)
	p("")
	p("## Processes")
	p("")
	if len(s.Processes) == 0 {
		p("none requested (use --process name1,name2) or none found")
	}
	for _, x := range s.Processes {
		p("### %s (pid %d)", x.Name, x.PID)
		p("")
		p("- RSS %s, %s threads, %s open fds; cgroup memory.current %s; oom %d, oom_kill %d (%s)", bytesText(x.RSSBytes), countText(x.Threads),
			countText(x.OpenFDs), bytesText(x.MemoryCurrent), x.CgroupEvents.Counters["oom"], x.CgroupEvents.Counters["oom_kill"], x.CgroupEvents.Status)
		p("- network namespace: %s", readingText(x.NetNS))
		if x.NetNSCounters != nil {
			p("")
			renderNetCounters(p, *x.NetNSCounters)
		}
		p("")
	}
	return b.String()
}

// ---- inspect diff ----

// Severity of a "what grew" entry; lower sorts first.
const (
	sevCritical = iota
	sevWarning
	sevInfo
)

var severityName = map[int]string{sevCritical: "critical", sevWarning: "warning", sevInfo: "info"}

type problemDef struct {
	Severity int
	Meaning  string
}

// problemCounters: counters whose growth means trouble, with a severity and
// a one-line meaning. All in one place. Process restarts and disappearances
// are critical, counter resets are warnings (see diffDynamic).
var problemCounters = map[string]problemDef{
	"TcpExt.TCPRcvQDrop":              {sevWarning, "packets dropped for lack of TCP memory"},
	"TcpExt.TCPMemoryPressures":       {sevWarning, "TCP entered memory pressure"},
	"TcpExt.TCPMemoryPressuresChrono": {sevWarning, "milliseconds spent under TCP memory pressure"},
	"TcpExt.TCPRcvPruned":             {sevWarning, "received data pruned under memory pressure"},
	"TcpExt.TCPOFODrop":               {sevWarning, "out-of-order packets dropped (no memory to queue them)"},
	"TcpExt.TCPTimeouts":              {sevInfo, "retransmission timeouts: peers stopped answering in time"},
	"TcpExt.ListenOverflows":          {sevCritical, "accept queue full: new connections were dropped"},
	"TcpExt.ListenDrops":              {sevCritical, "connections dropped at a listening socket"},
	"Tcp.RetransSegs":                 {sevInfo, "segments retransmitted"},
	"Tcp.AttemptFails":                {sevInfo, "outbound connection attempts failed"},
	"Tcp.EstabResets":                 {sevInfo, "established connections were reset"},
	"softnet.dropped":                 {sevCritical, "packets dropped: a CPU's input backlog was full (netdev_max_backlog)"},
	"softnet.time_squeeze":            {sevInfo, "packet processing ran out of its time budget (CPU too busy)"},
	"rx_errors":                       {sevCritical, "receive errors on the interface"},
	"tx_errors":                       {sevCritical, "transmit errors on the interface"},
	"rx_dropped":                      {sevCritical, "received packets dropped by the interface or driver"},
	"tx_dropped":                      {sevCritical, "packets dropped before transmit"},
	"oom":                             {sevCritical, "the cgroup reached its memory limit"},
	"oom_kill":                        {sevCritical, "a process was killed by the memory limit"},
}

type grewEntry struct {
	sev  int
	text string
}

type CounterDelta struct {
	Scope  string `json:"scope"` // host, interface eth0, netns of gost (pid 1234), gost cgroup (pid 1234)
	Name   string `json:"name"`
	Before int64  `json:"before"`
	After  int64  `json:"after"`
	Delta  int64  `json:"delta"`
	Reset  bool   `json:"reset"` // the counter went down: reboot or process restart
}

type GaugeChange struct {
	Scope  string `json:"scope"`
	Name   string `json:"name"`
	Before string `json:"before"`
	After  string `json:"after"`
}

type ProcessMatch struct {
	Name      string `json:"name"`
	PIDBefore int    `json:"pid_before"` // 0: not running before
	PIDAfter  int    `json:"pid_after"`  // 0: not running after
	Status    string `json:"status"`     // same, restarted, gone, new
}

// DiffReport is inspect-diff-<role>-<host>-<UTC>.json.
type DiffReport struct {
	InspectHeader
	Before    string         `json:"before_timestamp"`
	After     string         `json:"after_timestamp"`
	Seconds   float64        `json:"seconds_between"`
	WhatGrew  []string       `json:"what_grew"`
	Processes []ProcessMatch `json:"processes"`
	Counters  []CounterDelta `json:"counters"`
	Gauges    []GaugeChange  `json:"gauges"`
}

func readDynamic(path string) (*DynamicSnapshot, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s DynamicSnapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: not an inspect JSON file: %w", path, err)
	}
	if s.Kind != "dynamic" || s.SchemaVersion != inspectSchemaVersion {
		return nil, fmt.Errorf("%s: kind %q, schema %d; inspect diff needs two dynamic snapshots (schema %d)", path, s.Kind, s.SchemaVersion, inspectSchemaVersion)
	}
	return &s, nil
}

func diffCounters(d *DiffReport, scope string, a, b map[string]int64) {
	for _, k := range sortedKeys(b) {
		av, ok := a[k]
		if !ok {
			continue
		}
		c := CounterDelta{Scope: scope, Name: k, Before: av, After: b[k], Delta: b[k] - av}
		if c.Delta < 0 {
			c.Reset, c.Delta = true, 0
		}
		d.Counters = append(d.Counters, c)
	}
}

func diffGauge(d *DiffReport, scope, name, before, after string) {
	d.Gauges = append(d.Gauges, GaugeChange{scope, name, before, after})
}

func diffGauges(d *DiffReport, scope string, a, b map[string]int64) {
	for _, k := range sortedKeys(b) {
		if av, ok := a[k]; ok {
			diffGauge(d, scope, k, strconv.FormatInt(av, 10), strconv.FormatInt(b[k], 10))
		}
	}
}

func diffDynamic(a, b *DynamicSnapshot, now time.Time) (*DiffReport, error) {
	if a.Hostname != b.Hostname || a.Role != b.Role {
		return nil, fmt.Errorf("the snapshots are of different hosts or roles (%s/%s and %s/%s); diff compares one host with itself",
			a.Hostname, a.Role, b.Hostname, b.Role)
	}
	var grew []grewEntry
	d := &DiffReport{Before: a.Timestamp, After: b.Timestamp, WhatGrew: []string{}, Processes: []ProcessMatch{}, Counters: []CounterDelta{}, Gauges: []GaugeChange{}}
	d.SchemaVersion, d.Kind, d.Role, d.Hostname = inspectSchemaVersion, "diff", b.Role, b.Hostname
	d.Timestamp, d.Tool, d.Labels = now.UTC().Format(time.RFC3339), toolInfo(), b.Labels
	if ta, err1 := time.Parse(time.RFC3339, a.Timestamp); err1 == nil {
		if tb, err2 := time.Parse(time.RFC3339, b.Timestamp); err2 == nil {
			d.Seconds = tb.Sub(ta).Seconds()
		}
	}
	diffCounters(d, "host", a.TCP.Counters, b.TCP.Counters)
	diffGauges(d, "host", a.TCP.Gauges, b.TCP.Gauges)
	diffGauge(d, "host", "MemAvailable", fmtBytes(a.Host.MemAvailableBytes), fmtBytes(b.Host.MemAvailableBytes))
	diffGauge(d, "host", "conntrack count", countText(a.Conntrack), countText(b.Conntrack))
	diffGauge(d, "host", "IPVS connections", countText(a.IPVSConns), countText(b.IPVSConns))
	for _, ib := range b.Interfaces {
		for _, ia := range a.Interfaces {
			if ia.Name == ib.Name {
				diffCounters(d, "interface "+ib.Name, ia.Counters, ib.Counters)
			}
		}
	}

	// Processes by name and PID: same PID -> compared; a name whose PID
	// changed -> restarted (counters of different processes are not diffed).
	used := map[int]bool{}
	for _, pa := range a.Processes {
		var match *DynProcess
		for i := range b.Processes {
			if pb := &b.Processes[i]; pb.Name == pa.Name && pb.PID == pa.PID {
				match = pb
			}
		}
		if match == nil {
			for i := range b.Processes {
				if pb := &b.Processes[i]; pb.Name == pa.Name && !used[pb.PID] && !pidIn(a.Processes, pb.Name, pb.PID) {
					d.Processes = append(d.Processes, ProcessMatch{pa.Name, pa.PID, pb.PID, "restarted"})
					grew = append(grew, grewEntry{sevCritical, fmt.Sprintf("%s restarted: pid %d -> %d — the process was replaced during the test (crash, OOM kill or redeploy)", pa.Name, pa.PID, pb.PID)})
					used[pb.PID] = true
					match = pb
					break
				}
			}
			if match == nil {
				d.Processes = append(d.Processes, ProcessMatch{pa.Name, pa.PID, 0, "gone"})
				grew = append(grew, grewEntry{sevCritical, fmt.Sprintf("%s (pid %d) is gone — it was not running at the second snapshot", pa.Name, pa.PID)})
				continue
			}
			// Restarted: the cgroup may be shared, so its events still compare.
			diffCounters(d, fmt.Sprintf("%s cgroup", pa.Name), pa.CgroupEvents.Counters, match.CgroupEvents.Counters)
			continue
		}
		used[match.PID] = true
		d.Processes = append(d.Processes, ProcessMatch{pa.Name, pa.PID, match.PID, "same"})
		scope := fmt.Sprintf("%s (pid %d)", pa.Name, pa.PID)
		diffGauge(d, scope, "RSS", bytesText(pa.RSSBytes), bytesText(match.RSSBytes))
		diffGauge(d, scope, "open fds", countText(pa.OpenFDs), countText(match.OpenFDs))
		diffGauge(d, scope, "threads", countText(pa.Threads), countText(match.Threads))
		diffGauge(d, scope, "memory.current", bytesText(pa.MemoryCurrent), bytesText(match.MemoryCurrent))
		diffCounters(d, fmt.Sprintf("%s cgroup", pa.Name), pa.CgroupEvents.Counters, match.CgroupEvents.Counters)
		if pa.NetNSCounters != nil && match.NetNSCounters != nil {
			ns := fmt.Sprintf("netns of %s (pid %d)", pa.Name, pa.PID)
			diffCounters(d, ns, pa.NetNSCounters.Counters, match.NetNSCounters.Counters)
			diffGauges(d, ns, pa.NetNSCounters.Gauges, match.NetNSCounters.Gauges)
		}
	}
	for _, pb := range b.Processes {
		if !used[pb.PID] && !pidIn(a.Processes, pb.Name, pb.PID) {
			d.Processes = append(d.Processes, ProcessMatch{pb.Name, 0, pb.PID, "new"})
		}
	}

	// What grew: problem counters that increased (and resets), most severe
	// first; the order within a level is kept.
	for _, c := range d.Counters {
		def, problem := problemCounters[c.Name]
		short := c.Name[strings.LastIndex(c.Name, ".")+1:]
		switch {
		case c.Reset:
			grew = append(grew, grewEntry{sevWarning, fmt.Sprintf("%s reset in %s (%d -> %d) — the counter restarted: reboot or process restart", short, c.Scope, c.Before, c.After)})
		case problem && c.Delta > 0:
			grew = append(grew, grewEntry{def.Severity, fmt.Sprintf("%s +%d in %s — %s", short, c.Delta, c.Scope, def.Meaning)})
		}
	}
	sort.SliceStable(grew, func(i, j int) bool { return grew[i].sev < grew[j].sev })
	for _, g := range grew {
		d.WhatGrew = append(d.WhatGrew, severityName[g.sev]+": "+g.text)
	}
	return d, nil
}

func pidIn(ps []DynProcess, name string, pid int) bool {
	for _, p := range ps {
		if p.Name == name && p.PID == pid {
			return true
		}
	}
	return false
}

func renderDiffMarkdown(d *DiffReport) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	p("# inspect diff — %s (%s)", d.Hostname, d.Role)
	p("")
	p("%s -> %s (%.0f s) · tunnelbench %s", d.Before, d.After, d.Seconds, toolVersionLine(d.Tool))
	p("")
	p("## What grew")
	p("")
	if len(d.WhatGrew) == 0 {
		p("nothing: no problem counter increased, no process restarted")
	}
	for _, w := range d.WhatGrew {
		p("- %s", w)
	}
	p("")
	p("## Processes")
	p("")
	if len(d.Processes) == 0 {
		p("none in the snapshots")
	} else {
		pt := newMDTable("process", "pid before", "pid after", "status")
		for _, x := range d.Processes {
			pt.row(x.Name, fmt.Sprint(x.PIDBefore), fmt.Sprint(x.PIDAfter), x.Status)
		}
		pt.write(p)
	}
	p("")
	p("## Counters")
	p("")
	ct := newMDTable("scope", "counter", "before", "after", "delta")
	for _, c := range d.Counters {
		delta := fmt.Sprintf("+%d", c.Delta)
		if c.Reset {
			delta = "reset"
		}
		ct.row(c.Scope, c.Name, fmt.Sprint(c.Before), fmt.Sprint(c.After), delta)
	}
	ct.write(p)
	p("")
	p("## Gauges")
	p("")
	gt := newMDTable("scope", "gauge", "before", "after")
	for _, g := range d.Gauges {
		gt.row(g.Scope, g.Name, g.Before, g.After)
	}
	gt.write(p)
	return b.String()
}

// ---- writers and commands ----

func writeInspect(dir, kind, role, host string, at time.Time, v any, md string) (jsonPath, mdPath string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	h := unsafeFileChars.ReplaceAllString(host, "_")
	if h == "" {
		h = "unknown-host"
	}
	base := filepath.Join(dir, fmt.Sprintf("inspect-%s-%s-%s-%s", kind, role, h, at.UTC().Format("20060102T150405Z")))
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", "", err
	}
	jsonPath, mdPath = base+".json", base+".md"
	if err := os.WriteFile(jsonPath, append(b, '\n'), 0o644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(mdPath, []byte(md), 0o644); err != nil {
		return jsonPath, "", err
	}
	return jsonPath, mdPath, nil
}

func runInspectDynamic(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("inspect dynamic", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var role, ifaces, procs, root string
	var labels *LabelSet
	resultsDir := "results"
	fs.StringVar(&role, "role", "", "")
	fs.StringVar(&ifaces, "interface", "", "")
	fs.StringVar(&procs, "process", "", "")
	fs.StringVar(&resultsDir, "results-dir", resultsDir, "")
	fs.StringVar(&root, "root", "/", "")
	fs.Var(labelFlag{&labels}, "label", "")
	if err := fs.Parse(args); err != nil {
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
	if fs.NArg() > 0 || !inspectRoles[role] {
		fmt.Fprintf(stderr, "error: --role is required: generator, worker, exit or other\n\n%s", inspectUsage)
		return exitUsage
	}
	if runtime.GOOS != "linux" {
		fmt.Fprintf(stderr, "error: inspect dynamic reads Linux /proc and /sys and works only on Linux (this is %s)\n", runtime.GOOS)
		return exitUsage
	}
	now := time.Now()
	s := collectDynamic(dynamicOptions{Root: root, Role: role, Interfaces: splitList(ifaces), Processes: splitList(procs), Labels: labels, Now: now})
	md := renderDynamicMarkdown(s)
	fmt.Fprint(stdout, md)
	jsonPath, mdPath, err := writeInspect(resultsDir, "dynamic", role, s.Hostname, now, s, md)
	if err != nil {
		fmt.Fprintf(stderr, "error: writing snapshot: %v\n", err)
		return exitFail
	}
	fmt.Fprintf(stdout, "\nsnapshot saved: %s\n                %s\n", mdPath, jsonPath)
	return exitPass
}

func runInspectDiff(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("inspect diff", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	resultsDir := "results"
	fs.StringVar(&resultsDir, "results-dir", resultsDir, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 2 {
		fmt.Fprintf(stderr, "error: usage: tunnelbench inspect diff [--results-dir DIR] BEFORE.json AFTER.json\n")
		return exitUsage
	}
	a, err := readDynamic(fs.Arg(0))
	if err == nil {
		var b *DynamicSnapshot
		if b, err = readDynamic(fs.Arg(1)); err == nil {
			now := time.Now()
			var d *DiffReport
			if d, err = diffDynamic(a, b, now); err == nil {
				md := renderDiffMarkdown(d)
				fmt.Fprint(stdout, md)
				jsonPath, mdPath, werr := writeInspect(resultsDir, "diff", d.Role, d.Hostname, now, d, md)
				if werr != nil {
					fmt.Fprintf(stderr, "error: writing diff: %v\n", werr)
					return exitFail
				}
				fmt.Fprintf(stdout, "\ndiff saved: %s\n            %s\n", mdPath, jsonPath)
				return exitPass
			}
		}
	}
	fmt.Fprintf(stderr, "error: %v\n", err)
	return exitUsage
}
