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
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	headerTimeout = 30 * time.Second // request sent -> response headers
	// stallTimeout fails a tunnel that delivers no body bytes at all for this
	// long (a black-holed or hung path). Paced tunnels normally read every
	// ~250 ms and the kernel buffer masks only ~2 s, so 20 s of silence is a
	// failed delivery, not slowness.
	stallTimeout        = 20 * time.Second
	writeTimeout        = 30 * time.Second
	backoffBase         = 500 * time.Millisecond
	backoffMax          = 15 * time.Second
	cleanReconnectDelay = 100 * time.Millisecond
	maxLatencySamples   = 1_000_000
	errSamplesPerCat    = 3
	shutdownGrace       = 15 * time.Second

	// Verdict criteria beyond the whole-period averages (see buildReport).
	// throughputWindow: every customer's worst full window of this length
	// must reach passThreshold of its rate. Per-customer byte counters are
	// sampled every sampleResolution, independently of --progress-interval.
	throughputWindow = 60 * time.Second
	sampleResolution = time.Second
	// deficitLimit: a customer fails when its live tunnels stay below
	// passThreshold of its configured count for this long without a break.
	deficitLimit = 30 * time.Second
)

type phase int32

const (
	phaseStartup phase = iota
	phaseSteady
	phaseDone
)

func (p phase) String() string {
	return [...]string{"startup", "steady", "done"}[p]
}

type interval struct{ from, to time.Time }

// slot is one of a customer's tunnel positions. A slot owns at most one
// connection at a time and only opens a replacement after closing the old
// one, so a customer never exceeds its configured tunnel count.
type slot struct {
	id, customer int
	startOffset  time.Duration

	mu        sync.Mutex
	up        bool
	everUp    bool
	downSince time.Time
	upSince   time.Time
	downs     []interval // closed down intervals
	drops     int
	bytes     atomic.Int64 // payload of this slot (throughput workload only)
}

type customer struct {
	bytes atomic.Int64
	live  atomic.Int32
	peak  atomic.Int32
}

type phaseMetrics struct {
	attempts, failures         int64
	establishments, reconnects int64
	drops, cleanCloses         int64
	requests, completed        int64
	errors                     map[string]int64
	tcpLat, tunnelLat          []time.Duration
	tlsLat, ttfb               []time.Duration
	// hold workload: keep-alive probes on open tunnels
	probes, probeFailures, probeBytes int64
	probeLat                          []time.Duration
	// lifetimes: how long each abnormally dropped tunnel had been up
	lifetimes []time.Duration
}

type intervalSample struct {
	start, end time.Time
	phase      phase
	delta      []int64 // payload bytes per customer
	live       int
	errorsCum  int64
	reconnCum  int64
	sys        sysSample
	// Generator kernel TCP state at the end of the interval (-1: unavailable).
	tcpMemPages int64
	rcvqDropCum int64 // TCPRcvQDrop since run start
	win         int   // window the interval covers
	probesCum   int64 // hold: probes since run start
}

// byteSample is a snapshot of every customer's cumulative payload counter.
// Steady-state samples are taken at steady start, every sampleResolution and
// at the end of steady state.
type byteSample struct {
	t     time.Time
	bytes []int64
}

