package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	statusPass       = "PASS"
	statusFail       = "FAIL"
	statusIncomplete = "INCOMPLETE"
	// statusInvalid replaces PASS/FAIL when the generator self-check found
	// the generator SUSPECT: the run may have measured this host, not the
	// proxy. INCOMPLETE takes priority over it.
	statusInvalid = "INVALID"
)

var reportNotes = []string{
	"Virtual customers are synthetic workload groups that all share ONE proxy access (one username/password, one gateway host:port, one exit node). They are not separately authenticated customers and do not use distinct exit IPs.",
	"A PASS establishes a tested operating point for this access and path at this load. It is not the maximum capacity of the exit node and not a proven count of independently provisioned customers.",
	"A FAIL does not by itself identify the exit node as the bottleneck. Correlate with gateway/Go worker, file-source server and generator host metrics for the same time window.",
	"Throughput counts HTTP response-body bytes only, in decimal units (1 Mbit/s = 125,000 B/s). Each tunnel reads its share in ~250 ms chunks; TCP buffering lets the wire carry short bursts, so the target is sustained payload throughput, not perfectly smooth wire traffic.",
	"The proxy access and worker limits (bandwidth caps, connection limits) must permit the requested aggregate load; hitting such a limit shows up here as a FAIL.",
	"PASS requires every customer, over steady state only, to average >= 90% of its payload rate and of its tunnels, to reach >= 90% of its rate in its worst full 60 s window (when steady state lasts at least 60 s), and never to have fewer than 90% of its tunnels live for 30 s in a row.",
	"The latency canary adds at most one extra proxy tunnel and ~1 KiB per probe during steady state; it is not counted toward any virtual customer. Canary problems are reported as warnings only: a workload PASS does not certify any latency SLO. A null latency means not measured.",
}

type Report struct {
	Run          RunInfo             `json:"run"`
	Tool         string              `json:"tool"`
	Status       string              `json:"status"`
	Reasons      []string            `json:"status_reasons"`
	Warnings     []string            `json:"warnings"`
	Notes        []string            `json:"notes"`
	StartedAt    time.Time           `json:"started_at"`
	FinishedAt   time.Time           `json:"finished_at"`
	Interrupted  bool                `json:"interrupted"`
	Workload     WorkloadSpec        `json:"requested_workload"`
	Target       TargetInfo          `json:"target"`
	Preflight    *PreflightInfo      `json:"preflight"`
	Startup      PhaseReport         `json:"startup"`
	Steady       SteadyReport        `json:"steady_state"`
	Criteria     CriteriaReport      `json:"criteria"`
	Tunnels      TunnelReport        `json:"tunnel_stability"`
	Latency      LatencyReport       `json:"latency_ms"`
	ErrorSamples map[string][]string `json:"error_samples"`
	Canary       CanaryReport        `json:"latency_canary"`
	Generator    GeneratorReport     `json:"generator"`
	GenHealth    GeneratorHealth     `json:"generator_health"`
	Timeline     []TimelinePoint     `json:"timeline"`
	// Steps is present only for a stepped run (--steps): one entry per step
	// whose measurement window began, measurement window only.
	Steps []StepReport `json:"steps,omitempty"`
	// Rate is present only for the rate workload.
	Rate *RateReport `json:"rate,omitempty"`
	// Throughput is present only for the throughput workload.
	Throughput *ThroughputReport `json:"throughput,omitempty"`
	// Hold is present only for the hold workload.
	Hold *HoldReport `json:"hold,omitempty"`
	// Knee is present only for a stepped run: knee detection and capacity.
	Knee *KneeReport `json:"knee,omitempty"`
}

type WorkloadSpec struct {
	Kind                   string  `json:"workload"` // slow or hold
	VirtualCustomers       int     `json:"virtual_customers"`
	ConnectionsPerCustomer int     `json:"connections_per_customer"`
	TotalTunnels           int     `json:"total_tunnels"`
	MbpsPerCustomer        float64 `json:"mbps_per_customer"`
	BytesPerSecPerCustomer float64 `json:"bytes_per_sec_per_customer"`
	BytesPerSecPerTunnel   float64 `json:"bytes_per_sec_per_tunnel"`
	TotalMbps              float64 `json:"total_mbps"`
	TotalBytesPerSec       float64 `json:"total_bytes_per_sec"`
	StartupSeconds         float64 `json:"startup_seconds"`
	RampSeconds            float64 `json:"ramp_seconds"`
	SteadySecondsPlanned   float64 `json:"steady_seconds_planned"`
	ApproxSteadyPayload    int64   `json:"approx_steady_payload_bytes"`
	PassThreshold          float64 `json:"pass_threshold"`
	Units                  string  `json:"units"`
}

type TargetInfo struct {
	ProxyHost     string `json:"proxy_host"`
	ProxyPort     int    `json:"proxy_port"`
	ProxyProtocol string `json:"proxy_protocol"`
	Protocol      string `json:"protocol"` // http or socks5
	FileURL       string `json:"file_url"`
	Credentials   string `json:"credentials"`
	Access        string `json:"access"`
}

