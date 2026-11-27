package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

func renderText(rep *Report) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w, st, su, t := rep.Workload, rep.Steady, rep.Startup, rep.Tunnels

	p("==================== proxy-capacity report ====================")
	if rep.Run.Mode == modeDirect {
		p("CONTROL RUN (direct, no proxy) — compare with a proxy run of the same parameters")
	}
	if k := rep.Knee; k != nil && k.KneeResult == stepInvalid {
		p("!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!")
		p("!! GENERATOR SUSPECT — results may reflect the generator, not the proxy")
		p("!!   at the knee, step %d (%d clients):", k.KneeStep, k.KneeClients)
		for _, r := range k.Reasons {
			p("!!   - %s", r)
		}
		p("!! hint: %s", generatorSuspectHint)
		p("!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!")
	} else if g := rep.GenHealth; g.Suspect && rep.Knee == nil {
		p("!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!")
		p("!! GENERATOR SUSPECT — results may reflect the generator, not the proxy")
		for _, r := range g.Reasons {
			p("!!   - %s", r)
		}
		p("!! hint: %s", generatorSuspectHint)
		if rep.Throughput != nil && rep.Throughput.GeneratorHint != "" {
			p("!! hint: %s", rep.Throughput.GeneratorHint)
		}
		if g.StatusWithoutCheck != "" {
			p("!! the proxy criteria alone gave %s; the status is INVALID", g.StatusWithoutCheck)
		}
		p("!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!")
	}
	renderRunInfo(p, rep.Run)
	p("STATUS: %s", rep.Status)
	if rt := rep.Rate; rt != nil && rep.Knee == nil {
		p("%s", rt.ResultLine)
	}
	if t := rep.Throughput; t != nil {
		p("%s", t.ResultLine)
		if t.Saturation != nil {
			p("          %s", t.Saturation.Text)
		}
	}
	if rep.Knee != nil {
		p("capacity: %s", kneeLine(*rep.Knee))
		if rep.Knee.StoppedAtKnee {
			p("          (stopped at the knee; later steps were not run)")
		}
	}
	for _, r := range rep.Reasons {
		p("  - %s", r)
	}
	p("started %s, finished %s", rep.StartedAt.Format("2006-01-02 15:04:05 MST"), rep.FinishedAt.Format("15:04:05"))
	if rep.Target.Protocol == protoDirect {
		p("proxy   none (direct control run to the file server)")
	} else {
		p("proxy   %s:%d (%s; credentials not recorded)", rep.Target.ProxyHost, rep.Target.ProxyPort, protocolName(rep.Target.Protocol))
	}
	size := "size unknown"
	if rep.Preflight != nil && rep.Preflight.FileSizeBytes >= 0 {
		size = fmtBytes(rep.Preflight.FileSizeBytes)
	}
	p("file    %s (%s)", rep.Target.FileURL, size)
	p("NOTE: the %d virtual customers are synthetic workload groups sharing ONE proxy access, not separately authenticated customers or distinct exit IPs.", w.VirtualCustomers)
	p("")
	p("requested workload")
	p("  %d virtual customers x %d tunnels = %d tunnels", w.VirtualCustomers, w.ConnectionsPerCustomer, w.TotalTunnels)
	p("  %.3f Mbit/s per customer (%.0f B/s; %.1f B/s per tunnel) = %.3f Mbit/s total",
		w.MbpsPerCustomer, w.BytesPerSecPerCustomer, w.BytesPerSecPerTunnel, w.TotalMbps)
	p("  startup %s (tunnels opened over %s), steady state %s planned",
		secs(w.StartupSeconds), secs(w.RampSeconds), secs(w.SteadySecondsPlanned))
	p("")
	p("startup period (%s)", secs(su.ActualSeconds))
	p("  tunnels live at end of startup: %d/%d", su.TunnelsLiveAtEnd, w.TotalTunnels)
	p("  payload %s, avg %.2f Mbit/s (ramping)", fmtBytes(su.PayloadBytes), su.AvgMbps)
	p("  connect attempts %d, failed %d; errors: %s", su.ConnectAttempts, su.FailedAttempts, orNone(topErrors(su.Errors, 8)))
	p("")
	p("steady state (%s measured of %s planned)", secs(st.ActualSeconds), secs(st.PlannedSeconds))
	if st.ActualSeconds > 0 && len(st.Customers) > 0 {
		p("  payload %s, avg %.3f of %.3f Mbit/s (%.1f%%)", fmtBytes(st.PayloadBytes), st.AvgMbps, w.TotalMbps, st.AchievedRatio*100)
		d := st.PerCustomerMbps
		p("  per-customer Mbit/s: min %.3f  p10 %.3f  p50 %.3f  p90 %.3f  max %.3f (target %.3f)", d.Min, d.P10, d.P50, d.P90, d.Max, w.MbpsPerCustomer)
		p("  customers meeting every pass criterion: %d/%d -> %s", st.CustomersSustained, w.VirtualCustomers, yesNo(st.AllCustomersSustained))
		p("  live tunnels: min %d, max %d, time-weighted avg %.2f of %d (availability %.3f%%, %.1f missing tunnel-seconds)",
			st.LiveTunnelsMin, st.LiveTunnelsMax, st.LiveTunnelsAvg, w.TotalTunnels, st.TunnelAvailabilityPct, st.MissingTunnelSeconds)
		p("  drops %d (clean server closes %d), reconnects %d, failed connect attempts %d", st.Drops, st.CleanServerCloses, st.Reconnects, st.FailedAttempts)
		p("  errors: %s", orNone(topErrors(st.Errors, 8)))
	} else {
		p("  no steady-state data")
	}
	renderCriteria(p, rep)
	renderSteps(p, rep)
	p("")
	p("tunnel stability (whole run)")
	p("  peak live per customer %d (configured %d); never established %d; down at end %d", t.MaxPeakPerCustomer, t.ConfiguredPerCustomer, t.NeverEstablished, t.DownAtEnd)
	p("  first establishment after schedule: %s", latLine(t.FirstEstablishmentMs))
	p("  recovery after drop:                %s", latLine(t.RecoveryMs))
	p("")
	p("latency (ms)                         n       p50      p95      p99      max")
	for _, row := range []struct {
		name string
		l    PhaseLatency
	}{
		{tunnelRowName(rep.Target.Protocol), rep.Latency.TunnelEstablishment},
		{"TCP connect to gateway", rep.Latency.TCPConnect},
		{"TLS handshake (https only)", rep.Latency.TLSHandshake},
		{"request -> response headers", rep.Latency.FirstByte},
	} {
		if row.l.All.N == 0 {
			continue // e.g. TLS on an http:// URL
		}
		p("  %s", row.name)
		for _, ph := range []struct {
			n string
			s LatencyStats
		}{{"startup", row.l.Startup}, {"steady", row.l.Steady}, {"all", row.l.All}} {
			if ph.s.N == 0 {
				p("    %-30s %7d %9s", ph.n, 0, "-")
				continue
			}
			p("    %-30s %7d %9.1f %8.1f %8.1f %8.1f", ph.n, ph.s.N, ph.s.P50, ph.s.P95, ph.s.P99, ph.s.Max)
		}
	}
	if len(rep.ErrorSamples) > 0 {
		p("")
		p("error samples (sanitized)")
		renderSamples(p, rep.ErrorSamples)
	}
	renderRate(p, rep.Rate)
	renderThroughput(p, rep.Throughput)
	renderHold(p, rep.Hold)
	renderCanary(p, rep.Canary, rep.Target.Protocol)
	renderGeneratorHealth(p, rep.GenHealth)
	if len(st.Customers) > 0 {
		p("")
		p("per-customer steady state (worst window and deficit: see pass criteria)")
		p("    id    Mbit/s  %% target  worst-%-3s  avg tunnels  min  deficit-s  missing-s  drops  sustained", fmt.Sprintf("%.0fs", rep.Criteria.WindowSeconds))
		for _, c := range st.Customers {
			worst := "n/e"
			if c.WorstWindowMbps != nil {
				worst = fmt.Sprintf("%.3f", *c.WorstWindowMbps)
			}
			p("  %4d  %8.3f  %8.1f  %9s  %11.2f  %3d  %9.1f  %9.1f  %5d  %s", c.ID, c.AvgMbps, c.AchievedRatio*100, worst,
				c.AvgLiveTunnels, c.MinLiveTunnels, c.LongestDeficitS, c.MissingTunnelSeconds, c.Drops, yesNo(c.Sustained))
		}
	}
	g := rep.Generator
	p("")
	p("generator (this host)")
	p("  process CPU avg %.0f%% (steady), max %.0f%% of one core; GOMAXPROCS %d, CPUs %d", g.ProcessCPUPctAvgSteady, g.ProcessCPUPctMax, g.GOMAXPROCS, g.NumCPU)
	if g.HostCPUBusyPctAvg >= 0 {
		p("  host CPU busy avg %.0f%%, max %.0f%%; steal avg %.1f%%, max %.1f%%", g.HostCPUBusyPctAvg, g.HostCPUBusyPctMax, g.StealPctAvg, g.StealPctMax)
	}
	p("  RSS max %s, Go heap in use max %s, goroutines max %d, fd limit %d", fmtBytes(g.RSSMaxBytes), fmtBytes(int64(g.HeapInuseMaxBytes)), g.GoroutinesMax, g.FDLimit)
	if len(rep.Warnings) > 0 {
		p("")
		p("warnings")
		for _, x := range rep.Warnings {
			p("  - %s", x)
		}
	}
	p("")
	p("notes")
	for _, x := range rep.Notes {
		p("  - %s", x)
	}
	p("STATUS: %s", rep.Status)
	return b.String()
}

