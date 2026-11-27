package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	dialTimeout    = 15 * time.Second
	connectTimeout = 30 * time.Second // CONNECT response: gateway -> worker -> exit -> target dial
	tlsTimeout     = 30 * time.Second
	userAgent      = "proxy-capacity/1"
)

// Proxy protocols selectable with --protocol or the first prompt.
const (
	protoHTTP   = "http"
	protoSOCKS5 = "socks5"
	// protoDirect is the control mode (--direct): plain TCP straight to the
	// file server, no proxy, no credentials.
	protoDirect = "direct"
)

// handshakeLabel names the proxy handshake step of protocol proto for
// human-readable output ("CONNECT" or "SOCKS5").
func handshakeLabel(proto string) string {
	switch proto {
	case protoSOCKS5:
		return "SOCKS5"
	case protoDirect:
		return "direct"
	}
	return "CONNECT"
}

// protocolDescription is the report's target protocol line.
func protocolDescription(proto string) string {
	if proto == protoDirect {
		return "direct to the file server (control run, no proxy); HTTP/1.1 on each connection; no HTTP/2; no compression"
	}
	if proto == protoSOCKS5 {
		return "SOCKS5 (RFC 1928, username/password auth RFC 1929); HTTP/1.1 inside each tunnel; no HTTP/2; no compression"
	}
	return "HTTP CONNECT; HTTP/1.1 inside each tunnel; no HTTP/2; no compression"
}

// Endpoint describes where tunnels go. It contains no credentials.
type Endpoint struct {
	ProxyHost  string
	ProxyPort  int
	Scheme     string // http or https
	TargetHost string // host name or IP of the file server, no brackets
	Authority  string // host:port used in CONNECT
	HostHeader string
	RequestURI string
	DisplayURL string
}

// Dialer opens explicit HTTP CONNECT or SOCKS5 tunnels through the supplied
// proxy. It never consults HTTP_PROXY/HTTPS_PROXY/NO_PROXY and connects to
// the target directly only in the --direct control mode (direct = true),
// where proxyAddr is the file server's own host:port.
type Dialer struct {
	ep         Endpoint
	proxyAddr  string
	authHeader string // "Basic <token>": only ever written into CONNECT requests
	// SOCKS5 (RFC 1928 + RFC 1929). socksAuth is the prebuilt username/password
	// sub-negotiation request, nil when the credentials do not fit RFC 1929
	// (1..255 bytes each); it is only ever written to the proxy. socksConnect
	// is the prebuilt CONNECT request. socks selects SOCKS5 instead of HTTP
	// CONNECT; it is set only by enableSOCKS5.
	socks        bool
	direct       bool // control mode: no proxy, no handshake
	socksAuth    []byte
	socksConnect []byte
	tlsConfig    *tls.Config
	red          *redactor
	getRequest   string
	// handshakeTimeout bounds the proxy handshake (CONNECT reply, or the
	// whole SOCKS5 exchange); 0 means connectTimeout. Tests shorten it.
	handshakeTimeout time.Duration
}

type openTimings struct {
	tcp    time.Duration // TCP connect to the gateway (includes DNS)
	tunnel time.Duration // TCP connect + CONNECT answered with 200
	tls    time.Duration // TLS handshake with the file server inside the tunnel
}

// benchError carries a fixed category (safe to aggregate) and a sanitized
// free-text detail.
type benchError struct {
	Category string
	Detail   string
}

func (e *benchError) Error() string {
	if e.Detail == "" {
		return e.Category
	}
	return e.Category + ": " + e.Detail
}

