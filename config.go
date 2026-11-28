package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"time"
)

const (
	defaultConnsPerClient = 50
	defaultMbpsPerClient  = 3.0
	defaultDuration       = 20 * time.Minute
	defaultStartup        = 30 * time.Second
	defaultProgress       = 5 * time.Second
	defaultMaxErrorRate   = 0.005

	// passThreshold is the fraction of the requested per-customer payload rate
	// (and of the requested per-customer tunnel count) that every virtual
	// customer must sustain over the steady-state period for the run to pass.
	passThreshold = 0.90

	maxClients        = 100000
	maxConnsPerClient = 100000
	maxTotalTunnels   = 1000000
	maxMbpsPerClient  = 100000
	// Duration caps keep every time computation far from int64 overflow
	// (e.g. per-slot start offsets are spread*index/total with up to 1e6
	// tunnels) and reject typos such as 20000h.
	maxDuration = 7 * 24 * time.Hour
	maxStartup  = time.Hour
)

// Config is the validated command-line configuration. It never holds
// credentials or the file URL; those are read interactively.
type Config struct {
	Clients          int
	ConnsPerClient   int
	MbpsPerClient    float64
	Duration         time.Duration
	Startup          time.Duration
	ProgressInterval time.Duration
	ResultsDir       string
	CAFile           string
	// Steps is the stepped-load plan (--steps); nil for a normal run, which
	// keeps Config comparable. With steps, Clients is the largest step.
	Steps        *StepPlan
	StepRamp     time.Duration // --step-ramp: ramp of each step's new clients
	StepDuration time.Duration // --step-duration: measurement after each ramp
	// Knee detection (stepped runs only, flags only).
	KneeLatencyFactor float64       // --knee-latency-factor
	KneeLatencyFloor  time.Duration // --knee-latency-floor
	StopAtKnee        bool          // --stop-at-knee
	// Workload is workloadSlow (paced downloads, default) or workloadHold
	// (tunnels kept open and idle with keep-alive probes).
	Workload          string
	HoldProbeInterval time.Duration // --hold-probe-interval (hold only)
	// Throughput workload (flags only).
	MaxBytes       int64   // --max-bytes: stop at this total payload; 0 = unlimited
	MinMbps        float64 // --min-mbps: optional FAIL threshold on the steady p50; 0 = not given
	SaturationGain float64 // --saturation-gain: stepped; a step growing less is "saturated"
	// Rate workload (flags only, except Rate, which a terminal user is asked).
	Rate            float64       // --rate: new tunnels per second
	RateBytes       int           // --rate-bytes: Range GET size per tunnel
	RateMaxInflight int           // --rate-max-inflight: generator protection cap
	MaxP99          time.Duration // --max-p99: optional FAIL threshold on the total-latency p99
	// Direct is the --direct control mode: no proxy at all. When the flag is
	// absent, a terminal user is asked (Mode [proxy/direct]).
	Direct bool
	// Labels from --label key=value (flags only); nil when none were given,
	// which keeps Config comparable.
	Labels *LabelSet
	// Generator self-check limits (flags only, never asked).
	GenMaxDropRatio float64       // steady TCPRcvQDrop / InSegs above this is SUSPECT
	GenMaxPressures int           // steady TCPMemoryPressures above this is SUSPECT
	GenMaxSchedLag  time.Duration // rate: steady scheduling lag p99 above this is SUSPECT
	// --repeat series (flags only).
	Repeat          int           // runs in the series (1 = a single run)
	RepeatPause     time.Duration // pause between runs
	RepeatMaxSpread float64       // a metric spread above this gets an "unstable" note
	// Protocol is protoHTTP or protoSOCKS5, or "" when --protocol was not
	// given (the prompt then asks on a terminal and defaults to http).
	Protocol string
	// MaxErrorRate is the highest steady-state error rate (a fraction, see
	// CriteriaReport) a passing run may have.
	MaxErrorRate float64
}

