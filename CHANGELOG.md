# Changelog

Notable changes per release. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

This project is pre-v1.0: a breaking change bumps the **minor** version and is
listed under "Changed" or "Removed". See [RELEASING.md](RELEASING.md).

## [Unreleased]

### Changed

- The documented minimum memcached version is 1.6.20, the oldest release the
  test suite passes against. CI now also runs it against 1.6.20, 1.6.39,
  1.6.45 and the latest release.

## [0.1.0] - 2026-12-18

First tagged release. The meta protocol implementation and the client's failure
handling have been validated under sustained load and injected faults — see
[How It's Tested](https://github.com/pior/memcache/blob/v0.1.0/README.md#how-its-tested)
for the record. The API has not been used by enough callers to freeze, which is
what keeps this below v1.

Two modules are published, in lockstep:

- `github.com/pior/memcache` — the client and the `meta` protocol package.
- `github.com/pior/memcache/otelmemcache` — an OpenTelemetry tracing adapter,
  separate so the OTel dependency tree stays out of the core package.

### Added

- A `Client` speaking the memcached meta protocol: single-key reads, writes,
  deletes, counters and touch, plus `MultiGet` / `MultiSet` / `MultiDelete`.
- `ExecuteBatch`, which pipelines a mix of meta commands in one round trip and
  returns responses matched to requests by position, owned by the caller.
- Multi-server support with rendezvous hashing by default
  (`StableServerSelector`), jump hash for a static ordered list
  (`OrderedServerSelector`), or a caller-supplied `Config.ServerSelector`.
  `Servers` is an interface, so the list can come from service discovery.
- Per-server connection pools with a bounded size, connection lifetime and idle
  limits, health checks, and reaping of pools whose server has departed.
- Per-server circuit breakers (`Config.Breaker`), off by default, counting only
  transport-level failures against the server.
- A three-phase timeout model: pool checkout bounded by the caller's context,
  dial by `DialTimeout`, and I/O by the earlier of the context deadline and
  `OperationTimeout` — a cap that cannot be disabled.
- `Config.Observer`, invoked around every operation, and `PoolMetrics()` for
  pool and breaker state.
- TLS support.
- The `meta` package: the protocol codec (requests, responses, flags) as a
  building block for custom clients, alongside `Connection` and `Commands`.
- Requests that would not reach the server as written are rejected before
  anything is sent: `meta.Flags.Validate` refuses a flag that does not start
  with a letter, a token holding a space or a control byte, and a flag missing
  its token (#169, #192).
- `Execute` and `ExecuteBatch` reject requests that cannot be matched to exactly
  one reply: the quiet flag, `mn`, and `stats` (use `ExecuteStats`) (#186).
- In a batch, an `ms` answered with `CLIENT_ERROR` or `ERROR` ends that
  server's batch: the requests after it get `ErrBatchAborted`, and the
  connection is closed (#192).
- A reply that leaves the connection out of step fails the operation with a
  `*ParseError` and closes the connection: bytes left over after the reply
  (#196), or a raw key returned for a base64-key request, as memcached 1.6.45
  and older can send (#195).
- An `mg` with `C` and `v` accepts `HD`, memcached's answer when the CAS
  matches (#200).
- Every operation issued after `Client.Close` returns `ErrClientClosed` (#198).
- A batch keeps the results it did get when some of its servers fail.
  `MultiGet`, `MultiSet` and `MultiDelete` return one entry per key, in input
  order, whatever the error; `Status.Answered()` tells a key that got no answer
  from a miss. `Client.ExecuteBatch` returns one response per request once
  routed. The error joins one `*OpError` per failed server (#204).
- A dial cut short by `DialTimeout` (or the `Dialer`'s own timeout) counts as a
  breaker failure and fails with `os.ErrDeadlineExceeded`, so a host that drops
  packets opens its breaker. `context.DeadlineExceeded` means the caller's own
  deadline expired (#202).
- The breaker judges only the exchange with the server: a `ResponseFunc` that
  panics or calls `runtime.Goexit` no longer counts against a healthy server or
  loses the half-open probe. A request the client rejects itself never dials
  (#205).
- The README lists the client's limitations: no failover, TCP unless a custom
  `Dialer` does otherwise, and no authentication (#207).
- The README recommends memcached 1.6.46 or later, and lists the server bugs
  the client meets and how it handles each one (#197).

[Unreleased]: https://github.com/pior/memcache/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/pior/memcache/releases/tag/v0.1.0
