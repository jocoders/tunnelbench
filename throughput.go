package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	workloadThroughput = "throughput"

	defaultMaxBytes       = int64(10e9) // 10 GB
	defaultSaturationGain = 0.10
	// A byte-limit stop still yields a verdict when steady state lasted
	// at least this long; otherwise the run is INCOMPLETE.
	minSteadyForByteLimit = 30 * time.Second
	throughputBufSize     = 32 << 10
	// throughputGuardEvery is how often the byte guard checks the total.
	throughputGuardEvery = 100 * time.Millisecond
)

func (c Config) isThroughput() bool { return c.Workload == workloadThroughput }

// unpacedCopy reads and discards the body as fast as the tunnel delivers,
// counting payload for the customer and the slot. A read that sees no
// bytes for stall fails, exactly as in the paced copy.
func unpacedCopy(ctx context.Context, conn net.Conn, body io.Reader, c *customer, s *slot, buf []byte, stall time.Duration) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_ = conn.SetReadDeadline(time.Now().Add(stall))
		k, rerr := body.Read(buf)
		if k > 0 {
			c.bytes.Add(int64(k))
			s.bytes.Add(int64(k))
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// ---- --max-bytes: decimal (kB MB GB TB) or binary (KiB MiB GiB TiB) ----

func parseByteSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		mult   float64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"kB", 1e3}, {"KB", 1e3}, {"B", 1}}
	mult := 1.0
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.mult
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v*mult > 1e18 {
		return 0, errors.New("--max-bytes must be a size such as 10GB, 500MB or 0 (unlimited)")
	}
	return int64(v * mult), nil
}

type byteSizeFlag struct{ dst *int64 }

func (f byteSizeFlag) String() string { return "" }
func (f byteSizeFlag) Set(s string) error {
	v, err := parseByteSize(s)
	if err != nil {
		return err
	}
	*f.dst = v
	return nil
}

// ---- per-window throughput samples (control goroutine) ----

type tpSample struct {
	t     time.Time
	total int64 // payload bytes of all customers
}

func (r *Runner) totalBytes() int64 {
	var n int64
	for _, c := range r.customers {
		n += c.bytes.Load()
	}
	return n
}

func (r *Runner) slotBytes() []int64 {
	out := make([]int64, len(r.slots))
	for i, s := range r.slots {
		out[i] = s.bytes.Load()
	}
	return out
}

// throughputMark records a sample for measure window i; start/end also
// snapshot every slot's bytes (per-tunnel rates).
func (r *Runner) throughputMark(i int, now time.Time, edge string) {
	if !r.cfg.isThroughput() || i < 0 || i >= len(r.sched) || r.sched[i].kind != windowMeasure {
		return
	}
	ws := &r.wins[i]
	ws.tpSamples = append(ws.tpSamples, tpSample{now, r.totalBytes()})
	switch edge {
	case "start":
		ws.slotStart = r.slotBytes()
	case "end":
		ws.slotEnd = r.slotBytes()
	}
}

// ---- reporting ----

type MbpsStats struct {
	Samples int     `json:"samples"`
	P50     float64 `json:"p50"`
	P10     float64 `json:"p10"`
	Max     float64 `json:"max"`
	Mean    float64 `json:"mean"`
}

type TunnelMbps struct {
	Tunnels int     `json:"tunnels"`
	P50     float64 `json:"p50"`
	P10     float64 `json:"p10"`
}

