package main

import (
	"fmt"
	"math"
	"time"
)

const (
	defaultKneeLatencyFactor = 2.0
	defaultKneeLatencyFloor  = 100 * time.Millisecond
	maxKneeLatencyFactor     = 100

	// A step's canary success rate is checked only with enough probes.
	kneeCanaryMinSuccess = 0.99
	kneeCanaryMinProbes  = 10
)

// Step results.
const (
	stepOK         = "ok"
	stepFail       = "fail"
	stepInvalid    = "invalid"    // generator self-check was suspect in the window
	stepIncomplete = "incomplete" // measurement window cut short (interrupt)
	stepNotRun     = "not run"
	// stepSaturated (throughput workload): an ok step whose p50 grew less
	// than --saturation-gain; not a failure.
	stepSaturated = "saturated"
)

// KneeThresholds are the per-step rules (JSON knee.thresholds).
type KneeThresholds struct {
	// Workload hold skips the throughput and canary rules and checks the
	// probe p95 (instead of the canary p95) against step 1.
	Workload            string  `json:"workload"`
	SaturationGain      float64 `json:"saturation_gain,omitempty"` // throughput only
	MaxErrorRate        float64 `json:"max_error_rate"`
	MinAchievedFraction float64 `json:"min_achieved_fraction_of_target"`
	MinLiveFraction     float64 `json:"min_avg_live_tunnels_fraction"`
	MinCanarySuccess    float64 `json:"min_canary_success_rate"`
	MinCanaryProbes     int     `json:"min_canary_probes_for_success_check"`
	LatencyFactor       float64 `json:"canary_p95_factor_vs_step1"`
	LatencyFloorMs      float64 `json:"canary_p95_floor_ms_vs_step1"`
}

func kneeThresholds(cfg Config) KneeThresholds {
	return KneeThresholds{
		Workload: cfg.Workload, SaturationGain: satGain(cfg),
		MaxErrorRate: cfg.MaxErrorRate, MinAchievedFraction: passThreshold, MinLiveFraction: passThreshold,
		MinCanarySuccess: kneeCanaryMinSuccess, MinCanaryProbes: kneeCanaryMinProbes,
		LatencyFactor: cfg.KneeLatencyFactor, LatencyFloorMs: float64(cfg.KneeLatencyFloor) / float64(time.Millisecond),
	}
}

// CapacityReport is the last ok step before the knee.
type CapacityReport struct {
	Known          bool     `json:"known"`            // an ok step exists before the knee (or all ok)
	BelowFirstStep bool     `json:"below_first_step"` // step 1 already was not ok
	AtLeast        bool     `json:"at_least"`         // no knee: capacity is at least this step
	Step           int      `json:"step"`
	Clients        int      `json:"clients"`
	Tunnels        int      `json:"tunnels"`
	AchievedMbps   float64  `json:"achieved_mbps"`
	CanaryP95Ms    *float64 `json:"canary_p95_ms"` // null when not measured
	Summary        string   `json:"summary"`
}

// KneeReport is the JSON "knee" object of a stepped run.
type KneeReport struct {
	Found       bool           `json:"found"`
	KneeStep    int            `json:"knee_step"` // 0 when not found
	KneeClients int            `json:"knee_clients"`
	KneeResult  string         `json:"knee_result"` // fail or invalid; "" when not found
	Reasons     []string       `json:"reasons"`     // the knee step's reasons
	Capacity    CapacityReport `json:"capacity"`
	// Complete is false when a step was cut short or not run before any
	// knee was found (an interrupted run): then nothing is concluded beyond
	// the last ok step.
	Complete      bool           `json:"complete"`
	StopAtKnee    bool           `json:"stop_at_knee"`
	StoppedAtKnee bool           `json:"stopped_at_knee"` // later steps were not run because of the knee
	Thresholds    KneeThresholds `json:"thresholds"`
	// Saturation is present for a stepped throughput run.
	Saturation *SaturationReport `json:"saturation,omitempty"`
}