const maxViolationLines = 40

func renderCriteria(p func(string, ...any), rep *Report) {
	c, w := rep.Criteria, rep.Workload
	state := func(ok bool) string {
		if ok {
			return "evaluated"
		}
		return "NOT EVALUATED"
	}
	rateThr := c.ThresholdFraction * w.MbpsPerCustomer
	p("")
	p("pass criteria (every customer, steady state only, threshold %.0f%%)", c.ThresholdFraction*100)
	rateState, windowState := state(true), state(c.WindowEvaluated)
	if !c.ThroughputApplicable {
		rateState, windowState = "NOT APPLICABLE (hold)", "NOT APPLICABLE (hold)"
	}
	for _, row := range [][2]string{
		{fmt.Sprintf("average payload rate >= %.3f Mbit/s", rateThr), rateState},
		{fmt.Sprintf("average live tunnels >= %.1f of %d", c.DeficitBelowLive, w.ConnectionsPerCustomer), state(true)},
		{fmt.Sprintf("worst full %.0f s window >= %.3f Mbit/s (%.0f s byte samples)", c.WindowSeconds, rateThr, c.SamplingResolutionS),
			windowState},
		{fmt.Sprintf("never < %.1f of %d tunnels live for %.0f s in a row (exact timestamps)", c.DeficitBelowLive, w.ConnectionsPerCustomer, c.DeficitLimitSeconds),
			state(c.DeficitEvaluated)},
	} {
		p("  %-72s %s", row[0], row[1])
	}
	errRow := fmt.Sprintf("aggregate steady error rate <= %.3f%% (failed opens + abnormal drops / opens + responses + carried tunnels)", c.MaxErrorRate*100)
	if c.ErrorRateEvaluated {
		verdict := "ok"
		if c.ErrorRateExceeded {
			verdict = "EXCEEDED"
		}
		p("  %-72s %s", errRow, state(true))
		if c.ErrorRateProbes > 0 {
			p("    measured %.3f%% (%d errors / %d units, %d of them hold probes and %d carried tunnels), threshold %.3f%%: %s",
				c.ErrorRate*100, c.ErrorRateErrors, c.ErrorRateUnits, c.ErrorRateProbes, c.ErrorRateCarried, c.MaxErrorRate*100, verdict)
		} else {
			p("    measured %.3f%% (%d errors / %d units, %d of them carried tunnels), threshold %.3f%%: %s",
				c.ErrorRate*100, c.ErrorRateErrors, c.ErrorRateUnits, c.ErrorRateCarried, c.MaxErrorRate*100, verdict)
		}
	} else {
		p("  %-72s %s", errRow, state(false))
	}
	for _, s := range c.NotEvaluated {
		p("  not evaluated: %s", s)
	}
	if len(c.Violations) == 0 {
		p("  violations: none")
		return
	}
	p("  violations (%d):", len(c.Violations))
	for i, v := range c.Violations {
		if i == maxViolationLines {
			p("    ... %d more in the JSON report (criteria.violations)", len(c.Violations)-i)
			break
		}
		at := ""
		if v.AtSteadyS != nil {
			at = " at steady+" + fmtClock(time.Duration(*v.AtSteadyS*float64(time.Second)))
		}
		cmp := "below"
		if v.Criterion == critDeficit {
			cmp = "reached limit"
		}
		p("    customer %d: %s %.3f %s%s (%s %.3f)", v.Customer, v.Criterion, v.Measured, v.Unit, at, cmp, v.Threshold)
	}
}

