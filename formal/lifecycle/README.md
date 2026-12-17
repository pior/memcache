# lifecycle: pools, reaping, maintenance and Close

`Lifecycle.tla` asks whether lazy pool creation, the reaping of departed
servers, the maintenance pass and `Close` can leak a connection or a pool,
hang, or let an operation issued after `Close` see anything but
`ErrClientClosed`. Its header names the Go functions it models and the puddle
behaviour it relies on.

## puddle, as the model abstracts it

Read in `jackc/puddle/v2` v2.2.4 (`pool.go`), the version in `go.mod`. From
v2.2.2 it changes only `TryAcquire` and `CreateResource`, which the client
does not call, and `acquireSemAll`, whose new panic on zero `AcquireAllIdle`
never reaches (it returns first when nothing is idle):

- `Acquire` waits on a semaphore held by checked-out and constructing
  connections, with the caller's context. `Close` does not wake it: it wakes
  when a holder releases, then sees the pool closed (`ErrClosedPool`). A dial in
  progress is cancelled by `Close` (`baseAcquireCtx`).
- `Close` marks the pool closed, destroys the idle connections, and waits
  (`destructWG`) until every connection it created is destroyed. A connection
  released into a closed pool is destroyed.
- `AcquireAllIdle` takes idle connections only, and nothing from a closed pool.

## Properties

- `NoLeak` (B1): once `Close` has returned, every pool ever created is closed
  and holds no connection.
- `NoOrphanPool` (B2): a pool removed from the map is closed, or is being
  closed by the pass that removed it.
- `ClosedMeansClosed` (B3): an operation issued after `Close` returned fails
  with `ErrClientClosed`.
- `Capacity` (B5): at most `MaxConnsPerServer` connections per pool.
- `Grace2` (B6): a server is reaped only after two consecutive reaping passes
  without it.
- `CloseReturns` (B4, liveness): `Close` returns, under weak fairness.

## What it found

Before the model was written, reading the code for it showed that `B3` failed:
the client routed before checking whether it was closed, so after `Close` an
empty server list answered `ErrNoServers`. The `serverpools` model this one
replaces did not see it because it did not model routing. The fix (an atomic
flag checked first by every entry point) is modelled; the `route_first` mutant
restores the old order.

`Close` must not be called from a `ResponseFunc`: it waits for every
checked-out connection, including the one the callback holds. The model does
not include nested calls; the `Close` doc says so.

An operation that takes a pool just before the reaper or `Close` closes it gets
`ErrPoolClosed`. The model allows it: it is inherent to closing a pool that an
operation already holds.

## The serverpools model it replaces

`serverpools` modelled `getOrCreate` and `closeAll` alone. Its two mutants:

- `no_recheck` (the slow path skips the closed check under the write lock)
  moved here and is caught by `NoLeak`: the pool it creates is never closed.
  Go tests cannot reach it: the window is between the read lock and the write
  lock.
- `exists_before_closed` (the fast path hands out a pool from the map before
  checking closed) breaks no property here: the entry check answers every
  operation issued after `Close`, and one that overlaps `Close` may get
  `ErrPoolClosed` anyway. It only changes which error such an operation gets.
  `TestServerPools_AfterCloseAll` keeps that order.

## Bounds

Two addresses, two operation goroutines of one operation each, one connection
per pool, two maintenance passes, one server-list change: 1,832,700 distinct
states. Two operations per goroutine and two list changes give 18,068,818
states and catch the same mutants, in 17 minutes. A finished operation resets
its local variables, which cuts the state space by about three.
