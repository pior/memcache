# Memcached Meta Protocol Specification

The meta protocol as memcached actually implements it, checked against a live
server. Last verified against **memcached 1.6.47**, with the differences from
1.6.38 onward recorded.

## Contents

- **[META_PROTOCOL_SPEC.md](./META_PROTOCOL_SPEC.md)**: the specification, with
  every behaviour tied to the experiment case that shows it, and a table of
  version differences
- **[META_PROTOCOL_AI.md](./META_PROTOCOL_AI.md)**: the same facts in compact
  tables, for an LLM context window
- **[QUICK_REFERENCE.md](./QUICK_REFERENCE.md)**: common commands and patterns
- **[experiments/](./experiments/)**: the cases, run against a live server

## Experiments

`experiments/` is one Go program. Each case runs on its own connection with
its own keys, sends raw protocol bytes, and compares each response with the
behaviour the spec documents; a mismatch fails the case. The output is a wire
transcript of every case.

| File | Covers |
|------|--------|
| `01_mg.go` | `mg`: return flags, order, quiet, touch, `h`/`l`/`u`, vivify, recache, conditional fetch |
| `02_ms.go` | `ms`: modes, CAS, `E`/`I`, TTL rules, quiet, payload errors, size limit |
| `03_md.go` | `md`: delete, invalidate, `x`, CAS, quiet |
| `04_ma.go` | `ma`: arithmetic, overflow, padding, auto-create, CAS, quiet, errors |
| `05_keys.go` | keys, base64 keys, opaque tokens, `me`, `mn` |
| `06_errors.go` | error responses and whether the connection survives them |
| `07_pipeline.go` | pipelining, quiet batches, split writes |
| `08_text.go` | text protocol commands on the same items and connection |

Run against a fresh container (needs Docker), writing
`experiments/results/memcached-<version>.txt`:

```bash
./experiments/run_all.sh            # the release the spec was verified against
./experiments/run_all.sh 1.6.38     # any memcached image tag
```

Or against a server of your own, which the run flushes first:

```bash
cd experiments && go run . -addr 127.0.0.1:11211 [-run mg/]
```

The expectations are those of the latest verified release, so an older server
fails the cases listed in the spec's
[Version Differences](./META_PROTOCOL_SPEC.md#version-differences).

To verify a new release: run it, read every failing case's transcript, check
the behaviour against the memcached source, and update the case and the spec
together.

## Findings a Client Must Handle

- `q` means different things per command: `mg` hides only `EN`, `ms`/`md` hide
  `HD`, `ma` hides `HD` **and** `VA`.
- An opaque token is at most 31 bytes: the server's 32-byte limit counts the `O`.
- Flags are processed in token order: a `t` before `T` or `N` reports the old TTL.
- `md key x` resets the client flags to 0 and the TTL to unlimited unless `F`/`T`
  are given.
- `ma` decrement stores a space-padded value when the number gets shorter.
- `ms` data longer or shorter than `<datalen>` desynchronises the connection;
  an invalid `<datalen>` closes it (1.6.46+).
- The server accepts control characters, NUL and non-ASCII bytes in keys; the
  protocol does not.
- Since 1.6.40, `me <key> b` ignores `b` and `mn\n` (bare LF) is rejected.

## References

- [Protocol documentation](https://github.com/memcached/memcached/blob/master/doc/protocol.txt)
- [Meta commands wiki](https://github.com/memcached/memcached/wiki/MetaCommands)
