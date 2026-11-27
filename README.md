# proxy-capacity

Checks whether one proxy access sustains a requested number of **virtual customers**.
Each customer holds a fixed number of concurrent HTTP CONNECT or SOCKS5 tunnels that together
download a controlled file at a fixed payload rate.

```
Polish VPS (this tool) → gateway / Go worker (NL) → selected exit node → HTTP file server (DE)
```

Default workload per customer: 50 tunnels and **3 Mbit/s in total across those 50 tunnels**
(decimal units: 375,000 B/s per customer, 7,500 B/s per tunnel). The default run has a
30 s startup followed by 20 minutes of steady-state measurement.

| `--clients` | tunnels | total payload | steady-state volume (20 min) |
|---|---|---|---|
| 30 | 1,500 | 90 Mbit/s | ≈ 13.5 GB |
| 40 | 2,000 | 120 Mbit/s | ≈ 18.0 GB |
| 50 | 2,500 | 150 Mbit/s | ≈ 22.5 GB |

The virtual customers are synthetic workload groups that all share **one** proxy access:
the same credentials, gateway host:port and exit node. They are not separately authenticated
customers and they do not use distinct exit IPs. Every report states this.

## Prerequisites

1. **File source (not configured by this tool).** `/root/proxy-bench/test-100MiB.bin` exists on
   the German server, but that does not mean anything serves it over HTTP. Before testing, put
   it behind an HTTP(S) server (nginx, for example) that the exit node can reach. The server
   must:
   - serve the file directly with 200, with no redirects (they are reported but never followed);
   - send no compression (requests carry `Accept-Encoding: identity`);
   - preferably support `Range` and keep-alive (preflight checks both and warns if either is missing);
   - handle the full tunnel count as concurrent slow downloads, with egress for the total rate
     (150 Mbit/s for 50 customers), plus one short latency-canary request every 5 s.

   For https, the certificate must validate (system CAs, or a private CA via `--ca-file`).
2. **Limits.** The proxy access and the gateway/worker limits (bandwidth caps, connection limits)
   must allow the requested aggregate load. Otherwise the run fails at that limit, which is a
   real result but not one about exit capacity.
3. **Open files.** You need at least `tunnels + 1 + 128` file descriptors: the workload tunnels,
   one latency-canary tunnel and some overhead (1,629 for 30 customers, 2,629 for 50). Go raises the soft limit up to the hard limit automatically. If the hard limit
   is still too low, the tool stops with the exact `ulimit` command to run. It never changes
   system limits itself.
4. **TCP memory (Linux).** Every tunnel is read slowly, so each socket tends to keep its initial
   receive buffer (`net.ipv4.tcp_rmem` middle value, 131072 B by default; autotuning can grow it)
   full. All tunnels share the host's one `net.ipv4.tcp_mem` budget; above its middle (pressure)
   value the kernel drops data it has already advertised room for and the proxy has to retransmit
   it, so loss and latency seen during the run may come from the generator. The tool warns when the
   estimate `(tunnels + 1) x tcp_rmem[1]` exceeds `tcp_mem[1]` (pages): 2,500 tunnels are
   estimated at 80,032 pages (~328 MB), while a 2 GiB host's default is about 29,300. It is an
   estimate, not a guarantee in either direction. `tcp_mem` is visible only in the host's network
   namespace; inside a container the check is skipped with a warning.

## Build

The program is pure Go with no dependencies outside the standard library, and needs Go 1.21 or
newer. Cross-compile a static Linux binary on any machine that has Go:

```bash
cd proxy-capacity-load            # this repository
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o proxy-capacity .   # x86_64 VPS
# CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o proxy-capacity . # ARM VPS (check: uname -m)
scp proxy-capacity root@<polish-vps>:/root/proxy-bench/
```

Alternatively, if Go is installed on the VPS, clone this repository there and run
`go build -o proxy-capacity .` in it. The binary is git-ignored (`/proxy-capacity`).

Copy only the binary (and this README) to the VPS.

## Run

Use `tmux` or `screen` so an SSH disconnect does not end the run. If the session does drop,
SIGHUP still writes a partial report.

```bash
cd /root/proxy-bench
./proxy-capacity --clients 30
./proxy-capacity --clients 40
./proxy-capacity --clients 50
```

