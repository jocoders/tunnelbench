package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// accountingRunner is a runner whose events are driven by hand, so phase
// boundaries are exact: 1 customer x n tunnels, no network.
func accountingRunner(t *testing.T, n int) *Runner {
	t.Helper()
	cfg := Config{Clients: 1, ConnsPerClient: n, MbpsPerClient: 0.08, Startup: time.Second, Duration: time.Second,
		ProgressInterval: time.Second, MaxErrorRate: defaultMaxErrorRate}
	d := &Dialer{ep: Endpoint{ProxyHost: "gw.test", ProxyPort: 1080, DisplayURL: "http://file.test/f.bin"}, red: newRedactor("u", "p")}
	r := newRunner(cfg, d, io.Discard)
	r.t0 = time.Now()
	for _, s := range r.slots {
		s.downSince = r.t0
	}
	return r
}

var errTruncated = &benchError{Category: "body_truncated", Detail: "unexpected EOF"}
var errDial = &benchError{Category: "dial_refused", Detail: "connection refused"}

// The review reproduction: a tunnel opened in startup fails in steady state
// before any steady-state open or response. Under the old formula
// (units = attempts + responses) that was 1 error over 0 units, and the
// criterion silently became NOT EVALUATED. Now the carried tunnel is a unit.
func TestErrorRateCountsCarriedTunnelFailingInSteadyState(t *testing.T) {
	r := accountingRunner(t, 2)
	now := time.Now()
	r.recordOpen(r.slots[0], now, openTimings{tcp: time.Millisecond, tunnel: 2 * time.Millisecond}, nil)
	r.recordOpen(r.slots[1], now, openTimings{tcp: time.Millisecond, tunnel: 2 * time.Millisecond}, nil)

	r.steadyStart = time.Now()
	r.setPhase(phaseSteady)
	r.samples = []byteSample{{t: r.steadyStart, bytes: []int64{0}}}
	r.markDown(r.slots[0], time.Now(), true, false, errTruncated) // abnormal steady-state drop
	end := time.Now()
	r.samples = append(r.samples, byteSample{t: end, bytes: []int64{1}})
	r.setPhase(phaseDone)
	rep := r.buildReport(end, false, true, nil)

	sm := rep.Steady
	if sm.ConnectAttempts != 0 || sm.Requests != 0 || sm.Drops != 1 || sm.Errors["body_truncated"] != 1 {
		t.Fatalf("steady counters: attempts %d requests %d drops %d errors %v", sm.ConnectAttempts, sm.Requests, sm.Drops, sm.Errors)
	}
	c := rep.Criteria
	if !c.ErrorRateEvaluated || c.ErrorRateErrors != 1 || c.ErrorRateCarried != 2 || c.ErrorRateUnits != 2 || c.ErrorRate != 0.5 || !c.ErrorRateExceeded {
		t.Fatalf("criterion %+v, want 1 error over 2 carried units = 0.5, exceeded", c)
	}
	for _, s := range rep.Criteria.NotEvaluated {
		if strings.Contains(s, "error rate") {
			t.Fatalf("error rate marked not evaluated: %s", s)
		}
	}
	if rep.Status != statusFail || !strings.Contains(strings.Join(rep.Reasons, "\n"), "steady-state error rate was 50.000% (1 errors over 2 units") {
		t.Fatalf("status %s reasons %v", rep.Status, rep.Reasons)
	}
}

