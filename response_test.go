package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// scriptServer is a raw TCP "file server" whose reply to the n-th request
// on a connection (n counts from 0) is scripted by the test. A script returns
// false to close the connection after replying.
type scriptServer struct {
	ln       net.Listener
	requests atomic.Int64
}

func newScriptServer(t *testing.T, script func(n int, c net.Conn) bool) *scriptServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &scriptServer{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for n := 0; ; n++ {
					if _, err := http.ReadRequest(br); err != nil {
						return
					}
					s.requests.Add(1)
					if !script(n, c) {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *scriptServer) url() string { return "http://" + s.ln.Addr().String() + "/file.bin" }

const scriptBody = 2000

func fullResponse(c net.Conn, extraHeaders string) {
	io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2000\r\n"+extraHeaders+"\r\n")
	c.Write(make([]byte, scriptBody))
}

func resetClose(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetLinger(0) // close with RST
	}
	c.Close()
}

// TestDownloadResponseBoundaries pins the policy for how a reused tunnel may
// end: only a complete response with Connection: close, or a clean EOF on an
// idle keep-alive connection before any byte of the next response, is a clean
// close. Everything else is a categorized error.
func TestDownloadResponseBoundaries(t *testing.T) {
	cases := []struct {
		name      string
		script    func(n int, c net.Conn) bool
		wantClean bool
		wantCat   string // error category, "" for no error
		wantDone  int64  // completed downloads
	}{
		{
			name: "second response has truncated headers",
			script: func(n int, c net.Conn) bool {
				if n == 0 {
					fullResponse(c, "")
					return true
				}
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n")
				return false
			},
			wantCat: "http_response_truncated", wantDone: 1,
		},
		{
			name: "first response has truncated headers",
			script: func(n int, c net.Conn) bool {
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Len")
				return false
			},
			wantCat: "http_response_truncated",
		},
		{
			name: "truncated body",
			script: func(n int, c net.Conn) bool {
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2000\r\n\r\n")
				c.Write(make([]byte, 500))
				return false
			},
			wantCat: "body_truncated",
		},
		{
			name: "complete response with Connection: close",
			script: func(n int, c net.Conn) bool {
				fullResponse(c, "Connection: close\r\n")
				return false
			},
			wantClean: true, wantDone: 1,
		},
		{
			name: "idle keep-alive EOF before the next response",
			script: func(n int, c net.Conn) bool {
				if n == 0 {
					fullResponse(c, "")
					return true
				}
				return false // close without sending a byte
			},
			wantClean: true, wantDone: 1,
		},
		{
			name: "first request answered by EOF",
			script: func(n int, c net.Conn) bool {
				return false
			},
			wantCat: "http_closed_before_response",
		},
		{
			name: "reset instead of the second response",
			script: func(n int, c net.Conn) bool {
				if n == 0 {
					fullResponse(c, "")
					return true
				}
				resetClose(c)
				return false
			},
			wantCat: "http_connection_reset", wantDone: 1,
		},
		{
			name: "reset after part of the second response",
			script: func(n int, c net.Conn) bool {
				if n == 0 {
					fullResponse(c, "")
					return true
				}
				io.WriteString(c, "HTTP/1.1 200 OK\r\n")
				time.Sleep(50 * time.Millisecond)
				resetClose(c)
				return false
			},
			wantCat: "http_connection_reset", wantDone: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestProxy(t, testUser, testPass)
			srv := newScriptServer(t, tc.script)
			d, err := newDialer(testInputs(t, p, srv.url(), testUser, testPass), "")
			if err != nil {
				t.Fatal(err)
			}
			// 0.8 Mbit/s over one tunnel = 100,000 B/s: a 2,000-byte body takes ~20 ms.
			r := newRunner(Config{Clients: 1, ConnsPerClient: 1, MbpsPerClient: 0.8, Startup: time.Second, Duration: time.Second}, d, io.Discard)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, _, err := d.Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			clean, derr := r.download(ctx, r.slots[0], conn, &backoff{})

			if clean != tc.wantClean {
				t.Errorf("clean = %v, want %v (err %v)", clean, tc.wantClean, derr)
			}
			if tc.wantCat == "" {
				if derr != nil {
					t.Errorf("unexpected error %v", derr)
				}
			} else {
				var be *benchError
				if !errors.As(derr, &be) || be.Category != tc.wantCat {
					t.Errorf("error %v, want category %s", derr, tc.wantCat)
				}
			}
			if got := r.m[phaseStartup].completed; got != tc.wantDone {
				t.Errorf("completed downloads %d, want %d", got, tc.wantDone)
			}
		})
	}
}

// TestWorkloadTruncatedResponsesAreAbnormalDrops runs the real slot loop
// against a server that truncates every second response: each one must be an
// error and an abnormal drop, and replacements never exceed the tunnel count.
func TestWorkloadTruncatedResponsesAreAbnormalDrops(t *testing.T) {
	p := newTestProxy(t, testUser, testPass)
	srv := newScriptServer(t, func(n int, c net.Conn) bool {
		if n == 0 {
			fullResponse(c, "")
			return true
		}
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n")
		return false
	})
	// 4 tunnels x 10,000 B/s: a 2,000-byte download takes ~0.2 s.
	cfg := Config{Clients: 2, ConnsPerClient: 2, MbpsPerClient: 0.16, Startup: 300 * time.Millisecond, Duration: 2 * time.Second}
	rep := runWorkload(t, context.Background(), p, srv.url(), cfg)

	st := rep.Steady
	if st.Errors["http_response_truncated"] == 0 {
		t.Fatalf("steady errors %v, want http_response_truncated", st.Errors)
	}
	if st.CleanServerCloses != 0 {
		t.Errorf("%d drops counted as clean server closes; truncated responses are abnormal", st.CleanServerCloses)
	}
	if st.Drops == 0 || st.Reconnects == 0 {
		t.Errorf("drops %d reconnects %d, want the truncations to surface as drops", st.Drops, st.Reconnects)
	}
	if rep.Status == statusPass {
		t.Errorf("status PASS despite every reused tunnel failing")
	}
	if _, peak, _, _ := p.stats(); peak > 4+canaryTunnels {
		t.Errorf("proxy peak %d tunnels, configured 4 + canary", peak)
	}
	if rep.Tunnels.MaxPeakPerCustomer > 2 {
		t.Errorf("peak per customer %d, configured 2", rep.Tunnels.MaxPeakPerCustomer)
	}
	if !strings.Contains(renderText(rep), "http_response_truncated") {
		t.Error("text report does not name the truncation category")
	}
}
