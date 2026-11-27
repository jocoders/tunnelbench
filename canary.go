package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	canaryInterval = 5 * time.Second
	canaryTimeout  = 10 * time.Second // whole probe: TCP + CONNECT/SOCKS5 + TLS + request + body
	canaryBytes    = 1024
	// canaryTunnels is the most extra proxy tunnels the canary holds at once.
	canaryTunnels = 1
)

// canary measures fresh-request responsiveness while the workload holds its
// long-lived tunnels: every interval it opens a NEW tunnel through the same
// proxy access, requests a small byte range of the same file and closes the
// tunnel. Its connections and bytes are counted only here, never toward a
// virtual customer. At most one probe is in flight; a probe that is due
// while the previous one still runs is skipped, not queued.
type canary struct {
	d        *Dialer
	request  string
	interval time.Duration
	timeout  time.Duration
	busy     atomic.Bool

	mu                   sync.Mutex
	scheduled, attempted int64
	succeeded, failed    int64
	skipped, aborted     int64
	payload              int64
	tcp, connect, tls    []time.Duration
	headers, total       []time.Duration
	errors               map[string]int64
	errSamples           map[string][]string
}

func newCanary(d *Dialer) *canary {
	req := d.buildGET(fmt.Sprintf("Range: bytes=0-%d\r\n", canaryBytes-1))
	req = strings.Replace(req, "Connection: keep-alive\r\n", "Connection: close\r\n", 1)
	return &canary{
		d: d, request: req, interval: canaryInterval, timeout: canaryTimeout,
		errors: map[string]int64{}, errSamples: map[string][]string{},
	}
}

// run probes immediately and then every interval until ctx ends. It returns
// after the in-flight probe (if any) has closed its tunnel.
func (c *canary) run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	tick := time.NewTicker(c.interval)
	defer tick.Stop()
	fire := func() {
		c.mu.Lock()
		c.scheduled++
		c.mu.Unlock()
		if !c.busy.CompareAndSwap(false, true) {
			c.mu.Lock()
			c.skipped++
			c.mu.Unlock()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer c.busy.Store(false)
			c.probe(ctx)
		}()
	}
	fire()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			fire()
		}
	}
}

type probeResult struct {
	tm      openTimings
	headers time.Duration
	bytes   int64
	stage   string
}

func (c *canary) probe(parent context.Context) {
	c.mu.Lock()
	c.attempted++
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	start := time.Now()
	res, err := c.fetch(ctx)
	elapsed := time.Since(start)

	c.mu.Lock()
	defer c.mu.Unlock()
	if parent.Err() != nil {
		c.aborted++ // run ended (normal completion or interrupt); not a probe result
		return
	}
	if res.tm.tcp > 0 {
		c.tcp = appendCapped(c.tcp, res.tm.tcp)
	}
	if res.tm.tunnel > 0 {
		if !c.d.direct { // no proxy handshake in a direct control run: stays "not measured"
			c.connect = appendCapped(c.connect, res.tm.tunnel-res.tm.tcp)
		}
	}
	if res.tm.tls > 0 {
		c.tls = appendCapped(c.tls, res.tm.tls)
	}
	if res.headers > 0 {
		c.headers = appendCapped(c.headers, res.headers)
	}
	c.payload += res.bytes
	if err == nil {
		c.succeeded++
		c.total = appendCapped(c.total, elapsed)
		return
	}
	c.failed++
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = &benchError{"probe_timeout", fmt.Sprintf("no complete result within %s (stuck in %s)", c.timeout, c.stuckStage(res))}
	}
	cat, detail := "other_error", err.Error()
	var be *benchError
	if errors.As(err, &be) {
		cat, detail = be.Category, be.Detail
	}
	detail = c.d.red.clean(detail)
	c.errors[cat]++
	if s := c.errSamples[cat]; len(s) < errSamplesPerCat && !contains(s, detail) {
		c.errSamples[cat] = append(s, detail)
	}
}

func (c *canary) stuckStage(res probeResult) string {
	switch {
	case res.stage != "tunnel":
		return res.stage
	case res.tm.tcp == 0:
		return "TCP connect to the gateway"
	case res.tm.tunnel == 0:
		return "proxy " + handshakeLabel(c.d.protocol())
	}
	return "TLS handshake"
}

// fetch opens a fresh tunnel (TLS validated as usual for https), requests
// canaryBytes and reads at most that much, whether or not the server honours
// Range. Redirects and compressed bodies are failures, never followed.
func (c *canary) fetch(ctx context.Context) (res probeResult, err error) {
	res.stage = "tunnel"
	conn, tm, err := c.d.Open(ctx)
	res.tm = tm
	if err != nil {
		return res, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	res.stage = "request -> response headers"
	br, cr := newResponseReader(conn, 2048)
	sent := time.Now()
	if _, err := io.WriteString(conn, c.request); err != nil {
		return res, c.d.wrap("request_write_error", err)
	}
	resp, _, err := c.d.readResponse(br, cr)
	if err != nil {
		return res, err
	}
	res.headers = time.Since(sent)
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return res, c.d.statusError(resp)
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return res, &benchError{"http_compressed_response", "server sent Content-Encoding " + enc}
	}
	res.stage = "response body"
	res.bytes, err = io.Copy(io.Discard, io.LimitReader(resp.Body, canaryBytes))
	if err != nil {
		return res, c.d.classifyBody(err)
	}
	if res.bytes == 0 {
		return res, &benchError{"http_empty_body", "response carried no payload"}
	}
	return res, nil
}

