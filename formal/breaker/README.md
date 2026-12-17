# breaker: who gets blamed, and does the breaker open and close

`Breaker.tla` asks: is every failure blamed on the right party, and does the
breaker always open on a dead server and close after it recovers? Its header
names the Go functions it models, its abstractions and its fairness
assumptions.

## Fixes the model assumes

The model's real configs (`Mutant = {}`) check the code with two fixes. Both
are open pull requests at the time of writing:

| Fix | PR | Behaviour before it, kept as a mutant |
|-----|----|---------------------------------------|
| A dial cut short by `DialTimeout` (or the Dialer's own timeout) while the caller still waits becomes `os.ErrDeadlineExceeded` and counts as a failure. A caller whose own deadline fires first still gets its context error, excluded, and the dial's result never reaches the breaker. | #202 | `dial_timeout_excluded` |
| The outcome is recorded once the reply is read and validated; the `ResponseFunc` then runs outside the breaker. A callback that panics or calls `runtime.Goexit` leaves a success and cannot hold a half-open slot. | #205 | `panic_counted`, `goexit_lost` |

The code before both is `Mutant = {"dial_timeout_excluded", "panic_counted", "goexit_lost"}`.

## Dependencies, as the model abstracts them

Read at the versions in `go.mod`:

- gobreaker v2.4.0 (`gobreaker.go`, `counter.go`). `beforeRequest` rejects in
  open, and in half-open once `Requests - TotalExclusions` reaches
  `MaxRequests`: an excluded probe gives its slot back. `afterRequest` ignores
  a result from an older generation; every state change starts a new one.
  `Execute` recovers a panic and reports it as a failure; on `runtime.Goexit`
  `recover` returns nil and `afterRequest` never runs. In the closed state the
  rolling window drops a result whose bucket has aged out. Half-open counts
  never age.
- puddle v2.2.4 (`pool.go`, `context.go`). `initResourceValue` runs the
  constructor under a context that takes values from the caller's context but
  cancellation (and deadline) from the pool's. `Acquire` returns the caller's
  context error as soon as it is done; the dial goes on, and its result is
  released into the pool or dropped. When both are ready, `select` picks
  either.
- Go 1.26 `net`: a dial whose context expires returns `errTimeout`, whose `Is`
  matches `context.DeadlineExceeded`. A socket deadline returns
  `os.ErrDeadlineExceeded`, which does not.

## Properties

- `C1`: a timeout caused by the caller's deadline is never counted.
- `C2`: a timeout caused by `OperationTimeout` or `DialTimeout` while the caller
  still waits is counted as a failure.
- `C3` (liveness): if the server stays hung or blackholed and the window stops
  ageing, the server is shed again and again. With the code, that needs a
  caller whose budget is looser than `OperationTimeout`: the configs have one.
- `C4`: half-open never has more than `HalfOpenMaxRequests` probes unfinished
  or counted.
- `C5` (liveness): if the server stays up (healthy or slow), the breaker closes
  for good.
- `C6`: a `ResponseFunc` that panics or exits is never counted against the
  server.
- `D1`: a failure is counted only for an operation that found the
  server down.
- `NoSaturation`: the counters stay below their bound.

"Shed" means every operation fails fast with `ErrBreakerOpen`: the breaker is
open, the #142 marker is set, or half-open has lost its only slot.

## What it found before the fixes

Each was reproduced on `main` before #202 and #205 with a throwaway Go test
(not committed):

- `C2`, `C3`: a blackholed server never opens the breaker. Every dial ends on
  `DialTimeout`, matches `context.DeadlineExceeded`, and is excluded, even for
  callers without a deadline: 10 dial timeouts left it closed with 0 failures.
  With #202 applied, the same test opens it.
- `C6`: a panicking `ResponseFunc` counts as a failure: three of them opened
  the breaker on a healthy server.
- `C5`: a `ResponseFunc` that calls `runtime.Goexit` during the half-open probe
  never returns its slot: every later operation gets `ErrBreakerOpen` on a
  healthy server, for good. Panics also break `C5`: they reopen the breaker on
  a healthy server again and again.

`C1` and `C4` held.

## Mutants

| Mutant | Expected |
|--------|----------|
| `dial_timeout_excluded` | `C2` |
| `blackholed_never_opens` (`dial_timeout_excluded`, checking `C3` only) | liveness |
| `panic_counted` | `C6` |
| `goexit_lost` | liveness (`C5`) |
| `excluded_as_success` | `C1` |
| `stale_accepted` | `C4`: a probe from before the trip reports an exclusion in half-open and frees a slot it never held |
| `admit_by_requests` | liveness (`C5`): an excluded probe keeps its slot, so half-open wedges |

Half-open, open, a result from an older generation or an aged window, and the
half-open to closed transition were each asserted unreachable once; TLC found
every one.

## Hung servers with tight budgets: a design comparison

If every caller's budget is at or below `OperationTimeout`, a hung server's
timeouts are all the caller's and the breaker never opens (documented in
`BreakerConfig`). With #202 the same holds for a blackholed server when every
budget is below `DialTimeout`. `designs/` holds the configs that compare three
ways to close the gap; they are not run by `tlc.sh`. From `formal/breaker`:

    java -cp ~/.cache/tla2tools/1.7.4/tla2tools.jar tlc2.TLC -config designs/marker-tight.cfg Breaker.tla