func newDialer(in Inputs, caFile string) (*Dialer, error) {
	u := in.FileURL
	host, port := u.Hostname(), u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	ep := Endpoint{
		ProxyHost:  in.ProxyHost,
		ProxyPort:  in.ProxyPort,
		Scheme:     u.Scheme,
		TargetHost: host,
		Authority:  net.JoinHostPort(host, port),
		HostHeader: u.Host,
		RequestURI: u.RequestURI(),
		DisplayURL: displayURL(u),
	}
	d := &Dialer{
		ep:         ep,
		proxyAddr:  net.JoinHostPort(in.ProxyHost, strconv.Itoa(in.ProxyPort)),
		authHeader: "Basic " + base64.StdEncoding.EncodeToString([]byte(in.Username+":"+in.Password)),
		red:        newRedactor(in.Username, in.Password),
		socksAuth:  socksAuthRequest(in.Username, in.Password),
	}
	d.getRequest = d.buildGET("")
	if in.Protocol == protoDirect {
		d.direct, d.proxyAddr = true, ep.Authority
		d.authHeader, d.socksAuth = "", nil // no credentials exist in this mode
	} else if in.Protocol == protoSOCKS5 {
		if err := d.enableSOCKS5(); err != nil {
			return nil, err
		}
		d.authHeader = "" // never sent on the SOCKS5 path; keep no copy
	} else {
		d.socksAuth = nil
	}
	if ep.Scheme == "https" {
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, fmt.Errorf("reading --ca-file: %w", err)
			}
			if !roots.AppendCertsFromPEM(pem) {
				return nil, errors.New("--ca-file contains no PEM certificates")
			}
		}
		d.tlsConfig = &tls.Config{
			ServerName: host,
			RootCAs:    roots,
			MinVersion: tls.VersionTLS12,
			// HTTP/1.1 only: one request stream per tunnel, no HTTP/2 multiplexing.
			NextProtos:         []string{"http/1.1"},
			ClientSessionCache: tls.NewLRUClientSessionCache(1024),
		}
	}
	return d, nil
}

func (d *Dialer) buildGET(extraHeaders string) string {
	var b strings.Builder
	b.WriteString("GET " + d.ep.RequestURI + " HTTP/1.1\r\n")
	b.WriteString("Host: " + d.ep.HostHeader + "\r\n")
	b.WriteString("User-Agent: " + userAgent + "\r\n")
	b.WriteString("Accept: */*\r\n")
	b.WriteString("Accept-Encoding: identity\r\n") // no compression: payload bytes == file bytes
	b.WriteString("Connection: keep-alive\r\n")
	b.WriteString(extraHeaders)
	b.WriteString("\r\n")
	return b.String()
}

var getRequestTemplate = &http.Request{Method: http.MethodGet}

// protocol returns the selected proxy protocol (protoHTTP or protoSOCKS5).
func (d *Dialer) protocol() string {
	if d.direct {
		return protoDirect
	}
	if d.socks {
		return protoSOCKS5
	}
	return protoHTTP
}

// Open dials the proxy, establishes a CONNECT or SOCKS5 tunnel to the file server and,
// for https, completes certificate-validated TLS inside the tunnel.
func (d *Dialer) Open(ctx context.Context) (net.Conn, openTimings, error) {
	var tm openTimings
	// SO_RCVBUF is deliberately left at the kernel default. A small locked
	// buffer (tried: 8-16 KiB) made Linux drop data from slowly read
	// sockets, and retransmission backoff then stalled tunnels for
	// seconds. With defaults each new tunnel buffers ~100 KB on arrival;
	// pacing applies to the application reads after that.
	nd := net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	start := time.Now()
	raw, err := nd.DialContext(ctx, "tcp", d.proxyAddr)
	if err != nil {
		return nil, tm, d.classifyDial(err)
	}
	tm.tcp = time.Since(start)
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()

	if d.direct {
		// No proxy handshake: the "tunnel" is the TCP connection itself.
		tm.tunnel = tm.tcp
		return d.finishOpen(ctx, raw, tm, stop)
	}
	hs := d.handshakeTimeout
	if hs <= 0 {
		hs = connectTimeout
	}
	_ = raw.SetDeadline(time.Now().Add(hs))
	if d.socks {
		err = d.socks5Handshake(raw)
	} else {
		err = d.httpConnect(raw)
	}
	if err != nil {
		raw.Close()
		return nil, tm, err
	}
	tm.tunnel = time.Since(start)
	_ = raw.SetDeadline(time.Time{})
	return d.finishOpen(ctx, raw, tm, stop)
}

// finishOpen runs the TLS step for https (identical for every mode) and the
// cancellation check on an established tunnel or direct connection.
func (d *Dialer) finishOpen(ctx context.Context, raw net.Conn, tm openTimings, stop func() bool) (net.Conn, openTimings, error) {
	conn := raw
	if d.tlsConfig != nil {
		t0 := time.Now()
		tc := tls.Client(raw, d.tlsConfig)
		hctx, cancel := context.WithTimeout(ctx, tlsTimeout)
		err := tc.HandshakeContext(hctx)
		cancel()
		if err != nil {
			raw.Close()
			return nil, tm, d.classifyTLS(err)
		}
		tm.tls = time.Since(t0)
		conn = tc
	}
	if !stop() {
		conn.Close()
		return nil, tm, &benchError{"canceled", ""}
	}
	return conn, tm, nil
}

