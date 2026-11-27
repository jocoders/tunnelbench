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
	downs     []interval // closed down intervals
	drops     int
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
	t0        time.Time
	phase     atomic.Int32

	// mu guards the metrics below AND every phase transition (setPhase), and
	// is always taken before a slot's mu. Each event reads the phase and
	// updates its bucket under mu, so it lands in exactly one phase: the one
	// current when its result was recorded. Once the phase is phaseDone,
	// nothing more is recorded (no shutdown noise).
	mu sync.Mutex
	m  [2]phaseMetrics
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
	samples     []byteSample // steady state only

	// generator self-check, owned by the control goroutine in Run. kernel is
	// the source of every host reading (defaultKernel unless a test sets it).
	kernel kernelProbe
	// run metadata: meta comes from main (nil in tests), runID is set when
	// the run starts.
	meta                           *RunMeta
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
	for i := range r.m {
		r.m[i].errors = map[string]int64{}
	}
	for i := 0; i < cfg.Clients; i++ {
		r.customers = append(r.customers, &customer{})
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
	if p == phaseSteady {
		r.carried = 0
		for _, s := range r.slots {
			s.mu.Lock()
			if s.up {
				r.carried++
			}
			s.mu.Unlock()
		}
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
	steadyTimer := time.NewTimer(r.cfg.Startup)
	defer steadyTimer.Stop()
	var endC <-chan time.Time
	var endTimer *time.Timer
	canaryCtx, stopCanary := context.WithCancel(wctx)
	defer stopCanary()
	canaryDone := make(chan struct{})

	fmt.Fprintf(r.out, "startup: opening %d tunnels over %s, steady state begins at +%s\n",
		len(r.slots), r.cfg.rampSpread().Round(time.Second), r.cfg.Startup)
	interrupted := false
	steadyReached := false
loop:
	for {
		select {
		case <-ctx.Done():
			interrupted = true
			break loop
		case <-steadyTimer.C:
			now := time.Now()
			r.closeInterval(now, phaseStartup, sys)
			r.steadyStart = now
			r.setPhase(phaseSteady)
			r.tcpSteady = r.kernel.tcpSnapshot()
			r.notePeak(r.tcpSteady.memPages, true)
			r.takeSample(now)
			sampleTick.Reset(r.resolution)
			endTimer = time.NewTimer(r.cfg.Duration)
			endC = endTimer.C
			progress.Reset(r.cfg.ProgressInterval)
			steadyReached = true
			go func() {
				defer close(canaryDone)
				r.canary.run(canaryCtx)
			}()
			fmt.Fprintf(r.out, "--- startup complete: %d/%d tunnels live; steady-state measurement for %s begins (latency canary: 1 extra tunnel every %s) ---\n",
				r.liveTotal(), len(r.slots), r.cfg.Duration, r.canary.interval)
		case <-endC:
			break loop
		case now := <-sampleTick.C:
			steady := phase(r.phase.Load()) == phaseSteady
			if steady && now.After(r.steadyStart) {
				r.takeSample(time.Now())
			}
			r.notePeak(r.kernel.tcpMemPages(), steady)
		case <-progress.C:
			if time.Since(r.lastT) < r.cfg.ProgressInterval/2 {
				continue // tick queued just before the steady-state boundary
			}
			r.closeInterval(time.Now(), phase(r.phase.Load()), sys)
			r.printProgress()
		}
	}
	if endTimer != nil {
		endTimer.Stop()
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
	if interrupted {
		fmt.Fprintln(r.out, "interrupted: closing all tunnels and writing a partial report ...")
	}
	stopCanary()
	canaryStopped := true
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
	var errs, reconn int64
	for i := range r.m {
		errs += r.m[i].failures + r.m[i].drops - r.m[i].cleanCloses
		reconn += r.m[i].reconnects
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
		tcpMemPages: tcpMem, rcvqDropCum: rcvq,
	})
	r.lastT, r.lastBytes = now, cur
}

// notePeak records a sockstat TCP memory reading (pages; <0 = unavailable)
// in the whole-run peak and, when steady, the steady-state peak.
func (r *Runner) notePeak(pages int64, steady bool) {
	if pages < 0 {
		return
	}
	r.tcpPeakPages = max(r.tcpPeakPages, pages)
	if steady {
		r.tcpPeakPagesStdy = max(r.tcpPeakPagesStdy, pages)
	}
}

func (r *Runner) printProgress() {
	iv := r.intervals[len(r.intervals)-1]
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
	canary := ""
	if iv.phase == phaseSteady {
		cc := r.canary.counts()
		canary = fmt.Sprintf(" | canary ok %d fail %d skip %d", cc.succeeded, cc.failed, cc.skipped)
	}
	fmt.Fprintf(r.out, "[%s] %-20s tunnels %d/%d | %.2f of %.2f Mbit/s | per-customer min %.2f p50 %.2f max %.2f, below 90%%: %d/%d | errors %d, reconnects %d | payload %s | cpu %.0f%%%s\n",
		fmtClock(elapsed), where, iv.live, len(r.slots),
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
		clean, derr := r.download(ctx, s, conn, &bo)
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
	p := newPacer(r.cfg.BytesPerSecPerTunnel())
	buf := make([]byte, p.bufSize())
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
		if err := pacedCopy(ctx, conn, resp.Body, c, p, buf, r.stallTimeout); err != nil {
			return false, r.d.classifyBody(err)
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
	s.mu.Unlock()
	r.customers[s.customer].live.Add(-1)
	ph := r.phaseIdxLocked()
	if !countDrop || ph < 0 {
		return
	}
	r.m[ph].drops++
	if clean {
		r.m[ph].cleanCloses++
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
	}
}

func (r *Runner) recordCompleted() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ph := r.phaseIdxLocked(); ph >= 0 {
		r.m[ph].completed++
	}
}