// TotalTunnels is the most tunnels open at once: clients x connections, or
// the in-flight cap for the rate workload (used by the open-files and
// TCP-memory checks).
func (c Config) TotalTunnels() int {
	if c.isRate() {
		return c.RateMaxInflight
	}
	return c.Clients * c.ConnsPerClient
}

// BytesPerSecPerClient converts decimal network units:
// 1 Mbit/s = 1,000,000 bit/s = 125,000 bytes/s, so 3 Mbit/s = 375,000 B/s.
func (c Config) BytesPerSecPerClient() float64 { return c.MbpsPerClient * 1e6 / 8 }

// BytesPerSecPerTunnel splits the customer's TOTAL rate across its tunnels:
// 375,000 B/s / 50 tunnels = 7,500 B/s per tunnel.
func (c Config) BytesPerSecPerTunnel() float64 {
	return c.BytesPerSecPerClient() / float64(c.ConnsPerClient)
}

func (c Config) TotalBytesPerSec() float64 { return c.BytesPerSecPerClient() * float64(c.Clients) }
func (c Config) TotalMbps() float64        { return c.MbpsPerClient * float64(c.Clients) }

// rampSpread is the window over which tunnel opens are spread. The remainder
// of the startup period lets the last tunnels finish CONNECT before steady
// state begins.
// It is computed as Startup/6*5 plus the remainder's share, which cannot
// overflow for any Duration (Startup*5 can).
func (c Config) rampSpread() time.Duration { return c.Startup/6*5 + c.Startup%6*5/6 }

