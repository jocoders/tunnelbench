package main

import (
	"fmt"
	"sort"
	"time"
)

// Per-customer pass criteria. A customer is sustained only if it meets all
// that were evaluated.
const (
	critAvgRate    = "avg_payload_rate"
	critAvgTunnels = "avg_live_tunnels"
	critWindowRate = "worst_window_payload_rate"
	critDeficit    = "tunnel_deficit_duration"
)

type CriteriaReport struct {
	ThresholdFraction float64 `json:"threshold_fraction"`
	// Worst full window: per-customer byte counters are sampled every
	// SamplingResolutionS during steady state only, independent of
	// --progress-interval; each window spans the samples closest to
	// WindowSeconds (within half a sample) and never crosses startup or
	// shutdown.
	WindowSeconds       float64 `json:"throughput_window_seconds"`
	SamplingResolutionS float64 `json:"throughput_sampling_resolution_seconds"`
	WindowEvaluated     bool    `json:"throughput_window_evaluated"`
	// Tunnel deficit: computed exactly from per-tunnel up/down timestamps,
	// clipped to steady state.
	DeficitLimitSeconds float64 `json:"tunnel_deficit_limit_seconds"`
	DeficitBelowLive    float64 `json:"tunnel_deficit_below_live_tunnels"`
	DeficitEvaluated    bool    `json:"tunnel_deficit_evaluated"`
	// Error rate: aggregate over all customers, steady state only. Every
	// event counts in the phase current when its result is recorded.
	//   errors = failed tunnel opens + abnormal drops (drops - clean closes)
	//   units  = tunnel open attempts + HTTP responses received
	//            + tunnels already up when steady state began (carried)
	//   rate   = errors / units; the run fails when rate > MaxErrorRate.
	// errors <= units always holds, so a steady-state failure always counts.
	// units == 0 means nothing happened in steady state: rate 0 (other
	// criteria fail such a run). Evaluated whenever steady state was reached,
	// also for an interrupted run, which stays INCOMPLETE either way; not
	// evaluated when steady state was never reached.
	MaxErrorRate     float64 `json:"max_error_rate"`
	ErrorRate        float64 `json:"steady_error_rate"`
	ErrorRateErrors  int64   `json:"steady_error_rate_errors"`
	ErrorRateUnits   int64   `json:"steady_error_rate_units"`
	ErrorRateCarried int64   `json:"steady_error_rate_carried_tunnels"`
	ErrorRateProbes  int64   `json:"steady_error_rate_probes"` // hold workload only (0 for slow)
	// ThroughputApplicable is false for the hold workload: the payload-rate
	// criteria (average and worst window) are not evaluated there.
	ThroughputApplicable bool `json:"throughput_criteria_applicable"`
	// CustomerCriteriaApplicable is false for the throughput workload: no
	// per-customer criterion (rate, tunnels, deficit) is evaluated there.
	CustomerCriteriaApplicable bool        `json:"customer_criteria_applicable"`
	ErrorRateEvaluated         bool        `json:"error_rate_evaluated"`
	ErrorRateExceeded          bool        `json:"error_rate_exceeded"`
	NotEvaluated               []string    `json:"not_evaluated"`
	Violations                 []Violation `json:"violations"`
}

type Violation struct {
	Customer  int     `json:"customer"`
	Criterion string  `json:"criterion"`
	Measured  float64 `json:"measured"`
	Threshold float64 `json:"threshold"`
	Unit      string  `json:"unit"`
	// AtSteadyS is where the failing window or deficit starts, in seconds
	// after steady state began (null for whole-period averages).
	AtSteadyS *float64 `json:"at_steady_s"`
}

func ptr(x float64) *float64 { return &x }

type windowResult struct {
	mbps  float64
	start time.Time
	span  time.Duration
}

// worstWindow returns customer c's lowest payload rate over full windows of
// length w. Each window runs from one steady-state sample to the first later
// sample at least w-res/2 away, so with on-time samples it spans w +/- res/2
// and never dilutes a dip with more than half a sample of extra time. ok is
// false when the samples span less than that (no full window exists); no
// partial window is ever reported.
func worstWindow(samples []byteSample, c int, w, res time.Duration) (worst windowResult, ok bool) {
	need := w - res/2
	j := 0
	for i := range samples {
		if j <= i {
			j = i + 1
		}
		for j < len(samples) && samples[j].t.Sub(samples[i].t) < need {
			j++
		}
		if j >= len(samples) {
			break
		}
		span := samples[j].t.Sub(samples[i].t)
		mbps := float64(samples[j].bytes[c]-samples[i].bytes[c]) * 8 / span.Seconds() / 1e6
		if !ok || mbps < worst.mbps {
			worst, ok = windowResult{mbps, samples[i].t, span}, true
		}
	}
	return worst, ok
}

type liveStats struct {
	min, max     int
	longest      time.Duration // longest unbroken period with live < below
	longestStart time.Time
}