`*-tight.cfg` has one equal-budget and one tight-budget goroutine; `*-mixed.cfg`
swaps the equal one for a loose one. The server may be healthy, slow (answers
within `OperationTimeout`, after a tight budget), refusing, blackholed or hung.

- `bursts` (#138): the maintenance pass sends a probe through the breaker; if
  it times out, `TripMinRequests` more (here one after the other).
- `marker` (#142): the maintenance pass probes outside the breaker; three
  timeouts in a row set a marker that rejects every operation, any answer
  clears it.
- `silence`: no probes. A caller-deadline timeout counts as a failure once the
  server has left a request unanswered for an operator-set duration longer
  than `OperationTimeout`.

| Tight budgets | none | bursts | marker | silence |
|---|---|---|---|---|
| Dead server shed (`C3`) | no | partly, see below | yes | yes |
| Healthy or slow server blamed (`D1`) | no | no | no | **yes**: a slow server |
| Recovers (`C5`) | yes | yes | yes | **no** for a slow server |
| Distinct states | 7,240 | 454,990 | 43,440 | 23,095 |

With a loose caller (`*-mixed.cfg`) every design sheds a dead server, and
`silence` still blames a slow one.

`bursts` does open the breaker, but under steady tight-budget traffic it can
then stay parked in half-open: a live operation takes the probe slot, its
caller deadline is excluded and returns the slot, the next one takes it, and
the maintenance probe finds the slot taken (`ErrTooManyRequests`, not a
timeout) and does nothing. The model shows this can last forever, not that it
always happens: a probe that finds the slot free reopens the breaker. While
parked, the breaker never closes, but one operation at a time pays its full
budget.

"Blamed" for `silence` means a server that answers within
`OperationTimeout` but slower than every caller's budget, with the silence
threshold (modelled as longer than `OperationTimeout`) passing while no
answer can arrive: those callers abandon their connections before the reply,
so nothing is heard back and their timeouts count. By the breaker's
definition that server is healthy, so `D1` and `C5` fail. But every operation
on it fails anyway, and some operators would want it shed: whether to count
it is a policy question, not only a defect.

Machinery: `marker` adds a flag, a counter and one probe loop, outside the
breaker (#142: +150/−15 lines outside tests). `bursts` routes probes through
the breaker's admission and counts, with a burst size tied to
`TripMinRequests` (#138: +194/−43). `silence` needs a per-server clock touched
by every operation and a new setting, and its model needs a timing rule
(`Tick`) with no direct Go counterpart.

The model favours `marker`. Its costs, not modelled since the model has no
clock:

- Detection waits for the maintenance pass. With the default
  `MaintenanceInterval` (30s), a hung server goes unnoticed for up to 30s
  plus three probe timeouts, and every operation sent to it pays its full
  budget until then.
- Recovery also waits for the next pass.
- There are two shedding mechanisms to observe.

A possible refinement: start the probes as soon as several caller-deadline
timeouts pile up on a server, instead of waiting for the pass.

## Left out

Pooled connections (a pooled connection to a blackholed server behaves as
hung), `MaxConnsPerServer` waits, batches and stats (same `Execute` wrapper),
invalid requests and cancellations (excluded like a caller deadline),
connection resets on a live server, partial window ageing (one bucket at a
time), `OnStateChange`, metrics, and the idle-connection scan in #138 (it only
skips the probe when an idle ping was answered).

## Bounds

Three goroutines (loose, equal with a callback that may panic, tight with one
that may `Goexit`), `TripMinRequests = 2`, `TripFailureRatio = 3/5`, four
server modes, successes saturating at 2. `HalfOpenMaxRequests = 1`: 141,732
distinct states; `= 2` (`Breaker.half2.cfg`): 164,036. About 20 s each; the
whole directory, mutants included, about a minute.