const usageText = `usage: tunnelbench --clients N [options]

After launch you are prompted, in this order, for:
  -  mode             proxy or direct (only on a terminal and only without --direct);
                      in direct mode only the test file URL and the workload options follow
  0. protocol         http or socks5 (only on a terminal and only without --protocol)
  1. proxy host       host name or IP of the proxy entry point (gateway), not of an exit node
  2. proxy port       gateway proxy port for the selected protocol
  3. proxy username
  4. proxy password   (input hidden)
  5. test file URL    http:// or https:// URL of the controlled file server
  then, only on a terminal and only for options not given on the command line:
     clients, connections per client, Mbit/s per client, duration, startup,
     max error rate (Enter accepts the default shown)
Credentials are never accepted on the command line and never written to disk.

options:
  --version                    print version, commit and build date, then exit
  --clients N                  virtual customers (required, > 0; asked interactively when omitted)
  --connections-per-client N   concurrent tunnels per customer (default 50)
  --mbps-per-client X          payload Mbit/s per customer, TOTAL across its tunnels (default 3)
  --duration D                 steady-state measurement period (default 20m, at most 168h)
  --startup D                  bounded startup period; tunnels open during its first 5/6 (default 30s, at most 1h)
  --progress-interval D        progress line interval (default 5s)
  --results-dir DIR            report directory (default: results/ next to the binary)
  --steps N1,N2,...            stepped load: cumulative client counts per step, strictly increasing, 2-20
                               steps (replaces --clients, --startup and --duration; flags only). Earlier
                               clients keep running; each step opens only its new clients' tunnels
  --step-ramp D                time over which a step's new clients open their tunnels (default 30s)
  --step-duration D            measurement time of each step after its ramp (default 3m)
  --knee-latency-factor X      stepped: a step fails when its canary p95 exceeds both X times step 1's p95
                               and step 1's p95 plus --knee-latency-floor (default 2, range 1-100)
  --knee-latency-floor D       stepped: see --knee-latency-factor (default 100ms, at most 1m)
  --stop-at-knee=true|false    stepped: end the run right after the first step that is not ok (default true)
  --workload slow|hold|throughput|rate
                               slow: paced downloads (default); hold: open the tunnels and keep them mostly
                               idle with a tiny keep-alive probe, to measure connection capacity and idle-
                               tunnel survival; throughput: a few tunnels download unpaced to find the
                               maximum Mbit/s, e.g. --clients 1 --connections-per-client 8 (asked on a
                               terminal when omitted; --mbps-per-client unused in hold and throughput)
  --rate N                     rate workload (open loop): start N new tunnels per second at exact times,
                               whatever the proxy does; each opens, GETs --rate-bytes with Range, closes.
                               --clients, --connections-per-client and --mbps-per-client are not used;
                               with --steps the step values are tunnels per second (asked on a terminal)
  --rate-bytes N               rate: bytes requested per tunnel (default 1024)
  --rate-max-inflight N        rate: generator protection; a start due at this many in-flight tunnels is
                               not made and counts as generator_backlog (default 10000)
  --max-p99 D                  rate: FAIL when the steady total-latency p99 exceeds D (optional)
  --repeat N                   run the same test N times (1-10, default 1) with one set of answers and
                               credentials, then write a summary with medians (tunnelbench-<group>-summary)
  --repeat-pause D             pause between repeated runs so servers recover (default 60s, 0-30m)
  --repeat-max-spread X        summary: a metric whose (max - min) / median exceeds X is noted unstable
                               (default 0.2; a note, not a failure)
  --gen-max-sched-lag D        rate: the generator is SUSPECT (status INVALID) when the scheduling lag p99
                               exceeds D: it could not keep the schedule (default 50ms; per step with --steps)
  --max-bytes SIZE             throughput: stop when total payload reaches SIZE, e.g. 10GB, 500MB
                               (default 10GB; 0 = unlimited). A proxy's metered exit counts every byte twice
  --min-mbps X                 throughput: FAIL when the steady p50 aggregate is below X Mbit/s (optional)
  --saturation-gain X          throughput with --steps: a step whose p50 grows less than X over the previous
                               step is "saturated" (default 0.1 = 10%)
  --hold-probe-interval D      hold: probe each tunnel every D with Range: bytes=0-0 (default 30s, 100ms-1h)
  --direct                     control run: the same workload straight to the file server, no proxy and no
                               credentials (asked as "Mode" on a terminal when omitted); run it first to
                               check the test bench
  --protocol http|socks5       proxy protocol for all tunnels (default http; asked interactively when omitted on a terminal)
  --ca-file FILE               extra PEM CA to trust for an https file URL (system CAs still apply)
  --gen-max-drop-ratio X       generator self-check: steady kernel receive-queue drops / segments received above X
                               marks the generator SUSPECT (status INVALID); 0 <= X < 1 (default 0.0001)
  --gen-max-pressures N        generator self-check: more than N steady TCP memory-pressure events is SUSPECT (default 0)
  --label key=value            tag the run (repeatable, max 20; key a-z 0-9 _ . - up to 32 chars, value up
                               to 200 printable chars), e.g. --label exit=nl --label note=after-tcp-tuning.
                               WARNING: labels are written to the reports in plain text; never put credentials there
  --max-error-rate X           highest steady-state error rate a passing run may have, 0 <= X < 1 (default 0.005)

Host snapshots (read-only, Linux): tunnelbench inspect static --role worker
  (see tunnelbench inspect --help)
Combined report: tunnelbench report --run RUN.json --inspect SNAPSHOT.json ...
  (see tunnelbench report --help)
Shareable copies: tunnelbench redact [--keep-labels k1,k2] FILE...
  (see tunnelbench redact --help)

examples:
  ./tunnelbench --clients 30
  ./tunnelbench --clients 50 --duration 20m
`

// flagValueErr matches the flag package's "invalid value" error so it can be
// rewritten without echoing the offending value (it might be a pasted secret).
var flagValueErr = regexp.MustCompile(`^invalid value ".*" for flag (-\S+): (.*)$`)

// parseFlags parses and fully validates the command line (all workload
// parameters must come from flags or defaults).
func parseFlags(args []string, out io.Writer) (Config, error) {
	cfg, _, err := parseFlagsSet(args, out)
	if err != nil {
		return cfg, err
	}
	return cfg, cfg.validate()
}

