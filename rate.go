package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	workloadRate = "rate"

	defaultRateBytes       = 1024
	defaultRateMaxInflight = 10000
	maxRate                = 100000
	maxRateBytes           = 1 << 20
	maxRateInflight        = 1000000
	// rateDrainTimeout: after a window's scheduling ends, its in-flight
	// tunnels get this long to finish; the rest are closed and counted as
	// failed (rate_unfinished).
	rateDrainTimeout = 30 * time.Second
	// rateInflightEvery is how often the in-flight count is sampled.
	rateInflightEvery = 100 * time.Millisecond

	defaultGenMaxSchedLag = 50 * time.Millisecond

	catBacklog    = "generator_backlog"
	catUnfinished = "rate_unfinished"
)

func (c Config) isRate() bool { return c.Workload == workloadRate }

// rateStats are one window's results. Every tunnel counts in the window its
// start was SCHEDULED in (not where it completed), so scheduled starts and
// their outcomes are the same population. Guarded by r.mu.
type rateStats struct {
	scheduled, started, completed, failed, backlog, unfinished int64
	errors                                                     map[string]int64
	tcp, handshake, tls, ttfb, total, lag                      []time.Duration
	totalSum                                                   time.Duration // over finished tunnels (completed or failed after starting)
	totalN                                                     int64
	perSec                                                     []int64 // completions per second of the window, by completion time
	inflMin, inflMax                                           int64   // in-flight count sampled over the window's time
	inflSum                                                    float64
	inflN                                                      int
}

func newRateStats(dur time.Duration) rateStats {
	return rateStats{errors: map[string]int64{}, perSec: make([]int64, int(math.Ceil(dur.Seconds()))), inflMin: -1}
}

// rateState is the runner's rate-workload state.
type rateState struct {
	inflight    atomic.Int64
	winInflight []atomic.Int64 // by scheduled window
	winCtx      []context.Context
	winCancel   []context.CancelFunc
	planned     []time.Time // planned window starts
	stats       []rateStats // guarded by r.mu
	request     string
	tunnels     sync.WaitGroup
}

func windowRate(cfg Config, w window) float64 {
	if cfg.Steps != nil {
		return float64(cfg.Steps.Counts[w.step]) // steps are tunnels per second
	}
	return cfg.Rate
}

// rateWindowAt is the window whose planned span contains t.
func (r *Runner) rateWindowAt(t time.Time) int {
	rs := r.rate
	for i := len(rs.planned) - 1; i >= 0; i-- {
		if !t.Before(rs.planned[i]) {
			return i
		}
	}
	return 0
}

// runRateScheduler fires tunnel starts at exactly planned[w] + k/rate for
// every window, never waiting for earlier tunnels. When behind, it catches
// up immediately; the lateness is recorded as scheduling lag and every
// latency is measured from the scheduled time (no coordinated omission).
func (r *Runner) runRateScheduler(ctx context.Context) {
	rs := r.rate
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for w, win := range r.sched {
		rate := windowRate(r.cfg, win)
		start, end := rs.planned[w], rs.planned[w].Add(win.dur)
		for k := int64(0); ; k++ {
			ts := start.Add(time.Duration(float64(k) / rate * float64(time.Second)))
			if !ts.Before(end) {
				break
			}
			if d := time.Until(ts); d > 0 {
				timer.Reset(d)
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				}
			} else if ctx.Err() != nil {
				return
			}
			r.rateLaunch(ts, w)
		}
	}
}

