package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"sort"
	"syscall"
	"time"
)

const (
	workloadSlow = "slow"
	workloadHold = "hold"

	defaultHoldProbeInterval = 30 * time.Second
	// holdProbeTimeout bounds one probe (request written -> response read);
	// it reuses the response-header timeout of the slow workload.
	holdProbeTimeout = headerTimeout
	// holdMaxProbeBody is the most body a probe may carry; Range: bytes=0-0
	// asks for one byte. A larger body means the server ignored Range.
	holdMaxProbeBody = 64

	// Idle-timeout signature: at least this many abnormal drops whose
	// tunnel lifetimes lie within +/- holdIdleTolerance of their centre.
	holdIdleMinDrops  = 5
	holdIdleTolerance = 0.05
)

func (c Config) isHold() bool { return c.Workload == workloadHold }

// holdResult is what the per-tunnel reader goroutine saw: a probe response
// (body fully read) or the error that ended the connection.
type holdResult struct {
	status int
	body   int
	err    error
	conn   error // how the connection itself ended, if it did
}

// hold keeps one tunnel open without downloading: every probe interval
// (first one at a random phase) it sends GET <file> with Range: bytes=0-0 on
// the same tunnel and reads the response fully. A reader goroutine blocks on
// the connection the whole time, so a close or reset while idle is noticed
// when it happens (and its lifetime measured); a read deadline cannot be
// used for that because a timed-out TLS read breaks the connection. Any
// failure ends the tunnel as an error; it never ends cleanly.
func (r *Runner) hold(ctx context.Context, conn net.Conn) error {
	br, cr := newResponseReader(conn, 4096)
	results := make(chan holdResult)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			resp, _, err := r.d.readResponse(br, cr)
			res := holdResult{err: err, conn: cr.err}
			if err == nil {
				res.status = resp.StatusCode
				n, berr := io.Copy(io.Discard, io.LimitReader(resp.Body, holdMaxProbeBody+1))
				res.body = int(n)
				switch {
				case berr != nil:
					res.err, res.conn = berr, cr.err
				case n > holdMaxProbeBody:
					res.err = &benchError{"hold_probe_body_too_large", fmt.Sprintf("probe body exceeds %d bytes; the server ignored Range", holdMaxProbeBody)}
				}
			}
			select {
			case results <- res:
			case <-done:
				return
			}
			if res.err != nil {
				return
			}
		}
	}()

	interval := r.cfg.HoldProbeInterval
	next := time.NewTimer(time.Duration(rand.Int63n(int64(interval)) + 1)) // random phase per tunnel
	defer next.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case x := <-results: // nothing was asked: the tunnel ended (or spoke) while idle
			return r.holdIdleError(x)
		case <-next.C:
		}
		_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		sent := time.Now()
		if _, err := io.WriteString(conn, r.holdRequest); err != nil {
			r.recordProbe(0, 0, true)
			return r.d.wrap("hold_probe_write_error", err)
		}
		timeout := time.NewTimer(holdProbeTimeout)
		select {
		case <-ctx.Done():
			timeout.Stop()
			return ctx.Err()
		case <-timeout.C:
			r.recordProbe(0, 0, true)
			return &benchError{"hold_probe_timeout", fmt.Sprintf("no probe response within %s", holdProbeTimeout)}
		case x := <-results:
			timeout.Stop()
			if err := r.holdProbeError(x); err != nil {
				r.recordProbe(0, 0, true)
				return err
			}
			r.recordProbe(time.Since(sent), x.body, false)
		}
		next.Reset(interval)
	}
}

func holdConnCategory(err, connErr error) string {
	both := errors.Join(err, connErr)
	switch {
	case isTimeout(both):
		return "timeout"
	case errors.Is(both, syscall.ECONNRESET) || errors.Is(both, syscall.EPIPE):
		return "reset"
	case errors.Is(both, io.EOF) || errors.Is(both, io.ErrUnexpectedEOF):
		return "closed"
	}
	return ""
}