// parseFlagsSet parses the command line and reports which flags were given,
// so the missing workload parameters can be asked interactively. Given
// values are validated now; when --clients is missing, a placeholder of 1
// stands in for it, and the caller must run validate again once all
// parameters are known.
func parseFlagsSet(args []string, out io.Writer) (Config, map[string]bool, error) {
	set := map[string]bool{}
	fs := flag.NewFlagSet(toolName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfg := Config{}
	fs.IntVar(&cfg.Clients, "clients", 0, "")
	fs.IntVar(&cfg.ConnsPerClient, "connections-per-client", defaultConnsPerClient, "")
	fs.Float64Var(&cfg.MbpsPerClient, "mbps-per-client", defaultMbpsPerClient, "")
	fs.DurationVar(&cfg.Duration, "duration", defaultDuration, "")
	fs.DurationVar(&cfg.Startup, "startup", defaultStartup, "")
	fs.DurationVar(&cfg.ProgressInterval, "progress-interval", defaultProgress, "")
	fs.StringVar(&cfg.ResultsDir, "results-dir", "", "")
	fs.StringVar(&cfg.CAFile, "ca-file", "", "")
	fs.StringVar(&cfg.Protocol, "protocol", "", "")
	fs.Float64Var(&cfg.MaxErrorRate, "max-error-rate", defaultMaxErrorRate, "")
	fs.Float64Var(&cfg.GenMaxDropRatio, "gen-max-drop-ratio", defaultGenMaxDropRatio, "")
	fs.IntVar(&cfg.GenMaxPressures, "gen-max-pressures", defaultGenMaxPressures, "")
	fs.DurationVar(&cfg.GenMaxSchedLag, "gen-max-sched-lag", defaultGenMaxSchedLag, "")
	fs.IntVar(&cfg.Repeat, "repeat", 1, "")
	fs.DurationVar(&cfg.RepeatPause, "repeat-pause", defaultRepeatPause, "")
	fs.Float64Var(&cfg.RepeatMaxSpread, "repeat-max-spread", defaultRepeatMaxSpread, "")
	fs.Var(labelFlag{&cfg.Labels}, "label", "")
	fs.BoolVar(&cfg.Direct, "direct", false, "")
	fs.StringVar(&cfg.Workload, "workload", workloadSlow, "")
	fs.DurationVar(&cfg.HoldProbeInterval, "hold-probe-interval", defaultHoldProbeInterval, "")
	cfg.MaxBytes = defaultMaxBytes
	fs.Var(byteSizeFlag{&cfg.MaxBytes}, "max-bytes", "")
	fs.Float64Var(&cfg.MinMbps, "min-mbps", 0, "")
	fs.Float64Var(&cfg.SaturationGain, "saturation-gain", defaultSaturationGain, "")
	fs.Float64Var(&cfg.Rate, "rate", 0, "")
	fs.IntVar(&cfg.RateBytes, "rate-bytes", defaultRateBytes, "")
	fs.IntVar(&cfg.RateMaxInflight, "rate-max-inflight", defaultRateMaxInflight, "")
	fs.DurationVar(&cfg.MaxP99, "max-p99", 0, "")
	fs.Var(stepsFlag{&cfg.Steps}, "steps", "")
	fs.DurationVar(&cfg.StepRamp, "step-ramp", defaultStepRamp, "")
	fs.DurationVar(&cfg.StepDuration, "step-duration", defaultStepDuration, "")
	fs.Float64Var(&cfg.KneeLatencyFactor, "knee-latency-factor", defaultKneeLatencyFactor, "")
	fs.DurationVar(&cfg.KneeLatencyFloor, "knee-latency-floor", defaultKneeLatencyFloor, "")
	fs.BoolVar(&cfg.StopAtKnee, "stop-at-knee", true, "")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, usageText)
			return cfg, set, err
		}
		if m := flagValueErr.FindStringSubmatch(err.Error()); m != nil {
			return cfg, set, fmt.Errorf("invalid value for -%s: %s", m[1], m[2])
		}
		return cfg, set, err
	}
	if fs.NArg() > 0 {
		// Deliberately not echoed: a stray positional argument may be a secret.
		return cfg, set, fmt.Errorf("unexpected positional argument(s); credentials and the file URL are entered interactively")
	}
	cfg.Protocol = strings.ToLower(strings.TrimSpace(cfg.Protocol))
	cfg.Workload = strings.ToLower(strings.TrimSpace(cfg.Workload))
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	// Each field is checked on its own now, except a missing --clients (it
	// may still be asked). Cross-field limits are checked here only when
	// all their fields came from flags; otherwise after the questions.
	for _, f := range allFields {
		if f == fieldClients && !set[fieldClients] {
			continue
		}
		if err := cfg.fieldError(f); err != nil {
			return cfg, set, err
		}
	}
	if cfg.Steps != nil {
		// --steps replaces --clients, --startup and --duration.
		for _, f := range []string{fieldClients, fieldStartup, fieldDuration} {
			if set[f] {
				return cfg, set, fmt.Errorf("--%s cannot be combined with --steps (use --step-ramp and --step-duration; the largest step is the client count)", f)
			}
		}
		cfg.Clients = cfg.Steps.Max()
		set[fieldClients] = true // known: never asked, checked like a flag
	}
	for _, f := range []string{"step-ramp", "step-duration", "knee-latency-factor", "knee-latency-floor", "stop-at-knee"} {
		if set[f] && cfg.Steps == nil {
			return cfg, set, fmt.Errorf("--%s needs --steps", f)
		}
	}
	if cfg.Steps != nil {
		if err := cfg.stepError(); err != nil {
			return cfg, set, err
		}
	}
	if set[fieldHoldInterval] && set[fieldWorkload] && cfg.Workload != workloadHold {
		return cfg, set, errors.New("--hold-probe-interval needs --workload hold")
	}
	for _, f := range []string{fieldRate, fieldRateBytes, fieldRateInflight, fieldMaxP99, fieldGenSchedLag} {
		if set[f] && set[fieldWorkload] && cfg.Workload != workloadRate {
			return cfg, set, fmt.Errorf("--%s needs --workload rate", f)
		}
	}
	for _, f := range []string{fieldMaxBytes, fieldMinMbps, fieldSatGain} {
		if set[f] && set[fieldWorkload] && cfg.Workload != workloadThroughput {
			return cfg, set, fmt.Errorf("--%s needs --workload throughput", f)
		}
	}
	if cfg.Direct && set[fieldProtocol] {
		return cfg, set, errors.New("--protocol cannot be combined with --direct (a direct control run uses no proxy)")
	}
	if allSet(set, crossFields) {
		if err := cfg.crossFieldError(); err != nil {
			return cfg, set, err
		}
	}
	return cfg, set, nil
}

