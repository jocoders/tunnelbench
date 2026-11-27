package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// testProxy is a minimal HTTP CONNECT proxy requiring Basic auth. It tracks
// live and peak tunnel counts and can kill all tunnels on demand.
type testProxy struct {
	ln         net.Listener
	user, pass string

	mu       sync.Mutex
	active   map[net.Conn]struct{}
	peak     int
	connects int
	authFail int

	frozenBefore atomic.Int64 // unix nanos; tunnels started earlier relay nothing
	connectDelay atomic.Int64 // nanoseconds to wait before answering a CONNECT
}

func newTestProxy(t *testing.T, user, pass string) *testProxy {
	t.Helper()
	return newTestProxyOn(t, "127.0.0.1:0", user, pass)
}

func newTestProxyOn(t *testing.T, addr, user, pass string) *testProxy {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	p := &testProxy{ln: ln, user: user, pass: pass, active: map[net.Conn]struct{}{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.handle(c)
		}
	}()
	t.Cleanup(func() { ln.Close(); p.KillAll() })
	return p
}

func (p *testProxy) hostPort() (string, int) {
	a := p.ln.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

func (p *testProxy) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(p.user+":"+p.pass))
	if req.Header.Get("Proxy-Authorization") != want {
		p.mu.Lock()
		p.authFail++
		p.mu.Unlock()
		io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"test\"\r\nContent-Length: 0\r\n\r\n")
		return
	}
	up, err := net.DialTimeout("tcp", req.Host, 5*time.Second)
	if err != nil {
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer up.Close()
	if d := time.Duration(p.connectDelay.Load()); d > 0 {
		time.Sleep(d) // a slow proxy handshake
	}
	io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	p.mu.Lock()
	p.active[c] = struct{}{}
	p.connects++
	if len(p.active) > p.peak {
		p.peak = len(p.active)
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.active, c)
		p.mu.Unlock()
	}()
	started := time.Now().UnixNano()
	done := make(chan struct{}, 2)
	stop := make(chan struct{})
	go func() { io.Copy(up, br); done <- struct{}{} }()
	go func() {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32<<10)
		for {
			for started < p.frozenBefore.Load() { // black-holed: relay nothing, close nothing
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
			n, err := up.Read(buf)
			if n > 0 {
				if _, werr := c.Write(buf[:n]); werr != nil {
					return
				}
			}
			if errors.Is(err, syscall.ECONNRESET) {
				c.(*net.TCPConn).SetLinger(0) // pass an upstream reset on to the client
			}
			if err != nil {
				return
			}
		}
	}()
	<-done
	close(stop)
	c.Close()
	up.Close()
	<-done
}

// KillAll closes every live tunnel, like a worker dropping connections.
func (p *testProxy) KillAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.active {
		c.Close()
	}
}

// Freeze black-holes every tunnel established so far: they stay open but
// relay no more data. Tunnels opened afterwards work normally.
func (p *testProxy) Freeze() { p.frozenBefore.Store(time.Now().UnixNano()) }

func (p *testProxy) stats() (live, peak, connects, authFail int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active), p.peak, p.connects, p.authFail
}

// waitLive polls until the proxy has exactly n live tunnels or times out.
func (p *testProxy) waitLive(t *testing.T, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		live, _, _, _ := p.stats()
		if live == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy has %d live tunnels, want %d after %s", live, n, timeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type fileServer struct {
	srv      *httptest.Server
	requests atomic.Int64
	size     int
	caFile   string

	// Hooks for requests carrying a Range header. During a workload run only
	// the latency canary sends Range, so these degrade the canary alone.
	rangeDelay  atomic.Int64 // nanoseconds before answering
	rangeStatus atomic.Int32 // if set, answer with this status instead
}

// rangeHook applies the Range hooks; it reports whether it answered.
func (fs *fileServer) rangeHook(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Range") == "" {
		return false
	}
	if d := time.Duration(fs.rangeDelay.Load()); d > 0 {
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return true
		}
	}
	if st := int(fs.rangeStatus.Load()); st != 0 {
		w.WriteHeader(st)
		return true
	}
	return false
}

// newFileServer serves random data at /file.bin (Range-capable), a redirect
// at /redirect and a gzip-labelled body at /gzip.
func newFileServer(t *testing.T, size int, useTLS bool) *fileServer {
	t.Helper()
	data := make([]byte, size)
	rand.Read(data)
	fs := &fileServer{size: size}
	mux := http.NewServeMux()
	mux.HandleFunc("/file.bin", func(w http.ResponseWriter, r *http.Request) {
		fs.requests.Add(1)
		if fs.rangeHook(w, r) {
			return
		}
		http.ServeContent(w, r, "file.bin", time.Time{}, bytes.NewReader(data))
	})
	// /slow.bin sends at ~12.5 kB/s so client-side buffers stay nearly empty
	// (macOS ignores SO_RCVBUF, which would otherwise mask a killed tunnel).
	// It ignores Range and always answers 200 with the whole file.
	mux.HandleFunc("/slow.bin", func(w http.ResponseWriter, r *http.Request) {
		fs.requests.Add(1)
		if fs.rangeHook(w, r) {
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(size))
		for off := 0; off < size; off += 1000 {
			if _, err := w.Write(data[off:min(off+1000, size)]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(80 * time.Millisecond)
		}
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		fs.requests.Add(1)
		http.Redirect(w, r, "http://unrelated.invalid/file.bin", http.StatusFound)
	})
	mux.HandleFunc("/gzip", func(w http.ResponseWriter, r *http.Request) {
		fs.requests.Add(1)
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(data[:1024])
	})
	if useTLS {
		fs.srv = httptest.NewTLSServer(mux)
		fs.caFile = filepath.Join(t.TempDir(), "ca.pem")
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fs.srv.Certificate().Raw})
		if err := os.WriteFile(fs.caFile, pemBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		fs.srv = httptest.NewServer(mux)
	}
	t.Cleanup(fs.srv.Close)
	return fs
}

func (fs *fileServer) url(path string) string { return fs.srv.URL + path }

func testInputs(t *testing.T, p *testProxy, rawURL, user, pass string) Inputs {
	t.Helper()
	host, port := p.hostPort()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return Inputs{ProxyHost: host, ProxyPort: port, Username: user, Password: pass, FileURL: u}
}

// Credentials with characters that break naive URL/header handling.
const (
	testUser = "cust.o@m-er/ü%"
	testPass = `p@ss:w0rd/%#&"' ü\$!`
)

func secretVariants() []string {
	return []string{
		testPass, testUser,
		base64.StdEncoding.EncodeToString([]byte(testUser + ":" + testPass)),
		url.QueryEscape(testPass), url.PathEscape(testPass), url.QueryEscape(testUser),
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
