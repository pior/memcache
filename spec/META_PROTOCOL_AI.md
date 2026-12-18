# Memcached Meta Protocol - AI Reference

Verified against memcached 1.6.47 (see `experiments/`). Full detail and evidence: `META_PROTOCOL_SPEC.md`.

**Request:** `<cm> <key> [datalen] <flag>*\r\n[data\r\n]` | **Response:** `<RC> [size] <flag>*\r\n[data\r\n]`

## Commands

| Cmd | Purpose | Example |
|-----|---------|---------|
| `mg` | Get | `mg k v c\r\n` |
| `ms` | Set | `ms k 5 T60\r\nhello\r\n` |
| `md` | Delete | `md k I T30\r\n` |
| `ma` | Arithmetic | `ma k v D5\r\n` |
| `me` | Debug | `me k\r\n` |
| `mn` | No-op | `mn\r\n` |

Commands are case-sensitive. Tokens are separated by runs of spaces. Send `\r\n` (bare `\n` fails for `mn` and data blocks).

## Response Codes

| Code | When |
|------|------|
| `HD` | Success, no value |
| `VA <n>` | Success, `<n>`-byte data block follows |
| `EN` | `mg`/`me` miss (reflects `O`, `k`) |
| `NF` | `md`/`ma` miss; `ms` with `C` on a missing item |
| `NS` | `ms` add on hit; replace/append/prepend on miss |
| `EX` | CAS mismatch |
| `MN` | `mn` reply |
| `ME` | `me` reply |

Errors: `ERROR`, `CLIENT_ERROR <msg>`, `SERVER_ERROR <msg>`.

## Token Order

Response flags follow request token order, then `Z`, `X`, `W`. Item-changing flags (`T`, `N`) apply at their position: `mg k t T30` → old TTL, `mg k T30 t` → new.

## mg Flags

| Flag | Effect |
|------|--------|
| `v` | Value (`VA`) |
| `k` | `k<key>` (+ ` b` for binary keys, as base64) |
| `c` / `f` / `s` | CAS / client flags / size |
| `t` | Remaining TTL, `-1` unlimited |
| `h` | Fetched before this request: `0`/`1` |
| `l` | Seconds since last access, before this request; refreshed at most every 60s |
| `O<tok>` | Reflect (≤31 bytes) |
| `q` | Hide `EN` only; `HD`/`VA` hits still sent |
| `u` | No LRU bump, no fetched mark, no access-time update |
| `b` | Base64 key |
| `T<ttl>` | Touch; `T0` = unlimited |
| `N<ttl>` | Miss: create empty stub with TTL, return `W` |
| `R<ttl>` | `W` if item has a TTL below `<ttl>` and no token sent |
| `E<cas>` | CAS of the `N` stub |
| `C<cas>` | With `v`: `HD` (no value) if CAS matches, else `VA` (1.6.40+) |

## ms Flags

| Flag | Effect |
|------|--------|
| `F<u32>` | Client flags; omitted = 0 |
| `T<ttl>` | TTL; omitted/`T0` = unlimited; negative = expired; >2592000 = unix time |
| `MS`/`ME`/`MR`/`MA`/`MP` | set / add / replace / append / prepend (case-sensitive, first char only) |
| `N<ttl>` | Append/prepend: create on miss with this TTL |
| `C<cas>` | CAS: match `HD`, mismatch `EX`, missing `NF`; `C0` never matches |
| `E<cas>` | New CAS; `E0` = server assigns |
| `I` | With `C` older than item: store and mark stale |
| `c` / `k` / `s` / `O` | Return CAS / key / new size / opaque |
| `q` | Hide `HD` only |
| `b` | Base64 key |

Append/prepend keep the item's flags and TTL. `ms` without `F`/`T` resets flags to 0 and TTL to unlimited.

## md Flags

| Flag | Effect |
|------|--------|
| `C<cas>` | Only on match (`EX` otherwise) |
| `I` | Keep item, new CAS, stale: next `mg` gets `X W`, then `Z X`. Again: re-arms `W` |
| `T<ttl>` | With `I` or `x` only |
| `x` | Replace by empty item: flags **0**, TTL **unlimited**, CAS kept — unless `F`/`T`/`E` given |
| `E<cas>` | CAS for `I`/`x` |
| `k` / `O` | Reflected, also on `NF` |
| `q` | Hide `HD` only |