// evaluateStep sets s.Result and s.ResultReasons. base is step 1 (nil when
// s is step 1).
func evaluateStep(s *StepReport, base *StepReport, th KneeThresholds) {
	s.ResultReasons = []string{}
	if s.Result == stepNotRun {
		return
	}
	if !s.Complete {
		s.Result = stepIncomplete
		s.ResultReasons = append(s.ResultReasons, "measurement window was cut short; not evaluated")
		return
	}
	add := func(format string, a ...any) { s.ResultReasons = append(s.ResultReasons, fmt.Sprintf(format, a...)) }
	if s.ErrorRate.Rate > th.MaxErrorRate {
		add("error rate %.2f%% > %.2f%%", s.ErrorRate.Rate*100, th.MaxErrorRate*100)
	}
	hold := th.Workload == workloadHold
	// Throughput keeps only the error-rate and generator rules.
	tput := th.Workload == workloadThroughput
	// Rate: error rate, generator_backlog, total-latency p95 vs step 1, generator.
	rate := th.Workload == workloadRate
	tput = tput || rate // the slow throughput, live-tunnel and canary rules do not apply either
	if min := th.MinAchievedFraction * s.TargetMbps; !hold && !tput && s.AchievedMbps < min {
		add("achieved %.3f Mbit/s < %.0f%% of the %.3f Mbit/s target (%.3f)", s.AchievedMbps, th.MinAchievedFraction*100, s.TargetMbps, min)
	}
	if min := th.MinLiveFraction * float64(s.Tunnels); !tput && s.LiveTunnelsAvg < min {
		add("average live tunnels %.2f < %.0f%% of %d (%.2f)", s.LiveTunnelsAvg, th.MinLiveFraction*100, s.Tunnels, min)
	}
	if probes := s.Canary.Attempted - s.Canary.Aborted; !hold && !tput && probes >= int64(th.MinCanaryProbes) {
		if rate := float64(s.Canary.Succeeded) / float64(probes); rate < th.MinCanarySuccess {
			add("canary success %.1f%% (%d of %d probes) < %.0f%%", rate*100, s.Canary.Succeeded, probes, th.MinCanarySuccess*100)
		}
	}
	baseLat, lat, what := canaryLatency(base), canaryLatency(s), "canary"
	if hold {
		baseLat, lat, what = probeLatency(base), probeLatency(s), "probe"
	}
	if rate {
		baseLat, lat, what = rateLatency(base), rateLatency(s), "total latency"
		if s.Rate != nil && s.Rate.Backlog > 0 {
			add("generator_backlog %d > 0 (in-flight cap %s reached: the system is not keeping up with %d/s)", s.Rate.Backlog, "--rate-max-inflight", s.Clients)
		}
	}
	if baseLat != nil && lat != nil && (!tput || rate) {
		b := baseLat.P95
		limit := math.Max(b*th.LatencyFactor, b+th.LatencyFloorMs)
		if p := lat.P95; p > limit {
			add("%s p95 %.0f ms > %.0f ms (max of step 1 p95 %.0f ms x %g and + %.0f ms)", what, p, limit, b, th.LatencyFactor, th.LatencyFloorMs)
		}
	}
	if s.Generator.Suspect {
		for _, r := range s.Generator.Reasons {
			add("generator suspect: %s", r)
		}
		s.Result = stepInvalid
		return
	}
	s.Result = stepOK
	if len(s.ResultReasons) > 0 {
		s.Result = stepFail
	}
}

