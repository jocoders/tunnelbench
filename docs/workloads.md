# Workloads

All workloads open tunnels the same way (HTTP CONNECT or SOCKS5, then TLS for https) through
**one** proxy access: the same credentials and entry point for every tunnel. The "virtual
customers" of the slow workload are synthetic groups of tunnels, not separately authenticated
customers and not distinct exit IPs; every report says so.

## slow (default)

Each customer holds `--connections-per-client` tunnels that together download a controlled file at
`--mbps-per-client`. With the defaults (50 tunnels, 3 Mbit/s) each tunnel reads 7,500 B/s; the run
has a 30 s startup and 20 minutes of steady-state measurement.

| `--clients` | tunnels | total payload | steady-state volume (20 min) |
|---|---|---|---|
| 30 | 1,500 | 90 Mbit/s | ≈ 13.5 GB |
| 50 | 2,500 | 150 Mbit/s | ≈ 22.5 GB |

- Tunnel opens are spread over the first 5/6 of the startup, interleaved across customers.
- Each tunnel sends `GET` over HTTP/1.1 and discards the body through small fixed buffers; nothing
  is written to disk. A per-tunnel token bucket (at most 0.5 s of tokens, random start phase) paces
  the reads in ~250 ms chunks, so a tunnel never catches up after a stall. The target is sustained
  payload throughput, not perfectly smooth wire traffic: the kernel accepts about one receive
  window before paced reads take over.
- When a download completes, the tunnel requests the file again. Only a fully received response
  with `Connection: close`, or a clean EOF between downloads, is a clean close; a reset, a failed
  request write or a close mid-response is an error (`http_connection_reset`,
  `http_response_truncated`, `body_truncated`, ...) and an abnormal drop.
- A slot holds at most one connection and replaces it only after closing it. Reconnect backoff is
  0.5 s doubling to 15 s, with jitter.
- Timeouts: dial 15 s, CONNECT reply or SOCKS5 handshake 30 s, TLS 30 s, response headers 30 s,
  and 20 s without any body bytes (stall). There is no whole-download timeout.
- **Latency canary:** during steady state, every 5 s, one fresh tunnel through the same access with
  a 1 KiB Range GET (bounded to 10 s, at most one in flight). Its results are reported separately
  and never count toward any customer; canary problems are warnings only.

## hold

Opens the tunnels like `slow`, then downloads nothing. Every `--hold-probe-interval` (30s, random
phase) each tunnel sends `GET` with `Range: bytes=0-0` on the same tunnel. A probe failure, or the
tunnel closing or resetting while idle, ends it as an error (`hold_probe_timeout`,
`hold_idle_closed`, ...) and the slot reconnects. Measures connection capacity and idle-tunnel
survival: live tunnels, probe latency, and the lifetime of every abnormally dropped tunnel. When at
least 5 drops share a lifetime within ±5 %, the report says e.g.
`possible idle timeout ≈ 900 s (37 tunnels dropped at 893–905 s)`. Throughput criteria do not
apply; `--mbps-per-client` is not used.

## throughput

A few tunnels download **unpaced** (e.g. `--clients 1 --connections-per-client 8`) to find the
maximum Mbit/s. Reports aggregate Mbit/s per ~1 s (p50, p10, max, mean), per-tunnel Mbit/s, time to
first byte and stalls. `--max-bytes` (10 GB) ends the run when total payload reaches it; with at
least 30 s of steady state the run still gets a verdict, otherwise it is `INCOMPLETE`. `FAIL` if the
error rate is too high or the steady p50 is below the optional `--min-mbps`. Result line:
`throughput: p50 187.4 Mbit/s (p10 171.2, max 196.0) over 8 tunnels`.

## rate

Open loop: a scheduler starts `--rate` new tunnels per second at exact times, never waiting for
earlier ones. Each tunnel opens, does TLS for https, sends one Range GET of `--rate-bytes` (1024),
reads it and closes; the canary is not run.

- Latency (first byte, total) is measured from the **scheduled** start, so a generator that falls
  behind cannot hide slow periods (no coordinated omission). The scheduling lag is reported, and a
  lag p99 above `--gen-max-sched-lag` (50 ms) makes the generator SUSPECT.
- At `--rate-max-inflight` (10000) in-flight tunnels a due start is not made and counts as
  `generator_backlog`, an error: the system is not keeping up.
- Every tunnel counts in the window its start was scheduled in; at the end its in-flight tunnels
  get up to 30 s, the rest count as `rate_unfinished`.
- Reports scheduled, started, completed and failed per category, completions per second, latency
  for TCP connect, proxy handshake, TLS, first byte and total, in-flight min/avg/max and a
  Little's-law check. `FAIL` on the error rate (failed incl. backlog over scheduled) or the
  optional `--max-p99`.
- Many short connections leave `TIME_WAIT` sockets on the generator; local-port exhaustion shows as
  `local_ports_exhausted`. Widen `net.ipv4.ip_local_port_range` or use several generator hosts.

## Control run (`--direct`)

The same workload straight to the file server, without a proxy or credentials. Criteria and the
generator self-check are evaluated exactly as for a proxy run; reports say
`CONTROL RUN (direct, no proxy)` and their file names end in `-direct`. **If the control run is not
clean, the problem is the test bench (generator, file server, network), not the proxy.**

## Stepped load (`--steps`)

`--steps 10,20,40,60,80` grows the load within one run: cumulative client counts (tunnels per
second for `rate`). Earlier clients keep running; each step opens only its new clients' tunnels over
`--step-ramp` (30s) and then measures for `--step-duration` (3m). After each measurement window the
step is:

- `fail` if its error rate is above `--max-error-rate`, achieved Mbit/s is below 90 % of the step
  target, average live tunnels are below 90 %, the canary succeeded on fewer than 99 % of at least
  10 probes, or (from step 2) the canary p95 exceeds `max(step-1 p95 × --knee-latency-factor,
  step-1 p95 + --knee-latency-floor)`;
- `invalid` if the generator self-check was suspect in that window;
- otherwise `ok` (throughput also marks `saturated` when the p50 grew less than `--saturation-gain`).

Hold uses the probe p95 instead of the canary and skips throughput; rate uses the total-latency p95
and fails on any `generator_backlog`; throughput keeps only the error-rate and generator rules.

The **knee** is the first step that is not ok and the **capacity** is the last ok step before it.
With `--stop-at-knee` (default) the run ends after the knee step. Status: `INCOMPLETE` on interrupt,
`INVALID` if the knee step is invalid, `FAIL` if a knee was found (with the capacity), `PASS` if
every step was ok.

## Repeated runs (`--repeat`)

`--repeat N` runs the same test N times with one set of answers, pausing `--repeat-pause` (60s)
between runs so the servers recover. Each run is complete (own preflight, report and self-check)
and all share a `group_id`. The summary `tunnelbench-<group_id>-summary.{txt,json}` lists every run
and, per key metric, the median, min, max and spread = (max − min) / median. A metric is noted
`unstable` when its spread exceeds `--repeat-max-spread` (0.2) **and** its absolute difference
exceeds a floor (20 ms latency, 0.1 percentage points error rate, 3 stalls or drops, 1 Mbit/s,
1 % of the tunnels, 1/s). Summary status: `INCOMPLETE` if interrupted, `INVALID` if any run is
INVALID, `FAIL` if any run fails, `PASS` only if all pass. A run whose preflight fails gets a FAIL
row and the series continues.
