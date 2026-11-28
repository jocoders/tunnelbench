# inspect, report and redact

## inspect

Read-only snapshots of a server's state. They never change anything, open no network connections
and work as a normal user; anything unreadable is marked `needs root` or `not present`. `static`
and `dynamic` run on Linux only; `diff` works anywhere.

```bash
tunnelbench inspect static  --role worker --process gost [--interface eth0] [--label note=...]
tunnelbench inspect dynamic --role worker --process gost
tunnelbench inspect diff before.json after.json
```

Every file carries the same header: `schema_version`, `kind`, `role` (`generator`, `worker`,
`exit`, `other`), hostname, UTC timestamp, tool version and labels. Output goes to `--results-dir`
(`results/`) as `inspect-<kind>-<role>-<host>-<UTC>.{json,md}`; the Markdown is also printed.

**static** — settings, once before a test series: host (kernel, virtualization, CPUs, memory),
capacity-relevant sysctls (`tcp_mem`, `tcp_rmem`/`tcp_wmem`, `ip_local_port_range`, `somaxconn`,
conntrack, ...), interfaces (speed, MTU, queues), processes given with `--process` (open-files
limits, cgroup `memory.max`/`cpu.max`, own network namespace and its TCP buffers, and application
limits from an environment **allowlist**: `PROXY_MAX_*`, `GOMAXPROCS`, `GOMEMLIMIT`, `GOGC` — no
other environment variable is ever read out) and IPVS. A "Limits at a glance" section explains them
with numbers, e.g. how much memory TCP may use, the worst-case buffer memory of 1,000 tunnels, or
the number of local ports.

**dynamic** — state and counters, right before and right after each test: CPU busy and steal,
memory, load; host TCP counters (receive-queue drops, memory pressure, listen overflows,
retransmits, softnet drops, sockstat); conntrack and IPVS entries; interface counters; per process
RSS, threads, open fds, cgroup memory and OOM events, and the TCP counters of its own network
namespace.

**diff** — two dynamic snapshots of the same host and role: counter deltas (a counter that went
down is shown as `reset`), gauges before → after, processes matched by name and PID (a changed PID
is `restarted`), and on top a severity-ordered "what grew" (`critical`, `warning`, `info`), e.g.
`warning: TCPRcvQDrop +88628 in netns of gost (pid 1234) — packets dropped for lack of TCP memory`.

## report

```bash
tunnelbench report --run results/tunnelbench-<run_id>-<N>c.json --inspect <file>.json ... [--out report.md]
```

Combines a run report (or a `--repeat` summary, whose per-run reports are found next to it) with
any number of inspect files in any order. Snapshots are grouped by role and host: the latest static,
the last dynamic before the run and the first after it, diffed automatically (a given diff file is
used as is). Missing or misordered snapshots are reported as warnings, never as errors.

Sections: Summary (status — with critical server events next to it — workload, result line,
reasons, time span), Possible bottlenecks, Test setup, Generator health, one section per server
(limits at a glance, what grew, key gauges), Results detail, Data sources. The bottleneck rules link
symptoms on the generator with evidence on the servers, always stated as "possible", for example:

- body stalls on the generator and TCP receive-queue drops on a server → TCP memory pressure on that server;
- connect timeouts or 504s and a server interface above 80 % of its speed → link near saturation;
- a restarted process or an OOM kill; accept-queue overflows; conntrack or open files ≥ 90 % of their limit;
- peak tunnels ≥ 90 % of `ip_local_port_range` or `PROXY_MAX_GLOBAL_CONNS`;
- a generator-INVALID run always comes first: the results describe the test bench, not the proxy.

The report reads JSON only and works on any OS.

## redact

```bash
tunnelbench redact [--keep-labels note] [--write-map] run.json snapshots*.json report.md
```

Writes `<name>.public.<ext>` next to each input and never changes the originals. Host names become
`host-N`, proxy hosts `proxy-N.example`, URL hosts `files-N.example` (path kept, query removed),
IPs documentation addresses (`192.0.2.x`, `2001:db8::x`), label values `<redacted>` (except
`--keep-labels`), image digests `sha256:<redacted>`, container IDs `ctr-N` and absolute paths their
base name. Numbers, statuses, metrics, tool version, OS/kernel/CPU, sysctl values, run IDs and roles
are kept. The same value gets the same placeholder in every file given together, so give the JSON
files together with the Markdown made from them.

After writing, every output is scanned for every original value; if one remains, the file is
named (never the value), removed, and the command exits 1. `--write-map` also writes
`redact-map.json`, which maps placeholders back to originals: **never publish it**.