// windowThroughput computes the aggregate Mbit/s per sample interval
// (about one second) and the per-tunnel Mbit/s over window ws for its
// first `tunnels` slots.
func windowThroughput(ws winStats, tunnels int) (MbpsStats, TunnelMbps) {
	var agg MbpsStats
	var rates []float64
	for k := 1; k < len(ws.tpSamples); k++ {
		a, b := ws.tpSamples[k-1], ws.tpSamples[k]
		if secs := b.t.Sub(a.t).Seconds(); secs >= 0.05 {
			rates = append(rates, float64(b.total-a.total)*8/secs/1e6)
		}
	}
	if n := len(ws.tpSamples); n >= 2 {
		first, last := ws.tpSamples[0], ws.tpSamples[n-1]
		if secs := last.t.Sub(first.t).Seconds(); secs > 0 {
			agg.Mean = round3(float64(last.total-first.total) * 8 / secs / 1e6)
		}
	}
	if len(rates) > 0 {
		sort.Float64s(rates)
		agg.Samples, agg.P50, agg.P10, agg.Max = len(rates), round3(percentile(rates, 0.5)), round3(percentile(rates, 0.1)), round3(rates[len(rates)-1])
	}
	var tun TunnelMbps
	secs := ws.end.Sub(ws.start).Seconds()
	if secs > 0 && len(ws.slotStart) >= tunnels && len(ws.slotEnd) >= tunnels && tunnels > 0 {
		per := make([]float64, tunnels)
		for i := 0; i < tunnels; i++ {
			per[i] = float64(ws.slotEnd[i]-ws.slotStart[i]) * 8 / secs / 1e6
		}
		sort.Float64s(per)
		tun = TunnelMbps{Tunnels: tunnels, P50: round3(percentile(per, 0.5)), P10: round3(percentile(per, 0.1))}
	}
	return agg, tun
}

// ThroughputReport is the JSON "throughput" section (throughput workload).
type ThroughputReport struct {
	Steady       MbpsStats        `json:"steady_aggregate_mbps"` // per ~1 s sample
	PerTunnel    TunnelMbps       `json:"steady_per_tunnel_mbps"`
	TTFBMs       LatencyStats     `json:"steady_time_to_first_byte_ms"`
	Stalls       int64            `json:"steady_body_stalls"`
	Errors       map[string]int64 `json:"steady_errors"`
	TotalPayload int64            `json:"total_payload_bytes"` // whole run
	MaxBytes     int64            `json:"max_bytes"`           // 0 = unlimited
	ByteLimitHit bool             `json:"byte_limit_reached"`
	MinMbps      *float64         `json:"min_mbps"` // null when --min-mbps was not given
	ResultLine   string           `json:"result_line"`
	// Saturation is present for a stepped throughput run.
	Saturation *SaturationReport `json:"saturation,omitempty"`
	// GeneratorHint is set when the generator's CPU was above 85%: in this
	// workload the generator's own NIC and CPU are common bottlenecks.
	GeneratorHint string `json:"generator_hint,omitempty"`
}

type SaturationReport struct {
	Found       bool    `json:"found"`
	Step        int     `json:"step"`         // first saturated step
	FromTunnels int     `json:"from_tunnels"` // tunnels of the step before it
	ApproxMbps  float64 `json:"approx_mbps"`
	Gain        float64 `json:"min_gain"` // --saturation-gain
	Text        string  `json:"text"`
}

func throughputResultLine(agg MbpsStats, tunnels int) string {
	return fmt.Sprintf("throughput: p50 %.1f Mbit/s (p10 %.1f, max %.1f) over %d tunnels", agg.P50, agg.P10, agg.Max, tunnels)
}

const throughputCPUHint = "the generator's CPU was above 85%: in the throughput workload the generator's own NIC and CPU are common bottlenecks; compare with a --direct run of the same parameters"

// throughputReport builds the section. The caller holds r.mu.
func (r *Runner) throughputReport(rep *Report) *ThroughputReport {
	t := &ThroughputReport{Errors: map[string]int64{}, MaxBytes: r.cfg.MaxBytes, ByteLimitHit: r.stoppedByteLimit, TotalPayload: r.totalBytes()}
	if r.cfg.MinMbps > 0 {
		v := r.cfg.MinMbps
		t.MinMbps = &v
	}
	last := len(r.sched) - 1
	if r.wins[last].reached {
		t.Steady, t.PerTunnel = windowThroughput(r.wins[last], r.sched[last].clients*r.cfg.ConnsPerClient)
	}
	t.TTFBMs = rep.Latency.FirstByte.Steady
	for k, v := range rep.Steady.Errors {
		t.Errors[k] = v
	}
	t.Stalls = rep.Steady.Errors["body_stall_timeout"]
	t.ResultLine = throughputResultLine(t.Steady, rep.Workload.TotalTunnels)
	if r.cfg.Steps != nil {
		// Stepped: the result line names the best measured step.
		best, tunnels := MbpsStats{}, 0
		for _, s := range rep.Steps {
			if s.Throughput != nil && s.Throughput.Aggregate.P50 > best.P50 {
				best, tunnels = s.Throughput.Aggregate, s.Tunnels
			}
		}
		t.ResultLine = throughputResultLine(best, tunnels)
	}
	if g := rep.GenHealth; g.HostCPUBusyPctAvg > suspectHostCPUBusyPctMax {
		t.GeneratorHint = throughputCPUHint
	}
	for _, s := range rep.Steps {
		if s.Generator.HostCPUBusyPctAvg > suspectHostCPUBusyPctMax {
			t.GeneratorHint = throughputCPUHint
		}
	}
	return t
}

