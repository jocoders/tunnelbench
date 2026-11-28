# Reading results

## Progress

Every `--progress-interval` (5s) a line shows established vs planned tunnels, current Mbit/s, the
per-customer min/p50/max, how many customers are below 90 %, errors and reconnects, payload so
far, generator CPU and, in steady state, the canary. `gen drops N` appears when the generator's own
kernel dropped received data. Stepped and repeated runs prefix `step N/M` or `repeat i/N`.

## Statuses

| Status | Meaning | Exit code |
|---|---|---|
| `PASS` | Steady state completed and every pass criterion held | 0 |
| `FAIL` | A criterion failed, tunnels never came up, aggregate below 90 %, no payload, or (stepped) a knee was found | 1 |
| `INVALID` | The generator self-check was suspect; `generator_health.status_without_generator_check` keeps the proxy-only result | 3 |
| `INCOMPLETE` | Interrupted, or steady state never reached. Never passes; takes priority over INVALID | 130 |
| — | Bad input, environment check or preflight failed; no workload ran | 2 |

## Pass criteria (slow)

Per customer, over steady state only:

| Criterion | Requirement (defaults) | Measured from |
|---|---|---|
| `avg_payload_rate` | average ≥ 90 % of its rate | byte counters at steady start and end |
| `avg_live_tunnels` | average ≥ 90 % of its tunnels | exact per-tunnel up/down timestamps |
| `worst_window_payload_rate` | every full 60 s window ≥ 90 % of its rate | byte counters sampled every 1 s |
| `tunnel_deficit_duration` | never below 90 % of its tunnels for 30 s in a row | exact per-tunnel up/down timestamps |

If steady state is shorter than 60 s (or 30 s), the window (or deficit) criterion is marked **not
evaluated**. Brief isolated failures do not fail a run by themselves; every violation is listed with
the customer, value, threshold and position in steady state.

## Error rate

Aggregate over all customers, steady state only: errors / units ≤ `--max-error-rate` (0.005).

- errors = failed tunnel opens + abnormal drops (drops minus clean server closes);
- units = open attempts + HTTP responses + tunnels already up when steady state began, so a tunnel
  opened in startup that fails in steady state always counts;
- each event counts in the phase current when its result is recorded; results after the end are
  not counted. The hold workload adds probes to the units; rate uses failed (incl. backlog) over
  scheduled.

## Generator self-check

On Linux the tool reads the kernel's TCP counters at run start, at the start of steady state and at
the end, samples TCP memory every second and reads `tcp_mem`, `tcp_rmem` and `tcp_wmem` once. The
generator is **SUSPECT** when, during steady state:

- TCPRcvQDrop / InSegs exceeds `--gen-max-drop-ratio` (0.0001);
- TCPMemoryPressures exceeds `--gen-max-pressures` (0);
- peak TCP memory reached the `tcp_mem` pressure value;
- average host CPU busy was above 85 % or steal above 10 %;
- (rate) the scheduling lag p99 exceeded `--gen-max-sched-lag` (50 ms).

The run is then `INVALID`, the text report starts with a `GENERATOR SUSPECT` banner listing every
reason, and the JSON has `generator_health`. Off Linux the kernel counters are marked not available.

## Report sections

- Startup vs steady state: payload, Mbit/s, attempts, errors, tunnels live when measurement began.
- Tunnel stability: live tunnels, missing tunnel-seconds, availability, drops, reconnects,
  recovery time, tunnels down at the end and never established.
- Pass criteria and every violation; per-customer throughput, worst window and deficit.
- Latency p50/p95/p99 of tunnel establishment, TCP connect, TLS and first byte, per phase.
- Latency canary: probes and their latency; `not measured` (`null`) means no samples, never zero.
- Errors by category (`proxy_auth_rejected_407`, `proxy_connect_status_502`, `socks_reply_5`,
  `body_stall_timeout`, `body_truncated`, ...) with up to 3 sanitized samples each.
- Generator: process CPU, host CPU busy and steal, RSS, heap and goroutines.
- Workload sections: steps and knee, hold, throughput, rate, and the repeat summary.

## How to read a result

- A PASS is a **tested operating point** for this access and path at this load: not the maximum
  capacity of the proxy, not a count of independently provisioned customers, and not a latency SLO.
- A FAIL does not by itself show where the bottleneck is. Compare with the server snapshots
  (`inspect` and `report`) and with a `--direct` control run.
- A short loss on one tunnel can be hidden for a few seconds by data the kernel had already
  buffered; sustained problems show up as a rate shortfall, stalls and drops.