func allSet(set map[string]bool, names []string) bool {
	for _, n := range names {
		if !set[n] {
			return false
		}
	}
	return true
}

// Workload field names, as their flags are spelled. fieldError checks one
// field on its own; crossFieldError checks the limits that relate fields.
const (
	fieldClients      = "clients"
	fieldConns        = "connections-per-client"
	fieldMbps         = "mbps-per-client"
	fieldDuration     = "duration"
	fieldStartup      = "startup"
	fieldProgress     = "progress-interval"
	fieldProtocol     = "protocol"
	fieldMaxErrorRate = "max-error-rate"
	fieldGenDropRatio = "gen-max-drop-ratio"
	fieldGenPressures = "gen-max-pressures"
	fieldWorkload     = "workload"
	fieldHoldInterval = "hold-probe-interval"
	fieldMaxBytes     = "max-bytes"
	fieldMinMbps      = "min-mbps"
	fieldSatGain      = "saturation-gain"
	fieldRate         = "rate"
	fieldGenSchedLag  = "gen-max-sched-lag"
	fieldRepeat       = "repeat"
	fieldRepeatPause  = "repeat-pause"
	fieldRepeatSpread = "repeat-max-spread"
	fieldRateBytes    = "rate-bytes"
	fieldRateInflight = "rate-max-inflight"
	fieldMaxP99       = "max-p99"
)

