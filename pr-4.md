## Description

A request on an HTTP/2 peer with no connection dialed the first one while holding the peer's mutex. Every other request for that peer blocked on the mutex, which cannot be interrupted, so while a destination was slow to accept a connection, requests overran their deadlines by however long the dial took. If the dial failed, the waiting requests then dialed in turn, one after another.

### What changes

- The first connection is dialed **once**, in a goroutine of its own, however many requests are waiting for it.
- Every request that needs a connection waits for that dial **with its own context**: a request whose deadline passes returns at once, and the dial it leaves behind goes on and serves the next request.
- If the dial fails, the requests that were waiting for it **fail together** with its error, and the next request to need a connection starts another dial. A failure is not remembered.
- A dial that begins after another request has already added a connection does not add a second one.
- The mutex now only serializes creating the peer's pool (`createH2Pool`); `h2Sender` takes the request's context (it is unexported, so the signature change only touches tests).
- The first connection is still published as soon as it is dialed, with no extra round trip before it is used.

The pool creation, the transport-stopping and peer-released checks, and the publication order that `ReleasePeer` and `Stop` rely on are moved as they were, only out of the dial's critical section.

### Stack

This is part 4 of 5. Review only the last commit (`41ac0379`); the earlier ones are PRs 1–3. This PR touches only `transport/http`.

| # | PR | Branch | Change |
|---|---|---|---|
| 1 | _(to be opened)_ | `saurabhnegi/pool-1-benchmarks` (`7ef08549`) | Benchmarks for the pool (no production change) |
| 2 | _(to be opened)_ | `saurabhnegi/pool-2-scale-up` (`21510eff`) | Scale up in parallel; back off from failed dials |
| 3 | _(to be opened)_ | `saurabhnegi/pool-3-grpc-ready` (`e776b980`) | gRPC: send requests to connections that are ready |
| **4** | **_(to be opened)_** | `saurabhnegi/pool-4-h2-first-dial` (`41ac0379`) | **HTTP/2: share the first dial; honor request deadlines while it runs** |
| 5 | _(to be opened)_ | `saurabhnegi/pool-5-h2-conn-lifecycle` (`180405c0`) | HTTP/2: let a closing connection finish its requests; probe a silent one |

### Behavior changes

- A request waiting for the first connection returns at its own deadline instead of when the dial finishes. Through the Outbound it is reported as a client timeout, as before.
- Requests that arrive together before a peer's first connection exists (64 of them, with an instant connect) take about 50–70 µs longer in total, once per peer (see Benchmarks).
- When the first dial fails, every request that was waiting fails with that dial's error at once, instead of each making its own dial in turn. The trade-off: a destination that comes back between two of those sequential attempts used to let the later waiters through; now they fail together and the next request retries. In exchange, N waiting requests no longer take N dial-timeouts to fail.

Existing tests: `h2Sender()` became `h2Sender(context.Background())` in the tests and the contention benchmark that call it, and two comments that described the old two-step locking were updated. No assertion changed.

### Benchmarks

Before = PR 3, after = this PR; same harness, same machine, 10 runs each (medians; `benchstat` prints the change only where the difference is significant, p ≤ 0.05, and `~` where it is not). `H2PoolColdStartDeadline` is the scenario this PR is for: a burst of calls on a peer with no connection yet, each with a deadline shorter than the connect time. `overshoot-ms` is how long after its deadline the slowest call returned (`benchstat` prints metrics with SI prefixes, so `683.9m` of `overshoot-ms` is 0.68 ms).

