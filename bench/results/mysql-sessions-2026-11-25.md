# MySQL and MariaDB per-call sessions, 2026-11-25

Since [#45](https://github.com/anderson-0/qh/pull/45), each MySQL and MariaDB `query` call runs on a new database session that is closed when the call ends, and the setup statement before the user's SQL also checks the session's SQL mode and character set. This report measures what that costs, by comparing `main` before the change with the merged code.

In short:

- A sequential read costs about 0.6 to 0.7 ms more on a local container. A read-write `SELECT` costs 0.7 to 1.0 ms more.
- With 4 concurrent callers, read throughput is about half of what it was. With 8 callers sharing 4 slots, it is about 30%.
- Writes cost the same or slightly less, because the old code already opened a new session after each write.
- Every call returned the same outcome on both revisions, and no call session was reused.

## Setup

- **Revisions:** before, `main` at `cea4812`; after, `8da7175`, the engine code merged in #45.
- **Machine:** Apple M5 (10 cores, 32 GB), macOS 26.6, on battery with Low Power Mode on. Docker Desktop 4.95 with 10 CPUs and 25 GB. Go 1.27.2.
- **Servers:** one disposable container each of MySQL 8.0.46, MySQL 8.4.13, MariaDB 10.11.19 and MariaDB 11.4.13, over loopback. No other container ran during the measurement.
- **Method:** a throwaway Go probe opens the engine directly, not through MCP. Each worker runs warm-up calls, then times each call. There are 5 batches per revision, workload and pattern, with the revision order balanced across batches. Both revisions run against the same server in the same session. No model API was called.

Workloads:

| Name | Connection | Statement |
|---|---|---|
| ro-select | read-only | `SELECT id,name FROM users WHERE id=1` |
| rw-select | read-write | the same `SELECT` |
| rw-update | read-write | `UPDATE users SET name=IF(name='probe-a','probe-b','probe-a') WHERE id=1` |
| ro-explain | read-only | Explain of the `SELECT` |
| rw-explain-write | read-write | Explain of the `UPDATE` |

Patterns:

| Name | Callers | `pool_size` | Calls per caller | Pause between calls |
|---|---:|---:|---:|---:|
| seq | 1 | 1 | 100 | none |
| paced | 1 | 1 | 100 | 50 ms |
| conc4 | 4 | 4 | 50 | none |
| conc8 | 8 | 4 | 50 | none |

All times are milliseconds. Each value is the median of the five batch values. These are not confidence intervals. A local container has almost no network latency; over TLS, a slow authentication method or a remote network, each new session costs more.

## Sequential calls

p50 before → after, and the change:

| Workload | MySQL 8.0 | MySQL 8.4 | MariaDB 10.11 | MariaDB 11.4 |
|---|---|---|---|---|
| ro-select | 0.638 → 1.322 (+0.684) | 0.643 → 1.331 (+0.688) | 0.629 → 1.259 (+0.630) | 0.638 → 1.260 (+0.622) |
| rw-select | 2.516 → 3.474 (+0.958) | 2.649 → 3.473 (+0.824) | 1.160 → 1.821 (+0.661) | 1.159 → 1.832 (+0.673) |
| rw-update | 4.976 → 4.831 (−0.145) | 4.759 → 4.587 (−0.172) | 2.344 → 2.201 (−0.143) | 2.345 → 2.212 (−0.133) |
| ro-explain | 0.723 → 1.400 (+0.677) | 0.712 → 1.387 (+0.675) | 0.642 → 1.255 (+0.613) | 0.649 → 1.267 (+0.618) |
| rw-explain-write | 2.020 → 1.883 (−0.137) | 2.018 → 1.903 (−0.115) | 1.973 → 1.838 (−0.135) | 1.894 → 1.751 (−0.143) |

The p95 changed by about the same amounts: +0.56 to +0.78 ms for ro-select, +0.68 to +0.90 ms for rw-select. MySQL read-write calls cost more than MariaDB's on both revisions because they also use a control session that can stop the statement on timeout.

Writes do not get slower: before this change, a session that ran a write was already closed afterwards. Without the reset statement the old code sent, writes are slightly faster.

## Calls with pauses

With a 50 ms pause between calls, p50 before → after:

| Workload | MySQL 8.0 | MySQL 8.4 | MariaDB 10.11 | MariaDB 11.4 |
|---|---|---|---|---|
| ro-select | 1.315 → 3.731 | 1.282 → 3.636 | 1.243 → 3.447 | 1.250 → 3.543 |
| rw-select | 5.202 → 6.591 | 5.071 → 6.706 | 2.958 → 4.496 | 3.038 → 4.521 |
| rw-update | 8.769 → 8.633 | 8.489 → 8.364 | 5.507 → 5.369 | 5.564 → 5.411 |

Both revisions are slower here than in the sequential pattern, and the gap for reads is wider: +2.2 to +2.4 ms. The machine was on battery with Low Power Mode on. A likely cause is that idle pauses let the CPU and Docker's network path slow down, and opening a session crosses that path more times than reusing one. This was not confirmed, so treat these numbers as specific to this machine.

## Concurrent calls

Calls per second before → after, and the ratio:

| Pattern | Workload | MySQL 8.0 | MySQL 8.4 | MariaDB 10.11 | MariaDB 11.4 |
|---|---|---|---|---|---|
| conc4 | ro-select | 4180 → 2034 (0.49) | 4219 → 2062 (0.49) | 4379 → 2207 (0.50) | 4320 → 2118 (0.49) |
| conc4 | rw-select | 967 → 790 (0.82) | 983 → 792 (0.81) | 2248 → 1527 (0.68) | 2220 → 1500 (0.68) |
| conc4 | rw-update | 411 → 417 (1.02) | 480 → 489 (1.02) | 1108 → 1138 (1.03) | 1106 → 1131 (1.02) |
| conc4 | ro-explain | 3969 → 1963 (0.49) | 3940 → 1999 (0.51) | 4218 → 2142 (0.51) | 4110 → 2140 (0.52) |
| conc8 | ro-select | 4197 → 1214 (0.29) | 4328 → 1198 (0.28) | 4416 → 1285 (0.29) | 4186 → 1268 (0.30) |
| conc8 | rw-select | 969 → 813 (0.84) | 980 → 828 (0.84) | 2250 → 1128 (0.50) | 2278 → 1122 (0.49) |
| conc8 | rw-update | 404 → 423 (1.05) | 477 → 491 (1.03) | 1038 → 1080 (1.04) | 1036 → 1067 (1.03) |

Concurrent reads lose the most, because each call now spends part of its time connecting and authenticating. With 8 callers and 4 slots, callers also wait for a slot while another call connects. Writes keep their throughput. Every call in these patterns opened exactly one session (0.99 to 1.00 new sessions per call after warm-up).

## First call on a new connection

Single calls on a freshly opened engine, median of five, before → after:

| Workload | MySQL 8.0 | MySQL 8.4 | MariaDB 10.11 | MariaDB 11.4 |
|---|---|---|---|---|
| ro-select | 1.185 → 1.794 | 0.932 → 1.569 | 1.487 → 1.853 | 1.250 → 1.598 |
| rw-select | 6.413 → 6.896 | 6.543 → 6.825 | 2.454 → 2.701 | 3.448 → 3.298 |
| rw-update | 10.845 → 9.299 | 10.499 → 10.740 | 3.456 → 4.196 | 4.664 → 4.227 |

These are single samples per batch, so they vary more. The first read costs 0.3 to 0.6 ms more, because the old code reused the session that opening the engine had already connected.

## Outcomes and session checks

- Every workload returned the same outcome on both revisions: success, `query_error` for statements that fail, `timeout` for a statement that runs past its deadline, and truncated success for a capped read.
- A separate check ran 40 sequential calls and 160 concurrent calls per server and read each call's `CONNECTION_ID()`. After the change, no call ran on a session an earlier call had used, and no used session was left in the pool.
- The setup statement's mode check did not refuse any call: every server ran with its default SQL mode.
- Timeouts and cancellation behaved the same on both revisions.

## Costs and limits

- Each call pays for one connection and authentication. The local numbers above are the lower bound.
- Server limits that count connections, such as `max_user_connections` and `MAX_CONNECTIONS_PER_HOUR`, now see one connection per call. A server that refuses a connection because it has too many makes the call return `busy`.
- MySQL read-write calls can use up to twice `pool_size` connections, as before.
- This report measures the engine directly. It does not measure end-to-end MCP calls or model token use. The MCP tool surface did not change.

## Reproduction

The probe is a throwaway test harness and is not committed. To repeat the comparison, archive each revision into a temporary checkout, add a timing test to `internal/engine/mysql` that opens the engine with the `pool_size` and caller counts above, run both binaries against the same disposable containers in alternating order, and compare the batch medians. The measurement needs Docker and calls no model API.
