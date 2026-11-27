package main

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestServeFixtures is a manual aid and is skipped by default. With
// PROXY_CAPACITY_FIXTURE_SECONDS=N it serves the local fixture proxy and a
// 100 MiB file for N seconds and writes the five prompt answers to the file
// named by PROXY_CAPACITY_FIXTURE_INPUT, so the real binary can be
// load-checked locally:  ./proxy-capacity --clients 30 ... < "$INPUT"
// Optional: PROXY_CAPACITY_FIXTURE_LISTEN (proxy listen address, default
// 127.0.0.1:0) and PROXY_CAPACITY_FIXTURE_HOST (proxy host to advertise).
func TestServeFixtures(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("PROXY_CAPACITY_FIXTURE_SECONDS"))
	inputPath := os.Getenv("PROXY_CAPACITY_FIXTURE_INPUT")
	if secs <= 0 || inputPath == "" {
		t.Skip("set PROXY_CAPACITY_FIXTURE_SECONDS and PROXY_CAPACITY_FIXTURE_INPUT to serve fixtures")
	}
	listen := os.Getenv("PROXY_CAPACITY_FIXTURE_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	p := newTestProxyOn(t, listen, testUser, testPass)
	fs := newFileServer(t, 100<<20, false)
	host, port := p.hostPort()
	if h := os.Getenv("PROXY_CAPACITY_FIXTURE_HOST"); h != "" {
		host = h
	}
	input := strings.Join([]string{host, itoa(port), testUser, testPass, fs.url("/file.bin")}, "\n") + "\n"
	if err := os.WriteFile(inputPath, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Duration(secs) * time.Second)
	_, peak, connects, authFail := p.stats()
	t.Logf("fixture: peak %d live tunnels, %d CONNECTs, %d auth failures, %d file requests", peak, connects, authFail, fs.requests.Load())
}
