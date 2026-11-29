// Command tunnelbench checks whether one proxy access sustains a requested
// number of synthetic virtual customers, each holding a fixed number of paced
// HTTP CONNECT or SOCKS5 tunnels that download a controlled file. With
// --direct it runs the same workload straight to the file server as a
// control run of the test bench.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	exitPass        = 0
	exitFail        = 1
	exitUsage       = 2 // bad arguments/input, environment check or preflight failure
	exitInvalid     = 3 // generator self-check: the generator was SUSPECT (status INVALID)
	exitInterrupted = 130
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin *os.File, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version" || args[0] == "version") {
		fmt.Fprint(stdout, versionText())
		return exitPass
	}
	if len(args) > 0 && args[0] == "inspect" { // read-only host snapshots
		return runInspect(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "report" { // combined Markdown report
		return runReport(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "redact" { // shareable copies of reports
		return runRedact(args[1:], stdout, stderr)
	}
	cfg, set, err := parseFlagsSet(args, stdout)
	if errors.Is(err, flag.ErrHelp) {
		return exitPass
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\nrun with -h for usage\n", err)
		return exitUsage
	}
	if cfg.ResultsDir == "" {
		cfg.ResultsDir = defaultResultsDir()
	}
	// With the tunnel count fixed by flags, the host checks run before any
	// prompt, so nobody types credentials into a run that cannot start.
	tunnelsKnown := set["clients"] && set["connections-per-client"]
	hostChecks := func() bool {
		if err := checkFDLimit(cfg.TotalTunnels()); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return false
		}
		if err := checkTCPMemory(cfg.TotalTunnels()); err != nil {
			fmt.Fprintf(stderr, "warning: %v\n", err)
		}
		return true
	}
	if tunnelsKnown && !hostChecks() {
		return exitUsage
	}
	if err := checkWritableDir(cfg.ResultsDir); err != nil {
		fmt.Fprintf(stderr, "error: results directory %s is not writable: %v\n"+
			"no test was started. A directory created by a sudo run (e.g. sudo tunnelbench inspect) belongs to root:\n"+
			"  fix it with: sudo chown -R \"$(id -un)\" %s\n  or pass --results-dir DIR\n", cfg.ResultsDir, err, cfg.ResultsDir)
		return exitUsage
	}
	if tunnelsKnown {
		for _, w := range hostWarnings(cfg.TotalTunnels()) {
			fmt.Fprintf(stderr, "warning: %s\n", w)
		}
	}

	in, asked, err := promptInputs(stdin, stdout, stderr, &cfg, set)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	cfg.Direct = in.Protocol == protoDirect // the flag or the Mode answer
	if cfg.isThroughput() && cfg.MaxBytes == 0 {
		fmt.Fprintln(stderr, "warning: --max-bytes 0: the throughput run has no data-volume limit; on a metered link every byte through the proxy counts twice")
	}
	if err := cfg.validate(); err != nil {
		fmt.Fprintf(stderr, "error: %v\nrun with -h for usage\n", err)
		return exitUsage
	}
	if !tunnelsKnown {
		if !hostChecks() {
			return exitUsage
		}
		for _, w := range hostWarnings(cfg.TotalTunnels()) {
			fmt.Fprintf(stderr, "warning: %s\n", w)
		}
	}
	d, err := newDialer(in, cfg.CAFile)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	in.Password, in.Username = "", "" // the dialer holds the encoded credentials from here on

	printSummary(stdout, cfg, d)

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stopSignals()
	go func() {
		<-ctx.Done()
		stopSignals() // a second Ctrl+C now terminates immediately
	}()

	if cfg.Repeat > 1 {
		return runRepeat(ctx, cfg, d, RunMeta{Labels: cfg.Labels, Flags: set, Asked: asked, Host: hostInfo(), Tool: toolInfo()}, stdout, stderr)
	}
	if d.direct {
		fmt.Fprintln(stdout, "preflight: connecting directly to the file server (no proxy) and fetching the first 64 KiB ...")
	} else {
		fmt.Fprintln(stdout, "preflight: authenticating, opening one tunnel and fetching the first 64 KiB ...")
	}
	pf, err := preflight(ctx, d)
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(stderr, "interrupted during preflight; no workload was started")
			return exitInterrupted
		}
		fmt.Fprintf(stderr, "preflight FAILED: %v\nno workload was started\n", d.red.clean(err.Error()))
		return exitUsage
	}
	printPreflight(stdout, pf)

	runner := newRunner(cfg, d, stdout)
	runner.meta = &RunMeta{Labels: cfg.Labels, Flags: set, Asked: asked, Host: hostInfo(), Tool: toolInfo()}
	rep := runner.Run(ctx, pf)
	fmt.Fprint(stdout, "\n"+renderText(rep))
	jsonPath, txtPath, werr := writeWithFallback(cfg.ResultsDir, "report", stderr, func(dir string) (string, string, error) { return writeReports(dir, rep) })
	if werr != nil {
		fmt.Fprintf(stderr, "error: writing report: %v\n", werr)
	} else {
		fmt.Fprintf(stdout, "report saved: %s\n              %s\n", txtPath, jsonPath)
	}
	switch {
	case rep.Status == statusIncomplete:
		return exitInterrupted
	case rep.Status == statusInvalid:
		return exitInvalid
	case rep.Status != statusPass || werr != nil:
		return exitFail
	}
	return exitPass
}