Optional flags (defaults shown):

```
--connections-per-client 50   --mbps-per-client 3   --duration 20m
--startup 30s   --progress-interval 5s   --results-dir <binary dir>/results   --ca-file <pem>
--protocol http|socks5 (default http)   --max-error-rate 0.005
--gen-max-drop-ratio 0.0001   --gen-max-pressures 0   (flags only; never asked)
--label key=value   (repeatable, max 20; flags only)
--steps N1,N2,...  --step-ramp 30s  --step-duration 3m  --knee-latency-factor 2
--knee-latency-floor 100ms  --stop-at-knee=true   (stepped load; flags only)
--workload slow|hold  --hold-probe-interval 30s
```

`--label` tags a run, e.g. `--label worker=sha256:7ddd… --label exit=nl --label note=after-tcp-tuning`.
Keys are 1–32 characters of `a-z 0-9 _ . -`; values are up to 200 printable characters on one line; a
key may appear only once. **Labels are written to the reports in plain text: never put credentials
there.**

Every report carries a `run` object (and a "run info" block at the top of the text report): a
`run_id` (UTC timestamp + 6 random hex characters, also used in the report file names), start and
end time (UTC, RFC 3339), the tool version (`-ldflags "-X main.version=…"`, default `dev`, plus the
VCS commit, dirty flag and time when built from a checkout, and the Go version), the generator host
(hostname, OS/arch, kernel, CPUs and model, memory, open-files limits, TCP sysctls), the labels, and
every effective parameter with its source (`flag`, `prompt` or `default`). Credentials never appear.

`--protocol` selects the proxy protocol for every tunnel: workload, preflight and canary.
Without it, an interactive terminal is asked first; piped (non-terminal) input uses `http`
and keeps its five lines.

After launch it asks, in this order:

| Prompt | Enter |
|---|---|
| Protocol | `http` or `socks5`; Enter alone means `http`. Asked only on a terminal and only without `--protocol`. |
| Proxy host | The **gateway** host or IP of the access under test. Not the exit IP shown in the dashboard. |
| Proxy port | The gateway's proxy port **for the selected protocol** (HTTP or SOCKS5 port) for that access. Choosing the host/port chooses the exit being tested. |
| Proxy username | Taken exactly as typed. For `http` it must not contain `:` (Basic auth); for `socks5` it may, but must be at most 255 bytes (RFC 1929). |
| Proxy password | Hidden while you type. Taken exactly as typed, special characters included. For `socks5`, at most 255 bytes. |
| Test file URL | `http://` or `https://` URL of the German file server, e.g. `http://<de-ip>:<port>/test-100MiB.bin` |

Then, on a terminal only, it asks for each workload option **not** given as a flag; Enter accepts
the default shown, and an invalid answer is re-asked (up to 3 tries; the entered value is never
echoed) using that option's own flag rules: virtual customers (required, no default), connections
per client (50), Mbit/s per client (3, decimal point: `2.5`, not `2,5`), steady-state duration
(20m, at most 168h), startup (30s, at most 1h), max error rate (0.005, `0 ≤ x < 1`). Limits that
relate several options (total tunnels ≤ 1,000,000, at least 1 B/s per tunnel) are checked once
all values are known, so `--clients 100000` followed by `10` connections per client is accepted. With piped input nothing
is asked: flags and defaults apply, and `--clients` is required. When both `--clients` and
`--connections-per-client` are given, the open-files and TCP-memory checks run before any prompt;
otherwise they run right after the workload questions.

Credentials are only kept in memory. They are never accepted as arguments and never written to
the console, reports or logs. Error text is scrubbed of the username, the password and their
encoded forms. `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` and similar variables are ignored. The tool
connects to the target directly **only** in the `--direct` control mode (see below); otherwise every
connection goes through the proxy.

The tool then prints the plan (customers, tunnels, per-customer and total rate, duration,
approximate volume, latency canary), runs a **preflight** and starts without asking for confirmation. The
preflight authenticates, opens one tunnel, fetches the first 64 KiB and validates the
response. If preflight fails, nothing else starts.