// httpConnect performs the HTTP CONNECT exchange on raw, whose deadline the
// caller has set. On error the caller closes raw.
func (d *Dialer) httpConnect(raw net.Conn) error {
	req := "CONNECT " + d.ep.Authority + " HTTP/1.1\r\n" +
		"Host: " + d.ep.Authority + "\r\n" +
		"Proxy-Authorization: " + d.authHeader + "\r\n" +
		"User-Agent: " + userAgent + "\r\n\r\n"
	if _, err := io.WriteString(raw, req); err != nil {
		return d.classifyConnect(err)
	}
	br := bufio.NewReaderSize(raw, 1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return d.classifyConnect(err)
	}
	if resp.StatusCode != http.StatusOK {
		cat := fmt.Sprintf("proxy_connect_status_%d", resp.StatusCode)
		if resp.StatusCode == http.StatusProxyAuthRequired {
			cat = "proxy_auth_rejected_407"
		}
		return &benchError{cat, d.red.clean("proxy answered CONNECT with " + resp.Status)}
	}
	if br.Buffered() > 0 {
		return &benchError{"proxy_protocol_error", "unexpected bytes after CONNECT response"}
	}
	return nil
}

func isTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isPeerClosed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func (d *Dialer) wrap(cat string, err error) *benchError {
	return &benchError{Category: cat, Detail: d.red.clean(err.Error())}
}

func (d *Dialer) classifyDial(err error) *benchError {
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr):
		return d.wrap("dns_error", err)
	case errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE):
		return d.wrap("local_fd_exhausted", err)
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return d.wrap("local_ports_exhausted", err)
	case isTimeout(err):
		return d.wrap("dial_timeout", err)
	case errors.Is(err, syscall.ECONNREFUSED):
		return d.wrap("dial_refused", err)
	case errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH):
		return d.wrap("dial_unreachable", err)
	}
	return d.wrap("dial_error", err)
}

func (d *Dialer) classifyConnect(err error) *benchError {
	switch {
	case isTimeout(err):
		return d.wrap("proxy_connect_timeout", err)
	case isPeerClosed(err):
		return d.wrap("proxy_closed_during_connect", err)
	}
	return d.wrap("proxy_protocol_error", err)
}

func (d *Dialer) classifyTLS(err error) *benchError {
	var certErr *tls.CertificateVerificationError
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	switch {
	case errors.As(err, &certErr) || errors.As(err, &unknownCA) || errors.As(err, &hostErr) || errors.As(err, &invalid):
		return d.wrap("tls_certificate_invalid", err)
	case isTimeout(err):
		return d.wrap("tls_handshake_timeout", err)
	}
	return d.wrap("tls_handshake_error", err)
}

// connReader records the first error the connection itself returned, so a
// response that broke off can be told apart from a malformed one: the HTTP
// parser reports both a truncated header line and garbage as format errors.
type connReader struct {
	r   io.Reader
	err error
}

func (c *connReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil && c.err == nil {
		c.err = err
	}
	return n, err
}

func newResponseReader(conn net.Conn, size int) (*bufio.Reader, *connReader) {
	cr := &connReader{r: conn}
	return bufio.NewReaderSize(cr, size), cr
}

// readResponse reads the next response header. idleClose is true only when
// the connection ended with a clean EOF before any byte of the response
// arrived; err is then set as well, and only the caller can decide whether
// that is a normal end of a reused keep-alive connection. A reset, or a close
// after some bytes of the status line or headers, is always an error.
func (d *Dialer) readResponse(br *bufio.Reader, cr *connReader) (resp *http.Response, idleClose bool, err error) {
	if _, err := br.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, true, d.wrap("http_closed_before_response", err)
		}
		return nil, false, d.classifyHeader(err, nil, false)
	}
	resp, err = http.ReadResponse(br, getRequestTemplate)
	if err != nil {
		return nil, false, d.classifyHeader(err, cr.err, true)
	}
	return resp, false, nil
}