type canaryCounts struct{ scheduled, succeeded, failed, skipped int64 }

func (c *canary) counts() canaryCounts {
	c.mu.Lock()
	defer c.mu.Unlock()
	return canaryCounts{c.scheduled, c.succeeded, c.failed, c.skipped}
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// CanaryReport is kept apart from the workload: none of its tunnels, bytes,
// latencies or errors appear in the virtual-customer figures.
type CanaryReport struct {
	Description     string              `json:"description"`
	IntervalSeconds float64             `json:"interval_seconds"`
	TimeoutSeconds  float64             `json:"timeout_seconds"`
	RangeBytes      int                 `json:"range_request_bytes"`
	Scheduled       int64               `json:"scheduled"`
	Attempted       int64               `json:"attempted"`
	Succeeded       int64               `json:"succeeded"`
	Failed          int64               `json:"failed"`
	Skipped         int64               `json:"skipped_previous_still_running"`
	AbortedAtStop   int64               `json:"aborted_at_stop"`
	PayloadBytes    int64               `json:"payload_bytes"`
	Latency         CanaryLatency       `json:"latency_ms"`
	Errors          map[string]int64    `json:"errors"`
	ErrorSamples    map[string][]string `json:"error_samples"`
}

// CanaryLatency fields are null when nothing was measured; null never means
// zero latency.
type CanaryLatency struct {
	TCPConnect      *LatencyStats `json:"tcp_connect"`
	ProxyConnect    *LatencyStats `json:"proxy_connect_reply"`
	TLSHandshake    *LatencyStats `json:"tls_handshake"`
	ResponseHeaders *LatencyStats `json:"request_to_response_headers"`
	Total           *LatencyStats `json:"successful_probe_total"`
}

// description is canaryDescription for the selected protocol; a direct
// control run opens a fresh direct connection instead of a proxy tunnel.
func (c *canary) description() string {
	if c.d.protocol() == protoDirect {
		return fmt.Sprintf("steady state only: every %s one fresh direct connection to the file server (control run, no proxy), "+
			"a %d-byte Range GET of the same file URL, then close; at most one probe in flight (adds at most 1 connection "+
			"and ~%d bytes of payload per probe); not counted toward virtual-customer delivery, tunnels or errors",
			c.interval, canaryBytes, canaryBytes)
	}
	return fmt.Sprintf(canaryDescription, c.interval, protocolName(c.d.protocol()), canaryBytes, canaryBytes)
}

const canaryDescription = "steady state only: every %s one fresh %s tunnel through the same proxy access, " +
	"a %d-byte Range GET of the same file URL, then close; at most one probe in flight (adds at most 1 proxy tunnel " +
	"and ~%d bytes of payload per probe); not counted toward virtual-customer delivery, tunnels or errors"

func (c *canary) report() CanaryReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	measured := func(ds []time.Duration) *LatencyStats {
		if len(ds) == 0 {
			return nil
		}
		s := latencyStats(ds)
		return &s
	}
	rep := CanaryReport{
		Description:     c.description(),
		IntervalSeconds: c.interval.Seconds(), TimeoutSeconds: c.timeout.Seconds(), RangeBytes: canaryBytes,
		Scheduled: c.scheduled, Attempted: c.attempted, Succeeded: c.succeeded, Failed: c.failed,
		Skipped: c.skipped, AbortedAtStop: c.aborted, PayloadBytes: c.payload,
		Latency: CanaryLatency{
			TCPConnect: measured(c.tcp), ProxyConnect: measured(c.connect), TLSHandshake: measured(c.tls),
			ResponseHeaders: measured(c.headers), Total: measured(c.total),
		},
		Errors: map[string]int64{}, ErrorSamples: map[string][]string{},
	}
	for k, v := range c.errors {
		rep.Errors[k] = v
	}
	for k, v := range c.errSamples {
		rep.ErrorSamples[k] = append([]string(nil), v...)
	}
	return rep
}

// canaryWarnings turns canary trouble into diagnostics. It deliberately sets
// no latency threshold and never changes the workload verdict.
func canaryWarnings(c CanaryReport) []string {
	var out []string
	if c.Failed > 0 {
		out = append(out, fmt.Sprintf("latency canary: %d of %d probes failed (%s); fresh tunnels/requests through this access were failing under load",
			c.Failed, c.Attempted, topErrors(c.Errors, 5)))
	}
	if c.Skipped > 0 {
		out = append(out, fmt.Sprintf("latency canary: %d of %d scheduled probes skipped because the previous probe was still running (fresh requests slower than %s)",
			c.Skipped, c.Scheduled, time.Duration(c.IntervalSeconds*float64(time.Second))))
	}
	if c.Succeeded == 0 {
		out = append(out, "latency canary: no successful probe, so fresh-request latency under load was not measured")
	}
	return out
}