func renderCanary(p func(string, ...any), c CanaryReport, proto string) {
	p("")
	p("latency canary (separate from the workload; diagnostic only, no latency SLO is certified)")
	p("  %s", c.Description)
	p("  probes: scheduled %d, attempted %d, succeeded %d, failed %d, skipped %d, aborted at stop %d; payload %s",
		c.Scheduled, c.Attempted, c.Succeeded, c.Failed, c.Skipped, c.AbortedAtStop, fmtBytes(c.PayloadBytes))
	for _, row := range []struct {
		name string
		s    *LatencyStats
	}{
		{"TCP connect to gateway", c.Latency.TCPConnect},
		{proxyReplyRowName(proto), c.Latency.ProxyConnect},
		{"TLS handshake", c.Latency.TLSHandshake},
		{"request -> response headers", c.Latency.ResponseHeaders},
		{"whole successful probe", c.Latency.Total},
	} {
		if row.s == nil {
			p("  %-28s not measured", row.name)
			continue
		}
		p("  %-28s %s", row.name, latLine(*row.s))
	}
	p("  errors: %s", orNone(topErrors(c.Errors, 8)))
	renderSamples(p, c.ErrorSamples)
}

func renderSamples(p func(string, ...any), samples map[string][]string) {
	keys := make([]string, 0, len(samples))
	for k := range samples {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, s := range samples[k] {
			p("  %s: %s", k, s)
		}
	}
}

