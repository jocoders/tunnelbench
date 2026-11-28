# tunnelbench

Load and soak testing for HTTP CONNECT and SOCKS5 proxies with thousands of long-lived tunnels.

Most proxy problems do not show up as "requests per second". They show up after minutes, as
tunnels that stall, bodies that end early, or a proxy that quietly runs out of memory or file
descriptors. tunnelbench holds thousands of real tunnels open through one proxy access, paces
downloads through them for as long as you ask, and reports every stall, truncation, reset and
reconnect. It checks that the load generator itself is not the bottleneck, inspects the proxy
servers before and after the test, and combines everything into one report.

**How it differs from k6, wrk or g3bench:** those measure how many requests per second a server
answers. tunnelbench measures whether a proxy keeps many long-lived tunnels healthy at a given
load: live tunnels over time, per-customer throughput, worst 60-second windows, and the errors
that end tunnels. It also has an open-loop rate mode and a throughput mode for the
request-oriented questions.

## Features

- **Workloads:** `slow` (paced downloads per virtual customer), `hold` (mostly idle tunnels with
  keep-alive probes; detects idle timeouts), `throughput` (unpaced, finds the maximum Mbit/s) and
  `rate` (open loop: new tunnels per second, latency from the scheduled start).
- **Protocols:** HTTP CONNECT with Basic auth, SOCKS5 with username/password; TLS to the target for https.
- **`--direct` control run** straight to the file server, to prove the test bench is clean.
- **`--steps` and knee detection:** grow the load within one run and get the capacity.
- **`--repeat` and medians:** repeat a run and see how stable the result is.
- **Generator self-check:** kernel TCP drops and memory pressure, CPU busy and steal; a suspect
  generator makes the run `INVALID` instead of blaming the proxy.
- **`inspect static | dynamic | diff`:** read-only snapshots of the proxy servers with
  plain-language explanations, and what grew during the test.
- **`report`:** one Markdown report combining a run with the server snapshots, with rule-based
  hints about possible bottlenecks.
- **`redact`:** shareable copies with host names, IPs, URLs and labels replaced.

## Install

```bash
go install github.com/jocoders/tunnelbench@latest
```

Or download a static binary for linux/amd64, linux/arm64 or darwin/arm64 from the
[releases page](https://github.com/jocoders/tunnelbench/releases) and check it against
`SHA256SUMS`. Go 1.26 or newer is needed to build from source; there are no dependencies outside
the standard library.

## Quick start

You need a proxy you are allowed to test, its credentials, and an HTTP(S) file server reachable
from the proxy's exit that serves a large file (e.g. 100 MiB) without compression or redirects.

```bash
tunnelbench --version
tunnelbench --direct --clients 5 --duration 2m     # control run: straight to the file server
tunnelbench --clients 5 --duration 2m              # the same through the proxy
```

The tool asks for the proxy host, port, username, password (hidden) and the file URL, prints the
plan, runs a preflight and writes `results/tunnelbench-<run_id>-<N>c.{txt,json}`.

## Recommended workflow

1. **Inspect the servers** (worker/gateway and exit), once before the series:
   `tunnelbench inspect static --role worker --process <proxy-binary>`.
2. **Control run** with `--direct` and the parameters you plan to use. If it is not clean, fix
   the generator host, file server or network first.
3. **Find the knee** with a stepped run whose first step is well below the expected capacity:
   `tunnelbench --steps 10,20,40,60,80 --step-duration 3m`.
4. **Confirm** with a normal run at 70–80 % of that capacity, taking
   `tunnelbench inspect dynamic --role worker --process <proxy-binary>` on each server right before
   and right after it (`--repeat 3` shows how stable it is).
5. **Report:** `tunnelbench report --run results/tunnelbench-<run_id>-<N>c.json --inspect <snapshot>.json ...`.
6. **Redact before sharing:** `tunnelbench redact --keep-labels note <run>.json <snapshots>.json report-<run_id>.md`.

## Statuses and exit codes

| Status | Meaning | Exit code |
|---|---|---|
| `PASS` | Steady state completed and every pass criterion held | 0 |
| `FAIL` | A criterion failed (or, stepped, a knee was found) | 1 |
| `INVALID` | The generator self-check was suspect: the result describes the test bench, not the proxy | 3 |
| `INCOMPLETE` | Interrupted, or steady state never reached; never passes | 130 |
| — | Bad input, environment check or preflight failed; no workload ran | 2 |

## Preparing the generator host

- **Open files:** at least `tunnels + 129` file descriptors. The tool stops with the exact `ulimit`
  command if the hard limit is too low; it never changes system limits.
- **TCP memory (Linux):** slow tunnels keep their receive buffers full. All tunnels share
  `net.ipv4.tcp_mem`; above its middle (pressure) value the kernel drops data and the proxy has to
  retransmit, which looks like a proxy problem. The tool warns before the run and the self-check
  flags it afterwards. Give the host enough RAM or raise `tcp_mem`, or split clients across hosts.
- **Local ports:** `net.ipv4.ip_local_port_range` limits concurrent outbound connections to one
  destination; the `rate` workload also leaves sockets in `TIME_WAIT`.
- **Metered links:** a proxy's exit counts every byte twice (in and out). The default slow run moves
  gigabytes (50 customers × 3 Mbit/s for 20 minutes ≈ 22.5 GB); the `throughput` workload stops at
  `--max-bytes` (default 10 GB).

## Responsible use

Only test proxies you own or are explicitly authorised to test, and only through file servers you
control. Load tests can degrade a service for its other users. Credentials are asked interactively,
kept in memory only, and never written to the console, reports or logs; error text is scrubbed of
them. Labels are written in plain text, so never put credentials there.

## Limitations

- The generator self-check and `inspect` read Linux `/proc` and `/sys`; on other systems the load
  test runs but the kernel checks are not available, and `inspect` refuses to run.
- One generator host per run. For more load, run several hosts and compare their reports.
- HTTP/1.1 inside each tunnel; no HTTP/2 or compression.

## Documentation

- [Usage: flags, prompts, files](docs/usage.md)
- [Workloads, steps, repeat and control runs](docs/workloads.md)
- [inspect, report and redact](docs/inspect-and-report.md)
- [Reading results: criteria, error rate, generator self-check](docs/reading-results.md)
- [Example report (redacted)](examples/)

## License

[MIT](LICENSE)