// Runner drives the workload for one invocation.
type Runner struct {
	cfg          Config
	d            *Dialer
	out          io.Writer
	stallTimeout time.Duration
	// verdict parameters; tests shorten them
	window, resolution, deficitLimit time.Duration

	customers []*customer
	slots     []*slot
	canary    *canary
	// holdRequest is the hold workload's keep-alive probe (Range: bytes=0-0).
	holdRequest string
	// rate is the open-loop rate workload's state (nil otherwise).
	rate  *rateState
	t0    time.Time
	phase atomic.Int32

	// mu guards the metrics below AND every phase transition (setPhase), and
	// is always taken before a slot's mu. Each event reads the phase and
	// updates its bucket under mu, so it lands in exactly one phase: the one
	// current when its result was recorded. Once the phase is phaseDone,
	// nothing more is recorded (no shutdown noise).
	mu sync.Mutex
	m  [2]phaseMetrics
	// sched is the run as windows (see window); wm holds the same counters
	// per window, recorded in the same critical section as m. win is the
	// current window (-1 once done); it changes only under mu.
	sched []window
	wm    []phaseMetrics
	win   int
	wins  []winStats // per-window control data; carried is set under mu
	// carried counts tunnels that were already up when steady state began;
	// each is one steady-state error-rate unit (it can end in at most one
	// steady-state drop without a new open being recorded in steady state).
	carried    int64
	errSamples map[string][]string
	recoveries []time.Duration
	firstUp    []time.Duration

	// owned by the control goroutine in Run
	steadyStart time.Time
	lastT       time.Time
	lastBytes   []int64
	intervals   []intervalSample
	ctlWin      int          // window the control goroutine is in (intervals are split at window boundaries)
	samples     []byteSample // steady state only

	// generator self-check, owned by the control goroutine in Run. kernel is
	// the source of every host reading (defaultKernel unless a test sets it).
	kernel kernelProbe
	// run metadata: meta comes from main (nil in tests), runID is set when
	// the run starts.
	meta                           *RunMeta
	stoppedAtKnee                  bool // stepped: the run ended after the knee step
	stoppedByteLimit               bool // throughput: --max-bytes reached
	runID                          string
	tcpSysctls                     TCPSysctls
	tcpStart, tcpSteady, tcpEnd    tcpSnapshot
	tcpPeakPages, tcpPeakPagesStdy int64 // -1 until a reading succeeds
}

func newRunner(cfg Config, d *Dialer, out io.Writer) *Runner {
	r := &Runner{
		cfg:          cfg,
		d:            d,
		out:          out,
		stallTimeout: stallTimeout,
		window:       throughputWindow,
		resolution:   sampleResolution,
		deficitLimit: deficitLimit,
		canary:       newCanary(d),
		errSamples:   map[string][]string{},

		tcpPeakPages: -1, tcpPeakPagesStdy: -1, kernel: defaultKernel,
	}
	if d != nil {
		r.holdRequest = d.buildGET("Range: bytes=0-0\r\n")
	}
	for i := range r.m {
		r.m[i].errors = map[string]int64{}
	}
	r.sched = buildSchedule(cfg)
	r.wm = make([]phaseMetrics, len(r.sched))
	r.wins = make([]winStats, len(r.sched))
	for i := range r.wm {
		r.wm[i].errors = map[string]int64{}
		r.wins[i].peakPages = -1
	}
	if cfg.isRate() { // no customers or slots: an open-loop scheduler instead
		n := len(r.sched)
		r.rate = &rateState{winInflight: make([]atomic.Int64, n), winCtx: make([]context.Context, n),
			winCancel: make([]context.CancelFunc, n), planned: make([]time.Time, n), stats: make([]rateStats, n)}
		for i, w := range r.sched {
			r.rate.stats[i] = newRateStats(w.dur)
		}
		if d != nil {
			r.rate.request = d.buildGET(fmt.Sprintf("Range: bytes=0-%d\r\n", cfg.RateBytes-1))
		}
		return r
	}
	for i := 0; i < cfg.Clients; i++ {
		r.customers = append(r.customers, &customer{})
	}
	if cfg.Steps != nil {
		r.addSteppedSlots()
		return r
	}
	total := cfg.TotalTunnels()
	spread := cfg.rampSpread()
	// Interleave customers so every customer ramps up evenly.
	for k := 0; k < cfg.ConnsPerClient; k++ {
		for c := 0; c < cfg.Clients; c++ {
			i := len(r.slots)
			r.slots = append(r.slots, &slot{
				id:          i,
				customer:    c,
				startOffset: time.Duration(int64(spread) * int64(i) / int64(total)),
			})
		}
	}
	return r
}

// addSteppedSlots creates the slots of a stepped run: each step's new
// clients open their tunnels interleaved over the first 5/6 of that step's
// ramp window (like a normal startup), starting when the ramp begins.
func (r *Runner) addSteppedSlots() {
	spread := Config{Startup: r.cfg.StepRamp}.rampSpread()
	var at time.Duration
	prev := 0
	for _, w := range r.sched {
		if w.kind == windowRamp {
			n := (w.clients - prev) * r.cfg.ConnsPerClient
			j := 0
			for k := 0; k < r.cfg.ConnsPerClient; k++ {
				for c := prev; c < w.clients; c++ {
					r.slots = append(r.slots, &slot{
						id: len(r.slots), customer: c,
						startOffset: at + time.Duration(int64(spread)/int64(n)*int64(j)+int64(spread)%int64(n)*int64(j)/int64(n)),
					})
					j++
				}
			}
			prev = w.clients
		}
		at += w.dur
	}
}