Ctrl+C (or SIGTERM/SIGHUP) closes every tunnel and writes a partial report marked
`INCOMPLETE`. Press Ctrl+C a second time to exit immediately.

## Stepped load (`--steps`)

`--steps 10,20,30,40,50` grows the load within one run (2–20 cumulative client counts, strictly
increasing; flags only). It replaces `--clients`, `--startup` and `--duration` (combining them is an
error); the largest step is the client count for the open-files and TCP-memory checks. Clients of
earlier steps keep running. Each step opens only its new clients' tunnels, interleaved over the first
5/6 of `--step-ramp` (default 30s), then measures for `--step-duration` (default 3m). The latency
canary runs in every measurement window, and the generator self-check takes snapshots at each
window's start and end.

The JSON gets a `steps` array (measurement windows only, ramps excluded): target and achieved
Mbit/s, live tunnels min/avg, error rate (same formula as the criterion), errors by category, body
stalls, reconnects, canary counts and successful-probe p50/p95/p99, and generator counter deltas
with a suspect flag. The text report adds one row per step, and progress lines show `step N/M`.
**Knee detection.** After each step's measurement window the step is `ok`, `fail` or `invalid`:

- `fail` if the error rate is above `--max-error-rate`, achieved Mbit/s is below 90 % of the step
  target, average live tunnels are below 90 % of the step's tunnels, the canary succeeded on fewer
  than 99 % of at least 10 probes, or (from step 2 on) the canary p95 exceeds
  `max(step-1 p95 × --knee-latency-factor, step-1 p95 + --knee-latency-floor)` (defaults 2 and 100ms);
- `invalid` if the generator self-check was suspect in that window.

Every triggered rule is listed with its measured value and threshold. The **knee** is the first
step that is not `ok`; the **capacity** is the last `ok` step before it (clients, tunnels, achieved
Mbit/s, canary p95), "below the first step" if step 1 already fails, or "at least the last step" if
no knee is found. With `--stop-at-knee` (default true) the run ends right after the knee step and
the remaining steps are reported as `not run`; with `--stop-at-knee=false` all steps run.

Status of a stepped run: `INCOMPLETE` on interrupt; `INVALID` if the knee step is invalid; `FAIL`
if a knee was found (capacity in the reasons); `PASS` if every planned step is ok. The existing
per-customer criteria, steady state and generator_health are computed over the last planned step
when it ran and are informational only (their findings appear as warnings). The JSON has a `knee`
object and a `result`/`result_reasons` per step; the text report shows a `capacity:` line under
STATUS and a result column in the step table. Non-stepped runs keep their verdict exactly.

## Hold workload (`--workload hold`)

`--workload hold` (or answering `hold` to `Workload [slow/hold] (default slow):`, asked on a terminal
right after the Mode question) measures connection capacity and idle-tunnel survival instead of
throughput. Tunnels open exactly as in the slow workload (ramp, proxy protocol or direct, TLS), then
download nothing: every `--hold-probe-interval` (default 30s, random phase per tunnel) each tunnel
sends `GET <file URL>` with `Range: bytes=0-0` on the same tunnel and reads the response fully (at
most 64 body bytes). A probe failure, or the tunnel closing or resetting while idle, ends the tunnel
as an error (`hold_probe_timeout`, `hold_probe_reset`, `hold_probe_closed`, `hold_probe_status_N`,
`hold_probe_body_too_large`, `hold_idle_closed`, `hold_idle_reset`, …) and the slot reconnects with
the usual backoff. `--mbps-per-client` is not used (and not asked). Piped input stays slow.

Verdict: the error-rate criterion (failed opens + abnormal drops over attempts + probes + carried
tunnels; a failed probe is counted once, as the abnormal drop it causes), the average-live-tunnel
and tunnel-deficit criteria apply; the throughput criteria are shown as not applicable. With
`--steps`, each step is judged on error rate, live tunnels, probe p95 against step 1 (instead of
the canary p95) and the generator; throughput is skipped, so the knee is a connection-count knee.

The JSON has `run.workload` and a `hold` section (probes, failures, probe latency p50/p95/p99 per
phase, live tunnels, a histogram of tunnel lifetime at every abnormal drop, and
`possible_idle_timeout` when at least 5 drops share a lifetime within ±5 %, e.g.
`possible idle timeout ≈ 900 s (37 tunnels dropped at 893–905 s)`).