// Every event counts in the phase current when its result is recorded;
// nothing is recorded once the measurement has ended.
func TestPhaseAccountingExcludesStartupAndShutdown(t *testing.T) {
	r := accountingRunner(t, 3)
	now := time.Now()
	// Startup: one failed open, one tunnel that comes up and drops abnormally,
	// one that comes up and stays up into steady state.
	r.recordOpen(r.slots[0], now, openTimings{tcp: time.Millisecond}, errDial)
	r.recordOpen(r.slots[1], now, openTimings{tcp: time.Millisecond, tunnel: time.Millisecond}, nil)
	r.markDown(r.slots[1], now, true, false, errTruncated)
	r.recordOpen(r.slots[2], now, openTimings{tcp: time.Millisecond, tunnel: time.Millisecond}, nil)
	r.recordResponse(time.Millisecond)

	r.steadyStart = time.Now()
	r.setPhase(phaseSteady)
	r.recordResponse(time.Millisecond) // steady: one healthy response on the carried tunnel

	r.setPhase(phaseDone)
	// Shutdown noise: results finishing after the end must not count anywhere.
	r.recordOpen(r.slots[0], time.Now(), openTimings{tcp: time.Millisecond}, errDial)
	r.recordOpen(r.slots[1], time.Now(), openTimings{tcp: time.Millisecond, tunnel: time.Millisecond}, nil)
	r.markDown(r.slots[2], time.Now(), true, false, errTruncated)
	r.recordResponse(time.Millisecond)
	r.recordCompleted()

	su, ss := r.m[phaseStartup], r.m[phaseSteady]
	if su.attempts != 3 || su.failures != 1 || su.drops != 1 || su.requests != 1 || su.errors["dial_refused"] != 1 || su.errors["body_truncated"] != 1 {
		t.Errorf("startup bucket %+v", su)
	}
	if ss.attempts != 0 || ss.failures != 0 || ss.drops != 0 || ss.requests != 1 || ss.completed != 0 || len(ss.errors) != 0 {
		t.Errorf("steady bucket %+v: startup or shutdown events leaked in", ss)
	}
	if r.carried != 1 {
		t.Errorf("carried %d, want 1 (only slot 2 was up at the boundary)", r.carried)
	}
}

// Error rate alone decides: a healthy synthetic timeline passes with no
// steady errors, passes with many startup errors, and fails on steady
// errors above the threshold, with the reason in the same style as the
// other criteria.
func TestErrorRateCriterionDecidesTheVerdict(t *testing.T) {
	setRate := func(rate float64, f func(r *Runner)) func(*Runner) {
		return func(r *Runner) {
			r.cfg.MaxErrorRate = rate
			r.carried = 150 // 3 customers x 50 tunnels up at steady start
			f(r)
		}
	}
	pass := synthReportWith(t, 3, 2*time.Minute, healthy, setRate(0.005, func(r *Runner) {
		r.m[phaseStartup].failures, r.m[phaseStartup].attempts = 400, 550 // startup is excluded
	}))
	if pass.Status != statusPass || pass.Criteria.ErrorRate != 0 || !pass.Criteria.ErrorRateEvaluated {
		t.Fatalf("startup-only errors: status %s criteria %+v reasons %v", pass.Status, pass.Criteria, pass.Reasons)
	}
	fail := synthReportWith(t, 3, 2*time.Minute, healthy, setRate(0.005, func(r *Runner) {
		r.m[phaseSteady].drops = 1 // 1 / 150 = 0.667 % > 0.5 %
	}))
	if fail.Status != statusFail || len(fail.Reasons) != 1 || !strings.HasPrefix(fail.Reasons[0], "steady-state error rate was 0.667% (1 errors over 150 units") {
		t.Fatalf("status %s reasons %q", fail.Status, fail.Reasons)
	}
	edge := synthReportWith(t, 3, 2*time.Minute, healthy, setRate(1.0/150, func(r *Runner) {
		r.m[phaseSteady].drops = 1 // exactly at the threshold: not exceeded
	}))
	if edge.Status != statusPass {
		t.Fatalf("rate equal to the threshold: status %s %v", edge.Status, edge.Reasons)
	}
	clean := synthReportWith(t, 3, 2*time.Minute, healthy, setRate(0, func(r *Runner) {
		r.m[phaseSteady].drops, r.m[phaseSteady].cleanCloses = 40, 40 // clean closes are not errors
	}))
	if clean.Status != statusPass || clean.Criteria.ErrorRateErrors != 0 {
		t.Fatalf("clean closes counted: %+v %v", clean.Criteria, clean.Reasons)
	}

	text := renderText(fail)
	for _, want := range []string{"aggregate steady error rate <= 0.500%", "measured 0.667% (1 errors / 150 units, 150 of them carried tunnels), threshold 0.500%: EXCEEDED"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q", want)
		}
	}
	b, _ := json.Marshal(fail.Criteria)
	for _, want := range []string{`"max_error_rate":0.005`, `"steady_error_rate":0.006666`, `"steady_error_rate_errors":1`,
		`"steady_error_rate_units":150`, `"steady_error_rate_carried_tunnels":150`, `"error_rate_evaluated":true`, `"error_rate_exceeded":true`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("JSON lacks %s: %s", want, b)
		}
	}
}