// winBucketLocked is the current window's metrics, or nil once done.
func (r *Runner) winBucketLocked() *phaseMetrics {
	if r.win < 0 || r.win >= len(r.wm) {
		return nil
	}
	return &r.wm[r.win]
}

// countUpLocked counts slots that are up; caller holds r.mu.
func (r *Runner) countUpLocked() int64 {
	var n int64
	for _, s := range r.slots {
		s.mu.Lock()
		if s.up {
			n++
		}
		s.mu.Unlock()
	}
	return n
}

// setWindow enters window i under r.mu: it records the tunnels up at that
// instant for the window and, when the window is the steady phase, as
// r.carried, exactly as setPhase(phaseSteady) does.
func (r *Runner) setWindow(i int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	up := r.countUpLocked()
	r.wins[i].carried = up
	r.win = i
	p := phaseOfWindow(r.sched, i)
	if p == phaseSteady {
		r.carried = up
	}
	r.phase.Store(int32(p))
}

// phaseIdxLocked returns the metrics bucket for the current phase, or -1
// once the measurement has ended (shutdown noise is not recorded). The caller
// holds r.mu, which also serializes phase transitions.
func (r *Runner) phaseIdxLocked() int {
	p := phase(r.phase.Load())
	if p == phaseDone {
		return -1
	}
	return int(p)
}

// setPhase switches the phase under r.mu. Entering steady state also counts
// the tunnels that are up at that instant (r.carried); because opens and
// drops change a slot's up state and record their metrics in one r.mu
// critical section, every steady-state drop belongs either to a tunnel
// opened in steady state or to one counted here.
func (r *Runner) setPhase(p phase) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch p {
	case phaseSteady:
		r.carried = r.countUpLocked()
		r.win = len(r.sched) - 1
		r.wins[r.win].carried = r.carried
	case phaseDone:
		r.win = -1
	}
	r.phase.Store(int32(p))
}

func (r *Runner) liveTotal() int {
	n := 0
	for _, c := range r.customers {
		n += int(c.live.Load())
	}
	return n
}