func secs(s float64) string {
	return time.Duration(s * float64(time.Second)).Round(time.Second).String()
}

func latLine(l LatencyStats) string {
	if l.N == 0 {
		return "none"
	}
	return fmt.Sprintf("n=%d p50 %.0f ms, p95 %.0f ms, p99 %.0f ms, max %.0f ms", l.N, l.P50, l.P95, l.P99, l.Max)
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "NO"
}

func renderGeneratorHealth(p func(string, ...any), g GeneratorHealth) {
	p("")
	verdict := "ok"
	switch {
	case !g.Evaluated:
		verdict = "not evaluated (steady state never reached)"
	case g.Suspect:
		verdict = "SUSPECT"
	}
	p("generator self-check: %s", verdict)
	if !g.Available {
		p("  kernel TCP counters: not available (%s)", g.UnavailableReason)
	} else {
		mem := "not visible"
		if t := g.Sysctls.TCPMemPages; len(t) == 3 {
			mem = fmt.Sprintf("%d %d %d pages", t[0], t[1], t[2])
		}
		p("  net.ipv4.tcp_mem %s; peak TCP memory %d pages (steady %d)", mem, g.PeakTCPMemPages, g.PeakTCPMemPagesSteady)
		if g.Evaluated {
			p("  steady receive-queue drop ratio %.6f (limit %.6f); memory pressures %d (limit %d)",
				g.SteadyDropRatio, g.Thresholds.DropRatioMax, g.Steady.MemoryPressures, g.Thresholds.MemPressuresMax)
		}
		p("  phase     rcvq-drop  mem-pressure  rcv-pruned  ofo-drop  timeouts  retrans-segs   out-segs    in-segs")
		for _, row := range []struct {
			name string
			c    tcpCounters
		}{{"startup", g.Startup}, {"steady", g.Steady}} {
			c := row.c
			p("  %-8s %10d %13d %11d %9d %9d %13d %10d %10d", row.name, c.RcvQDrop, c.MemoryPressures, c.RcvPruned, c.OFODrop, c.Timeouts, c.RetransSegs, c.OutSegs, c.InSegs)
		}
	}
	for _, r := range g.Reasons {
		p("  suspect: %s", r)
	}
}