**HTTP/2 cold start with a deadline shorter than the connect time**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStartDeadline` | overshoot-ms | 71145.0m | 683.9m | -99.04% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | sec/op | 101.35m | 30.79m | -69.62% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | err/op | 1.000 | 1.000 | ~ (p=1.000 n=10) |
| `H2PoolColdStartDeadline` | B/op | 338.2Ki | 250.2Ki | -26.04% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | allocs/op | 4.088k | 3.597k | -12.02% (p=0.000 n=10) |

**Cold start without a deadline, and a warm pool**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | burst-ms | 21.90 | 22.04 | +0.64% (p=0.037 n=10) |
| `H2PoolColdStart/connect=20ms/burst=64` | sec/op | 21.95m | 22.11m | +0.73% (p=0.019 n=10) |
| `H2PoolColdStart/connect=20ms/burst=64` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | burst-ms | 20.92 | 20.94 | ~ (p=0.099 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | sec/op | 21.00m | 21.03m | ~ (p=0.063 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.263 | 1.339 | +6.02% (p=0.037 n=10) |
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.304m | 1.384m | +6.16% (p=0.043 n=10) |
| `H2PoolColdStart/instant/burst=64` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 40.75µ | 40.58µ | ~ (p=0.529 n=10) |
| `H2PoolSteadyState/callers=1` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | sec/op | 9.962µ | 9.888µ | ~ (p=0.971 n=10) |
| `H2PoolSteadyState/callers=256` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=32` | sec/op | 21.14µ | 21.14µ | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=32` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |

**Cold start, instant connect: 20 interleaved runs, before = PR 1 (`main`)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.254m | 1.325m | +5.66% (p=0.000 n=20) |
| `H2PoolColdStart/instant/burst=64` | B/op | 761.2Ki | 764.6Ki | +0.45% (p=0.000 n=20) |
| `H2PoolColdStart/instant/burst=64` | allocs/op | 8.283k | 8.289k | +0.07% (p=0.000 n=20) |

**Existing benchmark that drives `h2Sender` from 16 goroutines per connection (interleaved rounds on the whole machine, before = PR 3)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2ConnectionContention/conns=1` | sec/op | 1.654µ | 1.734µ | ~ (p=0.394 n=6) |
| `H2ConnectionContention/conns=1` | allocs/op | 55.00 | 55.00 | ~ (p=1.000 n=6) |
| `H2ConnectionContention/conns=2` | sec/op | 1.620µ | 1.735µ | ~ (p=0.485 n=6) |
| `H2ConnectionContention/conns=2` | allocs/op | 55.00 | 55.00 | ~ (p=1.000 n=6) |
| `H2ConnectionContention/conns=4` | sec/op | 1.672µ | 1.736µ | ~ (p=0.180 n=6) |
| `H2ConnectionContention/conns=4` | allocs/op | 55.00 | 55.00 | ~ (p=1.000 n=6) |
| `H2ConnectionContention/conns=8` | sec/op | 1.738µ | 1.790µ | ~ (p=0.485 n=6) |
| `H2ConnectionContention/conns=8` | allocs/op | 55.00 | 55.00 | ~ (p=1.000 n=6) |

What the tables show:

- **A request no longer waits out the first dial.** In `H2PoolColdStartDeadline` (calls with a 30 ms deadline, a 100 ms connect) the slowest call returns 0.7 ms after its deadline instead of 71 ms, and an iteration takes 31 ms instead of 101 ms.
- **A cold peer with an instant connect pays about 50–70 µs.** `H2PoolColdStart/instant/burst=64`, 64 requests arriving together before the first connection exists, takes 1.25 → 1.33 ms with this PR (+5.7%, p < 0.001, 20 interleaved runs of every tree; a second set of 20 runs gives 1.242 → 1.294 ms, +4.2%). It is paid once per peer, by the requests that arrive while the first dial runs, and it does not appear with 20 ms connects or handshakes (the other two cold-start rows differ by less than 1%). I did not find which part of the new wait costs it: making the first dial on the first request's own goroutine, instead of a goroutine of its own, gives the same time (1.297 ms against 1.294 ms in the second set), so it is not the extra goroutine.
- The sequential runs read this row as +6% against PR 3 (+14% against `main`) and back at `main`'s value in PR 5, which has the same code on that path: this row moves by about ±10% between sequential runs, so those figures are not precise enough for it, and the two sets of interleaved runs are the ones to read.
- Warm pools do not change (`H2PoolSteadyState`, the spike and ramp rows). One existing benchmark, `HTTP2GoAway`, is a few percent slower: see below.

