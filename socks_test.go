package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testSOCKSProxy is a minimal RFC 1928 / RFC 1929 SOCKS5 proxy on loopback
// that requires username/password auth and relays CONNECT tunnels. It keeps
// every byte a client sent during its handshake so tests can check exactly
// what went over the wire.
type testSOCKSProxy struct {
	ln         net.Listener
	user, pass string

	mu         sync.Mutex
	connects   int
	authFail   int
	handshakes [][]byte // client bytes up to and including the CONNECT request
	targets    []string // host:port the client asked for
	atyps      []byte
}

func newTestSOCKSProxy(t *testing.T, user, pass string) *testSOCKSProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &testSOCKSProxy{ln: ln, user: user, pass: pass}
	var wg sync.WaitGroup
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() { defer wg.Done(); p.handle(c) }()
		}
	}()
	t.Cleanup(func() { ln.Close(); wg.Wait() })
	return p
}

func (p *testSOCKSProxy) hostPort() (string, int) {
	a := p.ln.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

// recorder copies everything read from the client into buf.
type recorder struct {
	r   io.Reader
	buf bytes.Buffer
}

func (r *recorder) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	r.buf.Write(b[:n])
	return n, err
}

func (p *testSOCKSProxy) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	rec := &recorder{r: c}
	read := func(n int) []byte {
		b := make([]byte, n)
		if _, err := io.ReadFull(rec, b); err != nil {
			return nil
		}
		return b
	}
	hdr := read(2)
	if hdr == nil || hdr[0] != 5 {
		return
	}
	methods := read(int(hdr[1]))
	if !bytes.Contains(methods, []byte{2}) {
		c.Write([]byte{5, 0xFF})
		return
	}
	c.Write([]byte{5, 2})
	av := read(2)
	if av == nil || av[0] != 1 {
		return
	}
	user := read(int(av[1]))
	pl := read(1)
	if user == nil || pl == nil {
		return
	}
	pass := read(int(pl[0]))
	if string(user) != p.user || string(pass) != p.pass {
		p.mu.Lock()
		p.authFail++
		p.mu.Unlock()
		c.Write([]byte{1, 1})
		return
	}
	c.Write([]byte{1, 0})
	req := read(4)
	if req == nil || req[0] != 5 || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1:
		host = net.IP(read(4)).String()
	case 4:
		host = net.IP(read(16)).String()
	case 3:
		l := read(1)
		host = string(read(int(l[0])))
	default:
		c.Write([]byte{5, 8, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	pb := read(2)
	target := net.JoinHostPort(host, strconv.Itoa(int(pb[0])<<8|int(pb[1])))
	p.mu.Lock()
	p.handshakes = append(p.handshakes, append([]byte(nil), rec.buf.Bytes()...))
	p.targets = append(p.targets, target)
	p.atyps = append(p.atyps, req[3])
	p.mu.Unlock()
	up, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0x1F, 0x90})
	p.mu.Lock()
	p.connects++
	p.mu.Unlock()
	_ = c.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, c); up.(*net.TCPConn).CloseWrite(); done <- struct{}{} }()
	go func() { io.Copy(c, up); c.(*net.TCPConn).CloseWrite(); done <- struct{}{} }()
	<-done
	c.Close()
	up.Close()
	<-done
}

func (p *testSOCKSProxy) stats() (connects, authFail int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.connects, p.authFail
}

func socksInputs(t *testing.T, host string, port int, rawURL, user, pass string) Inputs {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return Inputs{Protocol: protoSOCKS5, ProxyHost: host, ProxyPort: port, Username: user, Password: pass, FileURL: u}
}

func socksDialer(t *testing.T, p *testSOCKSProxy, rawURL, caFile string) *Dialer {
	t.Helper()
	host, port := p.hostPort()
	d, err := newDialer(socksInputs(t, host, port, rawURL, testUser, testPass), caFile)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// scriptedSOCKS runs serve for each accepted connection; serve plays the
// server side of one (possibly broken) handshake.
func scriptedSOCKS(t *testing.T, serve func(c net.Conn)) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				serve(c)
			}()
		}
	}()
	t.Cleanup(func() { ln.Close(); wg.Wait() })
	a := ln.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