// toolVersionLine is "<version> (commit <short>[, dirty]) <go version>".
func toolVersionLine(t ToolInfo) string {
	commit := "commit unknown"
	if t.VCSRevision != "" {
		rev := t.VCSRevision
		if len(rev) > 12 {
			rev = rev[:12]
		}
		commit = "commit " + rev
	}
	switch {
	case t.VCSModified == nil:
	case *t.VCSModified:
		commit += ", dirty"
	default:
		commit += ", clean"
	}
	return fmt.Sprintf("%s (%s) %s", t.Version, commit, t.GoVersion)
}

func renderRunInfo(p func(string, ...any), r RunInfo) {
	if r.ID == "" {
		return
	}
	h := r.Host
	p("run info")
	p("  run id      %s", r.ID)
	p("  tool        proxy-capacity %s", toolVersionLine(r.Tool))
	p("  time (UTC)  %s -> %s", r.StartedAt, r.EndedAt)
	if r.Workload != "" {
		p("  workload    %s", r.Workload)
	}
	unknown := func(s string) string {
		if s == "" {
			return "unknown"
		}
		return s
	}
	mem := "unknown"
	if h.MemTotalBytes >= 0 {
		mem = fmtBytes(h.MemTotalBytes)
	}
	fd := func(v int64) string {
		if v < 0 {
			return "unlimited/unknown"
		}
		return strconv.FormatInt(v, 10)
	}
	p("  host        %s, %s/%s, kernel %s", unknown(h.Hostname), h.OS, h.Arch, unknown(h.KernelRelease))
	p("              %d logical CPUs (%s), %s RAM, open files %s soft / %s hard", h.LogicalCPUs, unknown(h.CPUModel), mem, fd(h.FDSoftLimit), fd(h.FDHardLimit))
	tri := func(v []uint64) string {
		if len(v) != 3 {
			return "not visible"
		}
		return fmt.Sprintf("%d %d %d", v[0], v[1], v[2])
	}
	t := h.TCPSysctls
	p("  tcp sysctl  tcp_mem %s pages; tcp_rmem %s; tcp_wmem %s", tri(t.TCPMemPages), tri(t.TCPRmemBytes), tri(t.TCPWmemBytes))
	if len(r.Labels) == 0 {
		p("  labels      none")
	} else {
		keys := make([]string, 0, len(r.Labels))
		for k := range r.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + "=" + r.Labels[k]
		}
		p("  labels      %s", strings.Join(parts, "  "))
	}
	parts := make([]string, 0, len(r.Parameters))
	for _, x := range r.Parameters {
		parts = append(parts, fmt.Sprintf("%s=%v[%s]", x.Name, x.Value, x.Source))
	}
	for i := 0; i < len(parts); i += 4 {
		head := "            "
		if i == 0 {
			head = "parameters  "
		}
		p("  %s%s", head, strings.Join(parts[i:min(i+4, len(parts))], "  "))
	}
}

