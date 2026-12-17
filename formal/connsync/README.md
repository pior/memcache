# connsync: stream synchronisation on one connection

`ConnSync.tla` asks two questions about one pooled connection: can a caller
receive a reply the server produced for another request, and can a connection
go back to the pool with a reply still owed? Its header names the Go functions
it models.

## Server behaviours

The server process follows these behaviours, read from memcached 1.6.39
(`proto_text.c`, `memcached.c`). "Source" means confirmed by reading the code;
"observed" means seen on the wire.

| # | Behaviour | Status | Modelled |
|---|-----------|--------|----------|
| S1 | One reply line per request, plus a data block for `VA`. The return code is any one `doc/protocol.txt` lists for the command and its flags: mg `VA`/`EN`, and `HD` with `C` and `v` when the CAS matches (1.6.40+); ms `HD`/`NS`/`EX`/`NF`; md `HD`/`NF`/`EX`; ma `VA`/`NF`/`NS`/`EX` with `v`. | protocol.txt; mg `C` observed on 1.6.39, 1.6.40, 1.6.47 | yes |
| S2 | `q` suppresses only the nominal status: mg `EN`, ms `HD`, md `HD`, ma success. Never an error: every error path goes through `out_errstring`, which clears `noreply`, and `noreply` is reset before each command. | source | yes (no quiet ma) |
| S3 | Every error is exactly one line (`CLIENT_ERROR …`, `SERVER_ERROR …`, `ERROR`). | source | yes |
| S4 | An ms error found after its tokens are parsed swallows the data block: the stream stays in sync ("object too large", "out of memory storing object"). | source | yes (`SERVER_ERROR`) |
| S5 | Up to 1.6.39, an ms error found earlier (key over 250 bytes, missing or bad size, more than 20 tokens) does **not** swallow the data block: memcached runs the value as command lines, producing replies to no request. The client rejects all of these but the token count. 1.6.40 swallows the data for a long key or too many tokens; a missing or bad size still runs the value until 1.6.46, which closes the connection instead. | source; observed on 1.6.39 and 1.6.40–1.6.45 | yes (`too_many`) |
| S11 | From 1.6.40, an ms whose flag starts with a byte that is neither a letter nor a digit (`!`) fails the tokenizer: `CLIENT_ERROR bad command line format`, no swallow, no close, so the value is run as commands as in S5. The client rejects such a flag. | source (`_mcmc_tokenize_meta`, `_process_request_mset`); observed on 1.6.47; reported by Shopify/async-memcached | yes (`invalid`) |
| S6 | A data block not ending in `\r\n`: `CLIENT_ERROR bad data chunk`, then the following bytes are read as commands. The client writes exact lengths, so it cannot cause this. | source | no |
| S7 | A command line with no `\n` within 2048 bytes: the server closes the connection without a reply. Nothing in the client bounds the line length. | source | yes (`long`) |
| S8 | `SERVER_ERROR out of memory reading request`: reply, drop the unread input, close. The client keeps a connection after `SERVER_ERROR`, so the next operation gets EOF: a spurious failure, not a wrong value. | source | yes |
| S9 | A NUL in a key: `CLIENT_ERROR`, then `ERROR`. The client rejects control bytes in keys. | observed | no |
| S10 | Hang, late replies, close or reset at any time, possibly mid-reply. | network | yes |
| S12 | Up to 1.6.45, an mg with `b` and `k` can get its key back raw (for an item created on a miss). A raw key holding a CRLF splits the reply in two: the client reads a reply with a bad key, then the rest of the key as a reply to no request. `meta.ValidateResponse` rejects the raw key (#195). | observed on 1.6.45 | yes (`mgb`, `SPLIT`) |

The model keeps the 1.6.39 behaviour of S5: the client must stay in sync
against older servers too.

## Properties

- `NoMisattribution`: every non-error reply a caller receives was produced
  for its request. An error delivered against the wrong request is
  acceptable: the caller sees a failure, not a wrong value.
- `ReleasedIsClean`: a connection goes back to the pool with nothing
  unflushed, in flight or unread. A server-side close is allowed: the next
  operation gets EOF and destroys the connection.
- `BatchBound`: a batch never holds more replies than it sent requests.

These three only check that nothing wrong gets through. The next two check
that the guards do not throw away what is right: both bugs fixed in #196 and
#200 were of that kind, and A1–A3 could not see them.

- `NoFalseReject`: on a stream in step, a reply the protocol allows for the
  request never becomes a parse error. The server answers from `Produces`,
  written from `doc/protocol.txt`; the client checks against `Allowed`,
  written from `meta.statusAllowed`. Neither is copied from the other: a code
  in the first and not the second is a good reply thrown away. "In step"
  means every reply read was produced for the request it was matched to and
  nothing followed the last one.
- `ErrorKept`: when the server answers a request with an error that closes
  the connection, and the stream was in step up to that reply, the caller
  gets that error, not a parse error, unless a reply was cut short. An error
  reply read after the stream went out of step is not known to be the
  request's own. An error that keeps the connection and is followed by
  stray bytes does become a parse error: that is what closes the connection.

Each is caught by its mutant: `mg_cas_rejects_hd` (`HD` refused for an mg
with `C` and `v`, before #200) breaks `NoFalseReject`, and
`drain_hides_error` (`checkDrained` run after a `CLIENT_ERROR` followed by
the value's `ERROR`, before the #196 review fix) breaks `ErrorKept`.
`ErrorKept` also catches `read_past_ms_error`: before F5, the `ms`'s
`CLIENT_ERROR` ended up as a parse error. Its two cfgs leave `ErrorKept` out
so that they still show the guards they were written for
(`NoMisattribution`, and `ReleasedIsClean` for `parse_error_reusable`).

The batch half of the `checkDrained` exemption is not exercised: the only
`CLIENT_ERROR` the modelled server sends answers an `ms`, which aborts the
batch before the marker, so a closing reply followed by bytes after the `MN`
never occurs. Seeding the bug in the batch path alone passes the model;
`drain_hides_error` is caught through the single path. The Go test
`TestConnection_RejectsBytesLeftAfterReply` ("not after a batch reply that
closes the connection") and the replay below cover the batch path. Extending the model would
need a `CLIENT_ERROR` for another command followed by stray bytes, which no
request the client accepts produces (S9's NUL key is rejected).

## What it found

An `mn` request inside a batch made `Connection.ExecuteBatch` stop at that
request's `MN`, taking it for its own end marker. With a quiet request in the
batch, nothing checked the reply count, so the connection went back to the
pool owing replies and the next operation read another key's value. Requests
that cannot be matched to exactly one reply (the quiet flag, `mn`, `stats`)
are now rejected before anything is written; the `accept_unframeable` mutant
keeps the old behaviour and must stay caught.

An ms rejected with `CLIENT_ERROR` before its data block was read (S5) made
the server answer the value's command lines too. In a batch, an injected `VA`
took the next request's slot and an injected `MN` passed for the end marker,
so the count check passed and a caller received another key's value (F5,
found at `MaxInjected = 2`). `Connection.ExecuteBatch` now stops reading at an
ms answered with `CLIENT_ERROR` or `ERROR`, gives each later request
`ErrBatchAborted`, and the connection is destroyed; the `read_past_ms_error`
mutant keeps the old behaviour and must stay caught.

With the batch ending there, the injected replies can no longer reach the
reply-count check or the `*ParseError` close: those guards now back up the
abort. Their mutants (`no_batch_bound`, `parse_error_reusable`) are checked
with `read_past_ms_error` seeded too.

`Connection.checkDrained` fails an operation when bytes already sit in the
read buffer after its reply. Adding it left the state count unchanged: in
every server behaviour above, nothing follows a complete reply that the other
guards have not already handled. It is a backstop for behaviours the model
leaves out, such as a reply split by a raw key with a CRLF (memcached before
1.6.46, also caught by `meta.ValidateResponse`) or a proxy that adds a reply.
It is skipped when a reply's error closes the connection anyway: memcached
1.6.39 and earlier follow the `CLIENT_ERROR` for an `ms` with too many flags
with an `ERROR` for its value line, and the caller must see the
`CLIENT_ERROR`, not a parse error.

## Replay in Go

`TestConnSyncReplay` (`connsync_replay_test.go`, part of the normal
`go test`) keeps the model and the code from drifting apart. It does not read
TLC traces: it enumerates the model's request shapes and the server
behaviours above in Go, with three ways for the replies to arrive (each in its
own read, all together, or together and followed by a stray reply), and runs
each operation, then a probe (an `mg` or the maintenance Ping), on a real
`ServerPool`. The server is scripted on `net.Pipe`, one write per arrival,
inside `testing/synctest`; every reply carries the id of its request. The
replay checks the five properties under the names used here, and its legal
return codes come from `doc/protocol.txt`, as `Produces` does.

It goes past the model in one place: a `CLIENT_ERROR` to an `mg`, `md` or
`ma`, with the stray reply, reaches the batch half of the `checkDrained`
exemption. Seeding the bug there alone fails the replay on `ErrorKept`. It
leaves out the `Commands` layer, which only
filters what `ServerPool.ExecuteBatch` returns, and the on-acquire probe:
`netconn.CheckIdle` sees nothing on `net.Pipe`, so its loopback tests stay
separate.

Each mutant above, carried to the Go code by hand, fails the replay; a new
mutant should be tried on both. `no_batch_bound` (with `read_past_ms_error`,
as here) shows only in the number of replies a batch reads: the count check
after the loop backs up the bound, and `ServerPool` drops the responses of a
failed batch.

## Partial batch results

`Commands.executeBatch` keeps a batch's replies by position, as
`Client.ExecuteBatch` callers get them: an error reply leaves only its own
request unanswered. A server's batch that fails hands over nothing, because
its replies may belong to other requests. The `keep_on_parse_error` mutant
seeds the opposite choice, per-server salvage (keeping the replies a failed
server batch read), and breaks `NoMisattribution` through S12: in a batch,
the rest of a split key is taken for the next request's reply.

No modelled layer ever delivered such replies before: `execBatchDirect`
already returned nil on error. The bug fixed with partial batch results,
`Connection.ExecuteBatch` returning its replies along with an error to
`Commands` over a bare `Connection`, is outside the model (it has no
bare-Connection layer) and is covered by the Go test
`TestCommands_OverConnection_OutOfStepBatchAnswersNothing` only.

Restricted to the `commands_batch` layer, `keep_on_parse_error` passes: the
requests `MultiGet`, `MultiSet` and `MultiDelete` send never put the stream
out of step in the modelled behaviours. The mutant is caught through
`ExecuteBatch` callers.

`accept_raw_key` (the #195 check removed) is caught by `ReleasedIsClean`: a
single `mg` accepts the first half of a split reply and releases the
connection with the rest unread.

The replay predates S12: it sends no `mg` with `b` and `k`, so
`keep_on_parse_error` and `accept_raw_key` are checked by the model and the
Go unit tests only.