## Control run (`--direct`)

Before testing a proxy, run the identical test straight to the file server:

```bash
./proxy-capacity --direct --clients 30      # same parameters as the proxy run you plan
./proxy-capacity --clients 30               # then the proxy run
```

`--direct` (or answering `direct` to the first question, `Mode [proxy/direct] (default proxy):`, on
a terminal) opens every workload connection, the preflight and the latency canary as plain TCP to
the file server's host:port, with TLS for https as usual. No proxy question is asked and no
credentials exist; only the test file URL and the workload options are asked. Criteria, error rate,
generator self-check and run metadata are evaluated exactly as for a proxy run. The reports say
`CONTROL RUN (direct, no proxy)` at the top, `run.mode` is `direct`, the protocol is `direct`, the
proxy fields are empty, and the report file names end in `-direct`. `--direct` cannot be combined
with `--protocol`. Piped input without `--direct` stays in proxy mode with exactly five lines.

**If the control run is not clean** (FAIL, INVALID, errors or stalls), the problem is the test bench
(generator host, file server or the network between them), not the proxy. Fix the bench before
testing the proxy; otherwise a proxy FAIL proves nothing about the proxy.

## How it behaves

- Tunnel opens are spread over the first 25 s of the 30 s startup, interleaved across customers.
  Measurement starts at +30 s and runs for `--duration`.
- Each tunnel sends `GET` over HTTP/1.1 inside its own CONNECT or SOCKS5 tunnel, with no HTTP/2 and no
  compression. Body bytes are discarded as they are read through small fixed buffers, so nothing
  is written to disk.
- Each tunnel reads its share (7,500 B/s by default) in chunks about every 250 ms. A per-tunnel
  token bucket holds at most 0.5 s of tokens, so a tunnel never catches up after a stall, and it
  starts empty with a random phase so tunnels don't all start in a burst.
  TCP buffering still lets the wire carry bursts: when a tunnel opens, the kernel accepts roughly
  its default receive window (~100 KB) before the paced reads take over. The target is
  **sustained payload throughput**, not perfectly smooth wire traffic.
- When a download completes, the same tunnel requests the file again. If the server closes the
  connection, the slot reconnects. Only two endings count as a clean server close: a fully
  received response that carried `Connection: close`, or a clean EOF on the reused connection
  before any byte of the next response. A reset, a failed request write, or a close after part of
  a status line, header block or body has arrived is an error (`http_connection_reset`,
  `request_write_error`, `http_response_truncated`, `body_truncated`, ...) and an abnormal drop.
- A slot holds at most one connection and replaces it only after closing it, so a customer never
  exceeds its tunnel count. After errors, reconnect backoff is 0.5 s doubling to 15 s, with jitter.
- Timeouts are sized for slow, long-lived downloads: dial 15 s, CONNECT reply or whole SOCKS5 handshake 30 s, TLS 30 s,
  response headers 30 s, and **20 s with no body bytes at all** (stall). There is deliberately no
  whole-download timeout.
- **Latency canary.** At 7,500 B/s a 100 MiB download takes about 3 h 53 min, so the workload
  tunnels issue almost no new requests after startup and cannot show how fresh requests behave
  under load. During steady state only, the canary therefore opens one **fresh** tunnel (CONNECT or SOCKS5)
  through the same proxy access every 5 s, does certificate-validated TLS for https, requests
  `Range: bytes=0-1023` of the same file URL, reads at most 1 KiB (even if Range is ignored) and
  closes. Each probe is bounded to 10 s. At most one probe is in flight: a probe that is due while
  the previous one is still running is skipped and counted, not queued. Redirects and compressed
  responses are failures. It adds at most one proxy tunnel and ~1 KiB per probe, and its
  connections, bytes, latencies and errors are reported separately and never counted toward any
  virtual customer.

## Reading results

Progress is printed every 5 s: established vs requested tunnels, current total Mbit/s, the
per-customer min/p50/max, how many customers are below 90 %, errors and reconnects, payload so
far, generator CPU and (in steady state) canary successes, failures and skips.

