## Description

Two ways an HTTP/2 connection stops being useful, neither handled well today. The two changes are independent (each can be reviewed, and if need be dropped, on its own); they share one commit because they both reshape how a connection leaves the pool.

- **GOAWAY.** When a server sent a GOAWAY, the client closed the connection at the next health poll, or as soon as a request failed on it. That aborted the requests the server had accepted and had said it would still answer, so they failed although the server was going to complete them.
- **Silent connections.** A connection that has silently died (its peer vanished without closing it), or that the server accepted and never served, fails every request sent on it by the requests' own deadlines. The transport's idle health check closes such a connection, but only after about 25 s (`golang.org/x/net/http2`'s `ReadIdleTimeout` of 15 s plus its `PingTimeout` of 10 s, both already set), and until then the pool keeps sending requests to it. A new connection is used as soon as it is dialed, with no PING first, because a PING before first use would add a round trip to every new connection; so a connection to a server that accepts connections and never answers is used like any other until a request on it times out.

### What changes

#### GOAWAY (`retireH2Conn`)

- A connection that is **closing** (a GOAWAY, shutdown, or its idle timeout) is now taken out of service, so that no new request is sent on it, but it is **left open until the requests on it are done**. It is moved to draining and marked not ready, and cancelled once nothing is left on it. `retireH2Conn` does this, and is run by the connection's watcher on every health poll (5 s) and by a request that fails on the connection. (`golang.org/x/net/http2` closes a connection that has received a GOAWAY as soon as its last request finishes; the watcher then removes it at its next poll.)
- A connection that is **closed**, or a closing one with nothing on it, is still removed at once, as before.
- `CanTakeNewRequest` is still not used to decide, for the reason the existing comment gives: a healthy connection at its stream limit must not be torn down.
- The pool's gauges are refreshed when a connection moves to draining.
- The pool no longer **reactivates a connection that is not ready**, so a connection that is draining because the server is closing it is not brought back. This is in `connpool` and also applies to gRPC (below).

#### Silent connections (`probeH2Conn`)

- When a request on a connection **runs out of time** (`context.DeadlineExceeded`), the connection is sent a **PING** in the background, which a server answers whatever its handlers are doing.
- If there is no answer within **3 s** (`defaultH2ProbeTimeout`), the connection is **closed and removed**. That fails the requests on it at once, and the next request gets a new connection. A connection that answers is kept, however many requests on it time out.
- At most **one probe runs at a time** per connection, and a connection is not probed again until **1 s** (`defaultH2ProbeInterval`) after the last one, so a connection whose requests keep timing out is not flooded with PINGs.
- Only a request that **timed out** starts a probe: not one the caller gave up on (`context.Canceled`), and not a connection that is already out of service.
- The probe ends with its connection: if the connection is removed while the PING is outstanding, nothing is done to it. An eviction is logged at warn level with the peer.
- `Wrapper.TryStartProbe` / `EndProbe` are a single atomic flag per connection.
- This change sends nothing before a connection's first use, and nothing at all unless a request on that connection has timed out (the transport's own idle-connection PING, `ReadIdleTimeout`, is unchanged).

### Stack

This is part 5 of 5. Review only the last commit (`180405c0`); the earlier ones are PRs 1–4. This is the last PR of the stack and nothing depends on it. This PR touches `transport/http` and, for the not-ready reactivation filter and the probe flag, `transport/internal/connpool`.

| # | PR | Branch | Change |
|---|---|---|---|
| 1 | _(to be opened)_ | `saurabhnegi/pool-1-benchmarks` (`7ef08549`) | Benchmarks for the pool (no production change) |
| 2 | _(to be opened)_ | `saurabhnegi/pool-2-scale-up` (`21510eff`) | Scale up in parallel; back off from failed dials |
| 3 | _(to be opened)_ | `saurabhnegi/pool-3-grpc-ready` (`e776b980`) | gRPC: send requests to connections that are ready |
| 4 | _(to be opened)_ | `saurabhnegi/pool-4-h2-first-dial` (`41ac0379`) | HTTP/2: share the first dial; honor request deadlines while it runs |
| **5** | **_(to be opened)_** | `saurabhnegi/pool-5-h2-conn-lifecycle` (`180405c0`) | **HTTP/2: let a closing connection finish its requests; probe a silent one** |

### Behavior changes and trade-offs