var allFields = []string{fieldClients, fieldConns, fieldMbps, fieldDuration, fieldStartup, fieldProgress, fieldProtocol, fieldMaxErrorRate, fieldGenDropRatio, fieldGenPressures, fieldWorkload, fieldHoldInterval, fieldMinMbps, fieldSatGain, fieldRate, fieldRateBytes, fieldRateInflight, fieldMaxP99, fieldGenSchedLag, fieldRepeat, fieldRepeatPause, fieldRepeatSpread}

// fieldError validates one field independently of every other field.
func (c Config) fieldError(name string) error {
	if c.isRate() && (name == fieldClients || name == fieldConns || name == fieldMbps) {
		return nil // not used by the rate workload
	}
	switch name {
	case fieldRate:
		// With --steps the step values are the rates (tunnels per second).
		if c.isRate() && c.Steps == nil && !(c.Rate > 0 && c.Rate <= maxRate) {
			return fmt.Errorf("--rate is required for the rate workload: new tunnels per second, more than 0 and at most %d", maxRate)
		}
	case fieldRateBytes:
		if c.RateBytes < 1 || c.RateBytes > maxRateBytes {
			return fmt.Errorf("--rate-bytes must be from 1 to %d", maxRateBytes)
		}
	case fieldRateInflight:
		if c.RateMaxInflight < 1 || c.RateMaxInflight > maxRateInflight {
			return fmt.Errorf("--rate-max-inflight must be from 1 to %d", maxRateInflight)
		}
	case fieldMaxP99:
		if c.MaxP99 < 0 || c.MaxP99 > time.Hour {
			return errors.New("--max-p99 must be a duration from 0 to 1h, such as 500ms")
		}
	case fieldClients:
		switch {
		case c.Clients <= 0:
			return errors.New("--clients is required and must be a positive integer")
		case c.Clients > maxClients:
			return fmt.Errorf("--clients must be at most %d", maxClients)
		}
	case fieldConns:
		switch {
		case c.ConnsPerClient <= 0:
			return errors.New("--connections-per-client must be a positive integer")
		case c.ConnsPerClient > maxConnsPerClient:
			return fmt.Errorf("--connections-per-client must be at most %d", maxConnsPerClient)
		}
	case fieldMbps:
		switch {
		case math.IsNaN(c.MbpsPerClient) || math.IsInf(c.MbpsPerClient, 0) || c.MbpsPerClient <= 0:
			return errors.New("--mbps-per-client must be a positive number")
		case c.MbpsPerClient > maxMbpsPerClient:
			return fmt.Errorf("--mbps-per-client must be at most %d", maxMbpsPerClient)
		}
	case fieldDuration:
		switch {
		case c.Duration <= 0:
			return errors.New("--duration must be a positive duration such as 20m or 90s")
		case c.Duration > maxDuration:
			return fmt.Errorf("--duration must be at most %s", maxDuration)
		}
	case fieldStartup:
		switch {
		case c.Startup <= 0:
			return errors.New("--startup must be a positive duration such as 30s")
		case c.Startup > maxStartup:
			return fmt.Errorf("--startup must be at most %s", maxStartup)
		}
	case fieldProgress:
		if c.ProgressInterval < 100*time.Millisecond {
			return errors.New("--progress-interval must be at least 100ms")
		}
	case fieldProtocol:
		if c.Protocol != "" && c.Protocol != protoHTTP && c.Protocol != protoSOCKS5 {
			return errors.New("--protocol must be http or socks5")
		}
	case fieldWorkload:
		if c.Workload != workloadSlow && c.Workload != workloadHold && c.Workload != workloadThroughput && c.Workload != workloadRate {
			return errors.New("--workload must be slow, hold, throughput or rate")
		}
	case fieldMinMbps:
		if math.IsNaN(c.MinMbps) || math.IsInf(c.MinMbps, 0) || c.MinMbps < 0 || c.MinMbps > 1e6 {
			return errors.New("--min-mbps must be a number from 0 to 1000000 (Mbit/s)")
		}
	case fieldSatGain:
		if !(c.SaturationGain >= 0 && c.SaturationGain < 10) {
			return errors.New("--saturation-gain must be a fraction from 0 up to (not including) 10, such as 0.1")
		}
	case fieldHoldInterval:
		if c.HoldProbeInterval < 100*time.Millisecond || c.HoldProbeInterval > time.Hour {
			return errors.New("--hold-probe-interval must be a duration from 100ms to 1h, such as 30s")
		}
	case fieldGenDropRatio:
		if !(c.GenMaxDropRatio >= 0 && c.GenMaxDropRatio < 1) {
			return errors.New("--gen-max-drop-ratio must be a fraction from 0 up to (not including) 1, such as 0.0001")
		}
	case fieldRepeat:
		if c.Repeat < 1 || c.Repeat > maxRepeat {
			return fmt.Errorf("--repeat must be from 1 to %d", maxRepeat)
		}
	case fieldRepeatPause:
		if c.RepeatPause < 0 || c.RepeatPause > 30*time.Minute {
			return errors.New("--repeat-pause must be a duration from 0 to 30m, such as 60s")
		}
	case fieldRepeatSpread:
		if !(c.RepeatMaxSpread >= 0 && c.RepeatMaxSpread <= 100) {
			return errors.New("--repeat-max-spread must be a number from 0 to 100, such as 0.2")
		}
	case fieldGenSchedLag:
		if c.GenMaxSchedLag <= 0 || c.GenMaxSchedLag > time.Minute {
			return errors.New("--gen-max-sched-lag must be a duration above 0 and at most 1m, such as 50ms")
		}
	case fieldGenPressures:
		if c.GenMaxPressures < 0 {
			return errors.New("--gen-max-pressures must be a whole number of at least 0")
		}
	case fieldMaxErrorRate:
		// NaN fails both comparisons' negation; +Inf fails < 1.
		if !(c.MaxErrorRate >= 0 && c.MaxErrorRate < 1) {
			return errors.New("--max-error-rate must be a fraction from 0 up to (not including) 1, such as 0.005")
		}
	}
	return nil
}

