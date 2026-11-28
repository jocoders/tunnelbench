# Changelog

## v0.1.0

First public release.

- Load and soak testing through HTTP CONNECT and SOCKS5 (RFC 1928 + RFC 1929) proxies, with TLS to
  the target for https and HTTP/1.1 inside every tunnel.
- Workloads: `slow` (paced long-lived downloads per virtual customer), `hold` (idle tunnels with
  keep-alive probes; idle-timeout detection), `throughput` (unpaced downloads, `--max-bytes` guard)
  and `rate` (open-loop new tunnels per second, latency from the scheduled start).
- Pass criteria per customer (average rate, live tunnels, worst 60 s window, tunnel deficit) and a
  steady-state error-rate criterion.
- Latency canary: one fresh tunnel and a small Range GET every 5 s during steady state.
- `--direct` control run straight to the file server.
- `--steps` stepped load with knee detection and `--stop-at-knee`; throughput saturation; rate knees.
- `--repeat` series with a median/min/max/spread summary and an unstable note.
- Generator self-check (kernel TCP drops and memory pressure, CPU busy and steal, rate scheduling
  lag): a suspect generator makes the run `INVALID`.
- Run metadata: run and group IDs, tool version, generator host, labels, every parameter with its source.
- `inspect static | dynamic | diff`: read-only server snapshots with plain-language hints and
  severity-ordered "what grew".
- `report`: one Markdown report combining a run with the server snapshots, with rule-based
  bottleneck hints.
- `redact`: shareable copies with host names, IPs, URLs, labels and paths replaced, plus a leak check.
- `--version`; static release binaries for linux/amd64, linux/arm64 and darwin/arm64.
