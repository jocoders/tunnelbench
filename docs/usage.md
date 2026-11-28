# Usage

```
tunnelbench [options]                      load test (asks for the proxy and the file URL)
tunnelbench inspect static|dynamic|diff    server snapshots (see inspect-and-report.md)
tunnelbench report --run FILE ...          combined report
tunnelbench redact FILE...                 shareable copies
tunnelbench --version
```

## Build and run

```bash
go install github.com/jocoders/tunnelbench@latest
# or a static Linux binary from a checkout:
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o tunnelbench .
```

Run long tests inside `tmux` or `screen` so an SSH disconnect does not end them. If the session
drops anyway, SIGHUP still writes a partial report.

## What it asks

On a terminal, in this order (piped input skips the questions marked *terminal only* and gives
exactly five lines: host, port, username, password, file URL):

| Prompt | Notes |
|---|---|
| Mode `[proxy/direct]` | *terminal only*, without `--direct`. `direct` = control run straight to the file server. |
| Workload `[slow/hold/throughput/rate]` | *terminal only*, without `--workload`. |
| Protocol `[http/socks5]` | *terminal only*, without `--protocol`; proxy mode only. |
| Proxy host | Host name or IP of the proxy entry point (gateway), not of an exit node. |
| Proxy port | The port for the selected protocol. |
| Proxy username | Taken exactly as typed. For `http` it must not contain `:`; for `socks5` at most 255 bytes. |
| Proxy password | Hidden while typing; taken exactly as typed. For `socks5` at most 255 bytes. |
| Test file URL | `http://` or `https://` URL of the file server, e.g. `http://203.0.113.10:8080/test-100MiB.bin`. |
| Workload options | *terminal only*, each option not given as a flag: clients, connections per client, Mbit/s per client, duration, startup, max error rate (or *New tunnels per second* for `rate`). Enter accepts the default; an invalid answer is re-asked up to 3 times and never echoed. |

Direct mode asks only for the file URL and the workload options. Credentials are never accepted as
arguments; `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` are ignored.

The tool then prints the test plan, runs a **preflight** (authenticates, opens one tunnel, fetches
the first 64 KiB and validates the response) and starts without asking for confirmation. If the
preflight fails, nothing else starts. Ctrl+C (or SIGTERM/SIGHUP) closes every tunnel and writes a
partial `INCOMPLETE` report; a second Ctrl+C exits immediately.

## The file server

The test file must be served directly with 200 (redirects are reported, never followed), without
compression (requests send `Accept-Encoding: identity`), preferably with `Range` and keep-alive
support (the preflight checks both). It must handle the full tunnel count as concurrent slow
downloads. For https the certificate must validate against the system CAs or `--ca-file`.

## Flags

Defaults in parentheses. Flags marked *flag only* are never asked.

| Flag | Meaning |
|---|---|
| `--version` | print version, commit and build date |
| `--clients N` | virtual customers (required; asked when omitted) |
| `--connections-per-client N` | tunnels per customer (50) |
| `--mbps-per-client X` | payload Mbit/s per customer, total across its tunnels (3) |
| `--duration D` | steady-state measurement (20m, at most 168h) |
| `--startup D` | startup period; tunnels open during its first 5/6 (30s, at most 1h) |
| `--progress-interval D` | progress line interval (5s) |
| `--results-dir DIR` | report directory (`results/` next to the binary) |
| `--ca-file FILE` | extra PEM CA for an https file URL |
| `--protocol http\|socks5` | proxy protocol (http) |
| `--direct` | control run without a proxy |
| `--workload slow\|hold\|throughput\|rate` | workload (slow); see [workloads.md](workloads.md) |
| `--hold-probe-interval D` | hold: probe interval (30s) |
| `--max-bytes SIZE` | throughput: stop at this payload (10GB; 0 = unlimited) |
| `--min-mbps X` | throughput: FAIL below this steady p50 (optional) |
| `--saturation-gain X` | throughput with steps: "saturated" below this growth (0.1) |
| `--rate N` | rate: new tunnels per second |
| `--rate-bytes N` | rate: bytes per Range GET (1024) |
| `--rate-max-inflight N` | rate: in-flight cap; above it a start is `generator_backlog` (10000) |
| `--max-p99 D` | rate: FAIL above this total-latency p99 (optional) |
| `--steps N1,N2,...` | stepped load, 2–20 cumulative steps; replaces `--clients`, `--startup`, `--duration` |
| `--step-ramp D` | ramp of each step's new clients (30s) |
| `--step-duration D` | measurement per step (3m) |
| `--knee-latency-factor X` | knee: latency factor vs step 1 (2) |
| `--knee-latency-floor D` | knee: latency floor vs step 1 (100ms) |
| `--stop-at-knee` | end after the first step that is not ok (true) |
| `--repeat N` | run N times (1, at most 10) |
| `--repeat-pause D` | pause between repeated runs (60s, at most 30m) |
| `--repeat-max-spread X` | summary: unstable note above this spread (0.2) |
| `--max-error-rate X` | steady-state error-rate limit, `0 ≤ X < 1` (0.005) |
| `--gen-max-drop-ratio X` | self-check: TCPRcvQDrop / InSegs limit (0.0001) |
| `--gen-max-pressures N` | self-check: TCP memory-pressure events limit (0) |
| `--gen-max-sched-lag D` | self-check, rate: scheduling-lag p99 limit (50ms) |
| `--label key=value` | tag the run (repeatable, at most 20; key `a-z 0-9 _ . -` up to 32 chars, value up to 200 printable chars). Written in plain text: never put credentials there. |

## Output files

Each run writes `tunnelbench-<run_id>-<N>c.txt` (readable) and `.json` (complete, with a timeline)
to the results directory; control runs end in `-direct`, a `--repeat` series also writes
`tunnelbench-<group_id>-summary.{txt,json}`. Every report carries a `run` object: run ID, start and
end (UTC), tool version, generator host (OS, kernel, CPUs, memory, open-files limits, TCP sysctls),
labels and every effective parameter with its source (`flag`, `prompt`, `default`, `not used`).

Reports from before the rename (`proxy-capacity-*.json`) are still read by `report` and `redact`.

## Development

```bash
make build     # ./tunnelbench with version, commit and build date
make lint      # go vet (also with -tags kernelstub) and gofmt
make test      # go test ./...
make release   # static binaries for linux/amd64, linux/arm64, darwin/arm64 in dist/, plus SHA256SUMS
```

The tests run a local CONNECT proxy, a local SOCKS5 proxy and a file server (no external network),
and use fake `/proc` and `/sys` trees under `testdata/`. The e2e tests build the binary with
`-tags kernelstub`, which replaces the host's kernel counters with fixed healthy values.