// rateLaunch starts (or, at the in-flight cap, refuses) one scheduled tunnel.
func (r *Runner) rateLaunch(ts time.Time, w int) {
	rs := r.rate
	lag := time.Since(ts)
	r.mu.Lock()
	st := &rs.stats[w]
	st.scheduled++
	if rs.inflight.Load() >= int64(r.cfg.RateMaxInflight) {
		st.backlog++
		st.failed++
		st.errors[catBacklog]++
		r.mu.Unlock()
		return
	}
	st.started++
	st.lag = appendCapped(st.lag, lag)
	r.mu.Unlock()
	rs.inflight.Add(1)
	rs.winInflight[w].Add(1)
	rs.tunnels.Add(1)
	go func() {
		defer rs.tunnels.Done()
		defer rs.winInflight[w].Add(-1)
		defer rs.inflight.Add(-1)
		r.rateTunnel(rs.winCtx[w], ts, w)
	}()
}

// rateTunnel: open (proxy or direct, TLS for https), one Range GET of
// --rate-bytes, read it, close. ts is the scheduled start.
func (r *Runner) rateTunnel(ctx context.Context, ts time.Time, w int) {
	conn, tm, err := r.d.Open(ctx)
	if err != nil {
		r.rateFail(w, ctx, err)
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := io.WriteString(conn, r.rate.request); err != nil {
		r.rateFail(w, ctx, r.d.wrap("request_write_error", err))
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(headerTimeout))
	br, cr := newResponseReader(conn, 4096)
	resp, _, err := r.d.readResponse(br, cr)
	if err != nil {
		r.rateFail(w, ctx, err)
		return
	}
	ttfb := time.Since(ts)
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		r.rateFail(w, ctx, r.d.statusError(resp))
		return
	}
	// At most --rate-bytes even if the server ignored Range.
	_ = conn.SetReadDeadline(time.Now().Add(r.stallTimeout))
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, int64(r.cfg.RateBytes))); err != nil {
		r.rateFail(w, ctx, r.d.classifyBody(err))
		return
	}
	done := time.Now()
	total := done.Sub(ts)
	r.mu.Lock()
	defer r.mu.Unlock()
	st := &r.rate.stats[w]
	st.completed++
	st.tcp = appendCapped(st.tcp, tm.tcp)
	if !r.d.direct {
		st.handshake = appendCapped(st.handshake, tm.tunnel-tm.tcp)
	}
	if tm.tls > 0 {
		st.tls = appendCapped(st.tls, tm.tls)
	}
	st.ttfb = appendCapped(st.ttfb, ttfb)
	st.total = appendCapped(st.total, total)
	st.totalSum += total
	st.totalN++
	if sec := int(done.Sub(r.rate.planned[w]).Seconds()); sec >= 0 && sec < len(st.perSec) {
		st.perSec[sec]++
	}
}