- Requests the server accepted before a GOAWAY now complete; new requests go to another connection (a request that finds the GOAWAY first fails on the old connection and is replayed, as before).
- A draining connection still counts toward `MaxConnections` until it is removed, so while one is draining the pool has one fewer connection of headroom for a scale-up. It cannot linger: `golang.org/x/net/http2` closes it when its last request finishes, and the pool removes it at the next health poll, at most 5 s later.
- gRPC: a connection that is not ready (reconnecting) is no longer reactivated by a scale-up, since it could not carry the requests the reactivation is for; the scale-up dials instead. That follows from PR 3, which made scale-up count ready connections only.
- A connection that does not answer a PING for 3 s after one of its requests timed out is closed, and its in-flight requests fail at once instead of waiting for their own deadlines. Where the connection had died, those requests were going to time out anyway, and the pool now replaces the connection in about the request's timeout plus 3 s instead of about 25 s after the last activity.
- **A false positive is possible.** A server that is stalled altogether, so that it does not answer a PING for 3 s, looks the same as a dead connection, and its connection is closed too, together with the requests on it that might have completed once it recovered. So does a client that is itself stalled for that long. The requests that would be cut were not being answered at that moment either, and an eviction only happens after a request on the connection has already timed out. The 3 s and 1 s are package-level defaults, not options, to keep the change small; making them configurable would be a follow-up if a deployment needs it.
- A request that times out on a healthy but slow server costs one PING per connection per second at most.

Existing tests: `TestConnectionPoolIdleReactivation` (gRPC integration test) now waits for the connection it marks idle to be ready before it expects a scale-up to reactivate it, because only a ready connection is brought back and the test's connection may still be making its first connect. `TestHasReactivatableConn` has three new cases for connections that are not ready. No assertion changed.

### The whole stack at a glance

Medians of 10 runs of each commit of the stack, same harness and machine throughout (PR 1 is `main` plus the benchmarks). Lower is better, except `dials` for the ramp, which only says how many connections were opened to reach the target, and `conns`, which is where the pool settles and should not change. Four rows are here because they got worse, and each is explained where it appears: `PoolRamp/handshake=0s` `sec/op` and `PoolSpike/handshake=0s` (PR 2, gRPC with an instant handshake) and `H2PoolColdStart/instant` (PR 4; its sequential medians move by about ±10% between runs of the same code, so read the interleaved figure there).

| Benchmark | Metric | PR 1 (`main`) | PR 2 | PR 3 | PR 4 | PR 5 |
|---|---|---|---|---|---|---|
| `ScaleUpRamp/connect=25ms` | ramp-ms | 216 | 54 | 53.9 | 54 | 54 |
| `ScaleUpRamp/connect=25ms` | dials | 9 | 9 | 9 | 9 | 9 |
| `ScaleUpFailingDials` | dial-attempts | 77 | 1.33 | 1.33 | 1.17 | 1.17 |
| `PoolRamp/handshake=0s` | ramp-ms | 25.8 | 18.4 | 17.5 | 17.2 | 16.5 |
| `PoolRamp/handshake=0s` | sec/op | 33.2 ms | 40.1 ms | 40.3 ms | 41.6 ms | 41.5 ms |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.6 | 50.5 | 51.2 | 50.2 | 50.4 |
| `PoolSpike/handshake=0s` | spike-ms | 137 | 145 | 145 | 146 | 144 |
| `PoolSpike/handshake=20ms` | spike-ms | 151 | 153 | 153 | 152 | 152 |
| `PoolSteadyState/callers=256` | conns | 4 | 4 | 4 | 4 | 4 |
| `PoolColdStart/handshake=20ms/burst=64` | burst-ms | 21.7 | 21.6 | 21.7 | 21.7 | 21.7 |
| `PoolSpikeRefusedDials` | err/op | 0.877 | 0 | 0 | 0 | 0 |
| `PoolBrokenConnection` | err/op | 0.887 | 0.888 | 0 | 0 | 0 |
| `H2PoolRamp/connect=20ms` | ramp-ms | 175 | 46.9 | 46.8 | 46.6 | 46.5 |
| `H2PoolSpike/connect=20ms` | spike-ms | 148 | 147 | 148 | 147 | 147 |
| `H2PoolSteadyState/callers=256` | conns | 4 | 4 | 4 | 4 | 4 |
| `H2PoolSpikeRefusedDials` | extra-dials | 667 | 1.67 | 1.17 | 1.17 | 1.5 |
| `H2PoolColdStartDeadline` | overshoot-ms | 71.1 | 71.3 | 71.1 | 0.684 | 0.676 |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.17 | 1.3 | 1.26 | 1.34 | 1.18 |
| `H2PoolHungListener` | err/op | 0.341 | 0.34 | 0.342 | 0.34 | 0.342 |
| `H2PoolGracefulGoAway` | inflight-failed | 16 | 16 | 16 | 16 | 0 |
| `H2PoolHalfOpen` | recover-ms | 6040 | 6,042 | 6042 | 6036 | 3,101 |

