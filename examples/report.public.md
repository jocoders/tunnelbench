# tunnelbench report — 20260101T000000Z-77a34f

## Summary

- **status: PASS — but 3 critical server events (host-2: gost restarted, oom +1, oom_kill +1)** — workload slow, mode proxy
- server events: 3 critical, 5 warning
- achieved 6.000 of 6.000 Mbit/s, error rate 0.00%
- run id 20260101T000000Z-77a34f
- time span (UTC): 2026-01-01T00:00:00Z -> 2026-01-01T00:02:30Z (2m30s)

## Possible bottlenecks

- possible: stalls likely caused by TCP memory pressure on host-2 (worker): the generator saw 12 body stalls or truncations; TCPMemoryPressures +3 in netns of gost (pid 1234), TCPRcvQDrop +88628 in netns of gost (pid 1234)
- possible: a process on host-2 (worker) was killed or restarted during the test: gost restarted (pid 5678 -> 6000); oom_kill +1 in gost cgroup

## Test setup

- tool: tunnelbench dev (commit unknown) go1.27.3
- generator: host-1, linux/amd64, kernel 6.8.0-48-generic, 4 CPUs, 8.59 GB RAM
- labels: note=synthetic-example

| parameter | value | source |
|---|---|---|
| direct | false | default |
| protocol | http | default |
| proxy_host | proxy-1.example | prompt |
| proxy_port | 3128 | prompt |
| file_url | http://files-1.example:8080/test-100MiB.bin | prompt |
| clients | 2 | default |
| connections-per-client | 50 | default |
| mbps-per-client | 3 | default |
| duration | 2m | default |
| startup | 30s | default |
| progress-interval | 5s | default |
| workload |  | default |
| max-error-rate | 0 | default |
| gen-max-drop-ratio | 0 | default |
| gen-max-pressures | 0 | default |
| repeat | 0 | default |
| results-dir |  | default |
| ca-file |  | default |

## Generator health

- ok
- kernel TCP counters: not available (kernel TCP counters (/proc/net/netstat, /proc/net/snmp, /proc/net/sockstat) not available on darwin)

## Server host-2 (worker)

### Limits at a glance

- TCP may use up to 1536 MB (38% of RAM); pressure (buffer trimming) starts at 512 MB — more than 25% of RAM can go to socket buffers (tcp_mem in 4096-byte pages)
- one connection may buffer up to 6144 KB received and 4096 KB to send; a proxied tunnel uses 2 sockets (client side and upstream), so one tunnel may buffer up to 20480 KB and 1000 tunnels could need up to 20972 MB in the worst case (tcp_mem max is 1536 MB)
- 28232 local ports (32768-60999) = at most 28232 concurrent outbound connections from one source IP to one destination IP:port
- gost (pid 1234) may open 65536 files = at most about 65536 sockets (hard limit 1048576)
- gost (pid 6000) may open 1024 files = at most about 1024 sockets (hard limit 524288)
- gost (pid 1234) container memory limit: 1074 MB (memory.max)
- gost (pid 6000) container memory: unlimited (no memory.max in its cgroup)
- conntrack is not loaded: no connection-tracking limit
- a listener can queue at most 4096 accepted and 1024 half-open connections in a burst (somaxconn, tcp_max_syn_backlog)
- tcp_slow_start_after_idle = 1: long-lived connections that pause (idle tunnels, paced downloads) restart slow start and are slower right after the pause
- eth0: 10000 Mbit/s, MTU 1500, 2 rx / 2 tx queues
- lo: speed unknown, MTU 65536, 1 rx / 1 tx queues

### What grew

2025-12-31T23:59:00Z -> 2026-01-01T00:03:30Z (270 s)

- critical: gost restarted: pid 5678 -> 6000 — the process was replaced during the test (crash, OOM kill or redeploy)
- critical: oom +1 in gost cgroup — the cgroup reached its memory limit
- critical: oom_kill +1 in gost cgroup — a process was killed by the memory limit
- warning: TCPMemoryPressuresChrono +40 in host — milliseconds spent under TCP memory pressure
- warning: TCPRcvPruned reset in host (7 -> 0) — the counter restarted: reboot or process restart
- warning: TCPTimeouts reset in host (41 -> 5) — the counter restarted: reboot or process restart
- warning: TCPMemoryPressures +3 in netns of gost (pid 1234) — TCP entered memory pressure
- warning: TCPRcvQDrop +88628 in netns of gost (pid 1234) — packets dropped for lack of TCP memory
- info: RetransSegs +25 in host — segments retransmitted

### Key gauges

| scope | gauge | before | after |
|---|---|---|---|

## Results detail

```
pass criteria (every customer, steady state only, threshold 90%)
  average payload rate >= 2.700 Mbit/s                                     evaluated
  average live tunnels >= 45.0 of 50                                       evaluated
  worst full 60 s window >= 2.700 Mbit/s (1 s byte samples)                evaluated
  never < 45.0 of 50 tunnels live for 30 s in a row (exact timestamps)     evaluated
  aggregate steady error rate <= 0.000% (failed opens + abnormal drops / opens + responses + carried tunnels) evaluated
    measured 0.000% (0 errors / 0 units, 0 of them carried tunnels), threshold 0.000%: ok
  violations: none
```

## Data sources

| file | kind | role | host | timestamp |
|---|---|---|---|---|
| tunnelbench-example-run.json | run | generator | host-1 | 2026-01-01T00:00:00Z |
| inspect-static-worker.json | static | worker | host-2 | 2025-12-31T23:00:00Z |
| inspect-dynamic-worker-before.json | dynamic | worker | host-2 | 2025-12-31T23:59:00Z |
| inspect-dynamic-worker-after.json | dynamic | worker | host-2 | 2026-01-01T00:03:30Z |