## ma Flags

| Flag | Effect |
|------|--------|
| `D<u64>` | Delta, default 1 |
| `MI`/`M+`, `MD`/`M-` | Increment (default), decrement |
| `N<ttl>` | Create on miss with `J` (default 0); delta not applied on create |
| `J<u64>` | Initial value; ignored without `N` |
| `T<ttl>` | Update TTL |
| `C<cas>` / `E<cas>` | CAS check / new CAS |
| `v` / `t` / `c` / `k` / `O` | Return value / TTL / CAS / key / opaque |
| `q` | Hide `HD` **and `VA`** |

Increment wraps at 2^64; decrement floors at 0. Decrement that shortens the number stores it space-padded (`100`-1 → stored `99 `, returned `99`). Non-numeric, negative, empty, >uint64 → `CLIENT_ERROR cannot increment or decrement non-numeric value`.

## Win Token

| Event | Next `mg` |
|-------|-----------|
| `mg N` miss | that request: `W`; later: `Z` |
| `mg R` below TTL | that request: `W`; later: `Z` |
| `md I` | first: `X W`; later: `Z X` |
| `ms` (set) | cleared |
| Item expires | gone; `N` wins again |

No separate timeout: bound it with `T` on `md I` or `N`'s TTL. Text `get` ignores stale state and the token.

## Errors (connection stays open unless noted)

| Input | Response |
|-------|----------|
| Unknown command | `ERROR` |
| Empty line / missing key | `CLIENT_ERROR bad command line format` |
| Duplicate flag (first char of token) | `CLIENT_ERROR duplicate flag` (`ma`: `invalid or duplicate flag`) |
| Unknown letter/digit flag | `CLIENT_ERROR invalid flag` (`ma`: `invalid or duplicate flag`) |
| Non-alphanumeric flag | `CLIENT_ERROR bad command line format` |
| Bad `T`/`N`/`R`/`C`/`E` token | `CLIENT_ERROR bad token in command line format` |
| Bad `F` | `CLIENT_ERROR bad command line format` |
| > 18 flags | `CLIENT_ERROR options flags are too long` |
| Key > 250 bytes | `CLIENT_ERROR bad command line format` (`ma`: `invalid or duplicate flag`) |
| Opaque > 31 bytes | `CLIENT_ERROR opaque token too long` |
| `ms` bad flag/key | error, payload discarded |
| `ms` bad datalen | `CLIENT_ERROR bad command line format`, **closed** (1.6.46+) |
| `ms` data too long / not CRLF | `CLIENT_ERROR bad data chunk`; extra bytes parsed as commands |
| `ms` data too short | waits; next command consumed as data |
| `ms` too large | `SERVER_ERROR object too large for cache`; old item deleted |
| > 2048 bytes without newline | **closed**, no response |

`q` never hides errors. Errors keep their place in a pipeline. Client policy: close on `CLIENT_ERROR`, validate before sending.

## Keys

- 1-250 bytes on the wire; base64 limit applies to the encoded form (≤248 → 186 bytes decoded).
- Server accepts control chars, NUL, non-ASCII; the protocol forbids control chars — clients must reject them.
- `b` keys share the ASCII namespace (`ms aGVsbG8= 1 b` = item `hello`); such items return `k` in base64 even to ASCII requests.
- Invalid/unpadded base64: `CLIENT_ERROR error decoding key`.

## me

`ME <key> exp=<ttl|-1> la=<s> cas=<n> fetch=<yes|no> cls=<id> size=<bytes>`, miss `EN`. Not a fetch. Since 1.6.40 `me <key> b` ignores `b` unless another token follows (`me <key> b x`).

## Limits

| Item | Limit |
|------|-------|
| Key | 250 bytes |
| Opaque | 31 bytes (32 with `O`) |
| Tokens | 20 incl. command and key |
| Line without `\n` | 2048 bytes, then closed |
| Item | 1MB incl. header and key |
| Flags / CAS / delta | u32 / u64 / u64 |
