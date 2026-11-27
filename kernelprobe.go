package main

import "sync/atomic"

type atomicUint64 = atomic.Uint64

// kernelProbe is every host-kernel reading the generator self-check uses.
// Runner holds one (r.kernel); procKernel reads the real /proc files, and
// tests inject healthyKernel so they never depend on the host's TCP
// counters or CPU load.
type kernelProbe interface {
	tcpSnapshot() tcpSnapshot // /proc/net/netstat, snmp, sockstat
	tcpSysctls() TCPSysctls   // /proc/sys/net/ipv4/tcp_{mem,rmem,wmem}
	tcpMemPages() int64       // sockstat TCP mem only; -1 if unavailable
	cpuStat() []uint64        // aggregate /proc/stat cpu line; nil if unavailable
}

type procKernel struct{}

func (procKernel) tcpSnapshot() tcpSnapshot { return readTCPSnapshot() }
func (procKernel) tcpSysctls() TCPSysctls   { return readTCPSysctls() }
func (procKernel) tcpMemPages() int64       { return readSockstatMem() }
func (procKernel) cpuStat() []uint64        { return readProcStat() }

// defaultKernel is what newRunner installs. Only a build with the
// kernelstub tag (used by the e2e tests) replaces it.
var defaultKernel kernelProbe = procKernel{}

// healthyKernel reports a fixed healthy host for tests: counters that grow
// without receive-queue drops or memory pressure, TCP memory far below the
// pressure value, and 10% CPU busy with no steal. It is safe for
// concurrent use; every call advances the counters a little.
type healthyKernel struct{ n *countingClock }

type countingClock struct{ ticks atomicUint64 }

func newHealthyKernel() healthyKernel { return healthyKernel{n: &countingClock{}} }

func (k healthyKernel) tick() uint64 { return k.n.ticks.Add(1) }

func (k healthyKernel) tcpSnapshot() tcpSnapshot {
	t := k.tick()
	return tcpSnapshot{ok: true, memPages: 100, inUse: 10, counters: tcpCounters{
		InSegs: 1000 * t, OutSegs: 800 * t, RetransSegs: t / 100,
	}}
}

func (healthyKernel) tcpSysctls() TCPSysctls {
	return TCPSysctls{TCPMemPages: []uint64{29301, 39068, 58602}, TCPRmemBytes: []uint64{4096, 131072, 6291456},
		TCPWmemBytes: []uint64{4096, 16384, 4194304}, PageSize: 4096}
}

func (healthyKernel) tcpMemPages() int64 { return 100 }

// cpuStat: user nice system idle iowait irq softirq steal, advancing by 10
// busy and 90 idle jiffies per call.
func (k healthyKernel) cpuStat() []uint64 {
	t := k.tick()
	return []uint64{10 * t, 0, 0, 90 * t, 0, 0, 0, 0}
}
