package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Inputs are the interactively supplied connection details. They live only in
// memory; nothing here is written to reports or logs except host, port and
// the sanitized file URL.
type Inputs struct {
	Workload  string // workloadSlow or workloadHold
	Protocol  string // protoHTTP or protoSOCKS5
	ProxyHost string
	ProxyPort int
	Username  string
	Password  string
	FileURL   *url.URL
}

// termGuard lets the signal handler restore terminal echo if the user
// presses Ctrl+C while the password prompt has echo disabled.
var termGuard struct {
	mu      sync.Mutex
	restore func()
}

func restoreTerminal() {
	termGuard.mu.Lock()
	defer termGuard.mu.Unlock()
	if termGuard.restore != nil {
		termGuard.restore()
		termGuard.restore = nil
	}
}

type prompter struct {
	in  *bufio.Reader
	out io.Writer
	fd  int
	tty bool
	// protocol is the --protocol value; "" asks on a terminal and otherwise
	// selects http, so piped input keeps its five lines.
	protocol string
	// directSet is true when --direct was given (direct is then its value);
	// otherwise a terminal user is asked and piped input means proxy mode.
	directSet, direct bool
	// workloadSet is true when --workload was given (workload is its value);
	// otherwise a terminal user is asked and piped input means slow.
	workloadSet bool
	workload    string
	// asked records which optional questions (by flag name) were answered,
	// for the report's per-parameter source.
	asked map[string]bool
}

func (p *prompter) markAsked(name string) {
	if p.asked == nil {
		p.asked = map[string]bool{}
	}
	p.asked[name] = true
}

const maxPromptAttempts = 3

var errInputEnded = errors.New("input ended before all fields were entered")

func (p *prompter) collect() (Inputs, error) {
	var in Inputs
	var err error
	direct := p.direct
	if !p.directSet && p.tty {
		mode, err := ask(p, "Mode [proxy/direct] (default proxy): ", false, parseMode)
		if err != nil {
			return in, fmt.Errorf("mode: %w", err)
		}
		direct = mode == modeDirect
		p.markAsked(fieldDirect)
	}
	in.Workload = workloadSlow
	if p.workloadSet {
		in.Workload = p.workload
	} else if p.tty {
		if in.Workload, err = ask(p, "Workload [slow/hold/throughput/rate] (default slow): ", false, parseWorkload); err != nil {
			return in, fmt.Errorf("workload: %w", err)
		}
		p.markAsked(fieldWorkload)
	}
	if direct {
		// Control run: no proxy questions at all.
		in.Protocol = protoDirect
		if in.FileURL, err = ask(p, "Test file URL: ", false, parseFileURL); err != nil {
			return in, fmt.Errorf("test file URL: %w", err)
		}
		return in, nil
	}
	switch {
	case p.protocol != "":
		in.Protocol = p.protocol
	case p.tty:
		if in.Protocol, err = ask(p, "Protocol [http/socks5] (default http): ", false, parseProtocol); err != nil {
			return in, fmt.Errorf("protocol: %w", err)
		}
		p.markAsked(fieldProtocol)
	default:
		in.Protocol = protoHTTP
	}
	if in.ProxyHost, err = ask(p, "Proxy host: ", false, parseProxyHost); err != nil {
		return in, fmt.Errorf("proxy host: %w", err)
	}
	if in.ProxyPort, err = ask(p, "Proxy port for the selected protocol: ", false, parsePort); err != nil {
		return in, fmt.Errorf("proxy port: %w", err)
	}
	if in.Username, err = ask(p, "Proxy username: ", false, usernameParser(in.Protocol)); err != nil {
		return in, fmt.Errorf("proxy username: %w", err)
	}
	if in.Password, err = ask(p, "Proxy password (hidden): ", true, passwordParser(in.Protocol)); err != nil {
		return in, fmt.Errorf("proxy password: %w", err)
	}
	if in.FileURL, err = ask(p, "Test file URL: ", false, parseFileURL); err != nil {
		return in, fmt.Errorf("test file URL: %w", err)
	}
	return in, nil
}

// ask re-prompts on an interactive terminal; with piped input the first
// invalid value is fatal. Validation errors never contain the entered value.
func ask[T any](p *prompter, label string, secret bool, parse func(string) (T, error)) (T, error) {
	var zero T
	for attempt := 1; ; attempt++ {
		fmt.Fprint(p.out, label)
		line, err := p.readLine(secret)
		if err != nil {
			return zero, err
		}
		v, err := parse(line)
		if err == nil {
			return v, nil
		}
		if !p.tty || attempt >= maxPromptAttempts {
			return zero, err
		}
		fmt.Fprintf(p.out, "  invalid: %v; try again\n", err)
	}
}