// evaluateSteps evaluates every step and finds the knee: the first step
// that is not ok. steps is in plan order; not-run steps carry Result
// stepNotRun on entry.
func evaluateSteps(steps []StepReport, th KneeThresholds) KneeReport {
	k := KneeReport{Reasons: []string{}, Thresholds: th, Complete: true}
	var base *StepReport
	for i := range steps {
		if i > 0 && steps[0].Result == stepOK {
			base = &steps[0]
		}
		evaluateStep(&steps[i], base, th)
	}
	if th.Workload == workloadThroughput {
		k.Saturation = markSaturation(steps, th.SaturationGain)
	}
	var lastOK *StepReport
	for i := range steps {
		s := &steps[i]
		switch s.Result {
		case stepOK, stepSaturated:
			lastOK = s
			continue
		case stepFail, stepInvalid:
			k.Found, k.KneeStep, k.KneeClients, k.KneeResult = true, s.Step, s.Clients, s.Result
			k.Reasons = append(k.Reasons, s.ResultReasons...)
		default: // incomplete or not run before any knee: nothing more can be concluded
			k.Complete = false
		}
		break
	}
	c := &k.Capacity
	switch {
	case lastOK != nil:
		c.Known, c.Step, c.Clients, c.Tunnels, c.AchievedMbps = true, lastOK.Step, lastOK.Clients, lastOK.Tunnels, lastOK.AchievedMbps
		lat := canaryLatency(lastOK)
		switch th.Workload {
		case workloadHold:
			lat = probeLatency(lastOK)
		case workloadRate:
			lat = rateLatency(lastOK)
		}
		if lat != nil {
			p := lat.P95
			c.CanaryP95Ms = &p
		}
		c.AtLeast = !k.Found
		c.Summary = fmt.Sprintf("%d clients, %d tunnels, %.1f Mbit/s achieved (step %d)", c.Clients, c.Tunnels, c.AchievedMbps, c.Step)
		if th.Workload == workloadRate && lastOK.Rate != nil {
			c.Summary = fmt.Sprintf("%d tunnels/s (%.1f/s completed, total latency p95 %.0f ms) (step %d)",
				c.Clients, lastOK.Rate.CompletedPerS.Mean, lastOK.Rate.LatencyMs.Total.P95, c.Step)
		}
		if c.AtLeast {
			if k.Complete {
				c.Summary = "no knee found; capacity is at least the last step: " + c.Summary
			} else {
				c.Summary = "no knee found before the run ended; capacity is at least " + c.Summary
			}
		}
	case k.Found:
		c.BelowFirstStep = true
		c.Summary = fmt.Sprintf("below the first step (%d clients)", steps[0].Clients)
		if th.Workload == workloadRate {
			c.Summary = fmt.Sprintf("below the first step (%d tunnels/s)", steps[0].Clients)
		}
	default:
		c.Summary = "unknown: no step was measured completely"
	}
	return k
}

// kneeLine is the text after "capacity: ".
func kneeLine(k KneeReport) string {
	if !k.Found {
		return k.Capacity.Summary
	}
	unit := "clients"
	if k.Thresholds.Workload == workloadRate {
		unit = "tunnels/s"
	}
	return fmt.Sprintf("%s — knee at step %d (%d %s, %s): %s", k.Capacity.Summary, k.KneeStep, k.KneeClients, unit, k.KneeResult, joinReasons(k.Reasons))
}

func joinReasons(rs []string) string {
	if len(rs) == 0 {
		return "no reason recorded"
	}
	out := rs[0]
	for _, r := range rs[1:] {
		out += "; " + r
	}
	return out
}

// steppedStatus is the status of a stepped run (knee logic only; the
// existing criteria are informational there). INCOMPLETE keeps priority.
func steppedStatus(k KneeReport, interrupted bool) (string, []string) {
	switch {
	case interrupted:
		return statusIncomplete, []string{"stepped run was interrupted; an interrupted run cannot pass (capacity so far: " + kneeLine(k) + ")"}
	case k.Found && k.KneeResult == stepInvalid:
		return statusInvalid, []string{"generator SUSPECT at the knee step: results may reflect the generator, not the proxy (capacity: " + kneeLine(k) + ")"}
	case k.Found:
		return statusFail, []string{"capacity: " + kneeLine(k)}
	case !k.Complete:
		return statusIncomplete, []string{"not every planned step was measured completely (capacity: " + kneeLine(k) + ")"}
	}
	return statusPass, []string{}
}

func canaryLatency(s *StepReport) *LatencyStats {
	if s == nil {
		return nil
	}
	return s.Canary.Latency
}

func probeLatency(s *StepReport) *LatencyStats {
	if s == nil || s.Probes == nil {
		return nil
	}
	return s.Probes.Latency
}

func satGain(cfg Config) float64 {
	if cfg.isThroughput() {
		return cfg.SaturationGain
	}
	return 0
}
