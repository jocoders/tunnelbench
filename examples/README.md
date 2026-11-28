# Example

`report.public.md` is a combined report (`tunnelbench report`) after `tunnelbench redact`:
a slow run with body stalls, plus static and dynamic snapshots of one worker that show TCP memory
pressure and an OOM kill in its network namespace and cgroup.

**It is synthetic**, built from the test fixtures, so its numbers are illustrative only. It will be
replaced by a redacted report from a real run.