func tunnelRowName(proto string) string {
	if proto == protoDirect {
		return "connection establishment (TCP only)"
	}
	return "tunnel establishment (TCP+" + handshakeLabel(proto) + ")"
}

func proxyReplyRowName(proto string) string {
	if proto == protoDirect {
		return "proxy reply (none: direct)"
	}
	return "proxy " + handshakeLabel(proto) + " reply"
}

// renderSteps prints the stepped-load table (one row per measured step).
func renderSteps(p func(string, ...any), rep *Report) {
	if len(rep.Steps) == 0 {
		return
	}
	p("")
	p("stepped load (measurement windows only, ramps excluded; the status comes from the step results and the knee)")
	latCol := "canary p95"
	if rep.Workload.Kind == workloadHold {
		latCol = " probe p95"
	}
	if rep.Workload.Kind == workloadThroughput {
		renderThroughputSteps(p, rep)
		return
	}
	if rep.Workload.Kind == workloadRate {
		renderRateSteps(p, rep)
		return
	}
	p("  step  clients  tunnels   Mbit/s target/achieved   error rate   stalls   %s   generator  result", latCol)
	for _, s := range rep.Steps {
		if s.Result == stepNotRun {
			p("  %4d  %7d  %7d   %8.2f / %-8s       %8s   %6s   %10s   %-9s  not run", s.Step, s.Clients, s.Tunnels, s.TargetMbps, "-", "-", "-", "-", "-")
			continue
		}
		p95 := "n/a"
		if s.Canary.Latency != nil {
			p95 = fmt.Sprintf("%.0f ms", s.Canary.Latency.P95)
		}
		if rep.Workload.Kind == workloadHold { // the hold column is the probe p95
			p95 = "n/a"
			if s.Probes != nil && s.Probes.Latency != nil {
				p95 = fmt.Sprintf("%.0f ms", s.Probes.Latency.P95)
			}
		}
		gen := "ok"
		switch {
		case s.Generator.Suspect:
			gen = "SUSPECT"
		case !s.Generator.Available && s.Generator.HostCPUBusyPctAvg < 0:
			gen = "n/a"
		}
		result := s.Result
		if result == "" {
			result = "-"
		}
		p("  %4d  %7d  %7d   %8.2f / %-8.2f       %7.3f%%   %6d   %10s   %-9s  %s",
			s.Step, s.Clients, s.Tunnels, s.TargetMbps, s.AchievedMbps, s.ErrorRate.Rate*100, s.BodyStalls, p95, gen, result)
	}
	for _, s := range rep.Steps {
		for _, r := range s.ResultReasons {
			p("  step %d %s: %s", s.Step, s.Result, r)
		}
	}
}

