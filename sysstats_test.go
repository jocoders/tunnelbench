package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The generator host of the 2026-11-22 runs (1 vCPU, 2 GiB, kernel 6.8):
// tcp_mem 21975 29300 43950 pages, tcp_rmem default 131072 bytes, 4 KiB pages.
// Every tunnel is read slowly, so each socket keeps its default receive buffer
// (131072 B) full. 2500 tunnels + 1 canary need 2501 * 131072 = 327,811,072 B,
// i.e. 80,032 pages, while the kernel enters memory pressure at 29,300 pages
// (120,012,800 B) and starts dropping received in-window data.
const (
	genTCPMem  = "21975\t29300\t43950\n"
	genTCPRmem = "4096\t131072\t6291456\n"
)

func TestCheckTCPMemoryBudget(t *testing.T) {
	tests := []struct {
		name     string
		tunnels  int
		tcpMem   string
		wantErr  bool
		wantText []string
	}{
		{
			name:     "50x50 workload exceeds the 2 GiB generator's budget",
			tunnels:  2500,
			tcpMem:   genTCPMem,
			wantErr:  true,
			wantText: []string{"2500 tunnels", "80032 pages", "29300 pages"},
		},
		{
			name:    "fits below the pressure threshold",
			tunnels: 900, // (900+1) * 131072 = 118,095,872 B < 120,012,800 B
			tcpMem:  genTCPMem,
		},
		{
			name:    "2500 tunnels fit once the pressure threshold covers them",
			tunnels: 2500,
			tcpMem:  "60024 80032 120048\n",
		},
		{
			name:    "one page short is reported",
			tunnels: 2500,
			tcpMem:  "60024 80031 120048\n",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkTCPMemoryBudget(tc.tunnels, tc.tcpMem, genTCPRmem, 4096)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			for _, s := range tc.wantText {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not mention %q", err, s)
				}
			}
		})
	}
}

func TestCheckTCPMemoryBudgetMalformed(t *testing.T) {
	for _, c := range []struct{ mem, rmem string }{
		{"21975 29300", genTCPRmem},
		{genTCPMem, "4096 x 6291456"},
		{"", genTCPRmem},
	} {
		if err := checkTCPMemoryBudget(2500, c.mem, c.rmem, 4096); err == nil {
			t.Errorf("tcp_mem %q tcp_rmem %q: want a parse error, got nil", c.mem, c.rmem)
		}
	}
}

// Regression: kernel 6.8 names the pruned-data counter TcpExt "RcvPruned" (no
// TCP prefix). Requiring "TCPRcvPruned" dropped every snapshot, so the
// self-check said "not available on linux" on every Linux host.
const kernel68Netstat = `TcpExt: SyncookiesSent SyncookiesRecv SyncookiesFailed EmbryonicRsts PruneCalled RcvPruned OfoPruned OutOfWindowIcmps LockDroppedIcmps ArpFilter TW TWRecycled TWKilled PAWSActive PAWSEstab DelayedACKs DelayedACKLocked DelayedACKLost ListenOverflows ListenDrops TCPHPHits TCPPureAcks TCPHPAcks TCPRenoRecovery TCPSackRecovery TCPSACKReneging TCPSACKReorder TCPRenoReorder TCPTSReorder TCPFullUndo TCPPartialUndo TCPDSACKUndo TCPLossUndo TCPLostRetransmit TCPRenoFailures TCPSackFailures TCPLossFailures TCPFastRetrans TCPSlowStartRetrans TCPTimeouts TCPLossProbes TCPLossProbeRecovery TCPRenoRecoveryFail TCPSackRecoveryFail TCPRcvCollapsed TCPDSACKOldSent TCPDSACKOfoSent TCPDSACKRecv TCPDSACKOfoRecv TCPAbortOnData TCPAbortOnClose TCPAbortOnMemory TCPAbortOnTimeout TCPAbortOnLinger TCPAbortFailed TCPMemoryPressures TCPMemoryPressuresChrono TCPSACKDiscard TCPDSACKIgnoredOld TCPDSACKIgnoredNoUndo TCPSpuriousRTOs TCPMD5NotFound TCPMD5Unexpected TCPMD5Failure TCPSackShifted TCPSackMerged TCPSackShiftFallback TCPBacklogCoalesce TCPBacklogDrop PFMemallocDrop TCPMinTTLDrop TCPDeferAcceptDrop IPReversePathFilter TCPTimeWaitOverflow TCPReqQFullDoCookies TCPReqQFullDrop TCPRetransFail TCPRcvCoalesce TCPOFOQueue TCPOFODrop TCPOFOMerge TCPChallengeACK TCPSYNChallenge TCPFastOpenActive TCPFastOpenActiveFail TCPFastOpenPassive TCPFastOpenPassiveFail TCPFastOpenListenOverflow TCPFastOpenCookieReqd TCPFastOpenBlackhole TCPSpuriousRtxHostQueues BusyPollRxPackets TCPAutoCorking TCPFromZeroWindowAdv TCPToZeroWindowAdv TCPWantZeroWindowAdv TCPSynRetrans TCPOrigDataSent TCPHystartTrainDetect TCPHystartTrainCwnd TCPHystartDelayDetect TCPHystartDelayCwnd TCPACKSkippedSynRecv TCPACKSkippedPAWS TCPACKSkippedSeq TCPACKSkippedFinWait2 TCPACKSkippedTimeWait TCPACKSkippedChallenge TCPWinProbe TCPKeepAlive TCPMTUPFail TCPMTUPSuccess TCPDelivered TCPDeliveredCE TCPAckCompressed TCPZeroWindowDrop TCPRcvQDrop TCPWqueueTooBig TCPFastOpenPassiveAltKey TcpTimeoutRehash TcpDuplicateDataRehash TCPDSACKRecvSegs TCPDSACKIgnoredDubious TCPMigrateReqSuccess TCPMigrateReqFailure TCPPLBRehash TCPAORequired TCPAOBad TCPAOKeyNotFound TCPAOGood TCPAODroppedIcmps
TcpExt: 0 0 0 0 120 17 0 0 0 0 51234 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 4210 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 9 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 88628 0 0 0 0 0 0 0 0 0 0 0 0 0 0
IpExt: InNoRoutes InTruncatedPkts InMcastPkts OutMcastPkts InBcastPkts OutBcastPkts InOctets OutOctets InMcastOctets OutMcastOctets InBcastOctets OutBcastOctets InCsumErrors InNoECTPkts InECT1Pkts InECT0Pkts InCEPkts ReasmOverlaps
IpExt: 0 0 0 0 12 0 98765432100 87654321000 0 0 1200 0 0 912345678 0 1400 0 0
MPTcpExt: MPCapableSYNRX MPCapableSYNTX
MPTcpExt: 0 0
`