// promptInputs reads the interactive fields (protocol first, unless given by
// --protocol or input is not a terminal), then, on a terminal, the workload
// parameters not given as flags. A signal during the
// prompts restores terminal echo before exiting.
func promptInputs(stdin *os.File, stdout, stderr io.Writer, cfg *Config, set map[string]bool) (Inputs, map[string]bool, error) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	defer func() {
		signal.Stop(sig)
		close(done)
	}()
	go func() {
		select {
		case <-sig:
			restoreTerminal()
			fmt.Fprintln(stderr, "\ninterrupted; no test was started")
			os.Exit(exitInterrupted)
		case <-done:
		}
	}()
	defer restoreTerminal()
	fd := int(stdin.Fd())
	p := &prompter{in: bufio.NewReader(stdin), out: stdout, fd: fd, tty: isTerminal(fd), protocol: cfg.Protocol,
		directSet: set[fieldDirect], direct: cfg.Direct,
		workloadSet: set[fieldWorkload], workload: cfg.Workload}
	in, err := p.collect()
	if err != nil {
		return in, p.asked, err
	}
	cfg.Workload = in.Workload // the flag or the Workload answer
	err = p.collectWorkload(cfg, set)
	return in, p.asked, err
}

func defaultResultsDir() string {
	exe, err := os.Executable()
	if err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		return filepath.Join(filepath.Dir(exe), "results")
	}
	return "results"
}

