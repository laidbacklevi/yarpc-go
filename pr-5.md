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
- If there is no answer within **3 s**, the connection is **closed and removed**. That fails the requests on it at once, and the next request gets a new connection. A connection that answers is kept, however many requests on it time out.
- **The 3 s is an option**: `HTTP2ProbeTimeout(d)` (`defaultH2ProbeTimeout` is the default), or `http2ProbeTimeout` in the http transport's config, which wins over the option. A timeout of zero or less turns the probe off, and a key left out of the YAML keeps the option, or else the default (the YAML field is a pointer, since a duration left out of YAML would otherwise read as zero and turn the probe off for every service that omits it).
- **Each connection closed by a probe is counted** in the new `<prefix>_probe_closed_connections_total` metric, so a deployment can see how often it happens.
- At most **one probe runs at a time** per connection, and a connection is not probed again until **1 s** (`defaultH2ProbeInterval`) after the last one, so a connection whose requests keep timing out is not flooded with PINGs.
- Only a request that **timed out** starts a probe: not one the caller gave up on (`context.Canceled`), and not a connection that is already out of service.
- The probe ends with its connection: if the connection is removed while the PING is outstanding, nothing is done to it. An eviction is logged at warn level with the peer.
- `Wrapper.TryStartProbe` / `EndProbe` are a single atomic flag per connection.
- This change sends nothing before a connection's first use, and nothing at all unless a request on that connection has timed out (the transport's own idle-connection PING, `ReadIdleTimeout`, is unchanged).

### Stack

This is part 5 of 5. Review only the last commit (`d23b5abe`); the earlier ones are PRs 1–4. This is the last PR of the stack and nothing depends on it. This PR touches `transport/http` and, for the not-ready reactivation filter and the probe flag, `transport/internal/connpool`.

| # | PR | Branch | Change |
|---|---|---|---|
| 1 | #2623 | `saurabhnegi/pool-1-benchmarks` (`7ef08549`) | Benchmarks for the pool (no production change) |
| 2 | #2624 | `saurabhnegi/pool-2-scale-up` (`b711e86d`) | Scale up in parallel; back off from failed dials |
| 3 | #2625 | `saurabhnegi/pool-3-grpc-ready` (`10afa28f`) | gRPC: send requests to connections that are ready |
| 4 | #2626 | `saurabhnegi/pool-4-h2-first-dial` (`196fca89`) | HTTP/2: share the first dial; honor request deadlines while it runs |
| **5** | **#2627** | `saurabhnegi/pool-5-h2-conn-lifecycle` (`d23b5abe`) | **HTTP/2: let a closing connection finish its requests; probe a silent one** |

### Behavior changes and trade-offs

- Requests the server accepted before a GOAWAY now complete; new requests go to another connection (a request that finds the GOAWAY first fails on the old connection and is replayed, as before).
- A draining connection still counts toward `MaxConnections` until it is removed, so while one is draining the pool has one fewer connection of headroom for a scale-up. It cannot linger: `golang.org/x/net/http2` closes it when its last request finishes, and the pool removes it at the next health poll, at most 5 s later.
- gRPC: a connection that is not ready (reconnecting) is no longer reactivated by a scale-up, since it could not carry the requests the reactivation is for; the scale-up dials instead. That follows from PR 3, which made scale-up count ready connections only.
- A connection that does not answer a PING for 3 s after one of its requests timed out is closed, and its in-flight requests fail at once instead of waiting for their own deadlines. Where the connection had died, those requests were going to time out anyway, and the pool now replaces the connection in about the request's timeout plus 3 s instead of about 25 s after the last activity.
- **A false positive is possible.** A server that is stalled altogether, so that it does not answer a PING for 3 s, looks the same as a dead connection, and its connection is closed too, together with the requests on it that might have completed once it recovered. So does a client that is itself stalled for that long. The requests that would be cut were not being answered at that moment either, and an eviction only happens after a request on the connection has already timed out. Measured (a scratch test with a real client and server, not part of this PR): a server that stops answering for 5 s, on a connection with a 30 s request in flight and one request that times out after 300 ms. On `main` and in PR 4 the long request completes after 5 s on the same connection. Here it fails after 3.3 s with `http2: client connection force closed via ClientConn.Close`, and the next request opens a second connection and succeeds. A stall of 2 s, even with the 300 ms request, behaves as on `main`, and so does the 5 s stall without that request, with `HTTP2ProbeTimeout(0)`, or with `HTTP2ProbeTimeout(10 * time.Second)`. The timeout can be raised, or the probe turned off, with the option above; the 1 s interval is a package-level default, not an option.
- A request that times out on a healthy but slow server costs one PING per connection per second at most.