// renderHold prints the hold-workload block.
func renderHold(p func(string, ...any), h *HoldReport) {
	if h == nil {
		return
	}
	p("")
	p("hold workload (tunnels kept open; keep-alive probe Range: bytes=0-0 every %s, timeout %s)",
		fmtDurationShort(time.Duration(h.ProbeIntervalSeconds*float64(time.Second))), fmtDurationShort(time.Duration(h.ProbeTimeoutSeconds*float64(time.Second))))
	p("  phase    probes  failed  body bytes   p50 ms   p95 ms   p99 ms   live min/avg/max   abnormal drops")
	for _, row := range []struct {
		name string
		x    HoldPhase
		full bool
	}{{"startup", h.Startup, false}, {"steady", h.Steady, true}} {
		x := row.x
		live := fmt.Sprintf("     -/%.1f/-", x.LiveTunnelsAvg)
		if row.full {
			live = fmt.Sprintf("%d/%.1f/%d", x.LiveTunnelsMin, x.LiveTunnelsAvg, x.LiveTunnelsMax)
		}
		lat := x.ProbeLatencyMs
		p("  %-7s %7d %7d %11d %8.1f %8.1f %8.1f   %16s   %14d", row.name, x.Probes, x.ProbeFailures, x.ProbeBodyBytes,
			lat.P50, lat.P95, lat.P99, live, x.AbnormalDrops)
	}
	if h.LifetimeDrops == 0 {
		p("  tunnel lifetime at drop: no abnormal drops")
	} else {
		var parts []string
		for _, b := range h.LifetimeHistogram {
			if b.Count > 0 {
				parts = append(parts, fmt.Sprintf("%s: %d", b.Label, b.Count))
			}
		}
		p("  tunnel lifetime at drop (%d abnormal drops): %s", h.LifetimeDrops, strings.Join(parts, ", "))
	}
	if h.IdleTimeout != nil {
		p("  %s", h.IdleTimeout.Text)
	}
}

// renderThroughput prints the throughput-workload block.
func renderThroughput(p func(string, ...any), t *ThroughputReport) {
	if t == nil {
		return
	}
	p("")
	p("throughput workload (unpaced downloads; steady state)")
	a := t.Steady
	p("  aggregate Mbit/s per ~1 s: p50 %.1f  p10 %.1f  max %.1f  mean %.1f  (%d samples)", a.P50, a.P10, a.Max, a.Mean, a.Samples)
	p("  per tunnel Mbit/s:         p50 %.2f  p10 %.2f  (%d tunnels)", t.PerTunnel.P50, t.PerTunnel.P10, t.PerTunnel.Tunnels)
	p("  time to first byte ms:     p50 %.0f  p95 %.0f  p99 %.0f  (n %d)", t.TTFBMs.P50, t.TTFBMs.P95, t.TTFBMs.P99, t.TTFBMs.N)
	errs := "none"
	if n := sumErrors(t.Errors); n > 0 {
		errs = fmt.Sprintf("%d (%s)", n, topErrors(t.Errors, 5))
	}
	p("  stalls %d; errors %s", t.Stalls, errs)
	guard := "unlimited (--max-bytes 0)"
	if t.MaxBytes > 0 {
		guard = fmtBytes(t.MaxBytes)
		if t.ByteLimitHit {
			guard += ", REACHED: the run stopped there"
		}
	}
	p("  total payload %s; byte guard %s", fmtBytes(t.TotalPayload), guard)
	if t.MinMbps != nil {
		p("  --min-mbps %.1f", *t.MinMbps)
	}
	if t.GeneratorHint != "" {
		p("  hint: %s", t.GeneratorHint)
	}
}

func renderThroughputSteps(p func(string, ...any), rep *Report) {
	p("  step  clients  tunnels   p50 Mbit/s   p10 Mbit/s   gain     per-tunnel p50   error rate   stalls   generator  result")
	for _, s := range rep.Steps {
		if s.Result == stepNotRun || s.Throughput == nil {
			p("  %4d  %7d  %7d   %10s   %10s   %6s   %14s   %10s   %6s   %-9s  %s", s.Step, s.Clients, s.Tunnels, "-", "-", "-", "-", "-", "-", "-", s.Result)
			continue
		}
		gain := "-"
		if g := s.Throughput.GainVsPrevious; g != nil {
			gain = fmt.Sprintf("%+.0f%%", *g*100)
		}
		gen := "ok"
		if s.Generator.Suspect {
			gen = "SUSPECT"
		}
		p("  %4d  %7d  %7d   %10.1f   %10.1f   %6s   %14.2f   %9.3f%%   %6d   %-9s  %s", s.Step, s.Clients, s.Tunnels,
			s.Throughput.Aggregate.P50, s.Throughput.Aggregate.P10, gain, s.Throughput.PerTunnel.P50, s.ErrorRate.Rate*100, s.BodyStalls, gen, s.Result)
	}
	for _, s := range rep.Steps {
		for _, r := range s.ResultReasons {
			p("  step %d %s: %s", s.Step, s.Result, r)
		}
	}
}