type PhaseReport struct {
	PlannedSeconds        float64          `json:"planned_seconds"`
	ActualSeconds         float64          `json:"actual_seconds"`
	PayloadBytes          int64            `json:"payload_bytes"`
	AvgMbps               float64          `json:"avg_mbps"`
	TargetMbps            float64          `json:"target_mbps"`
	AchievedRatio         float64          `json:"achieved_ratio,omitempty"`
	TunnelsLiveAtEnd      int              `json:"tunnels_live_at_end"`
	MissingTunnelSeconds  float64          `json:"missing_tunnel_seconds"`
	TunnelAvailabilityPct float64          `json:"tunnel_availability_pct"`
	ConnectAttempts       int64            `json:"connect_attempts"`
	FailedAttempts        int64            `json:"failed_attempts"`
	Establishments        int64            `json:"establishments"`
	Reconnects            int64            `json:"reconnects"`
	Drops                 int64            `json:"drops"`
	CleanServerCloses     int64            `json:"clean_server_closes"`
	Requests              int64            `json:"requests"`
	DownloadsCompleted    int64            `json:"downloads_completed"`
	Errors                map[string]int64 `json:"errors"`
}

type SteadyReport struct {
	PhaseReport
	LiveTunnelsMin          int              `json:"live_tunnels_min"`
	LiveTunnelsMax          int              `json:"live_tunnels_max"`
	LiveTunnelsAvg          float64          `json:"live_tunnels_time_weighted_avg"`
	PerCustomerMbps         Distribution     `json:"per_customer_mbps"`
	CustomersSustained      int              `json:"customers_sustained"`
	CustomersBelowThreshold int              `json:"customers_below_threshold"`
	AllCustomersSustained   bool             `json:"all_customers_sustained_90pct"`
	Customers               []CustomerReport `json:"customers"`
}

type Distribution struct {
	Min float64 `json:"min"`
	P10 float64 `json:"p10"`
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	Max float64 `json:"max"`
}

type CustomerReport struct {
	ID            int     `json:"id"`
	PayloadBytes  int64   `json:"payload_bytes"`
	AvgMbps       float64 `json:"avg_mbps"`
	AchievedRatio float64 `json:"achieved_ratio"`
	// Worst full throughput window; all three are null when steady state was
	// shorter than the window (criterion not evaluated).
	WorstWindowMbps    *float64 `json:"worst_window_mbps"`
	WorstWindowStartS  *float64 `json:"worst_window_start_steady_s"`
	WorstWindowSeconds *float64 `json:"worst_window_seconds"`
	AvgLiveTunnels     float64  `json:"avg_live_tunnels"`
	MinLiveTunnels     int      `json:"min_live_tunnels"`
	// Longest unbroken period with live tunnels below passThreshold of the
	// configured count; the start is null when there was none.
	LongestDeficitS      float64  `json:"longest_tunnel_deficit_s"`
	LongestDeficitStartS *float64 `json:"longest_tunnel_deficit_start_steady_s"`
	MissingTunnelSeconds float64  `json:"missing_tunnel_seconds"`
	PeakLiveTunnels      int      `json:"peak_live_tunnels"`
	Drops                int      `json:"drops"`
	FailedCriteria       []string `json:"failed_criteria"`
	Sustained            bool     `json:"sustained"`
}

type TunnelReport struct {
	ConfiguredPerCustomer int          `json:"configured_per_customer"`
	MaxPeakPerCustomer    int          `json:"max_peak_live_per_customer"`
	NeverEstablished      int          `json:"never_established"`
	DownAtEnd             int          `json:"down_at_end"`
	FirstEstablishmentMs  LatencyStats `json:"first_establishment_after_schedule_ms"`
	RecoveryMs            LatencyStats `json:"recovery_after_drop_ms"`
}

