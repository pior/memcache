# Memcached Meta Protocol Specification

**Verified against:** memcached 1.6.47 (latest release), on 2026-12-18
**Version differences:** checked back to 1.6.38, see [Version Differences](#version-differences)
**Evidence:** every behaviour below is exercised by a case in
[experiments/](./experiments/); the case id is given as `(case mg/vivify-N)`, and
[experiments/results/memcached-1.6.47.txt](./experiments/results/memcached-1.6.47.txt)
holds the wire transcript of each.

Where the server is more lenient than `doc/protocol.txt` (control characters in
keys, for example), this document says so, but a client follows the protocol
document, not the leniency.

## Table of Contents

1. [Protocol Basics](#protocol-basics)
2. [Response Codes](#response-codes)
3. [Meta Get (mg)](#meta-get-mg)
4. [Meta Set (ms)](#meta-set-ms)
5. [Meta Delete (md)](#meta-delete-md)
6. [Meta Arithmetic (ma)](#meta-arithmetic-ma)
7. [Meta Debug (me)](#meta-debug-me)
8. [Meta No-Op (mn)](#meta-no-op-mn)
9. [Keys and Opaque Tokens](#keys-and-opaque-tokens)
10. [Quiet Mode](#quiet-mode)
11. [Stale-While-Revalidate and the Win Token](#stale-while-revalidate-and-the-win-token)
12. [Errors and Connection State](#errors-and-connection-state)
13. [Pipelining](#pipelining)
14. [Mixed Protocol Compatibility](#mixed-protocol-compatibility)
15. [Protocol Limits](#protocol-limits)
16. [Version Differences](#version-differences)

---

## Protocol Basics

### Request Format

```
<cm> <key> [<datalen>] <flag>*\r\n
[<data block>\r\n]
```

- `<cm>`: two-character command, case-sensitive: `mg`, `ms`, `md`, `ma`, `me`, `mn`
  (`MG` is `ERROR`)
- `<key>`: 1-250 bytes, see [Keys](#keys-and-opaque-tokens)
- `<datalen>`: `ms` only, the length of the data block
- `<flag>`: a single character, optionally followed by a token (`T60`, `Oabc`)
- `<data block>`: `ms` only, exactly `<datalen>` bytes followed by `\r\n`

Tokens are separated by runs of spaces: `mg  key   v  ` is `mg key v`
(case keys/separator-is-space-runs). Only the space separates; a tab is part of
the token.

A request line ends with `\r\n`. Most commands also accept a bare `\n`, but
`mn\n` is rejected since 1.6.40, and the data block must end with `\r\n`
(case errors/bare-lf-line-ending). Send `\r\n`.

### Response Format

```
<RC> [<datalen>] <flag>*\r\n
[<data block>\r\n]
```

- `<RC>`: two-character return code
- `<datalen>`: only with `VA`
- `<flag>`: the return flags, in the order of the request tokens that asked for
  them (case mg/flags-returned-in-request-order), then `Z`, `X`, `W` (in that
  order) when they apply

### Flags Are Processed in Token Order

The server walks the tokens left to right. Flags that change the item (`T`, `N`)
take effect at their position, so a `t` before them reports the TTL before the
change:

```
mg key t T30      → HD t100      (old TTL)
mg key T60 t      → HD t60       (new TTL)
mg new t N30      → HD t-1 W     (stub not yet given its TTL)
ma key t T30      → HD t-1
```

(cases mg/touch-T-updates-ttl, mg/vivify-N-ttl-depends-on-token-order, ma/ttl-T)

### Flags Shared by All Commands

The flag parser is shared. A flag known to the parser but meaningless for the
command is accepted and ignored: `mg key F5 M+ D3 J4 I x v` returns the value
(case mg/accepts-flags-of-other-commands), and `ms` accepts `t f v h l` and
returns nothing for them (case ms/return-flags-not-for-ms).

`P` and `L`, with any token, are ignored by every command; they are hints for
proxies (case mg/proxy-hints-P-L-ignored).

A flag that takes no token ignores whatever follows its character: `value` is
`v`, `kkk` is `k` (case errors/flag-without-token-ignores-suffix).

---

## Response Codes

| Code | Meaning |
|------|---------|
| `HD` | Success, no value |
| `VA <n>` | Success, followed by an `<n>`-byte data block |
| `EN` | `mg`/`me` miss |
| `NF` | Not found: `md`/`ma` miss, `ms` with `C` on a missing item |
| `NS` | Not stored: `ms` add on an existing item, replace/append/prepend on a missing one |
| `EX` | CAS mismatch |
| `MN` | Reply to `mn` |
| `ME` | Reply to `me` |

Other responses: `ERROR` (unknown command), `CLIENT_ERROR <msg>`,
`SERVER_ERROR <msg>`. See [Errors](#errors-and-connection-state).

---

## Meta Get (mg)

```
mg <key> <flag>*\r\n
```

| Result | Response |
|--------|----------|
| Hit, no `v` | `HD <flags>` |
| Hit, `v` | `VA <size> <flags>\r\n<data>` |
| Miss | `EN`, followed by the `O` and `k` flags if requested (case mg/miss-reflects-only-O-and-k) |

```
mg key v s t c f O123 k   (miss)   → EN O123 kkey
```

### Flags

| Flag | Returns / does |
|------|----------------|
| `v` | Return the value (`VA` instead of `HD`) |
| `k` | `k<key>`; base64 plus a trailing `b` flag for a binary key |
| `c` | `c<cas>` |
| `f` | `f<client flags>`, 0 when unset |
| `s` | `s<value size>` |
| `t` | `t<remaining TTL>`, `t-1` for unlimited |
| `h` | `h0`/`h1`: whether the item had been fetched **before** this request |
| `l` | `l<seconds>` since the last access, **before** this request |
| `O<token>` | Reflects `O<token>` |
| `q` | Hide `EN`; hits are still returned, `HD` included (case mg/quiet-hides-miss-only) |
| `u` | Don't bump the LRU, don't mark fetched, don't touch the access time |
| `b` | The key is base64 |
| `T<ttl>` | Update the TTL (touch). `T0` makes it unlimited |
| `N<ttl>` | Vivify on miss, see below |
| `R<ttl>` | Win the recache token if the remaining TTL is below `<ttl>`, see below |
| `E<cas>` | CAS for an item that this request creates (the `N` stub) |
| `C<cas>` | Conditional fetch: with `v`, withhold the value if the CAS matches (1.6.40+) |

### `h` and `l`

`h` and `l` report the state before the request: the first fetch after a set
returns `h0`, the next `h1` (case mg/hit-before-h). Any fetch marks the item,
with or without `v`; `u` does not; a set resets it.

`l` is not reset by every access: memcached refreshes the access time at most
once every 60 seconds (`ITEM_UPDATE_INTERVAL`). An item read 2 seconds after
its set reports `l2`, and again `l2` right after (case mg/last-access-l).

```
ms key 1 → x                 (t=0)
mg key u h l v   → VA 1 h0 l2  (t=2, u: nothing recorded)
mg key h l       → HD h0 l2    (marks it fetched)
mg key h l       → HD h1 l2    (time refreshed less than 60s ago)
```

(case mg/no-bump-u)

### Vivify on Miss: `N`

On a miss, `N<ttl>` creates an empty item with that TTL and returns the win
token `W`. Later requests see `Z` until the token is cleared (case mg/vivify-N).

```
mg key s v N30 t   → VA 0 s0 t30 W\r\n\r\n
mg key v N30       → VA 0 Z\r\n\r\n
mg key c           → HD c14 Z
ms key 5 → fresh   → HD
mg key v N30       → VA 5\r\nfresh
```

- Without `v`: `HD W` then `HD Z` (case mg/vivify-N-without-v).
- `E<cas>` sets the stub's CAS: `mg key N30 E777 c` → `HD c777 W` (case mg/vivify-N-uses-E-cas).
- `q` does not hide it: the stub is a hit (case mg/vivify-N-quiet).
- The stub expires with its TTL; the next `N` request wins again (case mg/vivify-N-stub-expires).
- A text `get` of the stub returns an empty value (case text/get-vivified-stub).

### Early Recache: `R`

`R<ttl>` wins when the item has a TTL, the remaining TTL is below `<ttl>`, and no
token was sent yet. An item without TTL never wins (case mg/recache-R-ignores-unlimited-ttl).

```
ms key 1 T10 → x
mg key R5 t    → HD t10          (10 >= 5)
mg key R30 t   → HD t10 W
mg key R30 t   → HD t10 Z
mg key t       → HD t10 Z        (Z without R too)
```

(case mg/recache-R)

### Conditional Fetch: `C` (1.6.40+)

With `v` and `C<cas>`, the value is sent only if the item's CAS differs. A
match answers `HD`; the other flags apply either way (case mg/conditional-fetch-C).

```
mg key c              → HD c27
mg key v C27          → HD
mg key v c s C27      → HD c27 s5
mg key v C1           → VA 5\r\nhello
mg key v C27 T30 t    → HD t30      (T applied on a match)
mg key C27            → HD          (no v: C changes nothing)
```

Before 1.6.40, `C` on `mg` is accepted and ignored: the value is always sent.

### Opaque

`O` reflects its token verbatim, whatever the characters; an empty `O` is
reflected as `O` (case mg/opaque-is-any-token). Length limit: see
[Opaque Tokens](#opaque-tokens).

---

## Meta Set (ms)

```
ms <key> <datalen> <flag>*\r\n
<data block>\r\n
```

| Code | When |
|------|------|
| `HD` | Stored |
| `NS` | Add on an existing item; replace, append or prepend on a missing one |
| `EX` | `C` does not match the item's CAS |
| `NF` | `C` given and the item is missing |

### Flags

| Flag | Meaning |
|------|---------|
| `F<uint32>` | Client flags; omitted means 0, also when replacing an item that had flags (case ms/client-flags-F) |
| `T<ttl>` | TTL. Omitted or `T0` means unlimited, also when replacing an item that had a TTL (case ms/ttl-T) |
| `M<mode>` | Mode, below |
| `C<cas>` | Compare-and-swap |
| `E<cas>` | Set this CAS on the stored item |
| `I` | With `C`: accept an older CAS, mark the item stale |
| `N<ttl>` | Append/prepend: create the item on a miss, with this TTL |
| `c` | Return `c<new cas>` |
| `k` | Return `k<key>` |
| `s` | Return `s<stored size>` (the new size after append/prepend) |
| `O<token>` | Reflect |
| `q` | Hide `HD` |
| `b` | The key is base64 |

```
ms key 5 c k s O9   → HD c117 kkey s5 O9
ms key 5 O9 s k c   → HD O9 s5 kkey c118
```

(case ms/return-flags)

The data block is binary-safe: `\r\n`, `\n`, `\r` and NUL inside it are data
(case ms/binary-value). A zero-length value is `ms key 0\r\n\r\n`, read back as
`VA 0\r\n\r\n` (case ms/zero-length-value).

### TTL

| `T` | Effect |
|-----|--------|
| omitted, `T0` | Unlimited (`t-1`) |
| `T1`..`T2592000` | Seconds from now (30 days max) |
| above 2592000 | An absolute unix time; a small one is in the past: `T2592001` stores an already expired item (case ms/ttl-T-over-30-days-is-absolute) |
| negative | Already expired: `ms key 1 T-1` answers `HD`, the next `mg` is `EN` (case ms/ttl-T-negative-expires-immediately) |

### Modes (`M`)

| Mode | Command | On miss | On hit |
|------|---------|---------|--------|
| `S` (default) | set | store | store |
| `E` | add | store | `NS` |
| `R` | replace | `NS` | store |
| `A` | append | `NS` (store with `N`) | append |
| `P` | prepend | `NS` (store with `N`) | prepend |

- Modes are case-sensitive: `Ms`, `MX` and a bare `M` are
  `CLIENT_ERROR invalid mode for ms M token` (case ms/mode-tokens).
- Only the first character of the token is read: `MSet` is `MS` (1.6.40+;
  older versions answer `CLIENT_ERROR incorrect length for M token`).
- Append and prepend keep the item's client flags and TTL; `F` and `T` are
  ignored (case ms/append-MA-prepend-MP).
- With `N`, a miss creates the item from the data, with `N`'s TTL. On a hit, `N`
  is ignored and the TTL is kept (case ms/append-prepend-vivify-N).

### CAS: `C`, `E`, `I`

| Request | Item present, CAS matches | Item present, CAS differs | Item missing |
|---------|------|------|------|
| `C<cas>` | `HD` | `EX` | `NF` |
| `C<cas> MA`/`MP` | `HD` | `EX` | `NS` |
| `C<cas> MR` | `HD` | `EX` | `NF` |
| `C<cas> ME` | `NS` | `NS` | `HD` |

(cases ms/cas-C, ms/cas-C-on-miss, ms/cas-C-with-modes)

- `C0` never matches: `EX` on an existing item, `NF` on a missing one (case ms/cas-C0).
- `E<cas>` sets the new CAS: `ms key 1 E12345 c` → `HD c12345`; with `C`,
  `C` compares against the old CAS and `E` sets the new one. `E0` means no
  override: the server assigns the next CAS (case ms/explicit-cas-E).
- `I` with `C` lower than the item's CAS stores the data but marks the item stale:
  the next `mg` returns `X W`. A `C` that is higher than the item's CAS is still
  `EX`. `I` without `C` is a plain set (case ms/invalidate-I).

```
ms key 2 E200           → HD
ms key 2 C100 I E150    → HD
mg key v c              → VA 2 c150 X W
ms key 2 C999 I         → EX
```

### Quiet (`q`)

`q` hides `HD` only; `NS`, `EX`, `NF` and errors are returned (case ms/quiet-q).

### Payload Errors

| Request | Response | Connection |
|---------|----------|------------|
| Flag or key error (bad `F`, bad mode, key > 250 bytes, opaque too long, ...) | `CLIENT_ERROR ...` | Open; the payload is read and discarded (1.6.40+) |
| `<datalen>` not a number or negative | `CLIENT_ERROR bad command line format` | **Closed** (1.6.46+) |
| `<datalen>` missing (`ms key`) | `CLIENT_ERROR bad command line format` | Open (no payload expected) |
| Data longer than `<datalen>` | `CLIENT_ERROR bad data chunk` | Open, **out of sync**: the bytes after `<datalen>+2` are parsed as commands |
| Data shorter than `<datalen>` | none until more bytes come | **Out of sync**: the next command is read as the rest of the data |
| Data not ending in `\r\n` | `CLIENT_ERROR bad data chunk` | Open |
| Value over the item size limit | `SERVER_ERROR object too large for cache` | Open; the payload is discarded, and **the existing item is deleted** |

(cases ms/client-flags-F-invalid, ms/datalen-invalid-closes, ms/datalen-missing,
ms/data-longer-than-datalen, ms/data-shorter-than-datalen, ms/data-without-crlf,
ms/too-large, ms/too-large-removes-old-value)

The short-data case stores the next command as data:

```
ms key 12\r\nhello\r\n     (7 of the 14 bytes)
mg ab\r\n                  (the 7 missing bytes)
→ HD
mg key v → VA 12\r\nhello\r\nmg ab
```

The item size limit (1MB by default, `-I`) includes the item header and key:
a 1048576-byte value is too large, a 1048064-byte one fits (case ms/largest-value).

---

## Meta Delete (md)

```
md <key> <flag>*\r\n
```

| Code | When |
|------|------|
| `HD` | Deleted, invalidated or emptied |
| `NF` | Missing |
| `EX` | `C` does not match |

### Flags

| Flag | Meaning |
|------|---------|
| `C<cas>` | Only if the CAS matches |
| `I` | Invalidate: keep the item, mark it stale, give it a new CAS |
| `T<ttl>` | With `I` or `x`: the item's new TTL. Without them, ignored (the item is deleted) |
| `x` | Replace the value with an empty one |
| `E<cas>` | CAS for the invalidated or emptied item |
| `F<flags>` | With `x`: client flags of the empty item |
| `k`, `O` | Reflected, also on `NF` (case md/return-flags) |
| `q` | Hide `HD`; `NF` and `EX` are returned (case md/quiet-q) |
| `b` | The key is base64 |

### Invalidate (`I`)

The item keeps its value, client flags and TTL (unless `T`), gets a new CAS, and
is stale: the next `mg` returns `X W`, the following ones `Z X`
(case md/invalidate-I). `I T30` also sets the TTL (case md/invalidate-I-with-T),
`I E4242` sets the CAS (case md/invalidate-I-with-E), `I C<cas>` only applies on
a CAS match (case md/cas-C-with-I), and `I` on a missing item is `NF`.

A second `md I` re-arms the token: the next `mg` wins again (case md/invalidate-I-twice).

### Remove Value (`x`)

`md key x` replaces the item with an empty one. The new item takes everything
from the `md` request, not from the old item (cases md/remove-value-x,
md/remove-value-x-takes-F-T-E):

| | After `md key x` | After `md key x F7 T30 E4444` |
|---|---|---|
| Value | empty | empty |
| Client flags | **0** | 7 |
| TTL | **unlimited** | 30 |
| CAS | unchanged | 4444 |

`x I` leaves a stale tombstone: `mg key v f` → `VA 0 f0 X W` (case
md/remove-value-x-with-I). `x` on a missing item is `NF`.

---

## Meta Arithmetic (ma)

```
ma <key> <flag>*\r\n
```

| Code | When |
|------|------|
| `HD` | Applied (no `v`) |
| `VA <n>` | Applied, the new value follows |
| `NF` | Missing, no `N` |
| `NS` | Auto-create failed |
| `EX` | `C` does not match |

### Flags

| Flag | Meaning |
|------|---------|
| `D<uint64>` | Delta, default 1; max 18446744073709551615 (case ma/delta-max-uint64) |
| `M<mode>` | `I` or `+`: increment (default); `D` or `-`: decrement |
| `N<ttl>` | Create on miss with this TTL |
| `J<uint64>` | Value of the created item, default 0 |
| `T<ttl>` | Update the TTL |
| `C<cas>` | Only if the CAS matches |
| `E<cas>` | CAS of the updated or created item |
| `v` | Return the new value |
| `t`, `c`, `k`, `O` | Return TTL, CAS, key, opaque |
| `q` | Hide `HD` **and `VA`**; `NF` and `EX` are returned (case ma/quiet-q) |
| `b` | The key is base64 |

`f`, `s`, `h`, `l` are accepted and return nothing (case ma/return-flags).

### Arithmetic

- Values are unsigned 64-bit decimal strings.
- Increment wraps: `18446744073709551615` + 1 = `0`, `...610` + 10 = `4` (case ma/overflow-wraps).
- Decrement stops at 0 (case ma/decrement).
- Leading zeros and leading spaces parse: `007` + 1 = `8`, ` 7` + 1 = `8` (case ma/leading-zeros-and-spaces).
- `CLIENT_ERROR cannot increment or decrement non-numeric value` for: letters,
  `-5`, an empty value, all spaces, a number above uint64 (cases
  ma/non-numeric-value, ma/value-above-uint64). The connection stays open.
- An increment that adds a digit stores the longer value (`99` → `100`, `s3`).
- **A decrement that drops a digit keeps the stored length and pads with
  spaces**: `100` - 1 answers `VA 2\r\n99`, but `mg` reads `VA 3\r\n99 `
  (case ma/decrement-pads-stored-value). The padded value still parses for the
  next `ma`. The text `decr` does the same.

### Auto-create (`N`, `J`)

On a miss, `N` creates the item with `J` (default 0) and returns it. The delta
and the mode are not applied to the created value (case ma/autovivify-N):

```
ma k v N60 t           → VA 1 t60\r\n0
ma k v N60             → VA 1\r\n1
ma j v N60 J100 D5     → VA 3\r\n100
ma j v N60 J100 D5     → VA 3\r\n105
ma d v N60 J100 MD     → VA 3\r\n100
```

`J` without `N` does nothing: a miss is `NF` (case ma/J-without-N).
`E` also sets the CAS of a created item (case ma/explicit-cas-E).

### CAS

`C` must match; the operation then gives the item a new CAS (case ma/cas-C).

### Errors

`ma` reports every flag parsing error with one message,
`CLIENT_ERROR invalid or duplicate flag`: a duplicate, an unknown letter, a bad
`D` or `J`, a key over 250 bytes. Exceptions: an invalid mode is
`CLIENT_ERROR invalid mode for ma M token`, and a non-alphanumeric flag
character is `CLIENT_ERROR bad command line format` (case ma/invalid-tokens).

---

## Meta Debug (me)

```
me <key> [b]\r\n
→ ME <key> exp=<ttl> la=<seconds> cas=<cas> fetch=<yes|no> cls=<slab class> size=<bytes>\r\n
→ EN\r\n              (miss)
```

- `exp` is the remaining TTL, `-1` for unlimited; `la` the seconds since last
  access; `size` the total item size, header included (case me/hit, me/unlimited).
- `me` does not count as a fetch, and does not bump the item.
- A binary key is printed in base64.
- **Since 1.6.40, `me <key> b` ignores the `b`** and looks up the encoded string:
  `EN`. `b` works only when another token follows it: `me <key> b x`
  (case me/base64).

---

## Meta No-Op (mn)

```
mn\r\n → MN\r\n
```

Extra tokens are ignored: `mn foo v O1` → `MN` (case mn/noop). `mn` makes the
server flush its pending responses, which is why it ends a pipeline.

---

## Keys and Opaque Tokens

### Keys

- **Length**: 1-250 bytes on the wire. Longer is `CLIENT_ERROR bad command line format`
  (`ma`: `invalid or duplicate flag`); the connection stays open, and an `ms`
  payload is discarded (case keys/too-long).
- **Missing**: `mg\r\n` is `CLIENT_ERROR bad command line format` (case keys/missing).
- **Characters**: the protocol forbids whitespace and control characters. The
  server does not check: keys with `\x01`, `\t`, `\v`, `\f`, `\x7f` and (1.6.40+)
  NUL are stored and found (case keys/control-characters-accepted), as are
  non-ASCII bytes (case keys/non-ascii-accepted), and a CR that is not directly
  before the LF is part of the key (case keys/bare-cr-is-part-of-key). A client
  must not rely on this: a proxy may not be as lenient.

### Base64 Keys (`b`)

- The key token is padded standard base64; it is decoded before the lookup.
  Unpadded or invalid base64 is `CLIENT_ERROR error decoding key` (case base64/invalid).
- The 250-byte limit applies to the encoded token, before decoding: the longest
  valid token is 248 bytes, 186 decoded bytes (case base64/length-limit-is-on-encoded-key).
- The decoded bytes are the item key: binary keys share the namespace of ASCII
  keys. `ms aGVsbG8= 1 b` stores the item `hello`, which `mg hello` and the text
  `get hello` find (cases base64/shares-the-ascii-namespace, text/get-binary-key).
- The item remembers it was stored with `b`: `k` returns the key in base64,
  followed by a `b` flag, even to an ASCII request:
  `mg hello k` → `HD kaGVsbG8= b`.
- A decoded key may contain spaces and CRLF (case base64/decoded-key-may-contain-spaces).

### Opaque Tokens

The limit is 32 bytes **including the `O`**: the opaque itself is at most 31
bytes. `O` + 32 bytes is `CLIENT_ERROR opaque token too long`, on a hit, a miss,
and for every command; the rejected `ms` stores nothing and the rejected `md`
deletes nothing (case opaque/max-length).

---

## Quiet Mode

`q` hides the nominal response, which is not the same for every command:

| Command | Hidden | Still returned |
|---------|--------|----------------|
| `mg` | `EN` | `HD`, `VA` (every hit, including a vivified stub) |
| `ms` | `HD` | `NS`, `EX`, `NF` |
| `md` | `HD` | `NF`, `EX` |
| `ma` | `HD`, **`VA`** | `NF`, `EX` |

Errors are never hidden (case errors/quiet-does-not-hide-errors). End a quiet
batch with `mn` to know it was processed.

---

## Stale-While-Revalidate and the Win Token

The win token is a per-item flag. A request that receives `W` sets it; while
it is set, every `mg` of the item gets `Z`.

| Event | Effect |
|-------|--------|
| `mg` with `N` on a miss | Stub created, `W` |
| `mg` with `R` below the remaining TTL, token not set | `W` |
| First `mg` of a stale item, token not set | `X W` |
| Any `mg` while the token is set | `Z` (and `X` if stale) |
| `ms` set, with or without `C` | Token and stale mark cleared (cases md/recache-after-invalidate, md/recache-after-invalidate-plain-set, mg/vivify-N) |
| `md I` | Stale, token cleared: the next `mg` wins again (case md/invalidate-I-twice) |
| Item expires or is deleted | Gone; the next `N` creates a new stub and wins (case mg/vivify-N-stub-expires) |

There is no timeout on the token other than the item's TTL: use `T` on the
invalidation or `N` to bound it.

The text protocol does not see any of this: `get` returns a stale item like any
other, and does not consume the token (case text/get-stale-item).

```
ms key 3 → old
md key I T30          → HD
mg key c v            → VA 3 c… X W\r\nold     (this client recaches)
mg key v              → VA 3 Z X\r\nold        (others serve stale)
ms key 3 C<cas> → new → HD
mg key v              → VA 3\r\nnew
```

---

## Errors and Connection State

| Request | Response | Connection |
|---------|----------|------------|
| Unknown command, `MG`, `xx` | `ERROR` | Open |
| Empty line | `CLIENT_ERROR bad command line format` | Open |
| Line of spaces | `ERROR` | Open |
| Duplicate flag (`v v`, `O1 O2`, `T30 T60`) | `CLIENT_ERROR duplicate flag` (`ma`: `invalid or duplicate flag`) | Open |
| Unknown flag letter or digit (`a`, `S5`, `1`) | `CLIENT_ERROR invalid flag` | Open |
| Non-alphanumeric flag (`@`, `\x7f`, `\xc3`) | `CLIENT_ERROR bad command line format` | Open |
| Bad numeric token for `T`, `N`, `R`, `C`, `E` (`T`, `Tabc`, `T1x`, `E-1`) | `CLIENT_ERROR bad token in command line format` | Open |
| Bad `F` (`F-1`, `F4294967296`) | `CLIENT_ERROR bad command line format` | Open |
| More than 20 tokens (command + key + 18 flags) | `CLIENT_ERROR options flags are too long` | Open |
| Key over 250 bytes | `CLIENT_ERROR bad command line format` | Open |
| Opaque over 31 bytes | `CLIENT_ERROR opaque token too long` | Open |
| `ms` errors | see [Payload Errors](#payload-errors) | |
| Over 2048 bytes without a newline | none | **Closed** (case errors/line-too-long-closes) |
| An HTTP request line | none | **Closed** (case errors/http-request-closes) |
| `quit` | none | Closed |

(cases in experiments/06_errors.go)

Only the duplicate check is per flag character: it looks at the first character
of each token, so `T30 T60` is a duplicate.

In a pipeline, an error takes the place of the response to the faulty request,
and the following requests are processed (case errors/error-mid-pipeline).

**Client policy.** Apart from the cases marked closed, the server keeps the
connection open after a `CLIENT_ERROR`. That does not make it safe to reuse: after
a data block mismatch the server parses payload bytes as commands, and a client
cannot always tell which `CLIENT_ERROR` it got into. Closing the connection on
`CLIENT_ERROR` remains the safe policy, and rejecting invalid requests before
they reach the wire is better still.

---

## Pipelining

Requests can be sent without waiting; responses come back in request order
(case pipeline/responses-in-order):

```
ms k1 2 O1 → v1
ms k2 2 O2 → v2
mg k1 v O3
mg miss v O4
mg k2 v O5
md k1 O6
ma k2 O7
mn
```
```
HD O1
HD O2
VA 2 O3\r\nv1
EN O4
VA 2 O5\r\nv2
HD O6
CLIENT_ERROR cannot increment or decrement non-numeric value
MN
```

- Quiet batch: `mg k-0 v k q` … `mg k-3 v k q`, `mn` → only the hits, then `MN`
  (case pipeline/quiet-batch). 2000 quiet misses in one 79KB write, then `mn`,
  return only `MN` (case pipeline/large-quiet-batch).
- A command line and a data block may arrive in any number of pieces
  (cases pipeline/split-payload, pipeline/split-command-line).
- `O` matches responses to requests without the cost of `k`; a miss reflects it
  (`EN O4`), so a pipeline of `mg` with `O` can be matched without `mn`.

---

## Mixed Protocol Compatibility

Text and meta commands share the items and the connection (experiments/08_text.go):

| Text | Meta view |
|------|-----------|
| `set key 42 0 5` | `mg key v f t` → `VA 5 f42 t-1` |
| `get key` after `ms key 5 F7` | `VALUE key 7 5` |
| `gets key` | the same CAS as `mg key c` |
| `cas key 0 0 1 <mg c value>` | `STORED`; again → `EXISTS` |
| `incr`/`decr`/`touch`/`gat`/`delete` | work on meta-stored items; `decr` pads like `ma` |
| `get` of a stale item | the value, no stale mark, the win token untouched |
| `get` of a binary key | found by its decoded bytes |

`flush_all` → `OK`; `flush_all noreply` → nothing; `flush_all 2` empties the cache
two seconds later (cases text/flush-all, text/flush-all-delayed). `quit` closes
the connection.

---

## Protocol Limits

| Item | Limit | Over the limit |
|------|-------|----------------|
| Key | 250 bytes on the wire (base64: 248 encoded, 186 decoded) | `CLIENT_ERROR bad command line format` |
| Opaque | 31 bytes (32 with the `O`) | `CLIENT_ERROR opaque token too long` |
| Tokens per request | 20, command and key included (18 flags); 19 before 1.6.40 | `CLIENT_ERROR options flags are too long` |
| Line without newline | 2048 bytes | connection closed |
| Value | 1MB item, header and key included (`-I` to change) | `SERVER_ERROR object too large for cache` |
| Client flags | uint32 | `CLIENT_ERROR bad command line format` (1.6.45+) |
| CAS | uint64 | `CLIENT_ERROR bad token in command line format` |
| Delta, initial value | uint64 | `CLIENT_ERROR invalid or duplicate flag` |
| TTL | ≤ 2592000 relative, above is an absolute unix time, negative is expired | |

---

## Version Differences

Every case passes on 1.6.46 and 1.6.47. Running the suite against older
releases (`./experiments/run_all.sh <version>`) gives these differences, by the
release that introduced the current behaviour. 1.6.40 replaced the ASCII
request parser with the one shared with the proxy.

| Since | Change | Before |
|-------|--------|--------|
| 1.6.40 | `mg` with `C` and `v`: conditional fetch | `C` ignored, value always sent |
| 1.6.40 | `ms` payload discarded after a key-length error | Payload parsed as commands (`ERROR`) |
| 1.6.40 | 18 flags per request | 17 |
| 1.6.40 | `ms` mode: first character read (`MSet` = `MS`) | `CLIENT_ERROR incorrect length for M token` |
| 1.6.40 | Missing key (`mg`) and empty line: `CLIENT_ERROR bad command line format` | `ERROR` |
| 1.6.40 | Non-alphanumeric flag: `CLIENT_ERROR bad command line format` | `invalid flag`; bytes ≥ 0x7f: `duplicate flag` |
| 1.6.40 | Duplicate flag on `md`: `duplicate flag` | `invalid or duplicate flag` |
| 1.6.40 | Key over 250 bytes on `ma`: `invalid or duplicate flag` | `bad command line format` |
| 1.6.40 | NUL in a key accepted | Rejected: `CLIENT_ERROR bad command line format` for `ms`, `ERROR` for `mg` |
| 1.6.40 | Bytes after a `bad data chunk` parsed as a command (an empty line: `CLIENT_ERROR`) | Same, `ERROR` |
| 1.6.40 | **Regression**: `me <key> b` ignores `b` | Decoded |
| 1.6.40 | **Regression**: `mn\n` (bare LF) rejected | `MN` |
| 1.6.41 | Line of spaces: `ERROR` | 1.6.40 only: `SERVER_ERROR: shutdown not enabled` |
| 1.6.45 | `F` above uint32: `CLIENT_ERROR bad command line format` | Accepted |
| 1.6.46 | Invalid `ms` `<datalen>`: connection closed | Open, payload parsed as commands |

---

## References

- [Protocol documentation](https://github.com/memcached/memcached/blob/master/doc/protocol.txt)
- [Meta commands wiki](https://github.com/memcached/memcached/wiki/MetaCommands)
- memcached source, 1.6.47: `proto_parser.c` (meta flag parsing and commands), `proto_text.c`