// renderRate prints the rate-workload block.
func renderRate(p func(string, ...any), t *RateReport) {
	if t == nil {
		return
	}
	p("")
	p("rate workload (open loop: each tunnel opens, GETs %d bytes with Range, closes; latency from the SCHEDULED start)", t.RangeBytes)
	for _, row := range []struct {
		name string
		w    RateWindowReport
	}{{"startup (warm-up)", t.Startup}, {"steady", t.Steady}} {
		w := row.w
		p("  %s: %s/s for %s: scheduled %d, started %d, completed %d, failed %d (generator_backlog %d, unfinished %d), errors %.2f%%",
			row.name, fmtRate(w.RatePerSec), fmtDurationShort(time.Duration(w.Seconds*float64(time.Second))), w.Scheduled, w.Started, w.Completed, w.Failed, w.Backlog, w.Unfinished, w.ErrorRate*100)
	}
	w := t.Steady
	p("  steady completed per second: p50 %.1f  p10 %.1f  mean %.1f", w.CompletedPerS.P50, w.CompletedPerS.P10, w.CompletedPerS.Mean)
	p("  steady latency ms                 n       p50      p95      p99      max")
	for _, row := range []struct {
		name string
		l    LatencyStats
	}{{"TCP connect", w.LatencyMs.TCPConnect}, {"proxy handshake", w.LatencyMs.ProxyHandshake}, {"TLS handshake", w.LatencyMs.TLSHandshake},
		{"first byte (from schedule)", w.LatencyMs.FirstByte}, {"total (from schedule)", w.LatencyMs.Total}} {
		l := row.l
		p("    %-27s %6d %9.1f %8.1f %8.1f %8.1f", row.name, l.N, l.P50, l.P95, l.P99, l.Max)
	}
	p("  scheduling lag p99 %.1f ms; in flight min/avg/max %d/%.1f/%d (cap %d)", w.LagP99Ms, w.InflightMin, w.InflightAvg, w.InflightMax, t.MaxInflight)
	if w.LittlesLaw != "" {
		p("  Little's law: %s", w.LittlesLaw)
	}
	if n := sumErrors(w.Errors); n > 0 {
		p("  steady errors: %s", topErrors(w.Errors, 6))
	}
	if t.MaxP99Ms != nil {
		p("  --max-p99 %.0f ms", *t.MaxP99Ms)
	}
}

func renderRateSteps(p func(string, ...any), rep *Report) {
	p("  step   rate/s   scheduled   completed/s p50   error rate   backlog   total p95   generator  result")
	for _, s := range rep.Steps {
		if s.Rate == nil {
			p("  %4d  %7d   %9s   %15s   %10s   %7s   %9s   %-9s  %s", s.Step, s.Clients, "-", "-", "-", "-", "-", "-", s.Result)
			continue
		}
		gen := "ok"
		if s.Generator.Suspect {
			gen = "SUSPECT"
		}
		p("  %4d  %7d   %9d   %15.1f   %9.2f%%   %7d   %6.0f ms   %-9s  %s", s.Step, s.Clients, s.Rate.Scheduled,
			s.Rate.CompletedPerS.P50, s.Rate.ErrorRate*100, s.Rate.Backlog, s.Rate.LatencyMs.Total.P95, gen, s.Result)
	}
	for _, s := range rep.Steps {
		for _, r := range s.ResultReasons {
			p("  step %d %s: %s", s.Step, s.Result, r)
		}
	}
}