// holdProbeError categorizes a probe's outcome (nil: a good probe).
func (r *Runner) holdProbeError(x holdResult) error {
	var be *benchError
	if errors.As(x.err, &be) && be.Category == "hold_probe_body_too_large" {
		return be
	}
	if x.err != nil {
		if c := holdConnCategory(x.err, x.conn); c != "" {
			return r.d.wrap("hold_probe_"+c, x.err)
		}
		return r.d.wrap("hold_probe_protocol_error", x.err)
	}
	if x.status != http.StatusPartialContent && x.status != http.StatusOK {
		return &benchError{fmt.Sprintf("hold_probe_status_%d", x.status), "probe answered with HTTP " + fmt.Sprint(x.status)}
	}
	return nil
}

// holdIdleError categorizes what the reader saw while no probe was out.
func (r *Runner) holdIdleError(x holdResult) error {
	if x.err == nil {
		return &benchError{"hold_idle_unexpected_data", "the server sent a response while no probe was outstanding"}
	}
	switch holdConnCategory(x.err, x.conn) {
	case "reset":
		return r.d.wrap("hold_idle_reset", x.err)
	case "closed":
		return r.d.wrap("hold_idle_closed", x.err)
	}
	return r.d.wrap("hold_idle_error", x.err)
}

// recordProbe records one probe in the current phase and window.
func (r *Runner) recordProbe(lat time.Duration, body int, failed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ph := r.phaseIdxLocked()
	if ph < 0 {
		return
	}
	for _, m := range []*phaseMetrics{&r.m[ph], r.winBucketLocked()} {
		if m == nil {
			continue
		}
		m.probes++
		m.probeBytes += int64(body)
		if failed {
			m.probeFailures++
		} else {
			m.probeLat = appendCapped(m.probeLat, lat)
		}
	}
}

// ---- reporting ----

type HoldPhase struct {
	Probes         int64        `json:"probes"`
	ProbeFailures  int64        `json:"probe_failures"`
	ProbeBodyBytes int64        `json:"probe_body_bytes"`
	ProbeLatencyMs LatencyStats `json:"probe_latency_ms"` // successful probes
	AbnormalDrops  int64        `json:"abnormal_drops"`
	LiveTunnelsMin int          `json:"live_tunnels_min"`
	LiveTunnelsAvg float64      `json:"live_tunnels_avg"`
	LiveTunnelsMax int          `json:"live_tunnels_max"`
}

type LifetimeBucket struct {
	Label string  `json:"label"`
	FromS float64 `json:"from_s"`
	ToS   float64 `json:"to_s"` // -1: no upper bound
	Count int     `json:"count"`
}

type IdleTimeoutHint struct {
	ApproxSeconds float64 `json:"approx_seconds"`
	Drops         int     `json:"drops"`
	MinSeconds    float64 `json:"min_s"`
	MaxSeconds    float64 `json:"max_s"`
	Text          string  `json:"text"`
}

// HoldReport is the JSON "hold" section (hold workload only).
type HoldReport struct {
	ProbeIntervalSeconds float64   `json:"probe_interval_seconds"`
	ProbeTimeoutSeconds  float64   `json:"probe_timeout_seconds"`
	Startup              HoldPhase `json:"startup"`
	Steady               HoldPhase `json:"steady_state"`
	// Lifetime at drop: for every abnormal drop of the run, how long the
	// tunnel had been up.
	LifetimeDrops     int              `json:"lifetime_drops"`
	LifetimeHistogram []LifetimeBucket `json:"lifetime_histogram"`
	IdleTimeout       *IdleTimeoutHint `json:"possible_idle_timeout"` // null when no signature
}

var lifetimeEdges = []struct {
	label string
	to    float64 // seconds; -1 = open
}{{"<1s", 1}, {"1-10s", 10}, {"10-30s", 30}, {"30-60s", 60}, {"1-5m", 300}, {"5-15m", 900}, {"15-30m", 1800}, {"30-60m", 3600}, {">=1h", -1}}