Each run writes `results/proxy-capacity-<timestamp>-<N>c.txt` (readable) and `.json` (complete,
including a 5 s timeline). Status:

| Status | Meaning | Exit code |
|---|---|---|
| `PASS` | Steady state completed and **every** customer met every pass criterion below | 0 |
| `FAIL` | At least one customer violated a criterion, tunnels never came up, aggregate below 90 %, or no payload | 1 |
| `INVALID` | The generator self-check found this host SUSPECT (see below): neither PASS nor FAIL can be trusted. `generator_health.status_without_generator_check` keeps the proxy-only result. | 3 |
| `INCOMPLETE` | Interrupted, or steady state never reached. **Never passes.** Takes priority over `INVALID`. | 130 |
| (none) | Bad input, fd limit too low, or preflight failed; no workload ran | 2 |

Pass criteria, per customer, evaluated over steady state only (never across startup or shutdown):

| Criterion | Requirement (defaults) | Measured from |
|---|---|---|
| `avg_payload_rate` | average ≥ 90 % of its rate (2.7 Mbit/s) | byte counters at steady start and end |
| `avg_live_tunnels` | average ≥ 90 % of its tunnels (45 of 50) | exact per-tunnel up/down timestamps |
| `worst_window_payload_rate` | every full 60 s window ≥ 90 % of its rate | byte counters sampled every 1 s |
| `tunnel_deficit_duration` | never fewer than 90 % of its tunnels live for 30 s in a row | exact per-tunnel up/down timestamps |

One more criterion is aggregate over all customers, also steady state only:

| Criterion | Requirement (default) | Measured from |
|---|---|---|
| steady-state error rate | errors / units ≤ `--max-error-rate` (0.005; must be `0 ≤ x < 1`) | phase counters, see below |

- errors = failed tunnel opens + abnormal drops (drops minus clean server closes);
- units = tunnel open attempts + HTTP responses received + tunnels already up when steady state
  began. The last term means a tunnel opened during startup that fails during steady state
  always counts, even when no open or response happens in steady state; errors never exceed units.
- Each event counts in the phase that is current when its result is recorded (an open when it
  finishes, a drop when the tunnel ends). Results after the measurement ended are not counted.
- No units at all means nothing happened in steady state: rate 0 (other criteria fail such a
  run). An interrupted run reports the rate over its partial steady state and stays `INCOMPLETE`;
  if steady state was never reached the criterion is not evaluated.

The JSON keeps `criteria.max_error_rate`, `steady_error_rate`, `steady_error_rate_errors`,
`steady_error_rate_units`, `error_rate_evaluated`, `error_rate_exceeded`, and adds
`steady_error_rate_carried_tunnels`.

The 60 s windows run from one 1 s sample to the sample closest to 60 s later, so a window spans
60 s ± 0.5 s and an outage is not diluted by extra time. Sampling is independent of
`--progress-interval`. If steady state is shorter than 60 s, the window criterion is marked
**not evaluated** (in the report and as a warning) and no partial window is reported; the averages
and the deficit criterion still apply. Brief isolated failures do not fail a run by themselves:
for example, all 50 tunnels of a customer down for 5 s still leaves its worst window at 92 %.
Every violation is listed in the JSON (`criteria.violations`) and the text report with the
customer, the measured value, the threshold and where in steady state it happened.

**Generator self-check.** On Linux the tool reads the kernel's TCP counters at run start, at the
start of steady state and at the end (`/proc/net/netstat` TcpExt: TCPRcvQDrop, TCPMemoryPressures,
TCPRcvPruned, TCPOFODrop, TCPTimeouts; `/proc/net/snmp` Tcp: RetransSegs, OutSegs, InSegs), samples
TCP memory from `/proc/net/sockstat` every second, and reads `net.ipv4.tcp_mem`, `tcp_rmem` and
`tcp_wmem` once. The generator is **SUSPECT** when, during steady state, any of these holds:
TCPRcvQDrop / InSegs exceeded `--gen-max-drop-ratio` (default 0.0001, `0 ≤ x < 1`),
TCPMemoryPressures exceeded `--gen-max-pressures` (default 0), peak TCP memory reached the `tcp_mem` pressure (middle)
value, average host CPU busy was above 85 %, or average steal was above 10 %. The status then
becomes `INVALID` (exit 3), the text report starts with a `GENERATOR SUSPECT` banner listing every
reason, and the JSON has `generator_health` (per-phase counter deltas, peak memory, sysctls,
thresholds, `suspect`, `reasons`, `available`). The timeline shows `tcp_mem_pages` and
`tcp_rcvq_drop_cumulative` per progress interval, and the progress line adds `gen drops N` when that
counter grows. Off Linux the counters are marked not available; the CPU rules still apply where the
CPU figures exist.