// rateFail records a failed tunnel; one closed by the drain is unfinished.
func (r *Runner) rateFail(w int, ctx context.Context, err error) {
	cat := "other_error"
	var be *benchError
	switch {
	case ctx.Err() != nil:
		cat = catUnfinished
	case errors.As(err, &be):
		cat = be.Category
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := &r.rate.stats[w]
	st.failed++
	st.errors[cat]++
	if cat == catUnfinished {
		st.unfinished++
		return
	}
	if be != nil {
		samples := r.errSamples[cat]
		if len(samples) < errSamplesPerCat {
			r.errSamples[cat] = append(samples, r.d.red.clean(be.Detail))
		}
	}
}

// rateSampleInflight adds the current in-flight count to window w.
func (r *Runner) rateSampleInflight(w int) {
	if w < 0 {
		return
	}
	n := r.rate.inflight.Load()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := &r.rate.stats[w]
	if st.inflMin < 0 || n < st.inflMin {
		st.inflMin = n
	}
	st.inflMax = max(st.inflMax, n)
	st.inflSum += float64(n)
	st.inflN++
}

// rateDrain waits until window w's tunnels finished or the drain timeout
// passed, closes the rest (counted unfinished) and reports w on done.
func (r *Runner) rateDrain(w int, timeout time.Duration, done chan<- int) {
	rs := r.rate
	deadline := time.Now().Add(timeout)
	for rs.winInflight[w].Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	rs.winCancel[w]()
	for i := 0; rs.winInflight[w].Load() > 0 && i < 500; i++ { // closed tunnels return promptly
		time.Sleep(10 * time.Millisecond)
	}
	if done != nil {
		done <- w
	}
}

// runRate is Run for the rate workload: the same windows, kernel snapshots
// and report, but an open-loop scheduler instead of slot workers, and no
// latency canary (every rate tunnel is fresh).
func (r *Runner) runRate(ctx context.Context, pf *PreflightInfo) *Report {
	rs := r.rate
	r.tcpSysctls = r.kernel.tcpSysctls()
	r.tcpStart = r.kernel.tcpSnapshot()
	r.notePeak(r.tcpStart.memPages, false)
	r.t0 = time.Now()
	r.runID = newRunID(r.t0)
	at := r.t0
	for i, w := range r.sched {
		rs.planned[i] = at
		at = at.Add(w.dur)
		rs.winCtx[i], rs.winCancel[i] = context.WithCancel(context.Background())
	}
	schedCtx, stopSched := context.WithCancel(context.Background())
	defer stopSched()
	schedDone := make(chan struct{})
	go func() { defer close(schedDone); r.runRateScheduler(schedCtx) }()

	sys := newSysSampler(r.kernel.cpuStat)
	r.lastT = r.t0
	progress := time.NewTicker(r.cfg.ProgressInterval)
	defer progress.Stop()
	infl := time.NewTicker(rateInflightEvery)
	defer infl.Stop()
	cur := 0
	winTimer := time.NewTimer(r.sched[0].dur)
	defer winTimer.Stop()
	r.wins[0].reached, r.wins[0].start = true, r.t0
	drained := make(chan int, len(r.sched))
	fmt.Fprintf(r.out, "rate: starting %s new tunnels per second (open loop; in-flight cap %d)\n", fmtRate(windowRate(r.cfg, r.sched[0])), r.cfg.RateMaxInflight)
	if r.cfg.Steps != nil {
		r.printStepBanner(0)
	}
	interrupted := false
loop:
	for {
		select {
		case <-ctx.Done():
			interrupted = true
			break loop
		case <-infl.C:
			r.rateSampleInflight(r.ctlWin)
		case w := <-drained:
			if r.cfg.Steps != nil && r.cfg.StopAtKnee && r.sched[w].kind == windowMeasure && w < len(r.sched)-1 {
				if knee, sr := r.kneeReachedAt(w, time.Now()); knee {
					r.stoppedAtKnee = true
					fmt.Fprintf(r.out, "--- step %d/%d is %s (%s); stopping at the knee ---\n", sr.Step, len(r.cfg.Steps.Counts), sr.Result, joinReasons(sr.ResultReasons))
					break loop
				}
			}
		case <-winTimer.C:
			now := time.Now()
			r.closeInterval(now, phase(r.phase.Load()), sys)
			r.endWindow(cur, now)
			go r.rateDrain(cur, rateDrainTimeout, drained)
			next := cur + 1
			if next == len(r.sched) {
				break loop
			}
			cur = next
			r.ctlWin = cur
			r.setWindow(cur)
			ws := &r.wins[cur]
			ws.reached, ws.start = true, now
			winTimer.Reset(r.sched[cur].dur)
			if phaseOfWindow(r.sched, cur) == phaseSteady {
				r.steadyStart = now
				r.tcpSteady = r.kernel.tcpSnapshot()
				r.notePeak(r.tcpSteady.memPages, true)
				ws.tcpStart = r.tcpSteady
			} else if r.sched[cur].kind == windowMeasure {
				ws.tcpStart = r.kernel.tcpSnapshot()
				r.notePeak(ws.tcpStart.memPages, false)
			}
			if r.cfg.Steps != nil {
				r.printStepBanner(cur)
			} else if phaseOfWindow(r.sched, cur) == phaseSteady {
				fmt.Fprintf(r.out, "--- startup (warm-up) complete; steady-state measurement for %s begins ---\n", r.cfg.Duration)
			}
		case <-progress.C:
			if time.Since(r.lastT) < r.cfg.ProgressInterval/2 {
				continue
			}
			r.closeInterval(time.Now(), phase(r.phase.Load()), sys)
			r.printProgress()
		}
	}
	end := time.Now()
	stopSched()
	<-schedDone
	last := phase(r.phase.Load())
	if r.wins[cur].end.IsZero() { // interrupted or stopped at the knee mid-window
		r.endWindow(cur, end)
	}
	r.tcpEnd = r.kernel.tcpSnapshot()
	r.notePeak(r.tcpEnd.memPages, last == phaseSteady)
	if interrupted {
		fmt.Fprintln(r.out, "interrupted: closing all tunnels and writing a partial report ...")
		for _, c := range rs.winCancel {
			c()
		}
	} else if n := rs.inflight.Load(); n > 0 {
		fmt.Fprintf(r.out, "draining %d tunnels still in flight (up to %s) ...\n", n, rateDrainTimeout)
	}
	// Drain every window (scheduled results keep counting by schedule).
	var dw sync.WaitGroup
	for i := range r.sched {
		if !r.wins[i].reached {
			continue
		}
		dw.Add(1)
		go func(i int) { defer dw.Done(); r.rateDrain(i, rateDrainTimeout, nil) }(i)
	}
	dw.Wait()
	r.setPhase(phaseDone)
	r.closeInterval(end, last, sys)
	stopped := waitTimeout(&rs.tunnels, shutdownGrace)
	return r.buildReport(end, interrupted, stopped, pf)
}

func fmtRate(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%g", v)
}

// ---- reporting ----

type RateLatency struct {
	TCPConnect     LatencyStats `json:"tcp_connect"`
	ProxyHandshake LatencyStats `json:"proxy_handshake"` // empty in a direct run
	TLSHandshake   LatencyStats `json:"tls_handshake"`
	FirstByte      LatencyStats `json:"first_byte_from_schedule"`
	Total          LatencyStats `json:"total_from_schedule"`
}

type RateWindowReport struct {
	RatePerSec    float64          `json:"rate_per_second"`
	Seconds       float64          `json:"seconds"`
	Scheduled     int64            `json:"scheduled"`
	Started       int64            `json:"started"`
	Completed     int64            `json:"completed"`
	Failed        int64            `json:"failed"` // includes generator_backlog and rate_unfinished
	Backlog       int64            `json:"generator_backlog"`
	Unfinished    int64            `json:"unfinished"`
	Errors        map[string]int64 `json:"errors"`
	ErrorRate     float64          `json:"error_rate"` // failed / scheduled
	CompletedPerS struct {
		P50  float64 `json:"p50"`
		P10  float64 `json:"p10"`
		Mean float64 `json:"mean"`
	} `json:"completed_per_second"`
	LatencyMs     RateLatency `json:"latency_ms"`
	LagP99Ms      float64     `json:"scheduling_lag_p99_ms"`
	InflightMin   int64       `json:"in_flight_min"`
	InflightAvg   float64     `json:"in_flight_avg"`
	InflightMax   int64       `json:"in_flight_max"`
	LittlesLaw    string      `json:"littles_law"`
	AvgTotalLatMs float64     `json:"avg_total_latency_ms"`
}

// RateReport is the JSON "rate" section (rate workload only).
type RateReport struct {
	RangeBytes  int              `json:"range_bytes"`
	MaxInflight int              `json:"max_in_flight"`
	MaxP99Ms    *float64         `json:"max_p99_ms"` // null when --max-p99 was not given
	Startup     RateWindowReport `json:"startup"`
	Steady      RateWindowReport `json:"steady_state"`
	ResultLine  string           `json:"result_line"`
}

func mergeRateStats(parts ...rateStats) rateStats {
	m := rateStats{errors: map[string]int64{}, inflMin: -1}
	for _, p := range parts {
		m.scheduled += p.scheduled
		m.started += p.started
		m.completed += p.completed
		m.failed += p.failed
		m.backlog += p.backlog
		m.unfinished += p.unfinished
		for k, v := range p.errors {
			m.errors[k] += v
		}
		m.tcp, m.handshake, m.tls = append(m.tcp, p.tcp...), append(m.handshake, p.handshake...), append(m.tls, p.tls...)
		m.ttfb, m.total, m.lag = append(m.ttfb, p.ttfb...), append(m.total, p.total...), append(m.lag, p.lag...)
		m.totalSum += p.totalSum
		m.totalN += p.totalN
		m.perSec = append(m.perSec, p.perSec...)
		if p.inflN > 0 && (m.inflMin < 0 || p.inflMin < m.inflMin) {
			m.inflMin = p.inflMin
		}
		m.inflMax = max(m.inflMax, p.inflMax)
		m.inflSum += p.inflSum
		m.inflN += p.inflN
	}
	return m
}

func rateWindowReport(st rateStats, rate float64, secs float64) RateWindowReport {
	w := RateWindowReport{RatePerSec: rate, Seconds: round3(secs), Scheduled: st.scheduled, Started: st.started, Completed: st.completed,
		Failed: st.failed, Backlog: st.backlog, Unfinished: st.unfinished, Errors: map[string]int64{}}
	for k, v := range st.errors {
		w.Errors[k] = v
	}
	if st.scheduled > 0 {
		w.ErrorRate = float64(st.failed) / float64(st.scheduled)
	}
	if n := len(st.perSec); n > 0 {
		ps := make([]float64, n)
		var sum float64
		for i, v := range st.perSec {
			ps[i] = float64(v)
			sum += float64(v)
		}
		sort.Float64s(ps)
		w.CompletedPerS.P50, w.CompletedPerS.P10, w.CompletedPerS.Mean = round3(percentile(ps, 0.5)), round3(percentile(ps, 0.1)), round3(sum/float64(n))
	}
	w.LatencyMs = RateLatency{TCPConnect: latencyStats(st.tcp), ProxyHandshake: latencyStats(st.handshake), TLSHandshake: latencyStats(st.tls),
		FirstByte: latencyStats(st.ttfb), Total: latencyStats(st.total)}
	w.LagP99Ms = latencyStats(st.lag).P99
	if st.inflN > 0 {
		w.InflightMin, w.InflightMax, w.InflightAvg = st.inflMin, st.inflMax, round3(st.inflSum/float64(st.inflN))
	}
	if st.totalN > 0 {
		avg := st.totalSum.Seconds() / float64(st.totalN)
		w.AvgTotalLatMs = round3(avg * 1000)
		w.LittlesLaw = fmt.Sprintf("avg in-flight %.1f ≈ rate %s/s × avg total latency %.3f s = %.1f", w.InflightAvg, fmtRate(rate), avg, rate*avg)
	}
	return w
}

func rateResultLine(w RateWindowReport) string {
	return fmt.Sprintf("rate: %s/s scheduled, %.1f/s completed, total latency p50 %.0f ms p99 %.0f ms, errors %.2f%%",
		fmtRate(w.RatePerSec), w.CompletedPerS.Mean, w.LatencyMs.Total.P50, w.LatencyMs.Total.P99, w.ErrorRate*100)
}

// rateWindow builds window i's report. The caller holds r.mu.
func (r *Runner) rateWindow(i int) RateWindowReport {
	secs := r.sched[i].dur.Seconds()
	return rateWindowReport(r.rate.stats[i], windowRate(r.cfg, r.sched[i]), secs)
}

// rateReport builds the section: startup = every window before the last
// measure window, steady = the last one. The caller holds r.mu.
func (r *Runner) rateReport() *RateReport {
	t := &RateReport{RangeBytes: r.cfg.RateBytes, MaxInflight: r.cfg.RateMaxInflight}
	if r.cfg.MaxP99 > 0 {
		v := float64(r.cfg.MaxP99) / float64(time.Millisecond)
		t.MaxP99Ms = &v
	}
	last := len(r.sched) - 1
	var startup []rateStats
	var secs float64
	for i := 0; i < last; i++ {
		startup = append(startup, r.rate.stats[i])
		secs += r.sched[i].dur.Seconds()
	}
	t.Startup = rateWindowReport(mergeRateStats(startup...), windowRate(r.cfg, r.sched[0]), secs)
	t.Steady = r.rateWindow(last)
	t.ResultLine = rateResultLine(t.Steady)
	return t
}

// rateStatus is the status of a non-stepped rate run before the generator
// INVALID rule. The error rate is failed (incl. generator_backlog and
// unfinished) over scheduled.
func rateStatus(rep *Report, interrupted, hasSteady bool, maxErr, maxP99Ms float64) (string, []string) {
	t := rep.Rate
	switch {
	case interrupted:
		return statusIncomplete, []string{"run was interrupted; an interrupted run cannot pass (" + t.ResultLine + ")"}
	case !hasSteady:
		return statusIncomplete, []string{"steady state was never reached"}
	}
	var reasons []string
	s := t.Steady
	if s.Scheduled == 0 {
		reasons = append(reasons, "no tunnel was scheduled during steady state")
	}
	if s.ErrorRate > maxErr {
		reasons = append(reasons, fmt.Sprintf("error rate %.2f%% (%d failed of %d scheduled, %d generator_backlog) > %.2f%%",
			s.ErrorRate*100, s.Failed, s.Scheduled, s.Backlog, maxErr*100))
	}
	if maxP99Ms > 0 && s.LatencyMs.Total.P99 > maxP99Ms {
		reasons = append(reasons, fmt.Sprintf("total latency p99 %.0f ms > --max-p99 %.0f ms", s.LatencyMs.Total.P99, maxP99Ms))
	}
	if len(reasons) > 0 {
		return statusFail, append(reasons, t.ResultLine)
	}
	return statusPass, []string{}
}

func rateLatency(s *StepReport) *LatencyStats {
	if s == nil || s.Rate == nil || s.Rate.LatencyMs.Total.N == 0 {
		return nil
	}
	l := s.Rate.LatencyMs.Total
	return &l
}

func (r *Runner) printRateProgress(iv intervalSample) {
	var tot rateStats
	r.mu.Lock()
	tot = mergeRateStats(r.rate.stats...)
	r.mu.Unlock()
	where := "startup"
	if iv.phase == phaseSteady {
		where = fmt.Sprintf("steady %s/%s", fmtClock(iv.end.Sub(r.steadyStart)), fmtClock(r.cfg.Duration))
	}
	if r.cfg.Steps != nil && iv.win >= 0 {
		w, ws := r.sched[iv.win], r.wins[iv.win]
		where = fmt.Sprintf("step %d/%d ramp", w.step+1, len(r.cfg.Steps.Counts))
		if w.kind == windowMeasure {
			where = fmt.Sprintf("step %d/%d %s/%s", w.step+1, len(r.cfg.Steps.Counts), fmtClock(iv.end.Sub(ws.start)), fmtClock(w.dur))
		}
	}
	fmt.Fprintf(r.out, "[%s] %-20s rate %s/s | in flight %d | scheduled %d, completed %d, failed %d (backlog %d) | cpu %.0f%%\n",
		r.clockTag(iv.end.Sub(r.t0)), where, fmtRate(windowRate(r.cfg, r.sched[max(iv.win, 0)])), r.rate.inflight.Load(),
		tot.scheduled, tot.completed, tot.failed, tot.backlog, iv.sys.ProcCPUPct)
}