func (p *prompter) readLine(secret bool) (string, error) {
	if secret && p.tty {
		restore, err := disableEcho(p.fd)
		if err != nil {
			return "", fmt.Errorf("cannot disable terminal echo: %w", err)
		}
		termGuard.mu.Lock()
		termGuard.restore = restore
		termGuard.mu.Unlock()
		defer func() {
			restoreTerminal()
			fmt.Fprintln(p.out) // the user's Enter was not echoed
		}()
	}
	line, err := p.in.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if errors.Is(err, io.EOF) {
			return "", errInputEnded
		}
		return "", fmt.Errorf("reading input: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

const (
	modeProxy   = "proxy"
	modeDirect  = "direct"
	fieldDirect = "direct"
)

func parseWorkload(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", workloadSlow:
		return workloadSlow, nil
	case workloadHold:
		return workloadHold, nil
	case workloadThroughput:
		return workloadThroughput, nil
	case workloadRate:
		return workloadRate, nil
	}
	return "", errors.New("workload must be slow, hold, throughput or rate")
}

func parseMode(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", modeProxy:
		return modeProxy, nil
	case modeDirect:
		return modeDirect, nil
	}
	return "", errors.New("mode must be proxy or direct")
}

func parseProtocol(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", protoHTTP:
		return protoHTTP, nil
	case protoSOCKS5:
		return protoSOCKS5, nil
	}
	return "", errors.New("protocol must be http or socks5")
}

func parseProxyHost(s string) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", errors.New("host is empty")
	case strings.Contains(s, "://"):
		return "", errors.New("enter only the host name or IP, without http:// or socks5://")
	case strings.ContainsAny(s, "/@ \t"):
		return "", errors.New("enter only the host name or IP (no path, credentials or spaces)")
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	if net.ParseIP(s) != nil {
		return s, nil
	}
	if strings.Contains(s, ":") {
		return "", errors.New("enter the port separately at the next prompt")
	}
	if len(s) > 253 {
		return "", errors.New("host name is too long")
	}
	for _, r := range s {
		if !(r == '-' || r == '.' || r == '_' || r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r))) {
			return "", errors.New("host name contains invalid characters")
		}
	}
	return s, nil
}

func parsePort(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 || n > 65535 {
		return 0, errors.New("port must be an integer from 1 to 65535")
	}
	return n, nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// Credentials are taken verbatim (only the line terminator is removed), so
// spaces and any special characters are preserved exactly.
func parseUsername(s string) (string, error) {
	switch {
	case s == "":
		return "", errors.New("username is empty")
	case strings.Contains(s, ":"):
		return "", errors.New("username must not contain ':' (HTTP Basic authentication)")
	case hasControl(s):
		return "", errors.New("username contains control characters")
	}
	return s, nil
}

// maxSOCKSCredential is the RFC 1929 limit for username and password.
const maxSOCKSCredential = 255

// usernameParser applies the HTTP Basic rule (no ':') for http and the
// RFC 1929 length limit for socks5.
func usernameParser(proto string) func(string) (string, error) {
	if proto != protoSOCKS5 {
		return parseUsername
	}
	return func(s string) (string, error) {
		switch {
		case s == "":
			return "", errors.New("username is empty")
		case len(s) > maxSOCKSCredential:
			return "", fmt.Errorf("username must be at most %d bytes for SOCKS5", maxSOCKSCredential)
		case hasControl(s):
			return "", errors.New("username contains control characters")
		}
		return s, nil
	}
}

func passwordParser(proto string) func(string) (string, error) {
	if proto != protoSOCKS5 {
		return parsePassword
	}
	return func(s string) (string, error) {
		if len(s) > maxSOCKSCredential {
			return "", fmt.Errorf("password must be at most %d bytes for SOCKS5", maxSOCKSCredential)
		}
		return parsePassword(s)
	}
}

func parsePassword(s string) (string, error) {
	switch {
	case s == "":
		return "", errors.New("password is empty")
	case hasControl(s):
		return "", errors.New("password contains control characters")
	}
	return s, nil
}

func parseFileURL(s string) (*url.URL, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("URL is empty")
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, errors.New("URL is malformed")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, errors.New("URL must start with http:// or https://")
	case u.Opaque != "" || u.Hostname() == "":
		return nil, errors.New("URL must include a host, e.g. http://203.0.113.10:8080/test-100MiB.bin")
	case u.User != nil:
		return nil, errors.New("URL must not contain credentials")
	}
	if p := u.Port(); p != "" {
		if _, err := parsePort(p); err != nil {
			return nil, errors.New("URL port must be from 1 to 65535")
		}
	}
	u.Fragment, u.RawFragment = "", ""
	return u, nil
}