// readGreetingAuth consumes the client's greeting and RFC 1929 request.
func readGreetingAuth(c net.Conn) bool {
	b := make([]byte, 3)
	if _, err := io.ReadFull(c, b); err != nil {
		return false
	}
	if _, err := c.Write([]byte{5, 2}); err != nil {
		return false
	}
	h := make([]byte, 2)
	if _, err := io.ReadFull(c, h); err != nil {
		return false
	}
	rest := make([]byte, int(h[1])+1)
	if _, err := io.ReadFull(c, rest); err != nil {
		return false
	}
	pw := make([]byte, int(rest[len(rest)-1]))
	_, err := io.ReadFull(c, pw)
	return err == nil
}

// readConnect consumes a CONNECT request of any ATYP.
func readConnect(c net.Conn) bool {
	h := make([]byte, 4)
	if _, err := io.ReadFull(c, h); err != nil {
		return false
	}
	n := map[byte]int{1: 4, 4: 16}[h[3]]
	if h[3] == 3 {
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return false
		}
		n = int(l[0])
	}
	_, err := io.ReadFull(c, make([]byte, n+2))
	return err == nil
}

func TestSOCKS5HandshakeFailuresAreCategorized(t *testing.T) {
	afterAuth := func(reply []byte) func(net.Conn) {
		return func(c net.Conn) {
			if !readGreetingAuth(c) {
				return
			}
			c.Write([]byte{1, 0})
			if !readConnect(c) {
				return
			}
			c.Write(reply)
		}
	}
	cases := []struct {
		name  string
		serve func(net.Conn)
		cat   string
	}{
		{"greeting wrong version", func(c net.Conn) { io.ReadFull(c, make([]byte, 3)); c.Write([]byte{4, 2}) }, "socks_protocol_error"},
		{"no acceptable method", func(c net.Conn) { io.ReadFull(c, make([]byte, 3)); c.Write([]byte{5, 0xFF}) }, "socks_auth_rejected"},
		{"method not offered (no-auth)", func(c net.Conn) { io.ReadFull(c, make([]byte, 3)); c.Write([]byte{5, 0}) }, "socks_protocol_error"},
		{"auth reply version 0x05", func(c net.Conn) {
			if readGreetingAuth(c) {
				c.Write([]byte{5, 0})
			}
		}, "socks_protocol_error"},
		{"auth reply version 0x02", func(c net.Conn) {
			if readGreetingAuth(c) {
				c.Write([]byte{2, 0})
			}
		}, "socks_protocol_error"},
		{"auth rejected", func(c net.Conn) {
			if readGreetingAuth(c) {
				c.Write([]byte{1, 1})
			}
		}, "socks_auth_rejected"},
		{"reply wrong version", afterAuth([]byte{4, 0, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_protocol_error"},
		{"reply nonzero RSV", afterAuth([]byte{5, 0, 1, 1, 0, 0, 0, 0, 0, 0}), "socks_protocol_error"},
		{"reply unknown ATYP", afterAuth([]byte{5, 0, 0, 9, 0, 0, 0, 0, 0, 0}), "socks_protocol_error"},
		{"REP 1 general failure", afterAuth([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_1"},
		{"REP 2 not allowed", afterAuth([]byte{5, 2, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_2"},
		{"REP 3 net unreachable", afterAuth([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_3"},
		{"REP 4 host unreachable", afterAuth([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_4"},
		{"REP 5 refused", afterAuth([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_5"},
		{"REP 6 TTL expired", afterAuth([]byte{5, 6, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_6"},
		{"REP 7 command unsupported", afterAuth([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_7"},
		{"REP 8 ATYP unsupported", afterAuth([]byte{5, 8, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_8"},
		{"REP 0x42 unassigned", afterAuth([]byte{5, 0x42, 0, 1, 0, 0, 0, 0, 0, 0}), "socks_reply_66"},
		{"truncated greeting reply", func(c net.Conn) { io.ReadFull(c, make([]byte, 3)); c.Write([]byte{5}) }, "proxy_closed_during_connect"},
		{"truncated auth reply", func(c net.Conn) {
			if readGreetingAuth(c) {
				c.Write([]byte{1})
			}
		}, "proxy_closed_during_connect"},
		{"truncated reply header", afterAuth([]byte{5, 0, 0}), "proxy_closed_during_connect"},
		{"truncated IPv4 BND", afterAuth([]byte{5, 0, 0, 1, 127, 0}), "proxy_closed_during_connect"},
		{"truncated IPv6 BND", afterAuth(append([]byte{5, 0, 0, 4}, make([]byte, 10)...)), "proxy_closed_during_connect"},
		{"truncated domain BND", afterAuth([]byte{5, 0, 0, 3, 9, 'p', 'r', 'o'}), "proxy_closed_during_connect"},
		{"truncated BND.PORT", afterAuth([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0x1F}), "proxy_closed_during_connect"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, port := scriptedSOCKS(t, tc.serve)
			d, err := newDialer(socksInputs(t, host, port, "http://file.test:8080/f.bin", testUser, testPass), "")
			if err != nil {
				t.Fatal(err)
			}
			conn, _, err := d.Open(context.Background())
			if conn != nil {
				conn.Close()
				t.Fatal("handshake unexpectedly succeeded")
			}
			var be *benchError
			if !errors.As(err, &be) || be.Category != tc.cat {
				t.Fatalf("error %v, want category %s", err, tc.cat)
			}
			for _, s := range secretVariants() {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error leaks credential variant %q: %v", s, err)
				}
			}
		})
	}
}

func TestSOCKS5HandshakeTimeout(t *testing.T) {
	block := make(chan struct{})
	host, port := scriptedSOCKS(t, func(c net.Conn) {
		io.ReadFull(c, make([]byte, 3))
		<-block // never answer the greeting
	})
	// Registered after scriptedSOCKS so it runs first (cleanups are LIFO)
	// and the handler returns before the server's cleanup waits for it.
	t.Cleanup(func() { close(block) })
	d, err := newDialer(socksInputs(t, host, port, "http://file.test/f.bin", testUser, testPass), "")
	if err != nil {
		t.Fatal(err)
	}
	d.handshakeTimeout = 200 * time.Millisecond
	start := time.Now()
	_, _, err = d.Open(context.Background())
	var be *benchError
	if !errors.As(err, &be) || be.Category != "socks_connect_timeout" {
		t.Fatalf("error %v, want socks_connect_timeout", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("timeout took %s, want about the 200 ms handshake deadline", el)
	}
}

// Every ATYP of the CONNECT request (sent) and of the reply (consumed
// exactly: the first byte after BND.PORT must reach the application).
func TestSOCKS5AddressTypes(t *testing.T) {
	req := []struct {
		host string
		port int
		want []byte
	}{
		{"203.0.113.7", 8080, []byte{5, 1, 0, 1, 203, 0, 113, 7, 0x1F, 0x90}},
		{"2001:db8::1", 443, append(append([]byte{5, 1, 0, 4}, net.ParseIP("2001:db8::1").To16()...), 0x01, 0xBB)},
		{"files.example.net", 65535, append(append([]byte{5, 1, 0, 3, 17}, "files.example.net"...), 0xFF, 0xFF)},
		{"::ffff:192.0.2.1", 1, []byte{5, 1, 0, 1, 192, 0, 2, 1, 0, 1}}, // v4-mapped is sent as IPv4
	}
	for _, tc := range req {
		got, err := socksConnectRequest(tc.host, tc.port)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("request for %s:%d = % x, %v; want % x", tc.host, tc.port, got, err, tc.want)
		}
	}
	if _, err := socksConnectRequest(strings.Repeat("a", 256), 80); err == nil {
		t.Error("256-byte host name accepted")
	}
	for _, port := range []int{0, 65536} {
		if _, err := socksConnectRequest("h", port); err == nil {
			t.Errorf("port %d accepted", port)
		}
	}

	replies := map[string][]byte{
		"IPv4":   {5, 0, 0, 1, 10, 0, 0, 1, 0x30, 0x39},
		"IPv6":   append(append([]byte{5, 0, 0, 4}, net.ParseIP("2001:db8::2").To16()...), 0x30, 0x39),
		"domain": append(append([]byte{5, 0, 0, 3, 11}, "relay.local"...), 0x30, 0x39),
	}
	for name, reply := range replies {
		t.Run("reply "+name, func(t *testing.T) {
			host, port := scriptedSOCKS(t, func(c net.Conn) {
				if !readGreetingAuth(c) {
					return
				}
				c.Write([]byte{1, 0})
				if !readConnect(c) {
					return
				}
				// Reply and the first application bytes in one segment.
				c.Write(append(append([]byte(nil), reply...), "APPDATA"...))
				io.Copy(io.Discard, c)
			})
			d, err := newDialer(socksInputs(t, host, port, "http://file.test/f.bin", testUser, testPass), "")
			if err != nil {
				t.Fatal(err)
			}
			conn, tm, err := d.Open(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if tm.tcp <= 0 || tm.tunnel < tm.tcp || tm.tls != 0 {
				t.Errorf("timings %+v: tunnel must include TCP, no TLS for http", tm)
			}
			conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			b := make([]byte, 7)
			if _, err := io.ReadFull(conn, b); err != nil || string(b) != "APPDATA" {
				t.Fatalf("first bytes after handshake %q, %v; BND.ADDR/PORT not consumed exactly", b, err)
			}
		})
	}
}

func TestSOCKS5CredentialLimits(t *testing.T) {
	cases := []struct {
		name, user, pass string
		ok               bool
	}{
		{"empty username", "", "p", false},
		{"empty password", "u", "", false},
		{"256-byte username", strings.Repeat("u", 256), "p", false},
		{"256-byte password", "u", strings.Repeat("p", 256), false},
		{"255-byte both", strings.Repeat("u", 255), strings.Repeat("p", 255), true},
		{"colon allowed", "us:er", "p", true},
	}
	for _, tc := range cases {
		_, err := newDialer(socksInputs(t, "127.0.0.1", 1, "http://file.test/f.bin", tc.user, tc.pass), "")
		if (err == nil) != tc.ok {
			t.Errorf("%s: newDialer err=%v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && len(tc.user) > 3 && strings.Contains(err.Error(), tc.user) {
			t.Errorf("%s: error echoes the username", tc.name)
		}
		_, uerr := usernameParser(protoSOCKS5)(tc.user)
		_, perr := passwordParser(protoSOCKS5)(tc.pass)
		if (uerr == nil && perr == nil) != tc.ok {
			t.Errorf("%s: prompt parsers user=%v pass=%v, want ok=%v", tc.name, uerr, perr, tc.ok)
		}
	}
	// The HTTP rules are unchanged: ':' is still rejected for Basic auth.
	if _, err := usernameParser(protoHTTP)("us:er"); err == nil {
		t.Error("http username with ':' accepted")
	}
}

// The wire bytes of a real handshake: exact greeting, RFC 1929 request,
// domain CONNECT, and nothing HTTP-proxy-like at any point.
func TestSOCKS5WireFormatHasNoHTTPProxyHeaders(t *testing.T) {
	p := newTestSOCKSProxy(t, testUser, testPass)
	fs := newFileServer(t, 64<<10, false)
	// Use a host name so the request carries ATYP 0x03.
	u, _ := url.Parse(fs.url("/file.bin"))
	_, fport, _ := net.SplitHostPort(u.Host)
	d := socksDialer(t, p, "http://localhost:"+fport+"/file.bin", "")
	if d.authHeader != "" {
		t.Error("SOCKS5 dialer still holds an HTTP Basic header")
	}
	if _, err := preflight(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	hs, atyps, targets := p.handshakes, p.atyps, p.targets
	p.mu.Unlock()
	if len(hs) == 0 {
		t.Fatal("no handshake recorded")
	}
	auth := socksAuthRequest(testUser, testPass)
	conn, _ := socksConnectRequest("localhost", mustAtoi(t, fport))
	want := append(append([]byte{5, 1, 2}, auth...), conn...)
	for i, h := range hs {
		if !bytes.Equal(h, want) {
			t.Errorf("handshake %d = % x\nwant          % x", i, h, want)
		}
		for _, bad := range []string{"Proxy-Authorization", "CONNECT ", "HTTP/1.1", "Basic "} {
			if bytes.Contains(h, []byte(bad)) {
				t.Errorf("handshake %d contains %q", i, bad)
			}
		}
		if atyps[i] != 3 || targets[i] != "localhost:"+fport {
			t.Errorf("handshake %d: ATYP %d target %s", i, atyps[i], targets[i])
		}
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// HTTPS: certificate-validated TLS runs inside the SOCKS5 tunnel.
func TestSOCKS5PreflightHTTPSAfterHandshake(t *testing.T) {
	p := newTestSOCKSProxy(t, testUser, testPass)
	fs := newFileServer(t, 256<<10, true)
	d := socksDialer(t, p, fs.url("/file.bin"), fs.caFile)
	pf, err := preflight(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if pf.TLSVersion == "" || pf.TLSHandshakeMs <= 0 || (pf.HTTPStatus != 200 && pf.HTTPStatus != 206) || pf.BytesReceived == 0 {
		t.Fatalf("preflight %+v: no validated TLS through the SOCKS5 tunnel", pf)
	}
	// Without the CA the certificate must fail validation, through SOCKS5 too.
	d2 := socksDialer(t, p, fs.url("/file.bin"), "")
	if _, err := preflight(context.Background(), d2); err == nil || !strings.Contains(err.Error(), "tls_certificate_invalid") {
		t.Fatalf("untrusted certificate: %v", err)
	}
	// Wrong password: categorized, hinted, no credential in the message.
	host, port := p.hostPort()
	bad, err := newDialer(socksInputs(t, host, port, fs.url("/file.bin"), testUser, "wrong-"+testPass), fs.caFile)
	if err != nil {
		t.Fatal(err)
	}
	_, err = preflight(context.Background(), bad)
	if err == nil || !strings.Contains(err.Error(), "socks_auth_rejected") || !strings.Contains(err.Error(), "SOCKS5 proxy rejected") {
		t.Fatalf("wrong password: %v", err)
	}
	assertNoSecrets(t, "preflight error", []byte(err.Error()))
}

// Workload, preflight and canary all go through the selected protocol, and
// both reports name it and show the error rate and its threshold.
func TestSOCKS5WorkloadPreflightAndCanary(t *testing.T) {
	sp := newTestSOCKSProxy(t, testUser, testPass)
	hp := newTestProxy(t, testUser, testPass) // must see no traffic at all
	fs := newFileServer(t, 1<<20, false)
	d := socksDialer(t, sp, fs.url("/file.bin"), "") // tool-paced: no near-threshold server rate
	before := runtime.NumGoroutine()

	pf, err := preflight(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	afterPreflight, _ := sp.stats()
	cfg := Config{Clients: 2, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 500 * time.Millisecond,
		Duration: 2 * time.Second, ProgressInterval: 500 * time.Millisecond, MaxErrorRate: defaultMaxErrorRate}
	r := newRunner(cfg, d, io.Discard)
	r.kernel = newHealthyKernel()
	withCanary(300*time.Millisecond, 2*time.Second)(r)
	rep := r.Run(context.Background(), pf)

	if rep.Status != statusPass {
		t.Fatalf("status %s: %v", rep.Status, rep.Reasons)
	}
	connects, authFail := sp.stats()
	if authFail != 0 || afterPreflight < 1 || connects != afterPreflight+4+int(rep.Canary.Attempted) || rep.Canary.Succeeded == 0 {
		t.Fatalf("SOCKS5 proxy saw %d tunnels (preflight %d, want +4 workload +%d canary), auth failures %d, canary ok %d",
			connects, afterPreflight, rep.Canary.Attempted, authFail, rep.Canary.Succeeded)
	}
	if _, _, httpConnects, _ := hp.stats(); httpConnects != 0 {
		t.Fatalf("HTTP CONNECT proxy used %d times", httpConnects)
	}

	if rep.Target.Protocol != protoSOCKS5 || !strings.HasPrefix(rep.Target.ProxyProtocol, "SOCKS5") {
		t.Errorf("target %+v", rep.Target)
	}
	c := rep.Criteria
	if !c.ErrorRateEvaluated || c.ErrorRateExceeded || c.MaxErrorRate != defaultMaxErrorRate || c.ErrorRateCarried != 4 || c.ErrorRateUnits < 4 {
		t.Errorf("error-rate criterion %+v", c)
	}
	text := renderText(rep)
	var plan bytes.Buffer
	printSummary(&plan, cfg, d)
	if !strings.Contains(plan.String(), "via SOCKS5 (HTTP/1.1 per tunnel)") || !strings.Contains(plan.String(), "fresh SOCKS5 tunnel") {
		t.Errorf("test plan does not name SOCKS5:\n%s", plan.String())
	}
	assertNoSecrets(t, "test plan", plan.Bytes())
	for _, want := range []string{"(SOCKS5; credentials not recorded)", "tunnel establishment (TCP+SOCKS5)",
		"proxy SOCKS5 reply", "aggregate steady error rate <= 0.500%", "measured 0.000% (0 errors / "} {
		if !strings.Contains(text, want) {
			t.Errorf("text report lacks %q", want)
		}
	}
	b, _ := json.Marshal(rep)
	for _, want := range []string{`"protocol":"socks5"`, `"proxy_protocol":"SOCKS5`, `"max_error_rate":0.005`, `"steady_error_rate":0`,
		`"steady_error_rate_units":`, `"steady_error_rate_carried_tunnels":4`, `"proxy_connect_reply":`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("JSON lacks %s", want)
		}
	}
	assertNoSecrets(t, "text report", []byte(text))
	assertNoSecrets(t, "JSON report", b)

	// No leaked connections or goroutines once the run is over.
	waitGoroutines(t, before)
}

// waitGoroutines fails if the goroutine count does not drop back to about
// base: server-side handlers may take a moment to see the closes.
func waitGoroutines(t *testing.T, base int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base+2 {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("%d goroutines, started with %d\n%s", n, base, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Failed handshakes and cancelled opens close their sockets and leave no
// goroutines behind.
func TestSOCKS5NoLeaksAfterErrorsAndCancellation(t *testing.T) {
	block := make(chan struct{})
	host, port := scriptedSOCKS(t, func(c net.Conn) {
		if !readGreetingAuth(c) {
			return
		}
		c.Write([]byte{1, 0})
		select { // hold the CONNECT reply until the client gives up
		case <-block:
		case <-time.After(3 * time.Second):
		}
	})
	defer close(block)
	d, err := newDialer(socksInputs(t, host, port, "http://file.test/f.bin", testUser, testPass), "")
	if err != nil {
		t.Fatal(err)
	}
	base := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		conn, _, err := d.Open(ctx)
		cancel()
		if conn != nil || err == nil {
			t.Fatal("cancelled open returned a connection")
		}
	}
	d.handshakeTimeout = 50 * time.Millisecond
	for i := 0; i < 20; i++ {
		if _, _, err := d.Open(context.Background()); err == nil {
			t.Fatal("expected timeout")
		}
	}
	waitGoroutines(t, base)
}