### Benchmarks

Before = PR 4, after = this PR; same harness, same machine, 10 runs each (medians; `benchstat` prints the change only where the difference is significant, p ≤ 0.05, and `~` where it is not). `H2PoolGracefulGoAway` is the scenario for the GOAWAY change: the server sends a graceful GOAWAY while requests are in flight; `inflight-failed` is how many of the requests in flight at the GOAWAY failed. `H2PoolHalfOpen` and `H2PoolHungListener` are the scenarios for the probe: the only connection stops answering without closing (`recover-ms` is how long until calls succeed again, capped at the benchmark's 6 s window), and a spike whose new connections reach a server that accepts them and never answers.

**HTTP/2, graceful GOAWAY while requests are in flight**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolGracefulGoAway` | inflight-failed | 16.00 | 0.00 | -100.00% (p=0.000 n=10) |
| `H2PoolGracefulGoAway` | sec/op | 802.1m | 801.9m | ~ (p=0.684 n=10) |
| `H2PoolGracefulGoAway` | B/op | 301.8Ki | 292.5Ki | -3.08% (p=0.001 n=10) |
| `H2PoolGracefulGoAway` | allocs/op | 2.204k | 2.066k | -6.28% (p=0.000 n=10) |

**HTTP/2, a connection that stops answering**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolHalfOpen` | recover-ms | 6.037k | 3.101k | -48.63% (p=0.000 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.037 | 3.102 | -48.63% (p=0.000 n=10) |
| `H2PoolHalfOpen` | B/op | 405.7Ki | 435.5Ki | +7.36% (p=0.000 n=10) |
| `H2PoolHalfOpen` | allocs/op | 4.577k | 3.075k | -32.81% (p=0.000 n=10) |
| `H2PoolHungListener` | err/op | 339.6m | 342.4m | ~ (p=0.238 n=10) |
| `H2PoolHungListener` | spike-ms | 645.6 | 650.1 | ~ (p=0.926 n=10) |
| `H2PoolHungListener` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolHungListener` | sec/op | 646.2m | 650.8m | ~ (p=0.971 n=10) |
| `H2PoolHungListener` | B/op | 19.03Mi | 18.97Mi | ~ (p=0.631 n=10) |
| `H2PoolHungListener` | allocs/op | 215.3k | 214.9k | ~ (p=0.481 n=10) |

**Scenarios that must not move**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolRamp/connect=0s` | sec/op | 18.47m | 18.85m | ~ (p=0.971 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 7.854 | 8.224 | ~ (p=0.436 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 59.12m | 59.19m | ~ (p=0.739 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 46.64 | 46.53 | ~ (p=0.739 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 147.9m | 147.8m | ~ (p=0.739 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 147.4 | 147.4 | ~ (p=0.810 n=10) |
| `H2PoolSpike/connect=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/connect=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | sec/op | 129.9m | 127.9m | ~ (p=0.105 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 129.5 | 127.5 | ~ (p=0.127 n=10) |
| `H2PoolSpike/handshake=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | sec/op | 129.4m | 130.8m | ~ (p=0.315 n=10) |
| `H2PoolSpike/instant` | spike-ms | 128.9 | 130.3 | ~ (p=0.270 n=10) |
| `H2PoolSpike/instant` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 40.58µ | 38.55µ | -5.00% (p=0.002 n=10) |
| `H2PoolSteadyState/callers=1` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=1` | conns | 1.000 | 1.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | sec/op | 9.888µ | 9.581µ | ~ (p=0.105 n=10) |
| `H2PoolSteadyState/callers=256` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | conns | 4.000 | 4.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=32` | sec/op | 21.14µ | 19.55µ | -7.51% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=32` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=32` | conns | 1.000 | 1.000 | ~ (p=1.000 n=10) |

**gRPC, where the reactivation filter also applies**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolBrokenConnection` | sec/op | 6.460m | 6.322m | ~ (p=0.075 n=10) |
| `PoolSpike/handshake=0s` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 146.2 | 144.2 | ~ (p=0.255 n=10) |
| `PoolSpike/handshake=0s` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 147.1m | 145.2m | ~ (p=0.315 n=10) |
| `PoolSpike/handshake=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | spike-ms | 151.8 | 152.1 | ~ (p=0.591 n=10) |
| `PoolSpike/handshake=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | sec/op | 152.6m | 153.3m | ~ (p=0.579 n=10) |

What the tables show:

- **GOAWAY.** In `H2PoolGracefulGoAway` the 16 requests in flight when the server sends the GOAWAY now complete (`inflight-failed` 16 → 0). The iteration's `sec/op` does not change, since the server's hold time dominates it.
- **A connection that stops answering.** In `H2PoolHalfOpen` calls (100 ms deadline, one after another) succeed again after 3.1 s (`recover-ms` 6037 → 3101, `timeouts/op` 60 → 31). Before, the pool was still failing when the benchmark gave up after 6 s: the transport's own check closes such a connection after about 25 s. The 3.1 s are the first timeout, which starts the probe, plus the probe's 3 s.
- **A listener that accepts connections and never answers does not improve** (`H2PoolHungListener`: `err/op` 0.34 before and after). The new connections are used from the moment they are dialed, with no PING first, so the calls sent to them time out, and a probe needs 3 s to give up on a connection while the spike lasts 0.65 s. Only a PING before a connection's first use would help there, and it costs a round trip on every new connection.
- **Nothing else moves in the interleaved runs.** In the sequential runs above a few rows read 4–12% faster here (`H2PoolSteadyState/callers=1` and `callers=32`, `H2PoolColdStart/instant/burst=64`, and in gRPC `PoolColdStart/handshake=0s` and `PoolSteadyState/callers=256`); the interleaved runs do not reproduce that, and this PR does not touch those paths, so I read it as the noise of sequential runs. `H2PoolServerStreamLimit` and gRPC `PoolBrokenConnection` and `PoolSpike`, where the not-ready filter also applies, do not move in either. `H2PoolHalfOpen` allocates 7% more bytes per iteration (one more connection and the probe) and 33% fewer objects.

<details><summary>Changed rows, before = PR 1 (`main`): `transport/internal/connpool` (13 changed, 6 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.167 | -98.49% (p=0.000 n=10) |
| `ScaleUpFailingDials` | B/op | 61.42Ki | 30.66Ki | -50.08% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 894.5 | 439.0 | -50.92% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.859m | 9.198m | -15.30% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.588 | 4.159 | -25.56% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.45% (p=0.001 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 220.60m | 57.51m | -73.93% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 216.35 | 54.02 | -75.03% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | B/op | 95.55Ki | 94.68Ki | -0.91% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.70m | 17.25m | -68.46% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.80 | 12.49 | -74.91% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | B/op | 95.58Ki | 94.70Ki | -0.92% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.368k | 1.366k | -0.15% (p=0.004 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/grpc` (34 changed, 36 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | sec/op | 3.761m | 6.322m | +68.07% (p=0.000 n=10) |
| `PoolBrokenConnection` | err/op | 887.4m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.852Mi | 3.598Mi | +94.29% (p=0.000 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.69k | 49.91k | +119.98% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | sec/op | 322.8µ | 317.4µ | -1.67% (p=0.019 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 214.6m | 210.0m | -2.12% (p=0.020 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | B/op | 1.215Mi | 1.220Mi | +0.37% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | allocs/op | 15.80k | 15.80k | +0.01% (p=0.044 n=10) |
| `PoolColdStart/handshake=20ms/burst=64` | B/op | 1.206Mi | 1.222Mi | +1.30% (p=0.019 n=10) |
| `PoolRamp/handshake=0s` | sec/op | 33.22m | 41.50m | +24.92% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 25.83 | 16.45 | -36.28% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | B/op | 26.50Mi | 14.46Mi | -45.42% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | allocs/op | 394.4k | 207.0k | -47.52% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | sec/op | 67.27m | 66.57m | -1.04% (p=0.043 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.58 | 50.42 | -15.38% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | B/op | 41.82Mi | 26.10Mi | -37.60% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | allocs/op | 637.1k | 392.3k | -38.42% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 137.7m | 145.2m | +5.43% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 137.0 | 144.2 | +5.22% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | B/op | 31.13Mi | 31.37Mi | +0.76% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | allocs/op | 478.0k | 481.2k | +0.67% (p=0.000 n=10) |
| `PoolSpike/handshake=20ms` | B/op | 31.19Mi | 31.36Mi | +0.55% (p=0.002 n=10) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.5k | 480.3k | +0.58% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | sec/op | 64.61m | 427.77m | +562.06% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.711 | 1.000 | -63.11% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 877.2m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.711 | 1.000 | -41.55% (p=0.001 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 63.98 | 426.75 | +567.06% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | B/op | 12.97Mi | 29.72Mi | +129.09% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | allocs/op | 206.0k | 471.7k | +128.94% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | sec/op | 41.69µ | 44.66µ | +7.14% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | B/op | 15.14Ki | 15.17Ki | +0.14% (p=0.037 n=10) |
| `PoolSteadyState/callers=256` | sec/op | 7.909µ | 8.291µ | +4.84% (p=0.001 n=10) |
| `PoolSteadyState/callers=256` | B/op | 15.10Ki | 15.16Ki | +0.42% (p=0.000 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/http` scenarios (32 changed, 64 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStartDeadline` | sec/op | 101.26m | 30.77m | -69.62% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | overshoot-ms | 71070.0m | 675.8m | -99.05% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | B/op | 338.5Ki | 248.8Ki | -26.51% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | allocs/op | 4.088k | 3.594k | -12.08% (p=0.000 n=10) |
| `H2PoolGracefulGoAway` | inflight-failed | 16.00 | 0.00 | -100.00% (p=0.000 n=10) |
| `H2PoolGracefulGoAway` | B/op | 302.5Ki | 292.5Ki | -3.33% (p=0.009 n=10) |
| `H2PoolGracefulGoAway` | allocs/op | 2.198k | 2.066k | -6.01% (p=0.000 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.040 | 3.102 | -48.65% (p=0.000 n=10) |
| `H2PoolHalfOpen` | recover-ms | 6.040k | 3.101k | -48.65% (p=0.000 n=10) |
| `H2PoolHalfOpen` | timeouts/op | 60.00 | 31.00 | -48.33% (p=0.000 n=10) |
| `H2PoolHalfOpen` | B/op | 404.5Ki | 435.5Ki | +7.67% (p=0.000 n=10) |
| `H2PoolHalfOpen` | allocs/op | 4.619k | 3.075k | -33.42% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | sec/op | 22.18m | 18.85m | -14.98% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.695 | 8.224 | -47.60% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | B/op | 16.24Mi | 11.16Mi | -31.27% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | allocs/op | 182.4k | 124.6k | -31.68% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.54m | 59.19m | -67.22% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.55 | 46.53 | -73.34% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | B/op | 139.41Mi | 21.00Mi | -84.94% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612.3k | 239.8k | -85.12% (p=0.000 n=10) |
| `H2PoolServerStreamLimit` | allocs/op | 260.9k | 262.3k | +0.55% (p=0.035 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 148.9m | 147.8m | -0.72% (p=0.015 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 147.4 | -0.74% (p=0.014 n=10) |
| `H2PoolSpike/connect=20ms` | B/op | 22.99Mi | 22.90Mi | -0.38% (p=0.009 n=10) |
| `H2PoolSpike/connect=20ms` | allocs/op | 256.5k | 256.2k | -0.10% (p=0.004 n=10) |
| `H2PoolSpike/handshake=20ms` | sec/op | 186.2m | 127.9m | -31.32% (p=0.000 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 185.8 | 127.5 | -31.40% (p=0.000 n=10) |
| `H2PoolSpike/handshake=20ms` | B/op | 23.07Mi | 22.90Mi | -0.74% (p=0.011 n=10) |
| `H2PoolSpike/handshake=20ms` | allocs/op | 256.7k | 256.4k | -0.13% (p=0.001 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 667.350 | 1.500 | -99.78% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | allocs/op | 257.1k | 254.2k | -1.13% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=32` | sec/op | 20.31µ | 19.55µ | -3.74% (p=0.000 n=10) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 4: `transport/internal/connpool` (1 changed, 32 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `TryScaleUpSaturated/conns=4` | sec/op | 174.8n | 166.4n | -4.80% (p=0.009 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 4: `transport/grpc` (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 4: `transport/http` scenarios (1 changed, 14 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolSteadyState/callers=256` | B/op | 11.81Ki | 11.83Ki | +0.16% (p=0.028 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 4: `transport/http` existing benchmarks (1 changed, 99 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | server-writes/op | 5.270 | 5.285 | +0.28% (p=0.015 n=6) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = PR 4: `transport/grpc` (3 changed, 41 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolColdStart/handshake=0s/burst=1` | B/op | 210.3Ki | 211.6Ki | +0.61% (p=0.028 n=8) |
| `PoolColdStart/handshake=0s/burst=64` | burst-ms | 1.939 | 1.985 | +2.35% (p=0.038 n=8) |
| `PoolSpike/handshake=20ms` | B/op | 31.58Mi | 31.72Mi | +0.44% (p=0.021 n=8) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = PR 4: `transport/http` scenarios (4 changed, 42 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | B/op | 755.6Ki | 753.5Ki | -0.29% (p=0.050 n=8) |
| `H2PoolColdStart/handshake=20ms/burst=64` | allocs/op | 8.287k | 8.280k | -0.08% (p=0.046 n=8) |
| `H2PoolColdStart/instant/burst=64` | B/op | 765.5Ki | 764.7Ki | -0.10% (p=0.021 n=8) |
| `H2PoolSpike/instant` | allocs/op | 255.4k | 255.2k | -0.09% (p=0.050 n=8) |

</details>

Against `main`, the happy-path and one-GOAWAY rows of `HTTP2GoAway` stay where PR 4 put them (see PR 4 for why); this PR adds nothing on top of that (PR 4 against this PR: no significant change in any steady-state row).

CI's `benchcompare` rule (a row at least 50% worse at p ≤ 0.01) applied to the scenario runs above (CI itself does not run the scenarios: they are skipped unless `POOL_SCENARIOS` is set): `transport/grpc`:
```
sec/op: PoolSpikeRefusedDials +562.06% (p=0.000)
sec/op: PoolBrokenConnection +68.07% (p=0.000)
B/op: PoolSpikeRefusedDials +129.09% (p=0.000)
B/op: PoolBrokenConnection +94.29% (p=0.000)
allocs/op: PoolSpikeRefusedDials +128.94% (p=0.000)
allocs/op: PoolBrokenConnection +119.98% (p=0.000)
spike-ms: PoolSpikeRefusedDials +567.06% (p=0.000)
```

## Test Plan

Added in this PR:

- `transport/http/h2_drain_test.go`, with a controllable h2c server that can send a GOAWAY, hold requests, mute and count PINGs and requests:
  - `TestH2GoAwayLetsRequestsInFlightFinish`: the requests the server accepted are still answered.
  - `TestH2GoAwayNewRequestsUseANewConnectionWhileTheOldOneDrains`: requests made while the old connection drains get a connection of their own and do not wait for the old one.
  - `TestH2GoAwayFoundByARequestDoesNotCutTheRequestsInFlight`: a request that finds the GOAWAY before the health poll does fails on the old connection and is replayed on another.
  - `TestH2GoAwayKeepsTheRequestsTheServerAcceptedAndReplaysTheRest`: a GOAWAY that names the last request the server accepted keeps those and replays the ones after it.
  - `TestH2GoAwayOnAnIdleConnectionRemovesIt` and `TestH2ConnectionClosedByTheServerIsRemovedWhateverWasOnIt`: the cases that are still removed at once.
  - `TestRetireH2Conn`: `retireH2Conn` on connections in each of the states it tells apart.
- `transport/internal/connpool/retire_test.go`: a connection that is not ready is never reactivated; one comes back once it is ready again; with only such a connection to bring back a scale-up dials instead, and while backing off a round only starts to bring one back.
- `transport/http/h2_probe_test.go`, with the same server:
  - `TestH2ProbeClosesAConnectionThatHasStoppedAnswering`: the connection is closed and replaced once it fails to answer a PING, instead of failing every request until the transport's own health check notices.
  - `TestH2ProbeKeepsAConnectionThatAnswers`: kept however many requests on it time out.
  - `TestH2ProbeRepeatsAfterTheInterval`, `TestH2ProbeRunsOneAtATime`: the rate limits.
  - `TestH2ProbeIsForRequestsThatTimeOutOnly`: not a request the caller gave up on, and not a connection that is already out of service.
  - `TestH2ProbeFailsTheRequestsOnTheConnectionAtOnce`: the requests on a connection that stopped answering fail as soon as it is closed, not at their own deadlines.
  - `TestH2ProbeReplacesAFirstConnectionThatNeverAnswers`: a connection to a server that accepts and never serves is used like any other, its first request times out, and the probe closes it and the next request gets one that works.
  - `TestH2ProbeEndsWithItsConnection`, `TestH2ProbeLogsTheEviction`, `TestProbeH2ConnWithoutAPool`.
- `transport/internal/connpool/probe_test.go`: `TestWrapper_TryStartProbe`, `TestWrapper_EndProbeWithoutOneInProgress`, `TestWrapper_ProbeIsIndependentOfStateAndReadiness`, and `TestWrapper_TryStartProbeAdmitsOneConcurrentCaller` (of any number of callers at once, exactly one may probe).

How they were checked:

- On this commit, the head of the stack: every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and `go test ./transport/...` and a `-race` run of the three packages pass. The commit before it passes on its own too.
- The new tests were run 20 times under `-race` on the whole machine, and 10 times on two CPUs only (so goroutines wait for each other): all 25 tests passed 20 times in a row (http 17, connpool 8).
- Mutation check: with a closing connection cancelled at once, as before, 5 of the 25 tests added here fail (`TestH2GoAwayFoundByARequestDoesNotCutTheRequestsInFlight`, `TestH2GoAwayKeepsTheRequestsTheServerAcceptedAndReplaysTheRest`, `TestH2GoAwayLetsRequestsInFlightFinish`, `TestH2GoAwayNewRequestsUseANewConnectionWhileTheOldOneDrains`, `TestRetireH2Conn`).
- Mutation check: with connections that are not ready reactivated, 5 of the 25 tests added here fail (`TestH2GoAwayLetsRequestsInFlightFinish`, `TestScaler_BackoffDoesNotReactivateAConnectionThatIsNotReady`, `TestScaler_ReactivateIdleConnSkipsConnectionsThatAreNotReady`, `TestScaler_ReactivateIdleConnTakesBackAConnectionThatIsReadyAgain`, `TestScaler_TryScaleUpDialsInsteadOfReactivatingAConnectionThatIsNotReady`).
- Mutation check: with a request that times out not probing its connection, 8 of the 25 tests added here fail (`TestH2ProbeClosesAConnectionThatHasStoppedAnswering`, `TestH2ProbeEndsWithItsConnection`, `TestH2ProbeFailsTheRequestsOnTheConnectionAtOnce`, `TestH2ProbeKeepsAConnectionThatAnswers`, `TestH2ProbeLogsTheEviction`, `TestH2ProbeRepeatsAfterTheInterval`, `TestH2ProbeReplacesAFirstConnectionThatNeverAnswers`, `TestH2ProbeRunsOneAtATime`).
- Mutation check: with any number of probes allowed at once on a connection, 5 of the 25 tests added here fail (`TestH2ProbeKeepsAConnectionThatAnswers`, `TestH2ProbeRunsOneAtATime`, `TestWrapper_EndProbeWithoutOneInProgress`, `TestWrapper_TryStartProbe`, `TestWrapper_TryStartProbeAdmitsOneConcurrentCaller`).
- Lint: `gofmt -s`, `goimports`, `go vet`, `golint`, `staticcheck` and `errcheck -ignoretests` report nothing in the three packages.
- CI's benchmark run replayed on a 4-CPU slice (every tree on its own cores), `main` vs this PR (cumulative) and PR 4 vs this PR (as CI will see it once PR 4 has landed):

**CI regression rule: no row flagged.** (289 rows compared, 35 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `AddApplicationHeaders` | sec/op | 423.6n | 331.6n | -21.73% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderChangingEveryCall` | sec/op | 77.10n | 74.06n | -3.96% (p=0.041 n=6) |
| `ConfigResolverGet/ProviderUnchanged` | sec/op | 18.52n | 18.38n | -0.78% (p=0.002 n=6) |
| `DrainingBodyClose/end_not_yet_read` | sec/op | 342.0n | 329.3n | -3.71% (p=0.015 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/scan` | sec/op | 7.966µ | 7.767µ | -2.50% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/unfiltered` | sec/op | 6.212µ | 6.466µ | +4.08% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/mostly-ignored/default/before-system-pop` | sec/op | 1.605µ | 1.562µ | -2.68% (p=0.041 n=6) |
| `FromHTTPHeadersCapacity/mostly-ignored/default/scan` | sec/op | 1.932µ | 1.879µ | -2.69% (p=0.041 n=6) |
| `FromHTTPHeadersCapacity/proxy-and-grabbed/default/zero` | sec/op | 2.360µ | 2.256µ | -4.41% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/small/default/scan` | sec/op | 663.1n | 612.1n | -7.68% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/small/default/unfiltered` | sec/op | 556.9n | 541.6n | -2.76% (p=0.041 n=6) |
| `FromHTTPHeadersCapacity/typical/default/scan` | sec/op | 1.932µ | 1.802µ | -6.73% (p=0.017 n=6) |
| `FromHTTPHeadersCapacity/typical/default/zero` | sec/op | 2.043µ | 1.896µ | -7.22% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/op | 7.564Ki | 7.570Ki | +0.08% (p=0.006 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | sec/op | 18.61µ | 17.15µ | -7.82% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/s | 52.48Mi | 56.94Mi | +8.50% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | server-writes/op | 999.8m | 994.9m | -0.49% (p=0.017 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.588Ki | 7.587Ki | -0.02% (p=0.035 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | sec/op | 59.39µ | 55.66µ | -6.28% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | B/s | 526.2Mi | 561.4Mi | +6.70% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | sec/op | 46.02µ | 44.07µ | -4.24% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | B/s | 679.1Mi | 709.2Mi | +4.43% (p=0.026 n=6) |
| `H2ConnectionContention/conns=1` | sec/op | 8.497µ | 8.115µ | -4.50% (p=0.004 n=6) |
| `H2ConnectionContention/conns=4` | mutex-wait-sec/op | 4.031µ | 4.351µ | +7.94% (p=0.041 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_valid_Request.Body` | sec/op | 52.00µ | 56.18µ | +8.03% (p=0.041 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_valid_Request.Body` | B/op | 19.16Ki | 20.05Ki | +4.66% (p=0.015 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_valid_Request.Body` | allocs/op | 164.5 | 172.0 | +4.56% (p=0.015 n=6) |
| `HTTP2GoAway/saddest_path:_custom_middleware,_always_GOAWAY,_valid_Request.Body_becomes_invalid` | B/op | 9.471Ki | 9.997Ki | +5.56% (p=0.041 n=6) |
| `HTTP2GoAway/saddest_path:_custom_middleware,_always_GOAWAY,_valid_Request.Body_becomes_invalid` | allocs/op | 101.5 | 106.0 | +4.43% (p=0.039 n=6) |
| `IsReserved/rpc-service` | sec/op | 6.835n | 6.486n | -5.11% (p=0.002 n=6) |
| `RequestGetBody/happy_path:_one_Body_read,_no_GetBody_calls,_valid_Request.Body` | sec/op | 77.01n | 79.49n | +3.22% (p=0.026 n=6) |
| `RetainPeerShared` | sec/op | 74.42n | 72.43n | -2.69% (p=0.004 n=6) |
| `TransportRequestToMetadata/dense_sixteen` | sec/op | 1.687µ | 1.278µ | -24.24% (p=0.002 n=6) |
| `TransportRequestToMetadata/eight` | sec/op | 1066.0n | 866.8n | -18.69% (p=0.002 n=6) |
| `WithCoreHeaders` | sec/op | 860.4n | 936.1n | +8.79% (p=0.015 n=6) |

</details>

(`main` and PR 1 run the same production code, and the replay of PR 1 against `main` moves rows by up to about 25% in both directions: that is its noise floor, from running every tree on different cores.)

**CI regression rule: no row flagged.** (352 rows compared, 13 changed significantly)

<details><summary>CI benchmark replay, PR 4 vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ConfigResolverGet/ProviderUnchangedParallel` | sec/op | 3.345n | 3.358n | +0.40% (p=0.002 n=6) |
| `CreateRequest/with_app_headers` | sec/op | 796.5n | 810.1n | +1.71% (p=0.004 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/scan` | sec/op | 8.200µ | 7.767µ | -5.29% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/small/default/before-system-pop` | sec/op | 575.3n | 536.2n | -6.78% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/small/default/unfiltered` | sec/op | 561.6n | 541.6n | -3.55% (p=0.009 n=6) |
| `FromHTTPHeadersCapacity/typical/default/scan` | sec/op | 1.918µ | 1.802µ | -6.05% (p=0.002 n=6) |
| `H2ConnectionContention/conns=1` | sec/op | 7.860µ | 8.115µ | +3.24% (p=0.009 n=6) |
| `HandlerCreateSpan/recording` | sec/op | 1.054µ | 1.005µ | -4.60% (p=0.015 n=6) |
| `IsReserved/rpc-service` | sec/op | 6.610n | 6.486n | -1.88% (p=0.041 n=6) |
| `IsReserved/x-custom-header` | sec/op | 6.761n | 6.594n | -2.46% (p=0.041 n=6) |
| `OutboundResponseHeaderCapacity/header-heavy/zero` | sec/op | 4.705µ | 4.482µ | -4.74% (p=0.026 n=6) |
| `RetainPeerParallel` | sec/op | 102.25n | 98.28n | -3.88% (p=0.030 n=6) |
| `WithCoreHeaders` | sec/op | 897.4n | 936.1n | +4.31% (p=0.009 n=6) |

</details>

## Risk

[ ]Low
[x]Medium
[ ]High

### Reason:
It changes when a connection is removed, in two ways. A closing connection with requests on it now stays until they finish, where it used to be cancelled at the next poll or request failure; a closed connection, or a closing one with nothing on it, goes exactly when it did. And a connection that does not answer a PING after a request on it timed out is now closed, a deliberate trade-off between replacing a dead connection in seconds and the chance of closing a connection to a server that is only stalled. The request path is untouched (the work happens in the per-connection watcher and in the error path of a request that failed or timed out, and the probe runs in a goroutine that ends with its connection), the probes are rate limited, and nothing is sent on a connection before its first use. The other trade-offs are above: a draining connection counts toward `MaxConnections` until it finishes, and gRPC no longer reactivates a connection that is not ready.

RELEASE NOTES:
HTTP/2: when a server sends a GOAWAY, the requests it has already accepted now finish instead of being aborted; the connection is removed once they are done. A connection on which a request has timed out is probed with a PING, and closed and replaced if the server does not answer within 3 seconds, instead of being used until the transport's idle health check closes it after about 25 seconds. A connection that is not ready is no longer reactivated by a scale-up (gRPC and HTTP/2).