<details><summary>Changed rows, before = PR 1 (`main`): `transport/internal/connpool` (13 changed, 6 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.167 | -98.49% (p=0.000 n=10) |
| `ScaleUpFailingDials` | B/op | 61.42Ki | 30.70Ki | -50.02% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 894.5 | 439.0 | -50.92% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.859m | 9.001m | -17.11% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.588 | 3.988 | -28.63% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.48% (p=0.001 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 220.60m | 57.83m | -73.79% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 216.35 | 54.01 | -75.04% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | B/op | 95.55Ki | 94.62Ki | -0.97% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.70m | 17.44m | -68.12% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.80 | 12.57 | -74.75% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | B/op | 95.58Ki | 94.74Ki | -0.87% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.368k | 1.366k | -0.15% (p=0.001 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/grpc` (36 changed, 34 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | sec/op | 3.761m | 6.460m | +71.76% (p=0.000 n=10) |
| `PoolBrokenConnection` | err/op | 887.4m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.852Mi | 3.597Mi | +94.20% (p=0.000 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.69k | 49.91k | +119.98% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | sec/op | 322.8µ | 345.6µ | +7.05% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 214.6m | 230.2m | +7.32% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | B/op | 202.4Ki | 202.2Ki | -0.08% (p=0.009 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | sec/op | 1.768m | 1.919m | +8.53% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | burst-ms | 1.543 | 1.670 | +8.23% (p=0.000 n=10) |
| `PoolColdStart/handshake=20ms/burst=1` | sec/op | 20.71m | 20.82m | +0.51% (p=0.009 n=10) |
| `PoolColdStart/handshake=20ms/burst=1` | burst-ms | 20.53 | 20.59 | +0.29% (p=0.012 n=10) |
| `PoolRamp/handshake=0s` | sec/op | 33.22m | 41.59m | +25.20% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 25.83 | 17.16 | -33.53% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | B/op | 26.50Mi | 14.87Mi | -43.89% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | allocs/op | 394.4k | 213.6k | -45.85% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | sec/op | 67.27m | 66.22m | -1.57% (p=0.029 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.58 | 50.19 | -15.76% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | B/op | 41.82Mi | 25.95Mi | -37.95% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | allocs/op | 637.1k | 391.4k | -38.56% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 137.7m | 147.1m | +6.79% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 137.0 | 146.2 | +6.75% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | B/op | 31.13Mi | 31.37Mi | +0.76% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | allocs/op | 478.0k | 481.0k | +0.62% (p=0.000 n=10) |
| `PoolSpike/handshake=20ms` | B/op | 31.19Mi | 31.37Mi | +0.57% (p=0.002 n=10) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.5k | 480.1k | +0.54% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | sec/op | 64.61m | 427.05m | +560.95% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.711 | 1.000 | -63.11% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 877.2m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.711 | 1.000 | -41.55% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 63.98 | 425.55 | +565.18% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | B/op | 12.97Mi | 29.70Mi | +128.97% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | allocs/op | 206.0k | 471.4k | +128.81% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | sec/op | 41.69µ | 44.28µ | +6.23% (p=0.000 n=10) |
| `PoolSteadyState/callers=256` | sec/op | 7.909µ | 8.605µ | +8.81% (p=0.000 n=10) |
| `PoolSteadyState/callers=256` | B/op | 15.10Ki | 15.13Ki | +0.22% (p=0.003 n=10) |
| `PoolSteadyState/callers=32` | sec/op | 14.98µ | 15.16µ | +1.18% (p=0.035 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/http` scenarios (33 changed, 63 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | sec/op | 21.77m | 22.11m | +1.54% (p=0.000 n=10) |
| `H2PoolColdStart/connect=20ms/burst=64` | burst-ms | 21.73 | 22.04 | +1.40% (p=0.000 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | sec/op | 21.00m | 21.03m | +0.15% (p=0.029 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | B/op | 773.1Ki | 775.6Ki | +0.32% (p=0.002 n=10) |
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.214m | 1.384m | +14.06% (p=0.000 n=10) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.174 | 1.339 | +14.05% (p=0.000 n=10) |
| `H2PoolColdStart/instant/burst=64` | allocs/op | 8.267k | 8.274k | +0.10% (p=0.020 n=10) |
| `H2PoolColdStartDeadline` | sec/op | 101.26m | 30.79m | -69.59% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | overshoot-ms | 71070.0m | 683.9m | -99.04% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | B/op | 338.5Ki | 250.2Ki | -26.10% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | allocs/op | 4.088k | 3.597k | -12.01% (p=0.000 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.040 | 6.037 | -0.04% (p=0.023 n=10) |
| `H2PoolHalfOpen` | recover-ms | 6.040k | 6.037k | -0.05% (p=0.014 n=10) |
| `H2PoolRamp/connect=0s` | sec/op | 22.18m | 18.47m | -16.70% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.695 | 7.854 | -49.96% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | B/op | 16.24Mi | 10.88Mi | -32.97% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | allocs/op | 182.4k | 122.2k | -33.01% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.54m | 59.12m | -67.26% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.55 | 46.64 | -73.28% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | B/op | 139.41Mi | 20.43Mi | -85.35% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612.3k | 233.2k | -85.54% (p=0.000 n=10) |
| `H2PoolServerStreamLimit` | allocs/op | 260.9k | 262.5k | +0.62% (p=0.009 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 148.9m | 147.9m | -0.63% (p=0.009 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 147.4 | -0.67% (p=0.009 n=10) |
| `H2PoolSpike/connect=20ms` | allocs/op | 256.5k | 256.3k | -0.08% (p=0.002 n=10) |
| `H2PoolSpike/handshake=20ms` | sec/op | 186.2m | 129.9m | -30.22% (p=0.002 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 185.8 | 129.5 | -30.30% (p=0.001 n=10) |
| `H2PoolSpike/handshake=20ms` | B/op | 23.07Mi | 22.95Mi | -0.51% (p=0.023 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 667.350 | 1.167 | -99.83% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | spike-ms | 413.9 | 413.1 | -0.19% (p=0.041 n=10) |
| `H2PoolSpikeRefusedDials` | allocs/op | 257.1k | 254.3k | -1.07% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 39.32µ | 40.58µ | +3.20% (p=0.019 n=10) |
| `H2PoolSteadyState/callers=32` | sec/op | 20.31µ | 21.14µ | +4.08% (p=0.002 n=10) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 3: `transport/internal/connpool` (0 changed, 33 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 3: `transport/grpc` (1 changed, 14 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolSteadyState/callers=32` | B/op | 15.69Ki | 15.68Ki | -0.10% (p=0.004 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 3: `transport/http` scenarios (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 3: `transport/http` existing benchmarks (8 changed, 92 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | server-reads/op | 1.528 | 1.492 | -2.42% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=true` | server-reads/op | 4.576 | 4.476 | -2.19% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=true` | server-writes/op | 4.253 | 4.226 | -0.66% (p=0.015 n=6) |
| `HTTP2GoAway/happy_path:_no-op_middleware,_no_GOAWAY,_valid_Request.Body` | sec/op | 51.52µ | 54.17µ | +5.14% (p=0.041 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_invalid_Request.Body` | B/op | 8.669Ki | 8.778Ki | +1.26% (p=0.037 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_invalid_Request.Body` | allocs/op | 93.00 | 95.00 | +2.15% (p=0.013 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_valid_Request.Body` | sec/op | 47.71µ | 51.69µ | +8.35% (p=0.015 n=6) |
| `HTTP2GoAway/saddest_path:_no-op_middleware,_always_GOAWAY,_invalid_Request.Body` | allocs/op | 418.5 | 426.5 | +1.91% (p=0.013 n=6) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = PR 3: `transport/grpc` (0 changed, 44 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = PR 3: `transport/http` scenarios (7 changed, 39 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | sec/op | 21.70m | 21.80m | +0.48% (p=0.050 n=8) |
| `H2PoolColdStart/connect=20ms/burst=64` | B/op | 753.6Ki | 755.6Ki | +0.27% (p=0.050 n=8) |
| `H2PoolColdStart/handshake=20ms/burst=64` | B/op | 757.9Ki | 764.0Ki | +0.80% (p=0.003 n=8) |
| `H2PoolColdStart/handshake=20ms/burst=64` | allocs/op | 8.278k | 8.287k | +0.10% (p=0.005 n=8) |
| `H2PoolColdStart/instant/burst=64` | B/op | 761.7Ki | 765.5Ki | +0.50% (p=0.000 n=8) |
| `H2PoolColdStart/instant/burst=64` | allocs/op | 8.286k | 8.291k | +0.07% (p=0.000 n=8) |
| `H2PoolSpike/instant` | allocs/op | 255.2k | 255.4k | +0.08% (p=0.050 n=8) |

</details>

One existing benchmark is slower here: the happy path of `HTTP2GoAway` (one caller making one call after another on one connection) goes from 51.5 µs (PR 3) to 54.2 µs (+5%, p=0.04), and its one-GOAWAY variant by about 8% (p=0.015). It is not work on the request path. The same call path measured as `H2PoolSteadyState/callers=1` does not move (32.45 µs `main`, 32.37 PR 3, 32.42 this PR; 30 interleaved runs each, pinned to the same four cores). On the happy path of `HTTP2GoAway`, pinned the same way, 30 interleaved runs give 48.7 µs for `main`, 50.7 µs for this PR (+4.2%, p<0.001) and 49.1 µs, not significantly different from `main`, for this PR with the first dial made on the request's own goroutine instead of a goroutine of its own. For scale, in CI's replay this row reads 5.7% slower in PR 1 than on `main` (p=0.03, with a ±18% spread; PR 1 changes no production code). And it depends on which goroutine makes the first dial, not on anything a request does once the connection exists. My reading, which I did not profile further, is that it comes from where the connection's goroutines end up being scheduled on four cores: about 1.6 µs per call, in that benchmark. The separate goroutine is what lets a request leave at its own deadline, which is the point of this PR, so I kept it.

CI's `benchcompare` rule (a row at least 50% worse at p ≤ 0.01) applied to the scenario runs above (CI itself does not run the scenarios: they are skipped unless `POOL_SCENARIOS` is set): `transport/grpc`:
```
sec/op: PoolSpikeRefusedDials +560.95% (p=0.000)
sec/op: PoolBrokenConnection +71.76% (p=0.000)
B/op: PoolSpikeRefusedDials +128.97% (p=0.000)
B/op: PoolBrokenConnection +94.20% (p=0.000)
allocs/op: PoolSpikeRefusedDials +128.81% (p=0.000)
allocs/op: PoolBrokenConnection +119.98% (p=0.000)
spike-ms: PoolSpikeRefusedDials +565.18% (p=0.000)
```

## Test Plan

Added in this PR (`transport/http/h2_first_dial_test.go`, with real h2c servers and dial hooks):

- Deadlines: `TestH2FirstDialWaitersHonourTheirOwnDeadline`, `TestH2FirstDialOutlivesTheRequestsThatStartedIt` (the dial that requests gave up on goes on and serves the next one), `TestH2FirstDialOutboundCallReturnsAtItsDeadline` (through the Outbound, a client timeout at the deadline).
- Sharing: `TestH2FirstDialIsSharedByConcurrentRequests`, `TestH2FirstDialCreatesOnePoolForConcurrentRequests`, `TestH2FirstDialSkipsTheDialWhenAConnectionAppeared`, `TestH2FirstDialReplacesAConnectionThatIsDraining` (when no connection is active but the pool has one that is draining, the next request dials, as before).
- Failure: `TestH2FirstDialFailureReachesEveryWaiterAndTheNextRequestRetries`, `TestH2FirstDialFailureIsNotRemembered`.
- Shutdown: `TestH2FirstDialReleasedPeerFailsWaiters` (releasing the peer while the dial runs fails the waiters and ends the dial goroutine), `TestH2FirstDialStopWhileDialing` (stopping the outbound and transport ends the wait and leaves no goroutine behind: the package's leak check would fail the run).

The existing tests around peer release, transport stop and the pool-creation race (`TestConcurrentReleasePeerAndStop`, `TestH2SenderDoesNotCreatePoolAfterRelease`, `TestH2SenderDoesNotCreatePoolDuringTransportStop`, `TestH2SenderConcurrentFirstDial`, `TestH2SenderReusesExistingConnection`, …) pass unchanged apart from the signature.

How they were checked:

- On this commit on its own: every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and `go test ./transport/internal/connpool/... ./transport/grpc/... ./transport/http/...` passes. On the head of the stack, `go test ./transport/...` and a `-race` run of the three packages pass.
- The new tests were run 20 times under `-race` on the whole machine, and 10 times on two CPUs only (so goroutines wait for each other): all 11 tests passed 20 times in a row (http 11).
- Mutation check: with requests waiting for the first dial ignoring their own deadline, 3 of the 11 tests added here fail (`TestH2FirstDialOutboundCallReturnsAtItsDeadline`, `TestH2FirstDialOutlivesTheRequestsThatStartedIt`, `TestH2FirstDialWaitersHonourTheirOwnDeadline`).
- Mutation check: with a dial that starts after a connection appeared dialing a second one, 1 of the 11 tests added here fail (`TestH2FirstDialSkipsTheDialWhenAConnectionAppeared`).
- Lint: `gofmt -s`, `goimports`, `go vet`, `golint`, `staticcheck` and `errcheck -ignoretests` report nothing in the three packages.
- CI's benchmark run replayed on a 4-CPU slice (every tree on its own cores), `main` vs this PR (cumulative) and PR 3 vs this PR (as CI will see it once PR 3 has landed):

**CI regression rule: no row flagged.** (289 rows compared, 29 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `AddApplicationHeaders` | sec/op | 423.6n | 329.8n | -22.15% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderChangingEveryCall` | sec/op | 77.10n | 74.36n | -3.55% (p=0.041 n=6) |
| `ConfigResolverGet/ProviderUnchanged` | sec/op | 18.52n | 18.45n | -0.38% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderUnchangedParallel` | sec/op | 3.371n | 3.345n | -0.79% (p=0.002 n=6) |
| `CreateRequest/no_headers` | sec/op | 358.8n | 344.4n | -4.01% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/unfiltered` | sec/op | 6.212µ | 6.719µ | +8.15% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/small/default/scan` | sec/op | 663.1n | 630.7n | -4.89% (p=0.006 n=6) |
| `FromHTTPHeadersCapacity/typical/case-mapping/zero` | sec/op | 3.771µ | 3.686µ | -2.25% (p=0.045 n=6) |
| `FromHTTPHeadersCapacity/typical/default/before-system-pop` | sec/op | 1.807µ | 1.778µ | -1.60% (p=0.037 n=6) |
| `FromHTTPHeadersCapacity/typical/default/zero` | sec/op | 2.043µ | 1.927µ | -5.70% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/op | 7.564Ki | 7.569Ki | +0.06% (p=0.019 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | sec/op | 18.61µ | 17.47µ | -6.12% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/s | 52.48Mi | 55.91Mi | +6.54% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=true` | sec/op | 16.03µ | 15.47µ | -3.48% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=true` | B/s | 60.92Mi | 63.11Mi | +3.61% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=false` | sec/op | 57.76µ | 55.17µ | -4.47% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=false` | B/s | 541.1Mi | 566.4Mi | +4.67% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | sec/op | 59.39µ | 56.03µ | -5.66% (p=0.015 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | B/s | 526.2Mi | 557.8Mi | +6.00% (p=0.015 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | sec/op | 46.02µ | 43.56µ | -5.35% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | B/s | 679.1Mi | 717.5Mi | +5.65% (p=0.004 n=6) |
| `H2ConnectionContention/conns=1` | sec/op | 8.497µ | 7.860µ | -7.50% (p=0.002 n=6) |
| `HTTP2GoAway/happy_path:_no-op_middleware,_no_GOAWAY,_valid_Request.Body` | sec/op | 49.24µ | 53.36µ | +8.38% (p=0.026 n=6) |
| `HTTP2GoAway/saddest_path:_custom_middleware,_always_GOAWAY,_valid_Request.Body_becomes_invalid` | B/op | 9.471Ki | 9.814Ki | +3.62% (p=0.041 n=6) |
| `HTTP2GoAway/saddest_path:_custom_middleware,_always_GOAWAY,_valid_Request.Body_becomes_invalid` | allocs/op | 101.5 | 104.5 | +2.96% (p=0.032 n=6) |
| `IsReserved/rpc-service` | sec/op | 6.835n | 6.610n | -3.29% (p=0.009 n=6) |
| `OutboundResponseHeaderCapacity/small/zero` | sec/op | 463.1n | 437.6n | -5.53% (p=0.015 n=6) |
| `TransportRequestToMetadata/dense_sixteen` | sec/op | 1.687µ | 1.272µ | -24.60% (p=0.002 n=6) |
| `TransportRequestToMetadata/eight` | sec/op | 1066.0n | 859.0n | -19.41% (p=0.002 n=6) |

</details>

(`main` and PR 1 run the same production code, and the replay of PR 1 against `main` moves rows by up to about 25% in both directions: that is its noise floor, from running every tree on different cores.)

**CI regression rule: no row flagged.** (352 rows compared, 11 changed significantly)

<details><summary>CI benchmark replay, PR 3 vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ConfigResolverGet/ProviderUnchanged` | sec/op | 18.48n | 18.45n | -0.16% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderUnchangedParallel` | sec/op | 3.361n | 3.345n | -0.46% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/scan` | sec/op | 7.900µ | 8.200µ | +3.80% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/small/default/scan` | sec/op | 639.7n | 630.7n | -1.41% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | server-writes/op | 5.051 | 5.053 | +0.03% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=true` | server-writes/op | 4.367 | 4.357 | -0.21% (p=0.032 n=6) |
| `PickConn/conns=50` | sec/op | 20.66n | 21.95n | +6.22% (p=0.009 n=6) |
| `TransportRequestToMetadata/dense_sixteen` | sec/op | 1.356µ | 1.272µ | -6.19% (p=0.041 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 71.59n | 72.31n | +1.01% (p=0.006 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 93.79n | 99.86n | +6.47% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 82.96n | 85.69n | +3.30% (p=0.026 n=6) |

</details>

## Risk

[ ]Low
[x]Medium
[ ]High

### Reason:
This rewrites the cold-start path that every HTTP/2 peer goes through once: the lock-free join of a shared dial replaces a mutex around the dial. The fast path for a peer that has a connection is unchanged (`PickConn`, then return). The pool-creation locking, and the checks `ReleasePeer` and `Stop` rely on, are the same code in a smaller critical section, and the tests for releasing a peer and stopping the transport while a dial is running cover them. The one observable trade-off is the fan-out of a failed first dial to every waiting request, described above.

RELEASE NOTES:
HTTP/2: the first connection to a peer is dialed once and shared by every request waiting for it, and a request waiting for it now returns at its own deadline instead of when the dial finishes.