func printSummary(out io.Writer, cfg Config, d *Dialer) {
	steady := cfg.TotalBytesPerSec() * cfg.Duration.Seconds()
	// During startup tunnels come up linearly over the ramp: about half the
	// full rate over the ramp, then full rate for the settle remainder.
	startup := cfg.TotalBytesPerSec() * (cfg.rampSpread().Seconds()/2 + (cfg.Startup - cfg.rampSpread()).Seconds())
	proxyLine := fmt.Sprintf("%s:%d via %s (HTTP/1.1 per tunnel)", d.ep.ProxyHost, d.ep.ProxyPort, protocolName(d.protocol()))
	title := "tunnelbench: test plan (credentials hidden)"
	if d.direct {
		proxyLine = fmt.Sprintf("direct to %s, no proxy (HTTP/1.1 per connection)", d.ep.Authority)
		title = "tunnelbench: test plan, CONTROL RUN (direct, no proxy)"
	}
	durationLine := fmt.Sprintf("startup %s, then steady-state measurement %s", cfg.Startup, cfg.Duration)
	if cfg.Steps != nil {
		total := time.Duration(len(cfg.Steps.Counts)) * (cfg.StepRamp + cfg.StepDuration)
		durationLine = fmt.Sprintf("stepped load %s clients: each step ramps its new clients over %s, then measures %s (total %s); criteria use the last step",
			cfg.Steps, cfg.StepRamp, cfg.StepDuration, total)
		steady = cfg.TotalBytesPerSec() * cfg.StepDuration.Seconds()
		startup = 0
	}

	// Rows that apply to the selected workload only: the paced payload rate
	// and expected volume come from --mbps-per-client, which hold and
	// throughput do not use.
	var rows [][2]string
	row := func(label, format string, a ...any) { rows = append(rows, [2]string{label, fmt.Sprintf(format, a...)}) }
	row("proxy", "%s", proxyLine)
	row("test file", "%s", d.ep.DisplayURL)
	if !cfg.isRate() {
		row("virtual customers", "%d  (synthetic groups sharing ONE proxy access, not separate customers or exit IPs)", cfg.Clients)
		row("connections per customer", "%d  -> total tunnels %d", cfg.ConnsPerClient, cfg.TotalTunnels())
	}
	switch {
	case cfg.isRate():
		rate := fmtRate(cfg.Rate) + " new tunnels/s"
		if cfg.Steps != nil {
			rate = "steps " + cfg.Steps.String() + " new tunnels/s"
		}
		row("workload", "rate (open loop): %s at exact times; each opens, GETs %d bytes (Range), closes", rate, cfg.RateBytes)
		row("in-flight cap", "%d (a start due at the cap is not made: generator_backlog)", cfg.RateMaxInflight)
		row("duration", "%s (startup is a full-rate warm-up)", durationLine)
	case cfg.isHold():
		row("workload", "hold: tunnels kept open with a Range: bytes=0-0 probe every %s, no download", cfg.HoldProbeInterval)
		row("duration", "%s", durationLine)
	case cfg.isThroughput():
		guard := "UNLIMITED (--max-bytes 0)"
		if cfg.MaxBytes > 0 {
			guard = fmtBytes(cfg.MaxBytes) + " of payload, then the run stops"
		}
		row("workload", "throughput: unpaced downloads, as fast as each tunnel delivers")
		row("duration", "%s", durationLine)
		row("data-volume guard", "%s", guard)
		row("", "note: on a metered link (monthly quota) every byte through a proxy counts twice (into and out of the exit)")
	default:
		row("payload rate per customer", "%.3f Mbit/s = %.0f B/s total across its tunnels (%.1f B/s per tunnel)",
			cfg.MbpsPerClient, cfg.BytesPerSecPerClient(), cfg.BytesPerSecPerTunnel())
		row("payload rate total", "%.3f Mbit/s = %.0f B/s", cfg.TotalMbps(), cfg.TotalBytesPerSec())
		row("duration", "%s", durationLine)
		row("approx payload volume", "%s during steady state (+ about %s during startup)", fmtBytes(int64(steady)), fmtBytes(int64(startup)))
	}
	if cfg.isRate() {
		row("latency canary", "not run (every rate tunnel is fresh)")
	} else {
		row("latency canary", "steady state only: 1 extra tunnel, fresh %s tunnel + %d-byte range GET every %s (not counted as workload)",
			handshakeLabel(d.protocol()), canaryBytes, canaryInterval)
	}
	row("results directory", "%s", cfg.ResultsDir)

	var b strings.Builder
	b.WriteString("\n" + title + "\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "  %-27s%s\n", r[0], r[1])
	}
	b.WriteString("\n")
	fmt.Fprint(out, b.String())
}

// protocolName is the short protocol name for human-readable output.
func protocolName(proto string) string {
	if proto == protoDirect {
		return "direct, no proxy"
	}
	if proto == protoSOCKS5 {
		return "SOCKS5"
	}
	return "HTTP CONNECT"
}

func printPreflight(out io.Writer, pf *PreflightInfo) {
	size := "unknown"
	if pf.FileSizeBytes >= 0 {
		size = fmt.Sprintf("%s (%d bytes)", fmtBytes(pf.FileSizeBytes), pf.FileSizeBytes)
	}
	fmt.Fprintf(out, "preflight OK: tunnel %.0f ms (TCP %.0f ms)", pf.TunnelMs, pf.TCPConnectMs)
	if pf.TLSVersion != "" {
		fmt.Fprintf(out, ", %s handshake %.0f ms", pf.TLSVersion, pf.TLSHandshakeMs)
	}
	fmt.Fprintf(out, ", first byte %.0f ms, HTTP %d, %d payload bytes, file size %s, keep-alive reuse %s\n",
		pf.FirstByteMs, pf.HTTPStatus, pf.BytesReceived, size, pf.KeepAliveReuse)
	for _, w := range pf.Warnings {
		fmt.Fprintf(out, "preflight warning: %s\n", w)
	}
	fmt.Fprintln(out)
}