Existing tests: `TestConnectionPoolIdleReactivation` (gRPC integration test) now waits for the connection it marks idle to be ready before it expects a scale-up to reactivate it, because only a ready connection is brought back and the test's connection may still be making its first connect. `TestHasReactivatableConn` has three new cases for connections that are not ready, and `TestInFlightMetrics_NilSafe` and `TestInFlightMetrics_RegisteredWithTags` also cover the new counter. No assertion changed.

### The whole stack at a glance

Medians of 10 runs of each commit of the stack, same harness and machine throughout (PR 1 is `main` plus the benchmarks). Lower is better, except `dials` for the ramp, which only says how many connections were opened to reach the target, and `conns`, which is where the pool settles and should not change. Three rows are here because they got worse, and each is explained where it appears: `PoolRamp/handshake=0s` `sec/op` and `PoolSpike/handshake=0s` (PR 2, gRPC with an instant handshake) and `H2PoolColdStart/instant` (PR 4; its sequential medians move by about ±5% between runs of the same code, so read the interleaved figure there).

| Benchmark | Metric | PR 1 (`main`) | PR 2 | PR 3 | PR 4 | PR 5 |
|---|---|---|---|---|---|---|
| `ScaleUpRamp/connect=25ms` | ramp-ms | 217 | 54 | 53.9 | 53.9 | 53.8 |
| `ScaleUpRamp/connect=25ms` | dials | 9 | 9 | 9 | 9 | 9 |
| `ScaleUpFailingDials` | dial-attempts | 77 | 1.17 | 1 | 1 | 1.17 |
| `PoolRamp/handshake=0s` | ramp-ms | 26 | 17.1 | 16.7 | 16.3 | 16.4 |
| `PoolRamp/handshake=0s` | sec/op | 33.1 ms | 39.5 ms | 39.3 ms | 41.1 ms | 39.9 ms |
| `PoolRamp/handshake=20ms` | ramp-ms | 59 | 50.7 | 50.8 | 50.6 | 50.1 |
| `PoolSpike/handshake=0s` | spike-ms | 136 | 146 | 144 | 146 | 146 |
| `PoolSpike/handshake=20ms` | spike-ms | 151 | 152 | 151 | 151 | 151 |
| `PoolSteadyState/callers=256` | conns | 4 | 4 | 4 | 4 | 4 |
| `PoolColdStart/handshake=20ms/burst=64` | burst-ms | 21.5 | 21.5 | 21.4 | 21.5 | 21.6 |
| `PoolSpikeRefusedDials` | err/op | 0.876 | 0 | 0 | 0 | 0 |
| `PoolBrokenConnection` | err/op | 0.886 | 0.887 | 0 | 0 | 0 |
| `H2PoolRamp/connect=20ms` | ramp-ms | 175 | 46.8 | 46.3 | 47.6 | 47.3 |
| `H2PoolSpike/connect=20ms` | spike-ms | 148 | 147 | 147 | 147 | 147 |
| `H2PoolSteadyState/callers=256` | conns | 4 | 4 | 4 | 4 | 4 |
| `H2PoolSpikeRefusedDials` | extra-dials | 679 | 1.67 | 2 | 1.67 | 1.33 |
| `H2PoolColdStartDeadline` | overshoot-ms | 70.9 | 70.9 | 70.8 | 0.636 | 0.622 |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.22 | 1.12 | 1.13 | 1.19 | 1.16 |
| `H2PoolHungListener` | err/op | 0.338 | 0.341 | 0.341 | 0.34 | 0.337 |
| `H2PoolGracefulGoAway` | inflight-failed | 16 | 16 | 16 | 16 | 0 |
| `H2PoolHalfOpen` | recover-ms | 6,020 | 6,019 | 6,018 | 6,018 | 3,101 |

### Benchmarks