const kernel68SNMP = `Ip: Forwarding DefaultTTL InReceives InHdrErrors InAddrErrors ForwDatagrams InUnknownProtos InDiscards InDelivers OutRequests OutDiscards OutNoRoutes ReasmTimeout ReasmReqds ReasmOKs ReasmFails FragOKs FragFails FragCreates OutTransmits
Ip: 1 64 912345690 0 0 0 0 0 912345678 845678901 0 4 0 0 0 0 0 0 0 845678901
Icmp: InMsgs InErrors InCsumErrors InDestUnreachs InTimeExcds InParmProbs InSrcQuenchs InRedirects InEchos InEchoReps InTimestamps InTimestampReps InAddrMasks InAddrMaskReps OutMsgs OutErrors OutRateLimitGlobal OutRateLimitHost OutDestUnreachs OutTimeExcds OutParmProbs OutSrcQuenchs OutRedirects OutEchos OutEchoReps OutTimestamps OutTimestampReps OutAddrMasks OutAddrMaskReps
Icmp: 310 0 0 290 0 0 0 0 20 0 0 0 0 0 40 0 0 0 20 0 0 0 0 0 20 0 0 0 0
Tcp: RtoAlgorithm RtoMin RtoMax MaxConn ActiveOpens PassiveOpens AttemptFails EstabResets CurrEstab InSegs OutSegs RetransSegs InErrs OutRsts InCsumErrors
Tcp: 1 200 120000 -1 182345 2210 120 845 2504 900123456 845000123 61234 2 9123 0
Udp: InDatagrams NoPorts InErrors OutDatagrams RcvbufErrors SndbufErrors InCsumErrors IgnoredMulti MemErrors
Udp: 120345 12 0 120400 0 0 0 0 0
UdpLite: InDatagrams NoPorts InErrors OutDatagrams RcvbufErrors SndbufErrors InCsumErrors IgnoredMulti MemErrors
UdpLite: 0 0 0 0 0 0 0 0 0
`

const kernel68Sockstat = `sockets: used 5321
TCP: inuse 2504 orphan 3 tw 51234 alloc 2510 mem 187456
UDP: inuse 4 mem 2
UDPLITE: inuse 0
RAW: inuse 0
FRAG: inuse 0 memory 0
`

func TestParseTCPSnapshotKernel68(t *testing.T) {
	s, err := parseTCPSnapshot(kernel68Netstat, kernel68SNMP, kernel68Sockstat)
	if err != nil || !s.ok {
		t.Fatalf("kernel 6.8 sample: ok=%v err=%v", s.ok, err)
	}
	want := tcpCounters{RcvQDrop: 88628, MemoryPressures: 3, RcvPruned: 17, OFODrop: 9, Timeouts: 4210,
		RetransSegs: 61234, OutSegs: 845000123, InSegs: 900123456}
	if s.counters != want || s.memPages != 187456 || s.inUse != 2504 {
		t.Errorf("snapshot %+v mem %d inuse %d\nwant %+v mem 187456 inuse 2504", s.counters, s.memPages, s.inUse, want)
	}

	// A missing field is reported by name instead of being swallowed.
	dir := t.TempDir()
	broken := strings.Replace(kernel68Netstat, " RcvPruned ", " SomethingElse ", 1)
	paths := map[*string]string{&procNetNetstat: broken, &procNetSNMP: kernel68SNMP, &procNetSockstat: kernel68Sockstat}
	for p, text := range paths {
		old := *p
		*p = filepath.Join(dir, filepath.Base(old))
		t.Cleanup(func() { *p = old })
		if err := os.WriteFile(*p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if s := readTCPSnapshot(); s.ok || !strings.Contains(s.failure, "field RcvPruned") {
		t.Errorf("broken netstat: ok=%v failure %q, want it to name field RcvPruned", s.ok, s.failure)
	}
	r := &Runner{cfg: selfCheckCfg, tcpStart: tcpSnapshot{failure: "open /proc/net/netstat: permission denied"}, tcpPeakPages: -1, tcpPeakPagesStdy: -1}
	if h := r.generatorHealth(false, GeneratorReport{}); h.UnavailableReason != "kernel TCP counters not readable: open /proc/net/netstat: permission denied" {
		t.Errorf("reason %q", h.UnavailableReason)
	}
}