// Zero denominator and INCOMPLETE behavior.
func TestErrorRateZeroUnitsAndIncomplete(t *testing.T) {
	// Nothing happened in steady state: rate 0, evaluated, no extra warning.
	rep := synthReport(t, 1, 2*time.Minute, healthy)
	c := rep.Criteria
	if !c.ErrorRateEvaluated || c.ErrorRateUnits != 0 || c.ErrorRate != 0 || c.ErrorRateExceeded || len(c.NotEvaluated) != 0 {
		t.Fatalf("zero units: %+v", c)
	}
	// Defensive: errors without units can no longer occur, but would count as 100 %.
	rep = synthReportWith(t, 1, 2*time.Minute, healthy, func(r *Runner) { r.m[phaseSteady].failures = 1 })
	if rep.Criteria.ErrorRate != 1 || !rep.Criteria.ErrorRateExceeded || rep.Status != statusFail {
		t.Fatalf("errors without units: %+v %s", rep.Criteria, rep.Status)
	}

	// Steady state never reached: not evaluated, status INCOMPLETE.
	r := accountingRunner(t, 1)
	r.recordOpen(r.slots[0], time.Now(), openTimings{}, errDial)
	r.setPhase(phaseDone)
	rep = r.buildReport(time.Now(), true, true, nil)
	if rep.Status != statusIncomplete || rep.Criteria.ErrorRateEvaluated {
		t.Fatalf("no steady state: status %s criteria %+v", rep.Status, rep.Criteria)
	}

	// Interrupted during steady state: the rate over the partial steady
	// state is reported (and listed as a reason), but the status stays
	// INCOMPLETE, never FAIL or PASS.
	r = accountingRunner(t, 1)
	r.recordOpen(r.slots[0], time.Now(), openTimings{tcp: 1, tunnel: 1}, nil)
	r.steadyStart = time.Now()
	r.setPhase(phaseSteady)
	r.samples = []byteSample{{t: r.steadyStart, bytes: []int64{0}}}
	r.markDown(r.slots[0], time.Now(), true, false, errTruncated)
	end := time.Now()
	r.samples = append(r.samples, byteSample{t: end, bytes: []int64{0}})
	r.setPhase(phaseDone)
	rep = r.buildReport(end, true, true, nil)
	if rep.Status != statusIncomplete || !rep.Criteria.ErrorRateExceeded ||
		!strings.Contains(strings.Join(rep.Reasons, "\n"), "steady-state error rate was 100.000%") {
		t.Fatalf("interrupted: status %s criteria %+v reasons %v", rep.Status, rep.Criteria, rep.Reasons)
	}
}

// Real local run: the proxy kills every workload tunnel during steady state
// while long downloads are in progress (no steady-state responses). The
// failures must reach the verdict through the error rate.
func TestWorkloadSteadyStateTunnelFailuresFailTheRun(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 1<<20, false)
	cfg := Config{Clients: 1, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 500 * time.Millisecond,
		Duration: 2 * time.Second, MaxErrorRate: defaultMaxErrorRate}
	go func() {
		time.Sleep(900 * time.Millisecond) // ~0.4 s into steady state
		p.KillAll()
	}()
	rep := runWorkloadWith(t, context.Background(), p, fs.url("/slow.bin"), cfg, withCanary(time.Hour, time.Second))
	c := rep.Criteria
	if rep.Steady.Drops < 2 || c.ErrorRateErrors < 2 || c.ErrorRateCarried != 2 || !c.ErrorRateExceeded {
		t.Fatalf("drops %d, criterion %+v", rep.Steady.Drops, c)
	}
	if c.ErrorRateErrors > c.ErrorRateUnits {
		t.Fatalf("errors %d exceed units %d", c.ErrorRateErrors, c.ErrorRateUnits)
	}
	if rep.Status != statusFail || !strings.Contains(strings.Join(rep.Reasons, "\n"), "steady-state error rate was") {
		t.Fatalf("status %s reasons %v", rep.Status, rep.Reasons)
	}
	if sumErrors(rep.Startup.Errors) != 0 {
		t.Errorf("steady-state kill leaked into startup: %v", rep.Startup.Errors)
	}
}

