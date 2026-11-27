// Command proxy-capacity checks whether one proxy access sustains a requested
// number of synthetic virtual customers, each holding a fixed number of paced
// HTTP CONNECT or SOCKS5 tunnels that download a controlled file.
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
	"syscall"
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
	if err := os.MkdirAll(cfg.ResultsDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "error: cannot create results directory: %v\n", err)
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

	fmt.Fprintln(stdout, "preflight: authenticating, opening one tunnel and fetching the first 64 KiB ...")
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
	jsonPath, txtPath, werr := writeReports(cfg.ResultsDir, rep)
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
	p := &prompter{in: bufio.NewReader(stdin), out: stdout, fd: fd, tty: isTerminal(fd), protocol: cfg.Protocol}
	in, err := p.collect()
	if err != nil {
		return in, p.asked, err
	}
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
	fmt.Fprintf(out, `
proxy-capacity: test plan (credentials hidden)
  proxy                      %s:%d via %s (HTTP/1.1 per tunnel)
  test file                  %s
  virtual customers          %d  (synthetic groups sharing ONE proxy access, not separate customers or exit IPs)
  connections per customer   %d  -> total tunnels %d
  payload rate per customer  %.3f Mbit/s = %.0f B/s total across its tunnels (%.1f B/s per tunnel)
  payload rate total         %.3f Mbit/s = %.0f B/s
  duration                   startup %s, then steady-state measurement %s
  approx payload volume      %s during steady state (+ about %s during startup)
  latency canary             steady state only: 1 extra tunnel, fresh %s tunnel + %d-byte range GET every %s (not counted as workload)
  results directory          %s

`, d.ep.ProxyHost, d.ep.ProxyPort, protocolName(d.protocol()), d.ep.DisplayURL,
		cfg.Clients, cfg.ConnsPerClient, cfg.TotalTunnels(),
		cfg.MbpsPerClient, cfg.BytesPerSecPerClient(), cfg.BytesPerSecPerTunnel(),
		cfg.TotalMbps(), cfg.TotalBytesPerSec(),
		cfg.Startup, cfg.Duration, fmtBytes(int64(steady)), fmtBytes(int64(startup)), handshakeLabel(d.protocol()), canaryBytes, canaryInterval, cfg.ResultsDir)
}

// protocolName is the short protocol name for human-readable output.
func protocolName(proto string) string {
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