// sweepLive replays slot down-intervals (clipped to win) for k slots and
// returns the live-tunnel range and the longest unbroken period with fewer
// than below tunnels live. It works on exact up/down timestamps, so the
// result does not depend on any sampling interval.
func sweepLive(downs []interval, k int, win interval, below float64) liveStats {
	type event struct {
		t time.Time
		d int
	}
	var ev []event
	for _, iv := range downs {
		from, to := iv.from, iv.to
		if from.Before(win.from) {
			from = win.from
		}
		if to.After(win.to) {
			to = win.to
		}
		if to.After(from) {
			ev = append(ev, event{from, 1}, event{to, -1})
		}
	}
	sort.Slice(ev, func(i, j int) bool { return ev[i].t.Before(ev[j].t) })
	st := liveStats{min: k, max: 0}
	down, prev, seen := 0, win.from, false
	var runStart time.Time
	inRun := false
	closeRun := func(at time.Time) {
		if d := at.Sub(runStart); d > st.longest {
			st.longest, st.longestStart = d, runStart
		}
		inRun = false
	}
	segment := func(until time.Time) { // state `down` held over [prev, until)
		if !until.After(prev) {
			return
		}
		live := k - down
		seen = true
		st.min, st.max = min(st.min, live), max(st.max, live)
		if float64(live) < below {
			if !inRun {
				inRun, runStart = true, prev
			}
		} else if inRun {
			closeRun(prev)
		}
	}
	for i := 0; i < len(ev); {
		t := ev[i].t
		segment(t)
		for ; i < len(ev) && ev[i].t.Equal(t); i++ {
			down += ev[i].d
		}
		if t.After(prev) {
			prev = t
		}
	}
	segment(win.to)
	if inRun {
		closeRun(win.to)
	}
	if !seen {
		st.min, st.max = k, k
	}
	return st
}

// criterionReasons summarizes violations per criterion, naming the worst
// customer with its measured value, threshold and position in steady state.
func criterionReasons(rep *Report) []string {
	w := rep.Workload
	crit := rep.Criteria
	var out []string
	for _, name := range []string{critAvgRate, critAvgTunnels, critWindowRate, critDeficit} {
		var worst *Violation
		n := 0
		for i := range crit.Violations {
			v := &crit.Violations[i]
			if v.Criterion != name {
				continue
			}
			n++
			higherIsWorse := name == critDeficit
			if worst == nil || (higherIsWorse && v.Measured > worst.Measured) || (!higherIsWorse && v.Measured < worst.Measured) {
				worst = v
			}
		}
		if n == 0 {
			continue
		}
		at := ""
		if worst.AtSteadyS != nil {
			at = " from steady+" + fmtClock(time.Duration(*worst.AtSteadyS*float64(time.Second)))
		}
		var s string
		switch name {
		case critAvgRate:
			s = fmt.Sprintf("%d of %d customers averaged below %.0f%% of their payload rate (worst: customer %d, %.3f Mbit/s; threshold %.3f Mbit/s)",
				n, w.VirtualCustomers, passThreshold*100, worst.Customer, worst.Measured, worst.Threshold)
		case critAvgTunnels:
			s = fmt.Sprintf("%d of %d customers averaged fewer than %.0f%% of their tunnels (worst: customer %d, %.2f live; threshold %.2f of %d)",
				n, w.VirtualCustomers, passThreshold*100, worst.Customer, worst.Measured, worst.Threshold, w.ConnectionsPerCustomer)
		case critWindowRate:
			s = fmt.Sprintf("%d of %d customers fell below %.0f%% of their payload rate in their worst full %.0f s window (worst: customer %d, %.3f Mbit/s%s; threshold %.3f Mbit/s)",
				n, w.VirtualCustomers, passThreshold*100, crit.WindowSeconds, worst.Customer, worst.Measured, at, worst.Threshold)
		case critDeficit:
			s = fmt.Sprintf("%d of %d customers had fewer than %.1f of %d tunnels live for %.0f s or longer without a break (worst: customer %d, %.1f s%s)",
				n, w.VirtualCustomers, crit.DeficitBelowLive, w.ConnectionsPerCustomer, worst.Threshold, worst.Customer, worst.Measured, at)
		}
		out = append(out, s)
	}
	if crit.ErrorRateEvaluated && crit.ErrorRateExceeded {
		if crit.ErrorRateProbes > 0 {
			out = append(out, fmt.Sprintf("steady-state error rate was %.3f%% (%d errors over %d units: open attempts + %d hold probes + %d tunnels carried into steady state; threshold %.3f%%)",
				crit.ErrorRate*100, crit.ErrorRateErrors, crit.ErrorRateUnits, crit.ErrorRateProbes, crit.ErrorRateCarried, crit.MaxErrorRate*100))
		} else {
			out = append(out, fmt.Sprintf("steady-state error rate was %.3f%% (%d errors over %d units: open attempts + responses + %d tunnels carried into steady state; threshold %.3f%%)",
				crit.ErrorRate*100, crit.ErrorRateErrors, crit.ErrorRateUnits, crit.ErrorRateCarried, crit.MaxErrorRate*100))
		}
	}
	return out
}