// Real local run: tunnels killed during startup recover before steady
// state; those errors stay in startup and the run passes.
func TestWorkloadStartupFailuresDoNotCountInSteadyState(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	fs := newFileServer(t, 1<<20, false)
	// /slow.bin, not /file.bin: a full-speed body fills the socket buffer and
	// hides the kill (macOS ignores SO_RCVBUF); the read rate must stay close
	// to slow.bin's send rate for the same reason. The long startup lets the
	// replaced tunnels settle well before steady state, and the 3 s window
	// keeps one late reconnect from pushing the average under 90%.
	cfg := Config{Clients: 1, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 3500 * time.Millisecond,
		Duration: 3 * time.Second, MaxErrorRate: defaultMaxErrorRate}
	go func() {
		p.waitLive(t, 2, 2*time.Second)
		p.KillAll() // ~0.1-2.1 s into startup; backoff is at most ~0.75 s
	}()
	rep := runWorkloadWith(t, context.Background(), p, fs.url("/slow.bin"), cfg, withCanary(time.Hour, time.Second))
	if sumErrors(rep.Startup.Errors) == 0 || rep.Startup.Drops == 0 {
		t.Fatalf("startup kill not recorded: drops %d errors %v", rep.Startup.Drops, rep.Startup.Errors)
	}
	c := rep.Criteria
	if c.ErrorRateErrors != 0 || c.ErrorRateExceeded || sumErrors(rep.Steady.Errors) != 0 {
		t.Fatalf("startup errors counted in steady state: %+v %v", c, rep.Steady.Errors)
	}
	if rep.Status != statusPass {
		t.Fatalf("status %s: %v", rep.Status, rep.Reasons)
	}
}

// Concurrent events racing the phase boundaries: run under -race. Every
// event lands in exactly one bucket and errors never exceed units.
func TestPhaseAccountingConcurrentBoundaries(t *testing.T) {
	const n = 64
	r := accountingRunner(t, n)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for _, s := range r.slots {
		wg.Add(1)
		go func(s *slot) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if i%3 == 0 {
					r.recordOpen(s, time.Now(), openTimings{tcp: 1}, errDial)
					continue
				}
				r.recordOpen(s, time.Now(), openTimings{tcp: 1, tunnel: 1}, nil)
				r.recordResponse(1)
				r.markDown(s, time.Now(), true, i%2 == 0, errTruncated)
			}
		}(s)
	}
	time.Sleep(20 * time.Millisecond)
	r.steadyStart = time.Now()
	r.setPhase(phaseSteady)
	time.Sleep(20 * time.Millisecond)
	r.setPhase(phaseDone)
	r.mu.Lock()
	frozen := r.m // copy: nothing may change after phaseDone
	carried := r.carried
	r.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	close(stop)
	wg.Wait()

	r.mu.Lock()
	defer r.mu.Unlock()
	for ph := range r.m {
		a, b := frozen[ph], r.m[ph]
		if a.attempts != b.attempts || a.drops != b.drops || a.requests != b.requests || a.failures != b.failures {
			t.Errorf("phase %d changed after the end: %+v -> %+v", ph, a, b)
		}
	}
	ss := r.m[phaseSteady]
	errs := ss.failures + ss.drops - ss.cleanCloses
	units := ss.attempts + ss.requests + carried
	if ss.attempts == 0 || errs > units {
		t.Fatalf("steady errors %d, units %d (attempts %d, carried %d)", errs, units, ss.attempts, carried)
	}
	// Drops never outnumber the tunnels that could have produced them.
	if ss.drops > ss.attempts-ss.failures+carried {
		t.Fatalf("steady drops %d > successful opens %d + carried %d", ss.drops, ss.attempts-ss.failures, carried)
	}
}