// throughputStatus is the status of a non-stepped throughput run before the
// generator INVALID rule (applied afterwards, as for every workload).
func throughputStatus(rep *Report, interrupted, hasSteady, byteLimit bool, steadySecs, minMbps float64) (string, []string) {
	t := rep.Throughput
	switch {
	case interrupted:
		return statusIncomplete, []string{"run was interrupted; an interrupted run cannot pass (" + t.ResultLine + ")"}
	case !hasSteady && byteLimit:
		return statusIncomplete, []string{fmt.Sprintf("stopped: byte limit reached (%s) before steady state began", fmtBytes(t.MaxBytes))}
	case !hasSteady:
		return statusIncomplete, []string{"steady state was never reached"}
	case byteLimit && steadySecs < minSteadyForByteLimit.Seconds():
		return statusIncomplete, []string{fmt.Sprintf("stopped: byte limit reached (%s) after %.0f s of steady state; at least %.0f s are needed for a verdict (%s)",
			fmtBytes(t.MaxBytes), steadySecs, minSteadyForByteLimit.Seconds(), t.ResultLine)}
	}
	var reasons []string
	c := rep.Criteria
	if rep.Steady.PayloadBytes == 0 {
		reasons = append(reasons, "no payload was delivered during steady state")
	}
	if c.ErrorRateEvaluated && c.ErrorRateExceeded {
		reasons = append(reasons, fmt.Sprintf("steady-state error rate was %.3f%% (%d errors over %d units); threshold %.3f%%",
			c.ErrorRate*100, c.ErrorRateErrors, c.ErrorRateUnits, c.MaxErrorRate*100))
	}
	if minMbps > 0 && t.Steady.P50 < minMbps {
		reasons = append(reasons, fmt.Sprintf("steady p50 aggregate %.1f Mbit/s < --min-mbps %.1f", t.Steady.P50, minMbps))
	}
	if len(reasons) > 0 {
		return statusFail, append(reasons, t.ResultLine)
	}
	return statusPass, []string{}
}

// markSaturation sets Result "saturated" on ok steps whose p50 grew less
// than gain over the previous measured step, and summarizes the first one.
func markSaturation(steps []StepReport, gain float64) *SaturationReport {
	sat := &SaturationReport{Gain: gain}
	var prev *StepReport
	for i := range steps {
		s := &steps[i]
		if s.Throughput == nil || (s.Result != stepOK && s.Result != stepSaturated) {
			prev = nil
			continue
		}
		if prev != nil && prev.Throughput.Aggregate.P50 > 0 {
			g := s.Throughput.Aggregate.P50/prev.Throughput.Aggregate.P50 - 1
			s.Throughput.GainVsPrevious = ptr(round3(g))
			if g < gain {
				s.Result = stepSaturated
				s.ResultReasons = append(s.ResultReasons, fmt.Sprintf("p50 aggregate %.1f Mbit/s grew %.1f%% over step %d (%.1f Mbit/s), less than %.0f%%",
					s.Throughput.Aggregate.P50, g*100, prev.Step, prev.Throughput.Aggregate.P50, gain*100))
				if !sat.Found {
					sat.Found, sat.Step, sat.FromTunnels = true, s.Step, prev.Tunnels
					sat.ApproxMbps = round3(math.Max(s.Throughput.Aggregate.P50, prev.Throughput.Aggregate.P50))
				}
			}
		}
		prev = s
	}
	if sat.Found {
		sat.Text = fmt.Sprintf("throughput saturates at ≈ %.1f Mbit/s from %d tunnels (step %d grew less than %.0f%%)", sat.ApproxMbps, sat.FromTunnels, sat.Step, gain*100)
	} else {
		sat.Text = fmt.Sprintf("no saturation found: every step grew at least %.0f%%", gain*100)
	}
	return sat
}