// classifyHeader categorizes a failure while waiting for or reading response
// headers. connErr is how the connection ended, if it did; started says
// whether any response bytes had arrived.
func (d *Dialer) classifyHeader(err, connErr error, started bool) *benchError {
	both := errors.Join(err, connErr)
	switch {
	case isTimeout(both):
		return d.wrap("http_header_timeout", err)
	case errors.Is(both, syscall.ECONNRESET):
		return d.wrap("http_connection_reset", err)
	case errors.Is(both, io.EOF) || errors.Is(both, io.ErrUnexpectedEOF):
		if started {
			return d.wrap("http_response_truncated", err)
		}
		return d.wrap("http_closed_before_response", err)
	}
	return d.wrap("http_protocol_error", err)
}

func (d *Dialer) classifyBody(err error) *benchError {
	switch {
	case isTimeout(err):
		return d.wrap("body_stall_timeout", err)
	case errors.Is(err, syscall.ECONNRESET):
		return d.wrap("body_connection_reset", err)
	case errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		return d.wrap("body_truncated", err)
	}
	return d.wrap("body_read_error", err)
}

func (d *Dialer) statusError(resp *http.Response) *benchError {
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return &benchError{
			fmt.Sprintf("http_redirect_%d", resp.StatusCode),
			d.red.clean("redirect not followed; Location: " + resp.Header.Get("Location")),
		}
	}
	return &benchError{fmt.Sprintf("http_status_%d", resp.StatusCode), d.red.clean(resp.Status)}
}

// ---- SOCKS5 (RFC 1928, username/password auth per RFC 1929) ----

const (
	socksVersion        = 0x05
	socksAuthVersion    = 0x01 // RFC 1929 sub-negotiation version
	socksMethodUserPass = 0x02
	socksMethodNone     = 0xFF // "no acceptable methods"
	socksCmdConnect     = 0x01
	socksATYPIPv4       = 0x01
	socksATYPDomain     = 0x03
	socksATYPIPv6       = 0x04
)

// socksReplyText names the RFC 1928 section 6 reply codes.
var socksReplyText = map[byte]string{
	0x01: "general SOCKS server failure",
	0x02: "connection not allowed by ruleset",
	0x03: "network unreachable",
	0x04: "host unreachable",
	0x05: "connection refused",
	0x06: "TTL expired",
	0x07: "command not supported",
	0x08: "address type not supported",
}

// socksAuthRequest builds the RFC 1929 request, or returns nil when either
// credential is empty or longer than 255 bytes.
func socksAuthRequest(user, pass string) []byte {
	if len(user) < 1 || len(user) > 255 || len(pass) < 1 || len(pass) > 255 {
		return nil
	}
	b := make([]byte, 0, 3+len(user)+len(pass))
	b = append(b, socksAuthVersion, byte(len(user)))
	b = append(b, user...)
	b = append(b, byte(len(pass)))
	return append(b, pass...)
}

// socksConnectRequest builds the CONNECT request for host:port. A literal
// IPv4 or IPv6 address is sent as such; anything else is sent as a domain
// name for the proxy to resolve, so the generator never resolves the target.
func socksConnectRequest(host string, port int) ([]byte, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("target port %d out of range", port)
	}
	b := []byte{socksVersion, socksCmdConnect, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			b = append(append(b, socksATYPIPv4), v4...)
		} else {
			b = append(append(b, socksATYPIPv6), ip.To16()...)
		}
	} else {
		if len(host) < 1 || len(host) > 255 {
			return nil, errors.New("target host name must be 1..255 bytes for SOCKS5")
		}
		b = append(b, socksATYPDomain, byte(len(host)))
		b = append(b, host...)
	}
	return append(b, byte(port>>8), byte(port)), nil
}

