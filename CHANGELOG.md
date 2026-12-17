# Changelog

Notable changes per release. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

This project is pre-v1.0: a breaking change bumps the **minor** version and is
listed under "Changed" or "Removed". See [RELEASING.md](RELEASING.md).

## [Unreleased]

## [0.1.0] - YYYY-MM-DD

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
- The README recommends memcached 1.6.46 or later, and lists the server bugs
  the client meets and how it handles each one (#197).

[Unreleased]: https://github.com/pior/memcache/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/pior/memcache/releases/tag/v0.1.0
