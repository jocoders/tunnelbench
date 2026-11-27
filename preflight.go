package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	preflightBytes   = 64 << 10
	preflightTimeout = 90 * time.Second
	smallFileWarning = 10 << 20
)

// PreflightInfo is the sanitized outcome of the single-tunnel check that runs
// before the workload.
type PreflightInfo struct {
	ProxyAddresses []string `json:"proxy_resolved_addresses,omitempty"`
	TCPConnectMs   float64  `json:"tcp_connect_ms"`
	TunnelMs       float64  `json:"tunnel_established_ms"`
	TLSHandshakeMs float64  `json:"tls_handshake_ms,omitempty"`
	TLSVersion     string   `json:"tls_version,omitempty"`
	FirstByteMs    float64  `json:"first_byte_ms"`
	HTTPStatus     int      `json:"http_status"`
	BytesReceived  int64    `json:"payload_bytes_received"`
	FileSizeBytes  int64    `json:"file_size_bytes"` // -1 when unknown
	RangeSupported bool     `json:"range_supported"`
	KeepAliveReuse string   `json:"keepalive_reuse"`
	Warnings       []string `json:"warnings,omitempty"`
}

// preflight authenticates, opens one tunnel, fetches the first 64 KiB of the
// file and validates the response. Redirects are reported, never followed.
func preflight(ctx context.Context, d *Dialer) (*PreflightInfo, error) {
	info := &PreflightInfo{FileSizeBytes: -1, KeepAliveReuse: "not checked"}
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	if d.ep.ProxyHost != "" {
		if addrs, err := net.DefaultResolver.LookupHost(ctx, d.ep.ProxyHost); err == nil {
			info.ProxyAddresses = addrs
		}
	}
	conn, tm, err := d.Open(ctx)
	if err != nil {
		return nil, explainOpenError(d, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	info.TCPConnectMs, info.TunnelMs, info.TLSHandshakeMs = ms(tm.tcp), ms(tm.tunnel), ms(tm.tls)
	if tc, ok := conn.(*tls.Conn); ok {
		info.TLSVersion = tls.VersionName(tc.ConnectionState().Version)
	}

	br, cr := newResponseReader(conn, 4096)
	_ = conn.SetDeadline(time.Now().Add(headerTimeout))
	sent := time.Now()
	if _, err := io.WriteString(conn, d.buildGET(fmt.Sprintf("Range: bytes=0-%d\r\n", preflightBytes-1))); err != nil {
		return nil, fmt.Errorf("sending the request through the tunnel failed: %w", d.wrap("request_write_error", err))
	}
	resp, _, err := d.readResponse(br, cr)
	if err != nil {
		return nil, fmt.Errorf("no valid HTTP response from the file server through the tunnel: %w", err)
	}
	info.FirstByteMs = ms(time.Since(sent))
	info.HTTPStatus = resp.StatusCode
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		info.RangeSupported = true
		if _, total, ok := strings.Cut(resp.Header.Get("Content-Range"), "/"); ok {
			if n, err := strconv.ParseInt(total, 10, 64); err == nil {
				info.FileSizeBytes = n
			}
		}
	case resp.StatusCode == http.StatusOK:
		info.FileSizeBytes = resp.ContentLength
		info.Warnings = append(info.Warnings, "file server ignored the Range request (answered 200); preflight read only the first 64 KiB")
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, fmt.Errorf("file server answered HTTP %d (redirect to %q); redirects are not followed, supply the final file URL",
			resp.StatusCode, d.red.clean(resp.Header.Get("Location")))
	default:
		return nil, fmt.Errorf("file server answered %q through the tunnel; expected 200 or 206", d.red.clean(resp.Status))
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return nil, fmt.Errorf("file server sent a compressed response (Content-Encoding %s) despite Accept-Encoding: identity", enc)
	}
	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, preflightBytes))
	info.BytesReceived = n
	if n == 0 {
		if err == nil {
			return nil, errors.New("file server returned an empty body; the test file must contain data")
		}
		return nil, fmt.Errorf("no payload received: %w", d.classifyBody(err))
	}
	if err != nil {
		return nil, fmt.Errorf("payload stopped after %d bytes: %w", n, d.classifyBody(err))
	}

	// Keep-alive check: a second small request over the same tunnel.
	if resp.StatusCode == http.StatusPartialContent && !resp.Close && (resp.ContentLength < 0 || n == resp.ContentLength) {
		info.KeepAliveReuse = "no"
		if _, err := io.WriteString(conn, d.buildGET("Range: bytes=0-0\r\n")); err == nil {
			if r2, _, err := d.readResponse(br, cr); err == nil && r2.StatusCode/100 == 2 {
				if _, err := io.Copy(io.Discard, io.LimitReader(r2.Body, preflightBytes)); err == nil {
					info.KeepAliveReuse = "yes"
				}
			}
		}
	}
	if info.KeepAliveReuse == "no" {
		info.Warnings = append(info.Warnings, "file server did not reuse the connection for a second request; tunnels will reconnect after each completed download")
	}
	if info.FileSizeBytes >= 0 && info.FileSizeBytes < smallFileWarning {
		info.Warnings = append(info.Warnings, fmt.Sprintf("test file is only %s; downloads will complete and restart often", fmtBytes(info.FileSizeBytes)))
	}
	return info, nil
}

func explainOpenError(d *Dialer, err error) error {
	var be *benchError
	if !errors.As(err, &be) {
		return err
	}
	hint := ""
	switch {
	case be.Category == "proxy_auth_rejected_407":
		hint = "the proxy rejected the username/password"
	case strings.HasPrefix(be.Category, "proxy_connect_status_"):
		hint = fmt.Sprintf("the proxy refused the tunnel to %s; check that the access is active and the exit node can reach the file server", d.ep.Authority)
	case strings.HasPrefix(be.Category, "dial_") || be.Category == "dns_error":
		hint = fmt.Sprintf("could not connect to the proxy gateway at %s", d.proxyAddr)
		if d.direct {
			hint = fmt.Sprintf("could not connect directly to the file server at %s", d.proxyAddr)
		}
	case be.Category == "tls_certificate_invalid":
		hint = "the file server's TLS certificate failed validation (use --ca-file for a private CA, or an http:// URL)"
	case strings.HasPrefix(be.Category, "tls_"):
		hint = "TLS to the file server through the tunnel failed"
	case be.Category == "socks_auth_rejected":
		hint = "the SOCKS5 proxy rejected the username/password (or does not offer username/password auth)"
	case strings.HasPrefix(be.Category, "socks_reply_"):
		hint = fmt.Sprintf("the SOCKS5 proxy refused the tunnel to %s; check that the access is active and the exit node can reach the file server", d.ep.Authority)
	case strings.HasPrefix(be.Category, "socks_"):
		hint = "the proxy did not complete the SOCKS5 handshake (is the port a SOCKS5 port?)"
	case strings.HasPrefix(be.Category, "proxy_"):
		hint = "the proxy did not complete the " + handshakeLabel(d.protocol()) + " handshake"
	}
	if hint == "" {
		return be
	}
	return fmt.Errorf("%s [%w]", hint, be)
}

func ms(d time.Duration) float64 { return round3(float64(d) / float64(time.Millisecond)) }