// enableSOCKS5 switches Open from HTTP CONNECT to SOCKS5. It fails when the
// credentials or the target cannot be expressed in SOCKS5.
func (d *Dialer) enableSOCKS5() error {
	if d.socksAuth == nil {
		return errors.New("SOCKS5 username and password must each be 1..255 bytes (RFC 1929)")
	}
	_, portStr, err := net.SplitHostPort(d.ep.Authority)
	if err != nil {
		return fmt.Errorf("target authority: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("target port: %w", err)
	}
	req, err := socksConnectRequest(d.ep.TargetHost, port)
	if err != nil {
		return err
	}
	d.socksConnect, d.socks = req, true
	return nil
}

// socks5Handshake runs greeting, username/password sub-negotiation and
// CONNECT on raw, whose deadline the caller has set. Each step waits for the
// server's answer before the next is sent. raw is read unbuffered and the
// reply is consumed exactly, so any early target bytes stay in the socket for
// the TLS or HTTP layer. On error the caller closes raw.
func (d *Dialer) socks5Handshake(raw net.Conn) error {
	var buf [262]byte // largest reply: 4 header + 1 len + 255 domain + 2 port

	// Greeting: offer only username/password.
	if _, err := raw.Write([]byte{socksVersion, 1, socksMethodUserPass}); err != nil {
		return d.classifySOCKS(err)
	}
	if _, err := io.ReadFull(raw, buf[:2]); err != nil {
		return d.classifySOCKS(err)
	}
	switch {
	case buf[0] != socksVersion:
		return &benchError{"socks_protocol_error", fmt.Sprintf("greeting reply version 0x%02x, want 0x05", buf[0])}
	case buf[1] == socksMethodNone:
		return &benchError{"socks_auth_rejected", "proxy accepts none of the offered methods (username/password only)"}
	case buf[1] != socksMethodUserPass:
		return &benchError{"socks_protocol_error", fmt.Sprintf("proxy selected method 0x%02x, which was not offered", buf[1])}
	}

	// RFC 1929 sub-negotiation.
	if _, err := raw.Write(d.socksAuth); err != nil {
		return d.classifySOCKS(err)
	}
	if _, err := io.ReadFull(raw, buf[:2]); err != nil {
		return d.classifySOCKS(err)
	}
	// RFC 1929: the sub-negotiation reply version is 0x01; nothing else.
	if buf[0] != socksAuthVersion {
		return &benchError{"socks_protocol_error", fmt.Sprintf("auth reply version 0x%02x, want 0x01", buf[0])}
	}
	if buf[1] != 0x00 {
		return &benchError{"socks_auth_rejected", fmt.Sprintf("proxy rejected username/password (status 0x%02x)", buf[1])}
	}

	// CONNECT.
	if _, err := raw.Write(d.socksConnect); err != nil {
		return d.classifySOCKS(err)
	}
	if _, err := io.ReadFull(raw, buf[:4]); err != nil {
		return d.classifySOCKS(err)
	}
	if buf[0] != socksVersion {
		return &benchError{"socks_protocol_error", fmt.Sprintf("CONNECT reply version 0x%02x, want 0x05", buf[0])}
	}
	if buf[2] != 0x00 {
		return &benchError{"socks_protocol_error", fmt.Sprintf("CONNECT reply reserved byte 0x%02x, want 0x00", buf[2])}
	}
	if rep := buf[1]; rep != 0x00 {
		text, ok := socksReplyText[rep]
		if !ok {
			text = "unassigned reply code"
		}
		return &benchError{fmt.Sprintf("socks_reply_%d", rep), fmt.Sprintf("proxy answered CONNECT with 0x%02x (%s)", rep, text)}
	}
	// Consume BND.ADDR and BND.PORT; their values are not used.
	var n int
	switch buf[3] {
	case socksATYPIPv4:
		n = 4 + 2
	case socksATYPIPv6:
		n = 16 + 2
	case socksATYPDomain:
		if _, err := io.ReadFull(raw, buf[:1]); err != nil {
			return d.classifySOCKS(err)
		}
		n = int(buf[0]) + 2
	default:
		return &benchError{"socks_protocol_error", fmt.Sprintf("CONNECT reply address type 0x%02x", buf[3])}
	}
	if _, err := io.ReadFull(raw, buf[:n]); err != nil {
		return d.classifySOCKS(err)
	}
	return nil
}

// classifySOCKS categorizes an I/O error during the SOCKS5 handshake. A peer
// close reuses the existing proxy_closed_during_connect category.
func (d *Dialer) classifySOCKS(err error) *benchError {
	switch {
	case isTimeout(err):
		return d.wrap("socks_connect_timeout", err)
	case isPeerClosed(err):
		return d.wrap("proxy_closed_during_connect", err)
	}
	return d.wrap("socks_protocol_error", err)
}