// Run executes startup + steady state and returns the report. Cancelling ctx
// (Ctrl+C) stops early and yields a partial, INCOMPLETE report.
func (r *Runner) Run(ctx context.Context, pf *PreflightInfo) *Report {
	if r.cfg.isRate() {
		return r.runRate(ctx, pf)
	}
	r.tcpSysctls = r.kernel.tcpSysctls()
	r.tcpStart = r.kernel.tcpSnapshot()
	r.notePeak(r.tcpStart.memPages, false)
	r.t0 = time.Now()
	r.runID = newRunID(r.t0)
	for _, s := range r.slots {
		s.downSince = r.t0
	}
	wctx, cancelWorkers := context.WithCancel(context.Background())
	defer cancelWorkers()
	var wg sync.WaitGroup
	for _, s := range r.slots {
		wg.Add(1)
		go func(s *slot) {
			defer wg.Done()
			r.runSlot(wctx, s)
		}(s)
	}

	sys := newSysSampler(r.kernel.cpuStat)
	r.lastT = r.t0
	r.lastBytes = make([]int64, len(r.customers))
	progress := time.NewTicker(r.cfg.ProgressInterval)
	defer progress.Stop()
	// The verdict samples run on their own ticker so --progress-interval
	// cannot coarsen or disable the throughput-window criterion.
	sampleTick := time.NewTicker(r.resolution)
	defer sampleTick.Stop()
	// The schedule drives the run: a normal run is [startup, steady], so
	// this timer fires once at the steady boundary and once at the end,
	// exactly as the former startup and end timers did.
	cur := 0
	winTimer := time.NewTimer(r.sched[0].dur)
	defer winTimer.Stop()
	r.wins[0].reached, r.wins[0].start = true, r.t0
	canaryCtx, stopCanary := context.WithCancel(wctx)
	defer stopCanary()
	canaryDone := make(chan struct{})
	stepCanaryStopped := true
	var stopStepCanary func() // stops the canary of a non-final measure window

	if r.cfg.Steps == nil {
		fmt.Fprintf(r.out, "startup: opening %d tunnels over %s, steady state begins at +%s\n",
			len(r.slots), r.cfg.rampSpread().Round(time.Second), r.cfg.Startup)
	} else {
		r.printStepBanner(0)
	}
	var guardC <-chan time.Time // throughput: --max-bytes guard
	if r.cfg.isThroughput() && r.cfg.MaxBytes > 0 {
		guard := time.NewTicker(throughputGuardEvery)
		defer guard.Stop()
		guardC = guard.C
	}
	interrupted := false
	steadyReached := false
loop:
	for {
		select {
		case <-ctx.Done():
			interrupted = true
			break loop
		case <-winTimer.C:
			next := cur + 1
			if next == len(r.sched) {
				break loop
			}
			now := time.Now()
			r.closeInterval(now, phase(r.phase.Load()), sys)
			if stopStepCanary != nil { // a non-final measure window ends
				stopStepCanary()
				stopStepCanary = nil
			}
			r.endWindow(cur, now)
			if r.cfg.Steps != nil && r.cfg.StopAtKnee && r.sched[cur].kind == windowMeasure {
				if knee, sr := r.kneeReachedAt(cur, now); knee {
					r.stoppedAtKnee = true
					fmt.Fprintf(r.out, "--- step %d/%d is %s (%s); stopping at the knee ---\n",
						sr.Step, len(r.cfg.Steps.Counts), sr.Result, joinReasons(sr.ResultReasons))
					break loop
				}
			}
			cur = next
			r.ctlWin = cur
			w := r.sched[cur]
			r.setWindow(cur)
			ws := &r.wins[cur]
			ws.reached, ws.start = true, now
			r.throughputMark(cur, now, "start")
			winTimer.Reset(w.dur)
			if phaseOfWindow(r.sched, cur) == phaseSteady {
				r.steadyStart = now
				r.tcpSteady = r.kernel.tcpSnapshot()
				r.notePeak(r.tcpSteady.memPages, true)
				ws.tcpStart, ws.bytesStart, ws.canary = r.tcpSteady, r.byteCounters(), r.canary
				r.takeSample(now)
				sampleTick.Reset(r.resolution)
				progress.Reset(r.cfg.ProgressInterval)
				steadyReached = true
				go func() {
					defer close(canaryDone)
					r.canary.run(canaryCtx)
				}()
				if r.cfg.Steps == nil {
					fmt.Fprintf(r.out, "--- startup complete: %d/%d tunnels live; steady-state measurement for %s begins (latency canary: 1 extra tunnel every %s) ---\n",
						r.liveTotal(), len(r.slots), r.cfg.Duration, r.canary.interval)
				} else {
					r.printStepBanner(cur)
				}
				continue
			}
			if w.kind == windowMeasure { // a non-final step's measurement
				ws.tcpStart, ws.bytesStart = r.kernel.tcpSnapshot(), r.byteCounters()
				r.notePeak(ws.tcpStart.memPages, false)
				c := newCanary(r.d)
				c.interval, c.timeout = r.canary.interval, r.canary.timeout
				ws.canary = c
				cctx, cancel := context.WithCancel(wctx)
				done := make(chan struct{})
				go func() { defer close(done); c.run(cctx) }()
				stopStepCanary = func() {
					cancel()
					select {
					case <-done:
					case <-time.After(shutdownGrace):
						stepCanaryStopped = false
					}
				}
			}
			r.printStepBanner(cur)
		case <-guardC:
			if r.totalBytes() >= r.cfg.MaxBytes {
				r.stoppedByteLimit = true
				fmt.Fprintf(r.out, "--- stopped: byte limit reached (%s of payload; --max-bytes) ---\n", fmtBytes(r.totalBytes()))
				break loop
			}
		case now := <-sampleTick.C:
			steady := phase(r.phase.Load()) == phaseSteady
			if steady && now.After(r.steadyStart) {
				r.takeSample(time.Now())
			}
			r.throughputMark(r.ctlWin, time.Now(), "")
			r.notePeak(r.kernel.tcpMemPages(), steady)
		case <-progress.C:
			if time.Since(r.lastT) < r.cfg.ProgressInterval/2 {
				continue // tick queued just before the steady-state boundary
			}
			r.closeInterval(time.Now(), phase(r.phase.Load()), sys)
			r.printProgress()
		}
	}
	end := time.Now()
	last := phase(r.phase.Load())
	// Stop recording first: anything finishing after end is shutdown noise.
	r.setPhase(phaseDone)
	r.tcpEnd = r.kernel.tcpSnapshot()
	r.notePeak(r.tcpEnd.memPages, last == phaseSteady)
	if last == phaseSteady {
		r.takeSample(end)
	}
	r.closeInterval(end, last, sys)
	if stopStepCanary != nil {
		stopStepCanary()
	}
	if !r.stoppedAtKnee { // a window ended at the knee is already closed
		r.endWindowWith(cur, end, r.tcpEnd)
	}
	if interrupted {
		fmt.Fprintln(r.out, "interrupted: closing all tunnels and writing a partial report ...")
	}
	stopCanary()
	canaryStopped := stepCanaryStopped
	if steadyReached {
		select {
		case <-canaryDone:
		case <-time.After(shutdownGrace):
			canaryStopped = false
		}
	}
	cancelWorkers()
	stopped := waitTimeout(&wg, shutdownGrace) && canaryStopped
	return r.buildReport(end, interrupted, stopped, pf)
}