Sections of the report:

- **Startup vs steady state**: payload, average Mbit/s, attempts, errors, and tunnels live when
  measurement began.
- **Tunnel stability**: live-tunnel min/max/time-weighted average, missing tunnel-seconds,
  availability %, drops, reconnects, recovery time after a drop (p50/p95/max), tunnels down at
  the end and tunnels never established.
- **Pass criteria**: which criteria were evaluated, and every violation.
- **Throughput**: total and per-customer averages, the per-customer distribution, and each
  customer's worst 60 s window, minimum live tunnels and longest tunnel deficit.
- **Latency p50/p95/p99**: tunnel establishment (TCP + CONNECT or SOCKS5 handshake), TCP connect, TLS handshake and
  request → response headers, each split by phase.
  These are workload tunnels only; with a large file they are mostly startup samples.
- **Latency canary**: probes scheduled, attempted, succeeded, failed, skipped and aborted at stop,
  with steady-state TCP connect, proxy CONNECT/SOCKS5 reply (JSON key `proxy_connect_reply` for both), TLS (https only) and request → response
  headers p50/p95/p99, plus its own error categories (`probe_timeout`, `http_status_503`, ...).
  `not measured` (`null` in JSON) means there were no samples, never zero latency. Canary failures
  and skips are **warnings only**; no latency threshold affects the status.
- **Errors by category** (`proxy_auth_rejected_407`, `proxy_connect_status_502`, `socks_auth_rejected`,
  `socks_reply_5`, `socks_protocol_error`, `socks_connect_timeout`,
  `body_stall_timeout`, `body_truncated`, `http_response_truncated`, `dial_timeout`, and so on),
  with up to 3 sanitized samples each.
- **Generator**: process CPU (% of one core), host CPU busy and steal (Linux), RSS, heap and
  goroutines. If the generator is near saturation, a warning says so.

Read the result carefully:

- A PASS establishes a **tested operating point** for this access and path at this load. It is
  not the maximum capacity of the exit node and not a proven count of independently provisioned
  customers. It does not certify any latency SLO: check the canary section for that.
- A FAIL does not by itself show that the exit is the bottleneck. Compare the same time window
  with gateway/Go worker metrics, file-server metrics and generator-host metrics.
- A short loss on a single tunnel can be hidden for a few seconds by data the kernel had already
  buffered. Sustained problems show up as a rate shortfall, stall timeouts and drops.

## Development

```bash
cd capacity
go vet ./... && go test ./...
```

On recent macOS, Go 1.21 binaries need the external linker:
`GOFLAGS=-ldflags=-linkmode=external go test ./...`.

The tests run a local CONNECT proxy, a local SOCKS5 proxy and a file server (no external
network), and cover:

- authentication with special-character credentials;
- tunnel counts, pacing, and reuse after a completed download;
- recovery from dropped and black-holed tunnels;
- clean vs truncated/reset response endings;
- the pass criteria on synthetic 20-minute timelines (no 20-minute run needed);
- the latency canary: samples during long downloads, failures, skips, cancellation, no fallback;
- preflight failures (bad password, untrusted certificate, redirect, compression, proxy down);
- Ctrl+C cleanup and a credential-free output scan of the real binary;
- SOCKS5 handshake edge cases (auth version, RSV, every ATYP, truncation, REP codes, timeout,
  credential limits, HTTPS after the handshake) and SOCKS5 for workload, preflight and canary;
- error-rate accounting across startup, steady state and shutdown;
- interactive workload questions and flag boundaries.

`TestServeFixtures` is skipped by default. It can serve those fixtures so you can load-check the
binary locally; see its doc comment.