func lifetimeHistogram(ls []time.Duration) []LifetimeBucket {
	out := make([]LifetimeBucket, len(lifetimeEdges))
	from := 0.0
	for i, e := range lifetimeEdges {
		out[i] = LifetimeBucket{Label: e.label, FromS: from, ToS: e.to}
		from = e.to
	}
	for _, l := range ls {
		s := l.Seconds()
		for i, e := range lifetimeEdges {
			if e.to < 0 || s < e.to {
				out[i].Count++
				break
			}
		}
	}
	return out
}

// idleTimeoutHint finds the largest group of at least holdIdleMinDrops
// lifetimes that lie within +/- 5% of the group's centre: the signature of
// something closing tunnels after a fixed idle time.
func idleTimeoutHint(ls []time.Duration) *IdleTimeoutHint {
	if len(ls) < holdIdleMinDrops {
		return nil
	}
	s := make([]float64, len(ls))
	for i, l := range ls {
		s[i] = l.Seconds()
	}
	sort.Float64s(s)
	ratio := (1 + holdIdleTolerance) / (1 - holdIdleTolerance) // max/min of a +/-5% band
	bestI, bestJ := -1, -1
	j := 0
	for i := range s {
		if j < i {
			j = i
		}
		for j+1 < len(s) && s[j+1] <= s[i]*ratio {
			j++
		}
		if s[i] > 0 && j-i+1 >= holdIdleMinDrops && j-i > bestJ-bestI {
			bestI, bestJ = i, j
		}
	}
	if bestI < 0 {
		return nil
	}
	lo, hi := s[bestI], s[bestJ]
	h := &IdleTimeoutHint{ApproxSeconds: round3((lo + hi) / 2), Drops: bestJ - bestI + 1, MinSeconds: round3(lo), MaxSeconds: round3(hi)}
	f := "%.0f"
	if hi < 100 {
		f = "%.1f"
	}
	if hi < 10 {
		f = "%.2f"
	}
	h.Text = fmt.Sprintf("possible idle timeout ≈ "+f+" s (%d tunnels dropped at "+f+"–"+f+" s)", h.ApproxSeconds, h.Drops, lo, hi)
	return h
}

// holdReport builds the hold section. The caller holds r.mu.
func (r *Runner) holdReport(rep *Report) *HoldReport {
	h := &HoldReport{ProbeIntervalSeconds: r.cfg.HoldProbeInterval.Seconds(), ProbeTimeoutSeconds: holdProbeTimeout.Seconds()}
	phase := func(m *phaseMetrics) HoldPhase {
		return HoldPhase{Probes: m.probes, ProbeFailures: m.probeFailures, ProbeBodyBytes: m.probeBytes,
			ProbeLatencyMs: latencyStats(m.probeLat), AbnormalDrops: m.drops - m.cleanCloses}
	}
	h.Startup, h.Steady = phase(&r.m[phaseStartup]), phase(&r.m[phaseSteady])
	total := float64(rep.Workload.TotalTunnels)
	if secs := rep.Startup.ActualSeconds; secs > 0 {
		h.Startup.LiveTunnelsAvg = round3(total - rep.Startup.MissingTunnelSeconds/secs)
	}
	h.Steady.LiveTunnelsMin, h.Steady.LiveTunnelsMax = rep.Steady.LiveTunnelsMin, rep.Steady.LiveTunnelsMax
	if secs := rep.Steady.ActualSeconds; secs > 0 {
		h.Steady.LiveTunnelsAvg = round3(total - rep.Steady.MissingTunnelSeconds/secs)
	}
	all := append(append([]time.Duration(nil), r.m[phaseStartup].lifetimes...), r.m[phaseSteady].lifetimes...)
	h.LifetimeDrops = len(all)
	h.LifetimeHistogram = lifetimeHistogram(all)
	h.IdleTimeout = idleTimeoutHint(all)
	return h
}