type LatencyStats struct {
	N   int     `json:"n"`
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

type PhaseLatency struct {
	Startup LatencyStats `json:"startup"`
	Steady  LatencyStats `json:"steady"`
	All     LatencyStats `json:"all"`
}

type LatencyReport struct {
	TunnelEstablishment PhaseLatency `json:"tunnel_establishment_tcp_plus_connect"`
	TCPConnect          PhaseLatency `json:"tcp_connect"`
	TLSHandshake        PhaseLatency `json:"tls_handshake"`
	FirstByte           PhaseLatency `json:"request_to_response_headers"`
}

type GeneratorReport struct {
	GOMAXPROCS             int     `json:"gomaxprocs"`
	NumCPU                 int     `json:"num_cpu"`
	FDLimit                uint64  `json:"fd_limit"`
	ProcessCPUPctAvgSteady float64 `json:"process_cpu_pct_avg_steady"`
	ProcessCPUPctMax       float64 `json:"process_cpu_pct_max"`
	HostCPUBusyPctAvg      float64 `json:"host_cpu_busy_pct_avg_steady"` // -1: unavailable
	HostCPUBusyPctMax      float64 `json:"host_cpu_busy_pct_max"`
	StealPctAvg            float64 `json:"cpu_steal_pct_avg_steady"`
	StealPctMax            float64 `json:"cpu_steal_pct_max"`
	RSSMaxBytes            int64   `json:"rss_max_bytes"`
	HeapInuseMaxBytes      uint64  `json:"heap_inuse_max_bytes"`
	GoroutinesMax          int     `json:"goroutines_max"`
	WorkersStoppedCleanly  bool    `json:"workers_stopped_cleanly"`
}

type TimelinePoint struct {
	ElapsedS        float64 `json:"elapsed_s"`
	Phase           string  `json:"phase"`
	LiveTunnels     int     `json:"live_tunnels"`
	Mbps            float64 `json:"mbps"`
	MinCustomerMbps float64 `json:"min_customer_mbps"`
	ErrorsCum       int64   `json:"errors_cumulative"`
	ReconnectsCum   int64   `json:"reconnects_cumulative"`
	ProcessCPUPct   float64 `json:"process_cpu_pct"`
	// Generator kernel TCP state at the end of the interval (-1: unavailable).
	TCPMemPages    int64 `json:"tcp_mem_pages"`
	TCPRcvQDropCum int64 `json:"tcp_rcvq_drop_cumulative"`
	Step           int   `json:"step,omitempty"` // stepped runs: 1-based step of the interval
}

func overlap(a, b interval) time.Duration {
	from, to := a.from, a.to
	if b.from.After(from) {
		from = b.from
	}
	if b.to.Before(to) {
		to = b.to
	}
	if to.After(from) {
		return to.Sub(from)
	}
	return 0
}

func (r *Runner) buildReport(end time.Time, interrupted, workersStopped bool, pf *PreflightInfo) *Report {
	cfg := r.cfg
	nc, total := len(r.customers), len(r.slots)
	rep := &Report{
		Tool: toolName, StartedAt: r.t0, FinishedAt: end, Interrupted: interrupted,
		Preflight: pf, Notes: reportNotes, ErrorSamples: map[string][]string{},
	}
	rep.Workload = WorkloadSpec{
		Kind: cfg.Workload, VirtualCustomers: cfg.Clients, ConnectionsPerCustomer: cfg.ConnsPerClient, TotalTunnels: total,
		MbpsPerCustomer: cfg.MbpsPerClient, BytesPerSecPerCustomer: round3(cfg.BytesPerSecPerClient()),
		BytesPerSecPerTunnel: round3(cfg.BytesPerSecPerTunnel()), TotalMbps: round3(cfg.TotalMbps()),
		TotalBytesPerSec: round3(cfg.TotalBytesPerSec()), StartupSeconds: r.plannedStartup().Seconds(),
		RampSeconds: r.plannedRampSpread().Seconds(), SteadySecondsPlanned: r.plannedSteady().Seconds(),
		ApproxSteadyPayload: int64(cfg.TotalBytesPerSec() * r.plannedSteady().Seconds()),
		PassThreshold:       passThreshold, Units: "decimal: 1 Mbit/s = 1,000,000 bit/s = 125,000 bytes/s",
	}
	rep.Target = TargetInfo{
		ProxyHost: r.d.ep.ProxyHost, ProxyPort: r.d.ep.ProxyPort,
		ProxyProtocol: protocolDescription(r.d.protocol()), Protocol: r.d.protocol(),
		FileURL:     r.d.ep.DisplayURL,
		Credentials: "entered interactively; not recorded",
		Access:      "one proxy access shared by all virtual customers",
	}

	hasSteady := !r.steadyStart.IsZero()
	startupWin := interval{r.t0, end}
	steadyWin := interval{end, end}
	if hasSteady {
		startupWin.to = r.steadyStart
		steadyWin.from = r.steadyStart
	}
	far := end.Add(24 * time.Hour)

	missStartup := make([]time.Duration, nc)
	missSteady := make([]time.Duration, nc)
	custDrops := make([]int, nc)
	custDowns := make([][]interval, nc)
	var allDowns []interval
	var slotDowns [][]interval // per slot, in r.slots order (for steps)
	active := r.activeClients()
	for _, s := range r.slots {
		s.mu.Lock()
		ivs := append([]interval(nil), s.downs...)
		if !s.up {
			ivs = append(ivs, interval{s.downSince, far})
		}
		everUp, drops := s.everUp, s.drops
		s.mu.Unlock()
		custDowns[s.customer] = append(custDowns[s.customer], ivs...)
		slotDowns = append(slotDowns, ivs)
		allDowns = append(allDowns, ivs...)
		downAtEnd := false
		for _, iv := range ivs {
			missStartup[s.customer] += overlap(iv, startupWin)
			missSteady[s.customer] += overlap(iv, steadyWin)
			if !iv.from.After(end) && iv.to.After(end) {
				downAtEnd = true
			}
		}
		// Stepped runs count only clients of steps that ran (all clients for
		// a normal run, where activeClients is the full count).
		if s.customer < active {
			if !everUp {
				rep.Tunnels.NeverEstablished++
			}
			if downAtEnd {
				rep.Tunnels.DownAtEnd++
			}
		}
		custDrops[s.customer] += drops
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	fill := func(p *PhaseReport, m *phaseMetrics, win interval, miss []time.Duration, planned time.Duration) {
		p.PlannedSeconds = planned.Seconds()
		p.ActualSeconds = round3(win.to.Sub(win.from).Seconds())
		p.TargetMbps = round3(cfg.TotalMbps())
		p.ConnectAttempts, p.FailedAttempts = m.attempts, m.failures
		p.Establishments, p.Reconnects = m.establishments, m.reconnects
		p.Drops, p.CleanServerCloses = m.drops, m.cleanCloses
		p.Requests, p.DownloadsCompleted = m.requests, m.completed
		p.Errors = map[string]int64{}
		for k, v := range m.errors {
			p.Errors[k] = v
		}
		var missing time.Duration
		for _, x := range miss {
			missing += x
		}
		p.MissingTunnelSeconds = round3(missing.Seconds())
		if d := win.to.Sub(win.from); d > 0 && total > 0 { // no slots in the rate workload
			p.TunnelAvailabilityPct = round3(100 * (1 - missing.Seconds()/(float64(total)*d.Seconds())))
		}
	}
	fill(&rep.Startup, &r.m[phaseStartup], startupWin, missStartup, r.plannedStartup())
	fill(&rep.Steady.PhaseReport, &r.m[phaseSteady], steadyWin, missSteady, r.plannedSteady())

	// Startup payload and live counts from the progress intervals.
	for _, iv := range r.intervals {
		var sum int64
		for _, b := range iv.delta {
			sum += b
		}
		if iv.phase == phaseStartup {
			rep.Startup.PayloadBytes += sum
			if !iv.end.After(startupWin.to) {
				rep.Startup.TunnelsLiveAtEnd = iv.live
			}
		} else if iv.phase == phaseSteady {
			rep.Steady.TunnelsLiveAtEnd = iv.live
		}
	}
	if s := startupWin.to.Sub(startupWin.from).Seconds(); s > 0 {
		rep.Startup.AvgMbps = round3(float64(rep.Startup.PayloadBytes) * 8 / s / 1e6)
	}
	// Steady payload per customer from the samples at steady start and end.
	steadyBytes := make([]int64, nc)
	if n := len(r.samples); n >= 2 {
		for i := range steadyBytes {
			steadyBytes[i] = r.samples[n-1].bytes[i] - r.samples[0].bytes[i]
			rep.Steady.PayloadBytes += steadyBytes[i]
		}
	}

	steadyDur := steadyWin.to.Sub(steadyWin.from)
	steadySecs := steadyDur.Seconds()
	st := &rep.Steady
	crit := &rep.Criteria
	*crit = CriteriaReport{
		ThresholdFraction: passThreshold, WindowSeconds: r.window.Seconds(), SamplingResolutionS: r.resolution.Seconds(),
		DeficitLimitSeconds: r.deficitLimit.Seconds(), DeficitBelowLive: round3(passThreshold * float64(cfg.ConnsPerClient)),
		NotEvaluated: []string{}, Violations: []Violation{}, MaxErrorRate: cfg.MaxErrorRate, ThroughputApplicable: !cfg.isHold() && !cfg.isThroughput(),
		CustomerCriteriaApplicable: !cfg.isThroughput(),
	}
	if hasSteady {
		// See CriteriaReport for the formula. Every error has a unit: a
		// failed open is its own attempt, and an abnormal drop ends a tunnel
		// either opened in steady state (an attempt) or carried into it.
		sm := &r.m[phaseSteady]
		crit.ErrorRateErrors = sm.failures + sm.drops - sm.cleanCloses
		crit.ErrorRateCarried = r.carried
		// Hold: every probe is a unit; a failed probe ends its tunnel and is
		// counted once, as that abnormal drop. Slow runs have no probes.
		crit.ErrorRateProbes = sm.probes
		crit.ErrorRateUnits = sm.attempts + sm.requests + sm.probes + r.carried
		crit.ErrorRateEvaluated = true
		switch {
		case crit.ErrorRateUnits > 0:
			crit.ErrorRate = float64(crit.ErrorRateErrors) / float64(crit.ErrorRateUnits)
		case crit.ErrorRateErrors > 0: // cannot happen by construction; never let errors vanish
			crit.ErrorRate = 1
		}
		crit.ErrorRateExceeded = crit.ErrorRate > cfg.MaxErrorRate
	}
	if hasSteady && steadySecs > 0 && !cfg.isRate() { // rate has no customers or slots
		crit.WindowEvaluated = steadyDur >= r.window && crit.ThroughputApplicable
		crit.DeficitEvaluated = steadyDur >= r.deficitLimit
		if cfg.isThroughput() {
			crit.NotEvaluated = append(crit.NotEvaluated,
				"per-customer rate and tunnel criteria: not applicable to the throughput workload (see the throughput result and --min-mbps)")
		} else if !crit.ThroughputApplicable {
			crit.NotEvaluated = append(crit.NotEvaluated,
				"throughput criteria (average payload rate, worst-window rate, aggregate payload): not applicable to the hold workload")
		} else if !crit.WindowEvaluated {
			crit.NotEvaluated = append(crit.NotEvaluated, fmt.Sprintf(
				"worst-window throughput: steady state lasted %s, shorter than the %s window; not evaluated (whole-period averages still apply)",
				steadyDur.Round(time.Second), r.window))
		}
		if !crit.DeficitEvaluated {
			crit.NotEvaluated = append(crit.NotEvaluated, fmt.Sprintf(
				"tunnel deficit: steady state lasted %s, shorter than the %s limit; a deficit that long could not occur",
				steadyDur.Round(time.Second), r.deficitLimit))
		}
		st.AvgMbps = round3(float64(st.PayloadBytes) * 8 / steadySecs / 1e6)
		st.AchievedRatio = round3(float64(st.PayloadBytes) / (cfg.TotalBytesPerSec() * steadySecs))
		all := sweepLive(allDowns, total, steadyWin, 0)
		st.LiveTunnelsMin, st.LiveTunnelsMax = all.min, all.max
		var missing float64
		for _, x := range missSteady {
			missing += x.Seconds()
		}
		st.LiveTunnelsAvg = round3(float64(total) - missing/steadySecs)

		k := float64(cfg.ConnsPerClient)
		rateThr := passThreshold * cfg.MbpsPerClient
		rates := make([]float64, 0, nc)
		atSteady := func(t time.Time) *float64 { v := round3(t.Sub(steadyWin.from).Seconds()); return &v }
		for i := 0; i < nc; i++ {
			mbps := float64(steadyBytes[i]) * 8 / steadySecs / 1e6
			ratio := float64(steadyBytes[i]) / (cfg.BytesPerSecPerClient() * steadySecs)
			avgLive := k - missSteady[i].Seconds()/steadySecs
			live := sweepLive(custDowns[i], cfg.ConnsPerClient, steadyWin, passThreshold*k)
			c := CustomerReport{
				ID: i + 1, PayloadBytes: steadyBytes[i], AvgMbps: round3(mbps), AchievedRatio: round3(ratio),
				AvgLiveTunnels: round3(avgLive), MinLiveTunnels: live.min, LongestDeficitS: round3(live.longest.Seconds()),
				MissingTunnelSeconds: round3(missSteady[i].Seconds()), PeakLiveTunnels: int(r.customers[i].peak.Load()),
				Drops: custDrops[i], FailedCriteria: []string{},
			}
			if live.longest > 0 {
				c.LongestDeficitStartS = atSteady(live.longestStart)
			}
			violate := func(name string, measured, threshold float64, unit string, at *float64) {
				c.FailedCriteria = append(c.FailedCriteria, name)
				crit.Violations = append(crit.Violations, Violation{
					Customer: i + 1, Criterion: name, Measured: round3(measured), Threshold: round3(threshold), Unit: unit, AtSteadyS: at,
				})
			}
			if ratio < passThreshold && crit.ThroughputApplicable {
				violate(critAvgRate, mbps, rateThr, "Mbit/s", nil)
			}
			if avgLive < passThreshold*k && crit.CustomerCriteriaApplicable {
				violate(critAvgTunnels, avgLive, passThreshold*k, "live tunnels", nil)
			}
			if crit.WindowEvaluated {
				if w, ok := worstWindow(r.samples, i, r.window, r.resolution); ok {
					c.WorstWindowMbps, c.WorstWindowStartS = ptr(round3(w.mbps)), atSteady(w.start)
					c.WorstWindowSeconds = ptr(round3(w.span.Seconds()))
					if w.mbps < rateThr {
						violate(critWindowRate, w.mbps, rateThr, "Mbit/s", c.WorstWindowStartS)
					}
				}
			}
			if crit.DeficitEvaluated && live.longest >= r.deficitLimit && crit.CustomerCriteriaApplicable {
				violate(critDeficit, live.longest.Seconds(), r.deficitLimit.Seconds(), "seconds", c.LongestDeficitStartS)
			}
			c.Sustained = len(c.FailedCriteria) == 0
			st.Customers = append(st.Customers, c)
			rates = append(rates, mbps)
			if c.Sustained {
				st.CustomersSustained++
			} else {
				st.CustomersBelowThreshold++
			}
		}
		sort.Float64s(rates)
		st.PerCustomerMbps = Distribution{
			Min: round3(rates[0]), P10: round3(percentile(rates, 0.10)), P50: round3(percentile(rates, 0.5)),
			P90: round3(percentile(rates, 0.90)), Max: round3(rates[len(rates)-1]),
		}
		st.AllCustomersSustained = st.CustomersBelowThreshold == 0
	}

	rep.Tunnels.ConfiguredPerCustomer = cfg.ConnsPerClient
	for _, c := range r.customers {
		if p := int(c.peak.Load()); p > rep.Tunnels.MaxPeakPerCustomer {
			rep.Tunnels.MaxPeakPerCustomer = p
		}
	}
	rep.Tunnels.FirstEstablishmentMs = latencyStats(r.firstUp)
	rep.Tunnels.RecoveryMs = latencyStats(r.recoveries)

	pl := func(a, b []time.Duration) PhaseLatency {
		return PhaseLatency{Startup: latencyStats(a), Steady: latencyStats(b), All: latencyStats(append(append([]time.Duration(nil), a...), b...))}
	}
	su, ss := &r.m[phaseStartup], &r.m[phaseSteady]
	rep.Latency = LatencyReport{
		TunnelEstablishment: pl(su.tunnelLat, ss.tunnelLat),
		TCPConnect:          pl(su.tcpLat, ss.tcpLat),
		TLSHandshake:        pl(su.tlsLat, ss.tlsLat),
		FirstByte:           pl(su.ttfb, ss.ttfb),
	}
	for k, v := range r.errSamples {
		rep.ErrorSamples[k] = append([]string(nil), v...)
	}

	rep.Generator = r.generatorReport(workersStopped)
	for _, iv := range r.intervals {
		secs := iv.end.Sub(iv.start).Seconds()
		if secs <= 0 {
			continue
		}
		var sum int64
		minC := math.Inf(1)
		if len(iv.delta) == 0 { // rate workload: no customers
			minC = 0
		}
		for _, b := range iv.delta {
			sum += b
			minC = math.Min(minC, float64(b)*8/secs/1e6)
		}
		rep.Timeline = append(rep.Timeline, TimelinePoint{
			ElapsedS: round3(iv.end.Sub(r.t0).Seconds()), Phase: iv.phase.String(), LiveTunnels: iv.live,
			Mbps: round3(float64(sum) * 8 / secs / 1e6), MinCustomerMbps: round3(minC),
			ErrorsCum: iv.errorsCum, ReconnectsCum: iv.reconnCum, ProcessCPUPct: round3(iv.sys.ProcCPUPct),
			TCPMemPages: iv.tcpMemPages, TCPRcvQDropCum: iv.rcvqDropCum, Step: r.intervalStep(iv),
		})
	}
	if r.canary != nil {
		rep.Canary = r.canary.report()
	}
	rep.GenHealth = r.generatorHealth(hasSteady, rep.Generator)
	rep.Run = r.runInfo(end)
	if cfg.isHold() {
		rep.Hold = r.holdReport(rep)
	}
	if cfg.Steps != nil {
		rep.Steps = r.stepReports(slotDowns)
	}
	if cfg.isRate() {
		r.applyRateCriteria(rep)
	}
	rep.Status, rep.Reasons, rep.Warnings = verdict(rep, hasSteady)
	switch {
	case cfg.Steps != nil:
		r.applySteppedVerdict(rep, interrupted, hasSteady)
		if cfg.isThroughput() {
			r.applySteppedThroughput(rep)
		}
	case cfg.isRate():
		rep.Status, rep.Reasons = rateStatus(rep, interrupted, hasSteady, cfg.MaxErrorRate, float64(cfg.MaxP99)/float64(time.Millisecond))
		applyGeneratorVerdict(rep)
	case cfg.isThroughput():
		rep.Throughput = r.throughputReport(rep)
		rep.Status, rep.Reasons = throughputStatus(rep, interrupted, hasSteady, r.stoppedByteLimit, steadySecs, cfg.MinMbps)
		applyGeneratorVerdict(rep)
	default:
		applyGeneratorVerdict(rep)
	}
	return rep
}

func (r *Runner) generatorReport(stopped bool) GeneratorReport {
	g := GeneratorReport{
		GOMAXPROCS: runtime.GOMAXPROCS(0), NumCPU: runtime.NumCPU(), RSSMaxBytes: peakRSSBytes(),
		HostCPUBusyPctAvg: -1, HostCPUBusyPctMax: -1, StealPctAvg: -1, StealPctMax: -1,
		WorkersStoppedCleanly: stopped,
	}
	g.FDLimit, _, _ = fdLimit()
	var cpuSum, busySum, stealSum float64
	var n, nHost int
	for _, iv := range r.intervals {
		s := iv.sys
		g.ProcessCPUPctMax = math.Max(g.ProcessCPUPctMax, s.ProcCPUPct)
		if s.RSSBytes > g.RSSMaxBytes {
			g.RSSMaxBytes = s.RSSBytes
		}
		if s.HeapInuse > g.HeapInuseMaxBytes {
			g.HeapInuseMaxBytes = s.HeapInuse
		}
		if s.Goroutines > g.GoroutinesMax {
			g.GoroutinesMax = s.Goroutines
		}
		if s.SysBusyPct >= 0 {
			g.HostCPUBusyPctMax = math.Max(g.HostCPUBusyPctMax, s.SysBusyPct)
			g.StealPctMax = math.Max(g.StealPctMax, s.StealPct)
		}
		if iv.phase != phaseSteady {
			continue
		}
		cpuSum += s.ProcCPUPct
		n++
		if s.SysBusyPct >= 0 {
			busySum += s.SysBusyPct
			stealSum += s.StealPct
			nHost++
		}
	}
	if n > 0 {
		g.ProcessCPUPctAvgSteady = round3(cpuSum / float64(n))
	}
	if nHost > 0 {
		g.HostCPUBusyPctAvg = round3(busySum / float64(nHost))
		g.StealPctAvg = round3(stealSum / float64(nHost))
	}
	g.ProcessCPUPctMax = round3(g.ProcessCPUPctMax)
	g.HostCPUBusyPctMax = round3(g.HostCPUBusyPctMax)
	g.StealPctMax = round3(g.StealPctMax)
	return g
}

// verdict never passes an interrupted or incomplete run, and fails on any
// customer that violated an evaluated criterion (see CriteriaReport).
func verdict(rep *Report, hasSteady bool) (string, []string, []string) {
	var reasons, warnings []string
	st := &rep.Steady
	w := rep.Workload
	status := statusPass
	if rep.Interrupted {
		status = statusIncomplete
		reasons = append(reasons, fmt.Sprintf("run was interrupted after %s of %s planned steady state; an interrupted run cannot pass",
			fmtClock(time.Duration(st.ActualSeconds*float64(time.Second))), fmtClock(time.Duration(w.SteadySecondsPlanned*float64(time.Second)))))
	}
	if !hasSteady {
		status = statusIncomplete
		reasons = append(reasons, "steady state was never reached")
	}
	fail := func(s string) {
		if status == statusPass {
			status = statusFail
		}
		reasons = append(reasons, s)
	}
	if hasSteady {
		if st.PayloadBytes == 0 && rep.Criteria.ThroughputApplicable {
			fail("no payload was delivered during steady state")
		}
		for _, s := range criterionReasons(rep) {
			fail(s)
		}
		if st.AchievedRatio < passThreshold && rep.Criteria.ThroughputApplicable {
			fail(fmt.Sprintf("aggregate payload was %.1f%% of requested (%.2f of %.2f Mbit/s)", st.AchievedRatio*100, st.AvgMbps, w.TotalMbps))
		}
	}
	if rep.Tunnels.NeverEstablished > 0 {
		fail(fmt.Sprintf("%d of %d tunnels were never established", rep.Tunnels.NeverEstablished, w.TotalTunnels))
	}

	if hasSteady {
		for _, s := range rep.Criteria.NotEvaluated {
			warnings = append(warnings, "criterion not evaluated: "+s)
		}
		if rep.Startup.TunnelsLiveAtEnd < w.TotalTunnels {
			warnings = append(warnings, fmt.Sprintf("only %d/%d tunnels were live when steady state began", rep.Startup.TunnelsLiveAtEnd, w.TotalTunnels))
		}
		if st.LiveTunnelsMin < w.TotalTunnels {
			warnings = append(warnings, fmt.Sprintf("live tunnels dipped to %d/%d during steady state (%.1f missing tunnel-seconds, availability %.3f%%)",
				st.LiveTunnelsMin, w.TotalTunnels, st.MissingTunnelSeconds, st.TunnelAvailabilityPct))
		}
		if st.Drops > 0 {
			warnings = append(warnings, fmt.Sprintf("%d tunnel drops during steady state (%d clean server closes after a completed download); recovery p95 %.0f ms, max %.0f ms",
				st.Drops, st.CleanServerCloses, rep.Tunnels.RecoveryMs.P95, rep.Tunnels.RecoveryMs.Max))
		}
		if n := sumErrors(st.Errors); n > 0 {
			warnings = append(warnings, fmt.Sprintf("%d connection/download errors during steady state: %s", n, topErrors(st.Errors, 5)))
		}
	}
	if rep.Tunnels.DownAtEnd > 0 {
		warnings = append(warnings, fmt.Sprintf("%d tunnels were down when the measurement ended", rep.Tunnels.DownAtEnd))
	}
	if hasSteady {
		warnings = append(warnings, canaryWarnings(rep.Canary)...)
	}
	g := rep.Generator
	if g.ProcessCPUPctAvgSteady >= 85*float64(g.NumCPU) || g.HostCPUBusyPctAvg >= 90 {
		warnings = append(warnings, fmt.Sprintf("generator CPU was near saturation (process avg %.0f%% of one core, host busy avg %.0f%%); a shortfall may be caused by the generator itself",
			g.ProcessCPUPctAvgSteady, g.HostCPUBusyPctAvg))
	}
	if g.StealPctAvg >= 10 {
		warnings = append(warnings, fmt.Sprintf("high CPU steal on the generator host (avg %.0f%%)", g.StealPctAvg))
	}
	if !g.WorkersStoppedCleanly {
		warnings = append(warnings, "some tunnel workers did not stop within the shutdown grace period")
	}
	return status, reasons, warnings
}

func sumErrors(m map[string]int64) int64 {
	var n int64
	for _, v := range m {
		n += v
	}
	return n
}

func topErrors(m map[string]int64, k int) string {
	type kv struct {
		k string
		v int64
	}
	var xs []kv
	for a, b := range m {
		xs = append(xs, kv{a, b})
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i].v > xs[j].v || xs[i].v == xs[j].v && xs[i].k < xs[j].k })
	var parts []string
	for i, x := range xs {
		if i == k {
			parts = append(parts, "...")
			break
		}
		parts = append(parts, fmt.Sprintf("%s=%d", x.k, x.v))
	}
	return strings.Join(parts, ", ")
}