// stepError validates the stepped-load timing (the plan itself is checked
// when --steps is parsed).
func (c Config) stepError() error {
	switch {
	case c.StepRamp <= 0 || c.StepRamp > maxStartup:
		return fmt.Errorf("--step-ramp must be a positive duration of at most %s", maxStartup)
	case c.StepDuration <= 0 || c.StepDuration > maxDuration:
		return fmt.Errorf("--step-duration must be a positive duration of at most %s", maxDuration)
	case time.Duration(len(c.Steps.Counts))*(c.StepRamp+c.StepDuration) > maxDuration:
		return fmt.Errorf("a stepped run must last at most %s in total", maxDuration)
	case !(c.KneeLatencyFactor >= 1 && c.KneeLatencyFactor <= maxKneeLatencyFactor):
		return fmt.Errorf("--knee-latency-factor must be a number from 1 to %d, such as 2", maxKneeLatencyFactor)
	case c.KneeLatencyFloor < 0 || c.KneeLatencyFloor > time.Minute:
		return errors.New("--knee-latency-floor must be a duration from 0 to 1m, such as 100ms")
	}
	return nil
}

// crossFieldError checks the limits that depend on several fields. It is
// meaningful only once every field involved holds its final value.
func (c Config) crossFieldError() error {
	switch {
	case c.TotalTunnels() > maxTotalTunnels:
		return fmt.Errorf("total tunnels (clients x connections-per-client) must be at most %d", maxTotalTunnels)
	case c.Workload == workloadSlow && c.BytesPerSecPerTunnel() < 1: // only slow is paced
		return errors.New("per-tunnel rate is below 1 byte/s; raise --mbps-per-client or lower --connections-per-client")
	}
	return nil
}

// crossFields are the fields crossFieldError depends on.
var crossFields = []string{fieldClients, fieldConns, fieldMbps}

// validate checks every field, then the cross-field limits.
func (c Config) validate() error {
	for _, f := range allFields {
		if err := c.fieldError(f); err != nil {
			return err
		}
	}
	return c.crossFieldError()
}