// displayURL is the form of the file URL that may appear in output and
// reports: no userinfo, no fragment, query replaced.
func displayURL(u *url.URL) string {
	c := *u
	c.User = nil
	c.Fragment, c.RawFragment = "", ""
	if c.RawQuery != "" {
		c.RawQuery = "QUERY-REDACTED"
	}
	return c.String()
}

// collectWorkload asks, on a terminal only, for each workload parameter
// whose flag was not given (set), showing the current default and accepting
// it on empty input. Each answer is checked with that field's own rules
// (Config.fieldError) and re-asked when invalid, up to maxPromptAttempts.
// Cross-field limits are checked by the caller after all values are known.
// With piped input nothing is asked: flags and defaults apply, and the
// caller's final validate rejects a missing --clients.
func (p *prompter) collectWorkload(cfg *Config, set map[string]bool) error {
	if !p.tty {
		return nil
	}
	steps := []struct {
		flag, label string
		def         string // "" means no default (answer required)
		apply       func(c *Config, s string) error
	}{
		{"clients", "Virtual customers (clients): ", "", func(c *Config, s string) error {
			n, err := parseIntAnswer(s)
			c.Clients = n
			return err
		}},
		{"connections-per-client", "Connections per client", strconv.Itoa(cfg.ConnsPerClient), func(c *Config, s string) error {
			n, err := parseIntAnswer(s)
			c.ConnsPerClient = n
			return err
		}},
		{"mbps-per-client", "Mbit/s per client", strconv.FormatFloat(cfg.MbpsPerClient, 'g', -1, 64), func(c *Config, s string) error {
			x, err := parseFloatAnswer(s)
			c.MbpsPerClient = x
			return err
		}},
		{"duration", "Steady-state duration", fmtDurationShort(cfg.Duration), func(c *Config, s string) error {
			d, err := parseDurationAnswer(s)
			c.Duration = d
			return err
		}},
		{"startup", "Startup period", fmtDurationShort(cfg.Startup), func(c *Config, s string) error {
			d, err := parseDurationAnswer(s)
			c.Startup = d
			return err
		}},
		{"max-error-rate", "Max steady-state error rate (fraction)", strconv.FormatFloat(cfg.MaxErrorRate, 'g', -1, 64), func(c *Config, s string) error {
			x, err := parseFloatAnswer(s)
			c.MaxErrorRate = x
			return err
		}},
	}
	if cfg.isRate() {
		// Rate replaces clients, connections and Mbit/s with one question.
		rateStep := steps[0]
		rateStep.flag, rateStep.label, rateStep.def = fieldRate, "New tunnels per second: ", ""
		rateStep.apply = func(c *Config, s string) error {
			x, err := parseFloatAnswer(s)
			c.Rate = x
			return err
		}
		steps = append(steps[:1:1], steps[3:]...)
		steps[0] = rateStep
	}
	for _, st := range steps {
		if set[st.flag] || (st.flag == fieldRate && cfg.Steps != nil) {
			continue
		}
		if cfg.Steps != nil && (st.flag == fieldDuration || st.flag == fieldStartup) {
			continue // replaced by --step-ramp / --step-duration
		}
		if (cfg.Workload == workloadHold || cfg.Workload == workloadThroughput) && st.flag == fieldMbps {
			continue // hold downloads nothing; throughput is unpaced
		}
		label := st.label
		if st.def != "" {
			label = fmt.Sprintf("%s (default %s): ", st.label, st.def)
		}
		next, err := ask(p, label, false, func(line string) (Config, error) {
			c := *cfg
			s := strings.TrimSpace(line)
			if s == "" {
				if st.def == "" {
					return c, errors.New("a value is required")
				}
				s = st.def
			}
			if err := st.apply(&c, s); err != nil {
				return c, err
			}
			// Only this answer's own rules: limits relating several fields
			// are checked once every value is final (see main).
			return c, c.fieldError(st.flag)
		})
		if err != nil {
			return fmt.Errorf("%s: %w", strings.TrimSuffix(strings.TrimSpace(st.label), ":"), err)
		}
		*cfg = next
		p.markAsked(st.flag)
	}
	return nil
}

// The answer parsers never echo the entered value.
func parseIntAnswer(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.New("enter a whole number")
	}
	return n, nil
}

func parseFloatAnswer(s string) (float64, error) {
	x, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, errors.New("enter a number with a decimal point, such as 3 or 2.5")
	}
	return x, nil
}

func parseDurationAnswer(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, errors.New("enter a duration such as 90s, 20m or 1h30m")
	}
	return d, nil
}

// fmtDurationShort prints 20m0s as 20m and 1h0m0s as 1h.
func fmtDurationShort(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