// byteCounters snapshots every customer's cumulative payload bytes.
func (r *Runner) byteCounters() []int64 {
	b := make([]int64, len(r.customers))
	for i, c := range r.customers {
		b[i] = c.bytes.Load()
	}
	return b
}

// endWindow closes window i at now (measure windows take their end
// snapshots; ramps need none).
func (r *Runner) endWindow(i int, now time.Time) {
	var tcp tcpSnapshot
	if r.sched[i].kind == windowMeasure {
		tcp = r.kernel.tcpSnapshot()
		r.notePeak(tcp.memPages, phaseOfWindow(r.sched, i) == phaseSteady)
	}
	r.endWindowWith(i, now, tcp)
}

func (r *Runner) endWindowWith(i int, now time.Time, tcp tcpSnapshot) {
	r.throughputMark(i, now, "end")
	ws := &r.wins[i]
	ws.end = now
	ws.complete = !now.Before(ws.start.Add(r.sched[i].dur))
	if r.sched[i].kind == windowMeasure {
		ws.tcpEnd, ws.bytesE = tcp, r.byteCounters()
	}
}

// printStepBanner announces window i of a stepped run.
func (r *Runner) printStepBanner(i int) {
	w := r.sched[i]
	n := len(r.cfg.Steps.Counts)
	if w.kind == windowRamp {
		prev := 0
		if w.step > 0 {
			prev = r.cfg.Steps.Counts[w.step-1]
		}
		fmt.Fprintf(r.out, "--- step %d/%d: ramping %d new clients (%d -> %d, %d tunnels) over %s ---\n",
			w.step+1, n, w.clients-prev, prev, w.clients, w.clients*r.cfg.ConnsPerClient, w.dur)
		return
	}
	fmt.Fprintf(r.out, "--- step %d/%d: measuring %d clients for %s (%d/%d tunnels live; latency canary every %s) ---\n",
		w.step+1, n, w.clients, w.dur, r.liveTotal(), w.clients*r.cfg.ConnsPerClient, r.canary.interval)
}

func (r *Runner) takeSample(now time.Time) {
	b := make([]int64, len(r.customers))
	for i, c := range r.customers {
		b[i] = c.bytes.Load()
	}
	r.samples = append(r.samples, byteSample{t: now, bytes: b})
}

func waitTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

func (r *Runner) closeInterval(now time.Time, ph phase, sys *sysSampler) {
	cur := make([]int64, len(r.customers))
	delta := make([]int64, len(r.customers))
	for i, c := range r.customers {
		cur[i] = c.bytes.Load()
		delta[i] = cur[i] - r.lastBytes[i]
	}
	r.mu.Lock()
	var errs, reconn, probes int64
	for i := range r.m {
		errs += r.m[i].failures + r.m[i].drops - r.m[i].cleanCloses
		reconn += r.m[i].reconnects
		probes += r.m[i].probes
	}
	r.mu.Unlock()
	tcp := r.kernel.tcpSnapshot()
	r.notePeak(tcp.memPages, ph == phaseSteady)
	tcpMem, rcvq := int64(-1), int64(-1)
	if tcp.ok {
		tcpMem = tcp.memPages
		if r.tcpStart.ok {
			rcvq = int64(tcp.counters.sub(r.tcpStart.counters).RcvQDrop)
		}
	}
	r.intervals = append(r.intervals, intervalSample{
		start: r.lastT, end: now, phase: ph, delta: delta,
		live: r.liveTotal(), errorsCum: errs, reconnCum: reconn, sys: sys.sample(),
		tcpMemPages: tcpMem, rcvqDropCum: rcvq, win: r.ctlWin, probesCum: probes,
	})
	r.lastT, r.lastBytes = now, cur
}