Before = PR 4, after = this PR; same harness, same machine, 10 runs each (medians; `benchstat` prints the change only where the difference is significant, p ≤ 0.05, and `~` where it is not). `H2PoolGracefulGoAway` is the scenario for the GOAWAY change: the server sends a graceful GOAWAY while requests are in flight; `inflight-failed` is how many of the requests in flight at the GOAWAY failed. `H2PoolHalfOpen` and `H2PoolHungListener` are the scenarios for the probe: the only connection stops answering without closing (`recover-ms` is how long until calls succeed again, capped at the benchmark's 6 s window), and a spike whose new connections reach a server that accepts them and never answers.

**HTTP/2, graceful GOAWAY while requests are in flight**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolGracefulGoAway` | inflight-failed | 16.00 | 0.00 | -100.00% (p=0.000 n=10) |
| `H2PoolGracefulGoAway` | sec/op | 802.2m | 802.4m | ~ (p=0.165 n=10) |
| `H2PoolGracefulGoAway` | B/op | 299.5Ki | 292.7Ki | ~ (p=0.089 n=10) |
| `H2PoolGracefulGoAway` | allocs/op | 2.211k | 2.070k | -6.38% (p=0.000 n=10) |

**HTTP/2, a connection that stops answering**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolHalfOpen` | recover-ms | 6.018k | 3.101k | -48.47% (p=0.000 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.018 | 3.101 | -48.46% (p=0.000 n=10) |
| `H2PoolHalfOpen` | B/op | 401.5Ki | 435.3Ki | +8.43% (p=0.000 n=10) |
| `H2PoolHalfOpen` | allocs/op | 4.564k | 3.045k | -33.28% (p=0.000 n=10) |
| `H2PoolHungListener` | err/op | 339.7m | 337.4m | ~ (p=0.055 n=10) |
| `H2PoolHungListener` | spike-ms | 646.1 | 655.0 | ~ (p=0.060 n=10) |
| `H2PoolHungListener` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolHungListener` | sec/op | 646.7m | 655.5m | ~ (p=0.063 n=10) |
| `H2PoolHungListener` | B/op | 18.95Mi | 19.21Mi | +1.38% (p=0.019 n=10) |
| `H2PoolHungListener` | allocs/op | 215.1k | 215.3k | +0.13% (p=0.041 n=10) |

**Scenarios that must not move**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolRamp/connect=0s` | sec/op | 18.69m | 19.03m | ~ (p=0.912 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 7.832 | 8.011 | ~ (p=0.912 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 59.47m | 59.16m | ~ (p=0.971 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 47.56 | 47.29 | ~ (p=0.631 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 147.2m | 147.1m | ~ (p=0.393 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 146.8 | 146.7 | ~ (p=0.360 n=10) |
| `H2PoolSpike/connect=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/connect=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | sec/op | 126.5m | 128.0m | ~ (p=0.089 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 126.1 | 127.5 | ~ (p=0.100 n=10) |
| `H2PoolSpike/handshake=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | sec/op | 129.6m | 129.0m | ~ (p=0.143 n=10) |
| `H2PoolSpike/instant` | spike-ms | 129.2 | 128.6 | ~ (p=0.127 n=10) |
| `H2PoolSpike/instant` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 37.89µ | 38.39µ | ~ (p=0.190 n=10) |
| `H2PoolSteadyState/callers=1` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=1` | conns | 1.000 | 1.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | sec/op | 9.075µ | 9.343µ | ~ (p=0.436 n=10) |
| `H2PoolSteadyState/callers=256` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | conns | 4.000 | 4.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=32` | sec/op | 19.32µ | 19.59µ | ~ (p=0.971 n=10) |
| `H2PoolSteadyState/callers=32` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=32` | conns | 1.000 | 1.000 | ~ (p=1.000 n=10) |

**gRPC, where the reactivation filter also applies**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | err/op | 0.000 | 0.000 | ~ (p=0.373 n=10) |
| `PoolBrokenConnection` | sec/op | 6.118m | 6.031m | -1.41% (p=0.023 n=10) |
| `PoolSpike/handshake=0s` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 146.3 | 146.2 | ~ (p=0.811 n=10) |
| `PoolSpike/handshake=0s` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 147.1m | 147.1m | ~ (p=0.684 n=10) |
| `PoolSpike/handshake=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | spike-ms | 150.6 | 150.9 | ~ (p=0.516 n=10) |
| `PoolSpike/handshake=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | sec/op | 151.5m | 151.8m | ~ (p=0.631 n=10) |

What the tables show:

- **GOAWAY.** In `H2PoolGracefulGoAway` the 16 requests in flight when the server sends the GOAWAY now complete (`inflight-failed` 16 → 0). The iteration's `sec/op` does not change, since the server's hold time dominates it.
- **A connection that stops answering.** In `H2PoolHalfOpen` calls (100 ms deadline, one after another) succeed again after 3.1 s (`recover-ms` 6018 → 3101, `timeouts/op` 60 → 31). Before, the pool was still failing when the benchmark gave up after 6 s: the transport's own check closes such a connection after about 25 s. The 3.1 s are the first timeout, which starts the probe, plus the probe's 3 s.
- **A listener that accepts connections and never answers does not improve** (`H2PoolHungListener`: `err/op` 0.34 before and after). The new connections are used from the moment they are dialed, with no PING first, so the calls sent to them time out, and a probe needs 3 s to give up on a connection while the spike lasts 0.65 s. Only a PING before a connection's first use would help there, and it costs a round trip on every new connection.
- **Nothing else moves in the interleaved runs.** In the sequential runs above a few gRPC rows read 3–8% faster here (`PoolSteadyState/callers=256` and `callers=1`, `PoolColdStart/handshake=0s/burst=1`); the interleaved runs do not reproduce that, and this PR does not touch those paths, so I read it as the noise of sequential runs. The two rows that differ in the interleaved runs, at the 5% level, are gRPC `PoolSpike/handshake=0s` (3.0% faster) and `H2PoolColdStart/instant/burst=64` (2.5% faster, p=0.05), also on paths this PR does not change. `H2PoolServerStreamLimit`, where the not-ready filter also applies, does not move, and gRPC `PoolBrokenConnection` is 1.4% faster in the sequential run. `H2PoolHalfOpen` allocates 8% more bytes per iteration (one more connection and the probe) and 33% fewer objects.

<details><summary>Changed rows, before = PR 1 (`main`): `transport/internal/connpool` (13 changed, 6 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.167 | -98.49% (p=0.000 n=10) |
| `ScaleUpFailingDials` | B/op | 61.70Ki | 30.71Ki | -50.23% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 897.0 | 439.0 | -51.06% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.899m | 8.861m | -18.70% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.593 | 3.830 | -31.54% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.45% (p=0.001 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 219.78m | 56.46m | -74.31% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 217.20 | 53.84 | -75.21% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | B/op | 95.47Ki | 94.65Ki | -0.86% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.01m | 17.51m | -67.58% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.22 | 12.57 | -74.46% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | B/op | 96.02Ki | 94.73Ki | -1.34% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.367k | 1.366k | -0.07% (p=0.010 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/grpc` (29 changed, 41 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | sec/op | 3.708m | 6.031m | +62.67% (p=0.000 n=10) |
| `PoolBrokenConnection` | err/op | 885.7m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.855Mi | 3.596Mi | +93.83% (p=0.000 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.74k | 49.90k | +119.39% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | sec/op | 327.0µ | 306.5µ | -6.27% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 218.1m | 203.8m | -6.53% (p=0.000 n=10) |
| `PoolColdStart/handshake=20ms/burst=1` | sec/op | 20.56m | 20.59m | +0.14% (p=0.043 n=10) |
| `PoolColdStart/handshake=20ms/burst=1` | burst-ms | 20.42 | 20.44 | +0.10% (p=0.031 n=10) |
| `PoolRamp/handshake=0s` | sec/op | 33.11m | 39.90m | +20.51% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 26.00 | 16.38 | -37.02% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | B/op | 26.38Mi | 14.55Mi | -44.83% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | allocs/op | 390.8k | 208.6k | -46.63% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.02 | 50.09 | -15.15% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | B/op | 41.70Mi | 26.52Mi | -36.41% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | allocs/op | 634.2k | 399.1k | -37.07% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 136.9m | 147.1m | +7.45% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 136.3 | 146.2 | +7.26% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | B/op | 31.16Mi | 31.35Mi | +0.61% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | allocs/op | 478.2k | 480.6k | +0.50% (p=0.000 n=10) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.8k | 480.0k | +0.45% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | sec/op | 65.29m | 424.52m | +550.21% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.667 | 1.000 | -62.50% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 875.8m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.667 | 1.000 | -40.01% (p=0.001 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 64.74 | 423.85 | +554.70% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | B/op | 13.00Mi | 29.70Mi | +128.50% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | allocs/op | 206.4k | 471.6k | +128.48% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | sec/op | 41.98µ | 40.10µ | -4.47% (p=0.001 n=10) |
| `PoolSteadyState/callers=256` | sec/op | 7.932µ | 7.779µ | -1.93% (p=0.043 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/http` scenarios (30 changed, 66 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/handshake=20ms/burst=64` | sec/op | 20.94m | 20.82m | -0.56% (p=0.001 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | burst-ms | 20.88 | 20.77 | -0.53% (p=0.001 n=10) |
| `H2PoolColdStartDeadline` | sec/op | 101.13m | 30.70m | -69.64% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | overshoot-ms | 70930.0m | 621.8m | -99.12% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | B/op | 337.7Ki | 248.6Ki | -26.38% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | allocs/op | 4.088k | 3.591k | -12.15% (p=0.000 n=10) |
| `H2PoolGracefulGoAway` | inflight-failed | 16.00 | 0.00 | -100.00% (p=0.000 n=10) |
| `H2PoolGracefulGoAway` | allocs/op | 2.183k | 2.070k | -5.15% (p=0.000 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.020 | 3.101 | -48.48% (p=0.000 n=10) |
| `H2PoolHalfOpen` | recover-ms | 6.019k | 3.101k | -48.48% (p=0.000 n=10) |
| `H2PoolHalfOpen` | timeouts/op | 60.00 | 31.00 | -48.33% (p=0.000 n=10) |
| `H2PoolHalfOpen` | B/op | 412.2Ki | 435.3Ki | +5.60% (p=0.000 n=10) |
| `H2PoolHalfOpen` | allocs/op | 4.615k | 3.045k | -34.03% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | sec/op | 21.74m | 19.03m | -12.48% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.060 | 8.011 | -46.81% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | B/op | 15.90Mi | 11.03Mi | -30.62% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | allocs/op | 179.2k | 124.1k | -30.71% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.38m | 59.16m | -67.20% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.60 | 47.29 | -72.92% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | B/op | 139.71Mi | 21.51Mi | -84.60% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612.6k | 245.6k | -84.77% (p=0.000 n=10) |
| `H2PoolServerStreamLimit` | allocs/op | 261.0k | 262.3k | +0.52% (p=0.015 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 148.7m | 147.1m | -1.09% (p=0.000 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 146.7 | -1.11% (p=0.000 n=10) |
| `H2PoolSpike/connect=20ms` | B/op | 22.97Mi | 22.90Mi | -0.29% (p=0.019 n=10) |
| `H2PoolSpike/handshake=20ms` | B/op | 23.07Mi | 22.97Mi | -0.41% (p=0.004 n=10) |
| `H2PoolSpike/handshake=20ms` | allocs/op | 256.7k | 256.5k | -0.09% (p=0.001 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 679.300 | 1.333 | -99.80% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | allocs/op | 257.1k | 254.3k | -1.09% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=256` | sec/op | 9.615µ | 9.343µ | -2.83% (p=0.007 n=10) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 4: `transport/internal/connpool` (0 changed, 33 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 4: `transport/grpc` (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 4: `transport/http` scenarios (1 changed, 14 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolSteadyState/callers=256` | B/op | 11.80Ki | 11.83Ki | +0.27% (p=0.004 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 4: `transport/http` existing benchmarks (5 changed, 95 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | server-writes/op | 5.272 | 5.286 | +0.27% (p=0.017 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | server-writes/op | 4.817 | 4.848 | +0.62% (p=0.037 n=6) |
| `H2ConnectionContention/conns=2` | B/op | 5.131Ki | 5.139Ki | +0.14% (p=0.002 n=6) |
| `H2ConnectionContention/conns=4` | sec/op | 1.573µ | 1.634µ | +3.91% (p=0.026 n=6) |
| `HTTP2GoAway/saddest_path:_custom_middleware,_always_GOAWAY,_valid_Request.Body_becomes_invalid` | allocs/op | 436.5 | 430.0 | -1.49% (p=0.022 n=6) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = PR 4: `transport/grpc` (2 changed, 42 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolSpike/handshake=0s` | sec/op | 152.8m | 148.1m | -3.02% (p=0.028 n=8) |
| `PoolSpike/handshake=0s` | spike-ms | 151.9 | 147.6 | -2.86% (p=0.030 n=8) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = PR 4: `transport/http` scenarios (3 changed, 43 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.320m | 1.287m | -2.52% (p=0.050 n=8) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.278 | 1.246 | -2.50% (p=0.046 n=8) |
| `H2PoolColdStart/instant/burst=64` | allocs/op | 8.290k | 8.287k | -0.02% (p=0.043 n=8) |

</details>

Against `main`, the happy-path and one-GOAWAY rows of `HTTP2GoAway` stay where PR 4 put them (see PR 4 for why): per call (24 interleaved runs pinned to four cores, the scratch build described in PR 4) they read 57.13 and 57.16 µs in PR 4 and 56.99 and 56.54 µs here (p = 0.81 and 0.46), against 54.79 and 55.52 µs on `main`. `H2PoolSteadyState/callers=1` reads 33.88 µs in PR 4 and 33.36 µs here (30 interleaved runs, −1.5%, p = 0.006; `main` 33.54 µs), and in the interleaved scenario runs the `sec/op` of no `H2PoolSteadyState` row differs significantly between PR 4 and this PR (the `B/op` of `callers=256` is 0.27% higher, p = 0.004). The four sizes of the existing `H2ConnectionContention` benchmark read 2–6% higher here than in PR 4, with p = 0.026 for `conns=4` (+3.9%) and between 0.06 and 0.6 for the other three. Its `B/op` rises by 8 bytes, the one word that the request sender gained for the probe timeout; I did not look further into the time.

CI's `benchcompare` rule (a row at least 50% worse at p ≤ 0.01) applied to the scenario runs above (CI itself does not run the scenarios: they are skipped unless `POOL_SCENARIOS` is set): `transport/grpc`:
```
sec/op: PoolSpikeRefusedDials +550.21% (p=0.000)
sec/op: PoolBrokenConnection +62.67% (p=0.000)
B/op: PoolSpikeRefusedDials +128.50% (p=0.000)
B/op: PoolBrokenConnection +93.83% (p=0.000)
allocs/op: PoolSpikeRefusedDials +128.48% (p=0.000)
allocs/op: PoolBrokenConnection +119.39% (p=0.000)
spike-ms: PoolSpikeRefusedDials +554.70% (p=0.000)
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
  - `TestH2ProbeEndsWithItsConnection`, `TestH2ProbeLogsTheEviction`, `TestProbeH2ConnWithoutAPool`, `TestProbeH2ConnWithAPoolThatHasNoLogger`.
  - The option and the counter: `TestH2ProbeTimeoutOptionReplacesTheDefault` (a connection is closed after the option's time, not the default's), `TestH2ProbeCanBeTurnedOff` (with 0 or a negative timeout no PING is sent, the connection stays, and the request waiting on it is answered when the server recovers), `TestH2ProbeCountsTheConnectionsItCloses`, `TestH2ProbeDoesNotCountAConnectionThatAnswers`.
  - `TestTransportSpecHTTP2ProbeTimeout` (option, config key, `0s`, precedence, a key left out): it reads the setting from the transport the config builds. The `wantClient` checks of `TestTransportSpec` are not used for this, because the hook they go through (`buildClient`) is never called by `NewTransport`, so they assert nothing; I did not touch them here.
- `transport/internal/connpool/probe_test.go`: `TestWrapper_TryStartProbe`, `TestWrapper_EndProbeWithoutOneInProgress`, `TestWrapper_ProbeIsIndependentOfStateAndReadiness`, and `TestWrapper_TryStartProbeAdmitsOneConcurrentCaller` (of any number of callers at once, exactly one may probe); `TestPool_IncProbeClosedCountsTheConnection` and `TestPool_IncProbeClosedWithoutMetrics` for the counter.

How they were checked:

- On this commit, the head of the stack: every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and `go test ./transport/...` and a `-race` run of the three packages pass. The commit before it passes on its own too.
- The new tests were run 20 times under `-race` on the whole machine, and 10 times on two CPUs only (so goroutines wait for each other): all 33 tests passed 20 times in a row (http 23, connpool 10).
- Mutation check: with a closing connection cancelled at once, as before, 5 of the 33 tests added here fail (`TestH2GoAwayFoundByARequestDoesNotCutTheRequestsInFlight`, `TestH2GoAwayKeepsTheRequestsTheServerAcceptedAndReplaysTheRest`, `TestH2GoAwayLetsRequestsInFlightFinish`, `TestH2GoAwayNewRequestsUseANewConnectionWhileTheOldOneDrains`, `TestRetireH2Conn`).
- Mutation check: with connections that are not ready reactivated, 5 of the 33 tests added here fail (`TestH2GoAwayLetsRequestsInFlightFinish`, `TestScaler_BackoffDoesNotReactivateAConnectionThatIsNotReady`, `TestScaler_ReactivateIdleConnSkipsConnectionsThatAreNotReady`, `TestScaler_ReactivateIdleConnTakesBackAConnectionThatIsReadyAgain`, `TestScaler_TryScaleUpDialsInsteadOfReactivatingAConnectionThatIsNotReady`).
- Mutation check: with a request that times out not probing its connection, 11 of the 33 tests added here fail (`TestH2ProbeClosesAConnectionThatHasStoppedAnswering`, `TestH2ProbeCountsTheConnectionsItCloses`, `TestH2ProbeDoesNotCountAConnectionThatAnswers`, `TestH2ProbeEndsWithItsConnection`, `TestH2ProbeFailsTheRequestsOnTheConnectionAtOnce`, `TestH2ProbeKeepsAConnectionThatAnswers`, `TestH2ProbeLogsTheEviction`, `TestH2ProbeRepeatsAfterTheInterval`, `TestH2ProbeReplacesAFirstConnectionThatNeverAnswers`, `TestH2ProbeRunsOneAtATime`, `TestH2ProbeTimeoutOptionReplacesTheDefault`).
- Mutation check: with any number of probes allowed at once on a connection, 5 of the 33 tests added here fail (`TestH2ProbeKeepsAConnectionThatAnswers`, `TestH2ProbeRunsOneAtATime`, `TestWrapper_EndProbeWithoutOneInProgress`, `TestWrapper_TryStartProbe`, `TestWrapper_TryStartProbeAdmitsOneConcurrentCaller`).
- Mutation check: with the probe timeout option ignored, 2 of the 33 tests added here fail (`TestH2ProbeCanBeTurnedOff`, `TestH2ProbeTimeoutOptionReplacesTheDefault`).
- Mutation check: with a probe that cannot be turned off, 1 of the 33 tests added here fail (`TestH2ProbeCanBeTurnedOff`).
- Mutation check: with the http2ProbeTimeout config key ignored, 1 of the 33 tests added here fail (`TestTransportSpecHTTP2ProbeTimeout`).
- Mutation check: with connections closed by the probe not counted, 1 of the 33 tests added here fail (`TestH2ProbeCountsTheConnectionsItCloses`).
- **Mutation sweep.** Each statement this commit adds to production code was changed mechanically, one change at a time (a comparison or boolean operator flipped, an `if` condition forced true or false, a call, an assignment, an increment or a bare `return` deleted, a returned `true` or `false` flipped; log calls left alone), and the tests of the file's package (for `connpool`, also those of the gRPC and HTTP transports) were run on each change. That is 95 changes; 8 do not compile, and the tests fail on 87 of the other 87. As a control, 8 unchanged copies went through the same runs, and all of them passed. None survives.
- Lint: `gofmt -s`, `goimports`, `go vet`, `golint`, `staticcheck` and `errcheck -ignoretests` report nothing in the three packages.
- CI's benchmark run replayed on 4-CPU slices (the trees rotated over six slices, as in PR 1), `main` vs this PR (cumulative) and PR 4 vs this PR (as CI will see it once PR 4 has landed):

**CI regression rule: no row flagged.** (289 rows compared, 34 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `FromHTTPHeadersCapacity/header-heavy/default/scan` | sec/op | 8.059µ | 7.840µ | -2.71% (p=0.004 n=6) |
| `FromHTTPHeadersCapacity/small/default/scan` | sec/op | 687.8n | 652.3n | -5.16% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | sec/op | 34.36µ | 32.37µ | -5.78% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/s | 28.42Mi | 30.16Mi | +6.12% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/op | 8.007Ki | 7.588Ki | -5.23% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | allocs/op | 96.00 | 90.00 | -6.25% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | sec/op | 33.18µ | 30.92µ | -6.81% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | B/s | 29.44Mi | 31.59Mi | +7.31% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | B/op | 7.768Ki | 7.582Ki | -2.40% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | allocs/op | 93.00 | 90.00 | -3.23% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | sec/op | 18.35µ | 17.06µ | -7.01% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/s | 53.22Mi | 57.23Mi | +7.54% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | server-writes/op | 997.4m | 993.3m | -0.41% (p=0.006 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.592Ki | 7.599Ki | +0.09% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=true` | B/op | 7.602Ki | 7.598Ki | -0.06% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | B/op | 8.310Ki | 8.320Ki | +0.12% (p=0.028 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | sec/op | 44.56µ | 45.48µ | +2.07% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | B/s | 701.3Mi | 687.1Mi | -2.03% (p=0.026 n=6) |
| `H2ConnectionContention/conns=1` | B/op | 5.124Ki | 5.132Ki | +0.16% (p=0.002 n=6) |
| `H2ConnectionContention/conns=2` | sec/op | 4.461µ | 4.678µ | +4.86% (p=0.017 n=6) |
| `H2ConnectionContention/conns=2` | mutex-wait-sec/op | 11.29µ | 14.10µ | +24.86% (p=0.041 n=6) |
| `H2ConnectionContention/conns=2` | B/op | 5.129Ki | 5.138Ki | +0.17% (p=0.002 n=6) |
| `H2ConnectionContention/conns=4` | sec/op | 4.609µ | 4.689µ | +1.74% (p=0.013 n=6) |
| `H2ConnectionContention/conns=4` | B/op | 5.155Ki | 5.166Ki | +0.21% (p=0.006 n=6) |
| `HTTP2GoAway/happy_path:_no-op_middleware,_no_GOAWAY,_invalid_Request.Body` | B/op | 8.750Ki | 8.926Ki | +2.01% (p=0.002 n=6) |
| `HTTP2GoAway/happy_path:_no-op_middleware,_no_GOAWAY,_invalid_Request.Body` | allocs/op | 94.00 | 96.00 | +2.13% (p=0.002 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_invalid_Request.Body` | B/op | 8.711Ki | 8.895Ki | +2.11% (p=0.002 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_invalid_Request.Body` | allocs/op | 94.00 | 95.50 | +1.60% (p=0.011 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_valid_Request.Body` | sec/op | 46.41µ | 48.09µ | +3.63% (p=0.026 n=6) |
| `HTTP2GoAway/saddest_path:_no-op_middleware,_always_GOAWAY,_invalid_Request.Body` | allocs/op | 419.5 | 428.0 | +2.03% (p=0.004 n=6) |
| `HTTP2GoAway/saddest_path:_no-op_middleware,_always_GOAWAY,_valid_Request.Body` | B/op | 53.57Ki | 53.93Ki | +0.67% (p=0.048 n=6) |
| `HTTP2GoAway/saddest_path:_no-op_middleware,_always_GOAWAY,_valid_Request.Body` | allocs/op | 414.0 | 420.0 | +1.45% (p=0.032 n=6) |
| `HandlerCreateSpan/noop-pointer` | sec/op | 28.35n | 26.66n | -5.98% (p=0.041 n=6) |
| `WithCoreHeaders_MinimalFields` | sec/op | 732.0n | 717.8n | -1.95% (p=0.028 n=6) |

</details>

(The noise floor is in PR 1: `main` against PR 1, which has the same production code, changes 15 of 289 rows at p ≤ 0.05, none by more than 8.0%.)

**CI regression rule: no row flagged.** (352 rows compared, 10 changed significantly)

<details><summary>CI benchmark replay, PR 4 vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `FromHTTPHeadersCapacity/header-heavy/default/scan` | sec/op | 8.059µ | 7.840µ | -2.72% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/mostly-ignored/default/zero` | sec/op | 1.349µ | 1.287µ | -4.60% (p=0.015 n=6) |
| `FromHTTPHeadersCapacity/small/default/before-system-pop` | sec/op | 598.9n | 554.1n | -7.49% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/small/default/zero` | sec/op | 573.0n | 552.9n | -3.50% (p=0.015 n=6) |
| `FromHTTPHeadersCapacity/typical/default/scan` | sec/op | 1.964µ | 1.826µ | -7.05% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/typical/default/unfiltered` | sec/op | 1.720µ | 1.664µ | -3.26% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/typical/default/zero` | sec/op | 2.093µ | 1.980µ | -5.35% (p=0.041 n=6) |
| `H2ConnectionContention/conns=1` | B/op | 5.123Ki | 5.132Ki | +0.17% (p=0.002 n=6) |
| `H2ConnectionContention/conns=2` | B/op | 5.130Ki | 5.138Ki | +0.15% (p=0.002 n=6) |
| `H2ConnectionContention/conns=4` | B/op | 5.154Ki | 5.166Ki | +0.24% (p=0.004 n=6) |

</details>

## Risk

[ ]Low
[x]Medium
[ ]High

### Reason:
It changes when a connection is removed, in two ways. A closing connection with requests on it now stays until they finish, where it used to be cancelled at the next poll or request failure; a closed connection, or a closing one with nothing on it, goes exactly when it did. And a connection that does not answer a PING after a request on it timed out is now closed, a deliberate trade-off between replacing a dead connection in seconds and the chance of closing a connection to a server that is only stalled. The request path is untouched except that the sender allocated for each request is one word (8 bytes) larger; the work happens in the per-connection watcher and in the error path of a request that failed or timed out, and the probe runs in a goroutine that ends with its connection. The probes are rate limited, and nothing is sent on a connection before its first use. The other trade-offs are above: a draining connection counts toward `MaxConnections` until it finishes, and gRPC no longer reactivates a connection that is not ready.

RELEASE NOTES:
HTTP/2: when a server sends a GOAWAY, the requests it has already accepted now finish instead of being aborted; the connection is removed once they are done. A connection on which a request has timed out is probed with a PING, and closed and replaced if the server does not answer within 3 seconds (`HTTP2ProbeTimeout`, or `http2ProbeTimeout` in the config; 0 turns the probe off), instead of being used until the transport's idle health check closes it after about 25 seconds. New metric `<prefix>_probe_closed_connections_total`. A connection that is not ready is no longer reactivated by a scale-up (gRPC and HTTP/2).