// ---- helpers ----

func round3(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}
	return math.Round(x*1000) / 1000
}

// percentile uses nearest-rank on an ascending slice.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}

func latencyStats(ds []time.Duration) LatencyStats {
	if len(ds) == 0 {
		return LatencyStats{}
	}
	xs := make([]float64, len(ds))
	for i, d := range ds {
		xs[i] = float64(d) / float64(time.Millisecond)
	}
	sort.Float64s(xs)
	return LatencyStats{
		N: len(xs), P50: round3(percentile(xs, 0.5)), P95: round3(percentile(xs, 0.95)),
		P99: round3(percentile(xs, 0.99)), Max: round3(xs[len(xs)-1]),
	}
}

func fmtClock(d time.Duration) string {
	s := int64(d.Round(time.Second) / time.Second)
	if s < 0 {
		s = 0
	}
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

func fmtBytes(n int64) string {
	f := float64(n)
	switch {
	case f >= 1e9:
		return fmt.Sprintf("%.2f GB", f/1e9)
	case f >= 1e6:
		return fmt.Sprintf("%.1f MB", f/1e6)
	case f >= 1e3:
		return fmt.Sprintf("%.1f kB", f/1e3)
	}
	return fmt.Sprintf("%d B", n)
}

// checkWritableDir creates dir if missing and proves a file can be created in
// it, so a run never finishes only to lose its report.
func checkWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tunnelbench-write-check-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// writeWithFallback writes to dir; if that fails (the directory changed
// during the run), it writes to the OS temporary directory instead and says
// where. The error is returned only when both fail.
func writeWithFallback(dir, what string, stderr io.Writer, write func(dir string) (string, string, error)) (jsonPath, txtPath string, err error) {
	jsonPath, txtPath, err = write(dir)
	if err == nil {
		return jsonPath, txtPath, nil
	}
	fmt.Fprintf(stderr, "error: writing %s to %s: %v\n", what, dir, err)
	tmp := os.TempDir()
	jsonPath, txtPath, err2 := write(tmp)
	if err2 != nil {
		return "", "", fmt.Errorf("%v; the fallback to %s failed too: %v", err, tmp, err2)
	}
	fmt.Fprintf(stderr, "%s saved to the temporary directory instead: %s\n", what, jsonPath)
	return jsonPath, txtPath, nil
}

func writeReports(dir string, rep *Report) (jsonPath, txtPath string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	id := rep.Run.ID
	if id == "" {
		id = rep.StartedAt.UTC().Format("20060102T150405Z")
	}
	suffix := ""
	if rep.Run.Mode == modeDirect {
		suffix = "-direct"
	}
	base := filepath.Join(dir, fmt.Sprintf("tunnelbench-%s-%dc%s", id, rep.Workload.VirtualCustomers, suffix))
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return "", "", err
	}
	jsonPath, txtPath = base+".json", base+".txt"
	if err := os.WriteFile(jsonPath, append(b, '\n'), 0o644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(txtPath, []byte(renderText(rep)), 0o644); err != nil {
		return jsonPath, "", err
	}
	return jsonPath, txtPath, nil
}

// generatorHealth assembles the generator self-check from the snapshots
// taken at run start, steady start and end, and applies the suspect rules.
func (r *Runner) generatorHealth(hasSteady bool, g GeneratorReport) GeneratorHealth {
	h := GeneratorHealth{
		Sysctls: r.tcpSysctls, PeakTCPMemPages: r.tcpPeakPages, PeakTCPMemPagesSteady: r.tcpPeakPagesStdy, TCPInUseAtEnd: -1,
		HostCPUBusyPctAvg: g.HostCPUBusyPctAvg, StealPctAvg: g.StealPctAvg, Evaluated: hasSteady,
	}
	switch {
	case !r.tcpStart.ok || !r.tcpEnd.ok || (hasSteady && !r.tcpSteady.ok):
		h.UnavailableReason = "kernel TCP counters (/proc/net/netstat, /proc/net/snmp, /proc/net/sockstat) not available on " + runtime.GOOS
		for _, s := range []tcpSnapshot{r.tcpStart, r.tcpSteady, r.tcpEnd} {
			if !s.ok && s.failure != "" {
				h.UnavailableReason = "kernel TCP counters not readable: " + s.failure
				break
			}
		}
		h.PeakTCPMemPages, h.PeakTCPMemPagesSteady = -1, -1
	case hasSteady:
		h.Available = true
		h.Startup = r.tcpSteady.counters.sub(r.tcpStart.counters)
		h.Steady = r.tcpEnd.counters.sub(r.tcpSteady.counters)
	default: // steady state never reached: everything was startup
		h.Available = true
		h.Startup = r.tcpEnd.counters.sub(r.tcpStart.counters)
	}
	if h.Available {
		h.TCPInUseAtEnd = r.tcpEnd.inUse
	}
	evaluateGenerator(&h, r.cfg.GenMaxDropRatio, uint64(r.cfg.GenMaxPressures))
	if r.cfg.isRate() && r.rate != nil {
		applySchedLagRule(&h, r.rate.stats[len(r.sched)-1].lag, r.cfg.GenMaxSchedLag)
	}
	return h
}

// applyGeneratorVerdict turns PASS or FAIL into INVALID when the generator
// is SUSPECT, keeping the proxy-only status in StatusWithoutCheck and the
// original reasons after the generator ones.
func applyGeneratorVerdict(rep *Report) {
	h := &rep.GenHealth
	if !h.Suspect || rep.Status == statusIncomplete {
		return
	}
	h.StatusWithoutCheck = rep.Status
	lead := []string{"generator SUSPECT (the proxy criteria alone gave " + rep.Status + "): " + strings.Join(h.Reasons, "; ")}
	rep.Reasons = append(lead, rep.Reasons...)
	rep.Status = statusInvalid
}

// applySteppedVerdict replaces the status of a stepped run with the knee
// logic. The existing criteria, steady_state and generator_health stay as
// informational detail: their reasons become warnings.
func (r *Runner) applySteppedVerdict(rep *Report, interrupted, hasSteady bool) {
	k := evaluateSteps(rep.Steps, kneeThresholds(r.cfg))
	k.StopAtKnee, k.StoppedAtKnee = r.cfg.StopAtKnee, r.stoppedAtKnee
	rep.Knee = &k
	if hasSteady {
		for _, s := range rep.Reasons {
			rep.Warnings = append(rep.Warnings, "last-step criteria (informational, not part of the stepped status): "+s)
		}
	} else if r.stoppedAtKnee {
		note := fmt.Sprintf("all last-step criteria and the run-level generator check: the run stopped at the knee (step %d); see steps and knee", k.KneeStep)
		rep.Criteria.NotEvaluated = append(rep.Criteria.NotEvaluated, note)
	}
	rep.Status, rep.Reasons = steppedStatus(k, interrupted)
}

// applySteppedThroughput adds the throughput section of a stepped
// throughput run: --min-mbps applies to the best p50 among ok or saturated
// steps, and a byte-limit stop is named in the reasons.
func (r *Runner) applySteppedThroughput(rep *Report) {
	t := r.throughputReport(rep)
	if rep.Knee != nil {
		t.Saturation = rep.Knee.Saturation
	}
	rep.Throughput = t
	if r.stoppedByteLimit {
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("stopped: byte limit reached (%s); later steps were not run", fmtBytes(r.cfg.MaxBytes)))
	}
	if r.cfg.MinMbps > 0 && rep.Status == statusPass {
		best := 0.0
		for _, s := range rep.Steps {
			if s.Throughput != nil && (s.Result == stepOK || s.Result == stepSaturated) {
				best = math.Max(best, s.Throughput.Aggregate.P50)
			}
		}
		if best < r.cfg.MinMbps {
			rep.Status = statusFail
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("best step p50 aggregate %.1f Mbit/s < --min-mbps %.1f", best, r.cfg.MinMbps))
		}
	}
}

// applyRateCriteria fills the rate section and puts the rate error rate
// (failed incl. generator_backlog over scheduled) into the criteria, whose
// per-customer parts do not apply. The caller holds r.mu.
func (r *Runner) applyRateCriteria(rep *Report) {
	rep.Rate = r.rateReport()
	c := &rep.Criteria
	c.ThroughputApplicable, c.CustomerCriteriaApplicable, c.WindowEvaluated, c.DeficitEvaluated = false, false, false, false
	s := rep.Rate.Steady
	c.ErrorRateErrors, c.ErrorRateUnits, c.ErrorRateCarried, c.ErrorRateProbes = s.Failed, s.Scheduled, 0, 0
	c.ErrorRate, c.ErrorRateExceeded = s.ErrorRate, s.ErrorRate > r.cfg.MaxErrorRate
	c.NotEvaluated = []string{"per-customer rate and tunnel criteria: not applicable to the rate workload (error rate = failed incl. generator_backlog over scheduled)"}
	rep.Canary.Description = "not run: every rate tunnel is a fresh tunnel"
}