// curWindow is the current window index (-1 once done).
func (r *Runner) curWindow() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.win
}

// notePeak records a sockstat TCP memory reading (pages; <0 = unavailable)
// in the whole-run peak and, when steady, the steady-state peak.
func (r *Runner) notePeak(pages int64, steady bool) {
	if pages < 0 {
		return
	}
	r.tcpPeakPages = max(r.tcpPeakPages, pages)
	if i := r.curWindow(); i >= 0 && r.sched[i].kind == windowMeasure {
		r.wins[i].peakPages = max(r.wins[i].peakPages, pages)
	}
	if steady {
		r.tcpPeakPagesStdy = max(r.tcpPeakPagesStdy, pages)
	}
}

// intervalCanary is the canary running in the interval's window: the
// steady-state canary for a normal run, the step's canary when stepped.
func (r *Runner) intervalCanary(iv intervalSample) *canary {
	if r.cfg.Steps == nil {
		if iv.phase == phaseSteady {
			return r.canary
		}
		return nil
	}
	if iv.win >= 0 {
		return r.wins[iv.win].canary
	}
	return nil
}

func (r *Runner) printProgress() {
	iv := r.intervals[len(r.intervals)-1]
	if r.cfg.isRate() {
		r.printRateProgress(iv)
		return
	}
	gen := ""
	if iv.rcvqDropCum > 0 {
		prev := int64(0)
		if n := len(r.intervals); n >= 2 && r.intervals[n-2].rcvqDropCum > 0 {
			prev = r.intervals[n-2].rcvqDropCum
		}
		if iv.rcvqDropCum > prev {
			gen = fmt.Sprintf(" | gen drops %d", iv.rcvqDropCum)
		}
	}
	secs := iv.end.Sub(iv.start).Seconds()
	if secs <= 0 {
		return
	}
	target := r.cfg.MbpsPerClient
	rates := make([]float64, len(iv.delta))
	var total int64
	below := 0
	for i, b := range iv.delta {
		total += b
		rates[i] = float64(b) * 8 / secs / 1e6
		if rates[i] < target*passThreshold {
			below++
		}
	}
	sort.Float64s(rates)
	var cum int64
	for _, c := range r.customers {
		cum += c.bytes.Load()
	}
	elapsed := iv.end.Sub(r.t0)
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
	canary := ""
	if c := r.intervalCanary(iv); c != nil {
		cc := c.counts()
		canary = fmt.Sprintf(" | canary ok %d fail %d skip %d", cc.succeeded, cc.failed, cc.skipped)
	}
	if r.cfg.isThroughput() {
		fmt.Fprintf(r.out, "[%s] %-20s tunnels %d/%d | %.2f Mbit/s (unpaced) | errors %d, reconnects %d | payload %s | cpu %.0f%%%s\n",
			r.clockTag(elapsed), where, iv.live, len(r.slots), float64(total)*8/secs/1e6, iv.errorsCum, iv.reconnCum, fmtBytes(cum), iv.sys.ProcCPUPct, canary+gen)
		return
	}
	if r.cfg.isHold() {
		fmt.Fprintf(r.out, "[%s] %-20s tunnels %d/%d | hold: probes %d | errors %d, reconnects %d | cpu %.0f%%%s\n",
			r.clockTag(elapsed), where, iv.live, len(r.slots), iv.probesCum, iv.errorsCum, iv.reconnCum, iv.sys.ProcCPUPct, canary+gen)
		return
	}
	fmt.Fprintf(r.out, "[%s] %-20s tunnels %d/%d | %.2f of %.2f Mbit/s | per-customer min %.2f p50 %.2f max %.2f, below 90%%: %d/%d | errors %d, reconnects %d | payload %s | cpu %.0f%%%s\n",
		r.clockTag(elapsed), where, iv.live, len(r.slots),
		float64(total)*8/secs/1e6, r.cfg.TotalMbps(),
		rates[0], percentile(rates, 0.5), rates[len(rates)-1], below, len(rates),
		iv.errorsCum, iv.reconnCum, fmtBytes(cum), iv.sys.ProcCPUPct, canary+gen)
}

// ---- per-slot worker ----

type backoff struct{ cur time.Duration }

