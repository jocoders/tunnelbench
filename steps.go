package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	defaultStepRamp     = 30 * time.Second
	defaultStepDuration = 3 * time.Minute
	minSteps, maxSteps  = 2, 20
)

// StepPlan is the --steps list of cumulative client counts.
type StepPlan struct{ Counts []int }

func (p *StepPlan) Max() int { return p.Counts[len(p.Counts)-1] }

func (p *StepPlan) String() string {
	parts := make([]string, len(p.Counts))
	for i, n := range p.Counts {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

func parseSteps(s string) (*StepPlan, error) {
	fields := strings.Split(s, ",")
	if len(fields) < minSteps || len(fields) > maxSteps {
		return nil, fmt.Errorf("--steps needs %d to %d comma-separated client counts", minSteps, maxSteps)
	}
	p := &StepPlan{}
	for _, f := range fields {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		switch {
		case err != nil || n <= 0:
			return nil, errors.New("--steps values must be positive whole numbers")
		case n > maxClients:
			return nil, fmt.Errorf("--steps values must be at most %d", maxClients)
		case len(p.Counts) > 0 && n <= p.Counts[len(p.Counts)-1]:
			return nil, errors.New("--steps must be strictly increasing (cumulative client counts)")
		}
		p.Counts = append(p.Counts, n)
	}
	return p, nil
}

type stepsFlag struct{ dst **StepPlan }

func (f stepsFlag) String() string { return "" }
func (f stepsFlag) Set(s string) error {
	if *f.dst != nil {
		return errors.New("--steps given twice")
	}
	p, err := parseSteps(s)
	if err != nil {
		return err
	}
	*f.dst = p
	return nil
}

// ---- schedule of windows ----

type windowKind int

const (
	windowRamp windowKind = iota
	windowMeasure
)

// window is one stretch of the run. A normal run is exactly
// [ramp (startup), measure (steady state)]; a stepped run is ramp/measure
// pairs per step. Every window before the last measure window belongs to
// the startup phase, the last measure window is the steady phase, so all
// existing startup/steady figures and criteria keep their meaning.
type window struct {
	kind    windowKind
	step    int // 0-based
	clients int // cumulative clients active in this window
	dur     time.Duration
}

func buildSchedule(cfg Config) []window {
	if cfg.Steps == nil {
		return []window{
			{windowRamp, 0, cfg.Clients, cfg.Startup},
			{windowMeasure, 0, cfg.Clients, cfg.Duration},
		}
	}
	var w []window
	for i, n := range cfg.Steps.Counts {
		w = append(w, window{windowRamp, i, n, cfg.StepRamp}, window{windowMeasure, i, n, cfg.StepDuration})
	}
	return w
}

// phaseOfWindow maps a window to the startup/steady phase.
func phaseOfWindow(sched []window, i int) phase {
	if i == len(sched)-1 && sched[i].kind == windowMeasure {
		return phaseSteady
	}
	return phaseStartup
}

// winStats is what the control goroutine records per window.
type winStats struct {
	reached, complete  bool
	start, end         time.Time
	bytesStart, bytesE []int64
	tcpStart, tcpEnd   tcpSnapshot
	peakPages          int64
	carried            int64 // tunnels up when the window began (under r.mu)
	canary             *canary
	// throughput workload: aggregate samples and per-slot bytes at the edges
	tpSamples          []tpSample
	slotStart, slotEnd []int64
}

// ---- planned times (a normal run returns exactly the former cfg values) ----

func (r *Runner) plannedStartup() time.Duration {
	if r.cfg.Steps == nil {
		return r.cfg.Startup
	}
	var d time.Duration
	for _, w := range r.sched[:len(r.sched)-1] {
		d += w.dur
	}
	return d
}

func (r *Runner) plannedSteady() time.Duration {
	if r.cfg.Steps == nil {
		return r.cfg.Duration
	}
	return r.cfg.StepDuration
}

func (r *Runner) plannedRampSpread() time.Duration {
	if r.cfg.Steps == nil {
		return r.cfg.rampSpread()
	}
	return Config{Startup: r.cfg.StepRamp}.rampSpread()
}

func (r *Runner) intervalStep(iv intervalSample) int {
	if r.cfg.Steps == nil || iv.win < 0 || iv.win >= len(r.sched) {
		return 0
	}
	return r.sched[iv.win].step + 1
}

// ---- per-step report ----

type StepErrorRate struct {
	Errors   int64   `json:"errors"`
	Units    int64   `json:"units"`
	Carried  int64   `json:"carried_tunnels"`
	Rate     float64 `json:"rate"`
	Max      float64 `json:"max_error_rate"`
	Exceeded bool    `json:"exceeded"`
}

type StepCanary struct {
	Attempted int64 `json:"attempted"`
	Succeeded int64 `json:"succeeded"`
	Failed    int64 `json:"failed"`
	Skipped   int64 `json:"skipped"`
	Aborted   int64 `json:"aborted_at_window_end"` // in flight when the window ended
	// Latency of successful probes (whole probe); null when none succeeded.
	Latency *LatencyStats `json:"successful_probe_latency_ms"`
}

type StepProbes struct {
	Count    int64 `json:"count"`
	Failures int64 `json:"failures"`
	// Latency of successful probes; null when none succeeded.
	Latency *LatencyStats `json:"latency_ms"`
}

type StepThroughput struct {
	Aggregate      MbpsStats  `json:"aggregate_mbps"` // per ~1 s sample in the window
	PerTunnel      TunnelMbps `json:"per_tunnel_mbps"`
	GainVsPrevious *float64   `json:"p50_gain_vs_previous_step"` // null for step 1
}

type StepGenerator struct {
	Available         bool        `json:"available"`
	Counters          tcpCounters `json:"counters"`
	PeakTCPMemPages   int64       `json:"peak_tcp_mem_pages"`
	HostCPUBusyPctAvg float64     `json:"host_cpu_busy_pct_avg"` // -1: unavailable
	StealPctAvg       float64     `json:"cpu_steal_pct_avg"`
	Suspect           bool        `json:"suspect"`
	Reasons           []string    `json:"reasons"`
}

type StepReport struct {
	Step           int     `json:"step"` // 1-based
	Clients        int     `json:"clients"`
	NewClients     int     `json:"new_clients"`
	Tunnels        int     `json:"tunnels"`
	Complete       bool    `json:"complete"` // the measurement window ran its full --step-duration
	MeasureStartS  float64 `json:"measure_start_s"`
	MeasureSeconds float64 `json:"measure_seconds"`
	TargetMbps     float64 `json:"target_mbps"`
	AchievedMbps   float64 `json:"achieved_mbps"`
	AchievedRatio  float64 `json:"achieved_ratio"`
	LiveTunnelsMin int     `json:"live_tunnels_min"`
	LiveTunnelsAvg float64 `json:"live_tunnels_avg"`
	// Same formula as criteria.steady_error_rate, over this window.
	ErrorRate      StepErrorRate    `json:"error_rate"`
	Errors         map[string]int64 `json:"errors"`
	BodyStalls     int64            `json:"body_stalls"`
	Reconnects     int64            `json:"reconnects"`
	Drops          int64            `json:"drops"`
	ConnectAttempt int64            `json:"connect_attempts"`
	FailedAttempts int64            `json:"failed_attempts"`
	Requests       int64            `json:"requests"`
	Canary         StepCanary       `json:"latency_canary"`
	// Probes is present only for the hold workload.
	Probes *StepProbes `json:"hold_probes,omitempty"`
	// Throughput is present only for the throughput workload.
	Throughput *StepThroughput `json:"throughput,omitempty"`
	// Rate is present only for the rate workload (Clients is then the step's
	// tunnels per second).
	Rate      *RateWindowReport `json:"rate,omitempty"`
	Generator StepGenerator     `json:"generator"`
	// IsVerdictWindow marks the last planned step: the existing criteria
	// sections are computed over it (informational in a stepped run).
	IsVerdictWindow bool `json:"is_verdict_window"`
	// Result is ok, fail, invalid, incomplete or "not run" (knee detection);
	// ResultReasons lists every triggered rule with value and threshold.
	Result        string   `json:"result"`
	ResultReasons []string `json:"result_reasons"`
}

// stepReports builds one entry per measurement window that began. The
// caller holds r.mu (buildReport). slotDowns is each slot's down intervals.
func (r *Runner) stepReports(slotDowns [][]interval) []StepReport {
	return r.stepReportsUpTo(slotDowns, len(r.sched)-1, true)
}

// stepReportsUpTo builds the entries of measurement windows up to window
// index upto. withNotRun adds planned steps whose window never began, with
// Result stepNotRun. The caller holds r.mu.
func (r *Runner) stepReportsUpTo(slotDowns [][]interval, upto int, withNotRun bool) []StepReport {
	cfg := r.cfg
	var out []StepReport
	prev := 0
	for i, w := range r.sched {
		if i > upto {
			break
		}
		if w.kind == windowRamp {
			continue
		}
		ws := r.wins[i]
		newClients := w.clients - prev
		prev = w.clients
		if !ws.reached {
			if withNotRun {
				out = append(out, StepReport{Step: w.step + 1, Clients: w.clients, NewClients: newClients,
					Tunnels: w.clients * cfg.ConnsPerClient, TargetMbps: round3(cfg.MbpsPerClient * float64(w.clients)),
					Errors: map[string]int64{}, Result: stepNotRun, ResultReasons: []string{},
					IsVerdictWindow: phaseOfWindow(r.sched, i) == phaseSteady})
			}
			continue
		}
		m := r.wm[i]
		tunnels := w.clients * cfg.ConnsPerClient
		win := interval{ws.start, ws.end}
		secs := ws.end.Sub(ws.start).Seconds()
		sr := StepReport{
			Step: w.step + 1, Clients: w.clients, NewClients: newClients, Tunnels: tunnels, Complete: ws.complete,
			MeasureStartS: round3(ws.start.Sub(r.t0).Seconds()), MeasureSeconds: round3(secs),
			TargetMbps: round3(cfg.MbpsPerClient * float64(w.clients)),
			Errors:     map[string]int64{},
			BodyStalls: m.errors["body_stall_timeout"], Reconnects: m.reconnects, Drops: m.drops,
			ConnectAttempt: m.attempts, FailedAttempts: m.failures, Requests: m.requests,
			IsVerdictWindow: phaseOfWindow(r.sched, i) == phaseSteady,
		}
		for k, v := range m.errors {
			sr.Errors[k] = v
		}
		// Payload of the clients active in this step (later clients are 0).
		// (the rate workload has no customers: w.clients is its tunnels/s)
		if len(ws.bytesStart) == len(r.customers) && len(ws.bytesE) == len(r.customers) && len(r.customers) >= w.clients && secs > 0 {
			var b int64
			for c := 0; c < w.clients; c++ {
				b += ws.bytesE[c] - ws.bytesStart[c]
			}
			sr.AchievedMbps = round3(float64(b) * 8 / secs / 1e6)
			if sr.TargetMbps > 0 {
				sr.AchievedRatio = round3(sr.AchievedMbps / sr.TargetMbps)
			}
		}
		// Live tunnels of this step's slots, from exact up/down timestamps.
		var downs []interval
		var missing time.Duration
		for si, s := range r.slots {
			if s.customer < w.clients {
				downs = append(downs, slotDowns[si]...)
				for _, iv := range slotDowns[si] {
					missing += overlap(iv, win)
				}
			}
		}
		live := sweepLive(downs, tunnels, win, 0)
		sr.LiveTunnelsMin = live.min
		if secs > 0 {
			sr.LiveTunnelsAvg = round3(float64(tunnels) - missing.Seconds()/secs)
		}
		// Error rate: the existing formula over this window.
		er := StepErrorRate{Errors: m.failures + m.drops - m.cleanCloses, Carried: ws.carried, Max: cfg.MaxErrorRate}
		er.Units = m.attempts + m.requests + m.probes + ws.carried
		switch {
		case er.Units > 0:
			er.Rate = float64(er.Errors) / float64(er.Units)
		case er.Errors > 0:
			er.Rate = 1
		}
		er.Exceeded = er.Rate > cfg.MaxErrorRate
		sr.ErrorRate = er
		if ws.canary != nil {
			cr := ws.canary.report()
			sr.Canary = StepCanary{Attempted: cr.Attempted, Succeeded: cr.Succeeded, Failed: cr.Failed, Skipped: cr.Skipped, Aborted: cr.AbortedAtStop, Latency: cr.Latency.Total}
		}
		sr.Generator = r.stepGenerator(i, ws)
		if cfg.isRate() {
			rw := r.rateWindow(i)
			sr.Rate = &rw
			sr.Tunnels, sr.TargetMbps = 0, 0
			// The rate error rate: failed (incl. generator_backlog) over scheduled.
			sr.ErrorRate = StepErrorRate{Errors: rw.Failed, Units: rw.Scheduled, Rate: rw.ErrorRate, Max: cfg.MaxErrorRate, Exceeded: rw.ErrorRate > cfg.MaxErrorRate}
			sr.Errors = rw.Errors
		}
		if cfg.isThroughput() {
			agg, tun := windowThroughput(ws, tunnels)
			sr.Throughput = &StepThroughput{Aggregate: agg, PerTunnel: tun}
		}
		if cfg.isHold() {
			sr.Probes = &StepProbes{Count: m.probes, Failures: m.probeFailures}
			if len(m.probeLat) > 0 {
				l := latencyStats(m.probeLat)
				sr.Probes.Latency = &l
			}
		}
		out = append(out, sr)
	}
	return out
}

// stepGenerator applies the generator suspect rules to one window.
func (r *Runner) stepGenerator(i int, ws winStats) StepGenerator {
	busy, steal := -1.0, -1.0
	var nb, ns int
	var sb, ss float64
	for _, iv := range r.intervals {
		if iv.win != i {
			continue
		}
		if iv.sys.SysBusyPct >= 0 {
			sb += iv.sys.SysBusyPct
			nb++
		}
		if iv.sys.StealPct >= 0 {
			ss += iv.sys.StealPct
			ns++
		}
	}
	if nb > 0 {
		busy = round3(sb / float64(nb))
	}
	if ns > 0 {
		steal = round3(ss / float64(ns))
	}
	h := GeneratorHealth{Sysctls: r.tcpSysctls, PeakTCPMemPagesSteady: ws.peakPages, HostCPUBusyPctAvg: busy, StealPctAvg: steal, Evaluated: true}
	if ws.tcpStart.ok && ws.tcpEnd.ok {
		h.Available = true
		h.Steady = ws.tcpEnd.counters.sub(ws.tcpStart.counters)
	}
	evaluateGenerator(&h, r.cfg.GenMaxDropRatio, uint64(r.cfg.GenMaxPressures))
	if r.cfg.isRate() && r.rate != nil { // per step: the step's own scheduling lag
		applySchedLagRule(&h, r.rate.stats[i].lag, r.cfg.GenMaxSchedLag)
	}
	return StepGenerator{Available: h.Available, Counters: h.Steady, PeakTCPMemPages: ws.peakPages,
		HostCPUBusyPctAvg: busy, StealPctAvg: steal, Suspect: h.Suspect, Reasons: h.Reasons}
}

// snapshotSlotDowns copies every slot's down intervals, closing an open one
// at far (as buildReport does).
func (r *Runner) snapshotSlotDowns(far time.Time) [][]interval {
	out := make([][]interval, len(r.slots))
	for i, s := range r.slots {
		s.mu.Lock()
		ivs := append([]interval(nil), s.downs...)
		if !s.up {
			ivs = append(ivs, interval{s.downSince, far})
		}
		s.mu.Unlock()
		out[i] = ivs
	}
	return out
}

// kneeReachedAt evaluates the steps measured up to window i and reports
// whether the step of window i is not ok (fail or invalid), with its
// reasons. Used by --stop-at-knee right after a measurement window ends;
// that step's canary has already stopped.
func (r *Runner) kneeReachedAt(i int, now time.Time) (bool, StepReport) {
	downs := r.snapshotSlotDowns(now.Add(24 * time.Hour))
	r.mu.Lock()
	reps := r.stepReportsUpTo(downs, i, false)
	r.mu.Unlock()
	evaluateSteps(reps, kneeThresholds(r.cfg))
	last := reps[len(reps)-1]
	return last.Result == stepFail || last.Result == stepInvalid, last
}

// activeClients is the number of clients whose tunnels were scheduled to
// open by the time the run ended (all clients for a normal run).
func (r *Runner) activeClients() int {
	if r.cfg.Steps == nil {
		return len(r.customers)
	}
	n := 0
	for i, w := range r.sched {
		if r.wins[i].reached {
			n = w.clients
		}
	}
	return n
}