func (b *backoff) next() time.Duration {
	if b.cur == 0 {
		b.cur = backoffBase
	}
	d := b.cur/2 + time.Duration(rand.Int63n(int64(b.cur))) // jitter: [0.5, 1.5) x
	if d > backoffMax {
		d = backoffMax
	}
	b.cur *= 2
	if b.cur > backoffMax {
		b.cur = backoffMax
	}
	return d
}

func (b *backoff) reset() { b.cur = 0 }

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *Runner) runSlot(ctx context.Context, s *slot) {
	if !sleepCtx(ctx, s.startOffset) {
		return
	}
	var bo backoff
	for {
		conn, tm, err := r.d.Open(ctx)
		if ctx.Err() != nil {
			if conn != nil {
				conn.Close()
			}
			return
		}
		// The open's attempt, failure and (on success) the slot going up are
		// recorded together, in the phase current when the open finished.
		r.recordOpen(s, time.Now(), tm, err)
		if err != nil {
			if !sleepCtx(ctx, bo.next()) {
				return
			}
			continue
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		var clean bool
		var derr error
		if r.cfg.isHold() {
			derr = r.hold(ctx, conn) // never a clean end
		} else {
			clean, derr = r.download(ctx, s, conn, &bo)
		}
		stop()
		conn.Close()
		canceled := ctx.Err() != nil
		// Drop and its error category are recorded together, in one phase.
		r.markDown(s, time.Now(), !canceled, clean, derr)
		if canceled {
			return
		}
		delay := cleanReconnectDelay
		if derr != nil {
			delay = bo.next()
		}
		if !sleepCtx(ctx, delay) {
			return
		}
	}
}

// download issues GET requests back-to-back over one tunnel, reusing it while
// the server keeps the connection alive. clean reports a normal end of the
// connection, which is not an error:
//   - a fully received response carried Connection: close, or
//   - after at least one completed download, the server closed the idle
//     keep-alive connection (clean EOF) before sending any byte of the next
//     response.
//
// A reset, a failed request write, or a close after part of a status line,
// header block or body has arrived is an error, even on a reused connection.
func (r *Runner) download(ctx context.Context, s *slot, conn net.Conn, bo *backoff) (clean bool, err error) {
	c := r.customers[s.customer]
	br, cr := newResponseReader(conn, 4096)
	var p *pacer
	var buf []byte
	if r.cfg.isThroughput() {
		buf = make([]byte, throughputBufSize) // unpaced: no token bucket
	} else {
		p = newPacer(r.cfg.BytesPerSecPerTunnel())
		buf = make([]byte, p.bufSize())
	}
	for n := 0; ; n++ {
		_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		if _, err := io.WriteString(conn, r.d.getRequest); err != nil {
			return false, r.d.wrap("request_write_error", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(headerTimeout))
		sent := time.Now()
		resp, idleClose, err := r.d.readResponse(br, cr)
		if err != nil {
			if idleClose && n > 0 {
				return true, nil // idle keep-alive connection closed between downloads
			}
			return false, err
		}
		r.recordResponse(time.Since(sent))
		if resp.StatusCode != http.StatusOK {
			// Body deliberately not drained; the caller closes the tunnel.
			return false, r.d.statusError(resp)
		}
		if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
			return false, &benchError{"http_compressed_response", "server sent Content-Encoding " + enc}
		}
		bo.reset()
		var cerr error
		if p == nil {
			cerr = unpacedCopy(ctx, conn, resp.Body, c, s, buf, r.stallTimeout)
		} else {
			cerr = pacedCopy(ctx, conn, resp.Body, c, p, buf, r.stallTimeout)
		}
		if cerr != nil {
			return false, r.d.classifyBody(cerr)
		}
		r.recordCompleted()
		if resp.Close {
			return true, nil
		}
	}
}

// pacedCopy reads and discards the body at the pacer's rate, counting payload
// bytes for the customer. A read that sees no bytes for stall fails.
func pacedCopy(ctx context.Context, conn net.Conn, body io.Reader, c *customer, p *pacer, buf []byte, stall time.Duration) error {
	for {
		n, err := p.take(ctx, len(buf))
		if err != nil {
			return err
		}
		_ = conn.SetReadDeadline(time.Now().Add(stall))
		k, rerr := body.Read(buf[:n])
		if k > 0 {
			p.consume(k)
			c.bytes.Add(int64(k))
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// ---- metrics recording ----

// markUpLocked flips slot s up and records the establishment in bucket ph
// (-1: not recorded). The caller holds r.mu.
func (r *Runner) markUpLocked(s *slot, now time.Time, ph int) {
	s.mu.Lock()
	if s.up {
		s.mu.Unlock()
		return
	}
	reconnect := s.everUp
	waited := now.Sub(s.downSince)
	first := now.Sub(r.t0.Add(s.startOffset))
	s.downs = append(s.downs, interval{s.downSince, now})
	s.up, s.everUp = true, true
	s.upSince = now
	s.mu.Unlock()

	c := r.customers[s.customer]
	v := c.live.Add(1)
	for {
		p := c.peak.Load()
		if v <= p || c.peak.CompareAndSwap(p, v) {
			break
		}
	}
	if ph < 0 {
		return
	}
	r.m[ph].establishments++
	if w := r.winBucketLocked(); w != nil {
		w.establishments++
		if reconnect {
			w.reconnects++
		}
	}
	if reconnect {
		r.m[ph].reconnects++
		r.recoveries = append(r.recoveries, waited)
	} else {
		r.firstUp = append(r.firstUp, first)
	}
}

// markDown flips slot s down. When countDrop is set, the drop, its clean
// flag and its error category (derr, if any) are recorded in one bucket.
func (r *Runner) markDown(s *slot, now time.Time, countDrop, clean bool, derr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s.mu.Lock()
	if !s.up {
		s.mu.Unlock()
		return
	}
	s.up = false
	s.downSince = now
	if countDrop {
		s.drops++
	}
	lived := now.Sub(s.upSince)
	s.mu.Unlock()
	r.customers[s.customer].live.Add(-1)
	ph := r.phaseIdxLocked()
	if !countDrop || ph < 0 {
		return
	}
	r.m[ph].drops++
	if clean {
		r.m[ph].cleanCloses++
	} else {
		r.m[ph].lifetimes = appendCapped(r.m[ph].lifetimes, lived)
	}
	if w := r.winBucketLocked(); w != nil {
		w.drops++
		if clean {
			w.cleanCloses++
		}
	}
	if derr != nil {
		r.addErrorLocked(ph, derr)
	}
}

func appendCapped(s []time.Duration, d time.Duration) []time.Duration {
	if len(s) < maxLatencySamples {
		s = append(s, d)
	}
	return s
}

// recordOpen records one finished open of slot s; on success it also flips
// the slot up, in the same critical section.
func (r *Runner) recordOpen(s *slot, now time.Time, tm openTimings, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ph := r.phaseIdxLocked()
	if ph >= 0 {
		m := &r.m[ph]
		m.attempts++
		if tm.tcp > 0 {
			m.tcpLat = appendCapped(m.tcpLat, tm.tcp)
		}
		if tm.tunnel > 0 {
			m.tunnelLat = appendCapped(m.tunnelLat, tm.tunnel)
		}
		if tm.tls > 0 {
			m.tlsLat = appendCapped(m.tlsLat, tm.tls)
		}
		if err != nil {
			m.failures++
			r.addErrorLocked(ph, err)
		}
		if w := r.winBucketLocked(); w != nil {
			w.attempts++
			if err != nil {
				w.failures++
			}
		}
	}
	if err == nil {
		r.markUpLocked(s, now, ph)
	}
}

func (r *Runner) addErrorLocked(ph int, err error) {
	cat, detail := "other_error", err.Error()
	var be *benchError
	if errors.As(err, &be) {
		cat, detail = be.Category, be.Detail
	}
	detail = r.d.red.clean(detail)
	r.m[ph].errors[cat]++
	if w := r.winBucketLocked(); w != nil {
		w.errors[cat]++
	}
	samples := r.errSamples[cat]
	if len(samples) < errSamplesPerCat {
		for _, x := range samples {
			if x == detail {
				return
			}
		}
		r.errSamples[cat] = append(samples, detail)
	}
}

func (r *Runner) recordResponse(ttfb time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ph := r.phaseIdxLocked(); ph >= 0 {
		r.m[ph].requests++
		r.m[ph].ttfb = appendCapped(r.m[ph].ttfb, ttfb)
		if w := r.winBucketLocked(); w != nil {
			w.requests++
		}
	}
}

func (r *Runner) recordCompleted() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ph := r.phaseIdxLocked(); ph >= 0 {
		r.m[ph].completed++
		if w := r.winBucketLocked(); w != nil {
			w.completed++
		}
	}
}
