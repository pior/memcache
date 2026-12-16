----------------------------- MODULE Lifecycle -----------------------------
(***************************************************************************)
(* Pool and client lifecycle.                                              *)
(*                                                                         *)
(* Do lazy pool creation, reaping of departed servers, the maintenance     *)
(* pass and Close ever leak a connection or a pool, hang, or let an        *)
(* operation issued after Close see anything but ErrClientClosed?          *)
(*                                                                         *)
(* Models:                                                                 *)
(*   Client.Execute (entry check, routing, getPoolForServer);              *)
(*   serverPools.getOrCreate / reapDeparted / closeAll / isClosed;         *)
(*   Client.Close, maintenanceLoop, runMaintenancePass,                    *)
(*   reapDepartedPools (an empty server list skips reaping), closePools;   *)
(*   ServerPool.acquireHealthy (a dead connection is destroyed and another *)
(*   acquired, at most MaxConnsPerServer + 1 attempts),                    *)
(*   execRequestDirect (release, or destroy on a closing error),           *)
(*   checkIdleConnections (idle connections may be destroyed).             *)
(* puddle v2.2.2 is abstracted per pool as closed / idle / out / total,    *)
(* from its source:                                                        *)
(*   - Acquire waits on a semaphore until a slot frees, and only then sees *)
(*     that the pool closed (ErrClosedPool);                               *)
(*   - Close destroys the idle connections and waits until every checked- *)
(*     out one is returned, which destroys it;                             *)
(*   - AcquireAllIdle takes idle connections only.                         *)
(* The I/O of an operation is not modelled (see ConnSync): it ends with a *)
(* release, or a destroy.                                                  *)
(*                                                                         *)
(* Mutant is a set of seeded bugs ({} for the real code); each             *)
(* Lifecycle.mutant-*.cfg must be caught:                                  *)
(*   "route_first"         routing before the closed check (before the fix *)
(*                         that made an empty list answer ErrClientClosed) *)
(*   "reap_after_one"      reapAfterMissedPasses = 1                       *)
(*   "no_wait_maintenance" Close does not wait for the maintenance loop    *)
(*   "leak_on_panic"       a panicking ResponseFunc leaks the slot         *)
(*   "reap_without_close"  reaped pools are forgotten but not closed       *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Addrs,          \* server addresses
    OpProcs,        \* concurrent operation goroutines
    NOps,           \* operations per goroutine
    MaxConns,       \* MaxConnsPerServer
    MaxPasses,      \* maintenance passes
    MaxDiscovery,   \* server-list changes
    Mutant          \* a set of seeded bugs, see above

MutantNames == {"route_first", "reap_after_one", "no_wait_maintenance",
                "leak_on_panic", "reap_without_close"}
ASSUME Mutant \subseteq MutantNames

Seeded(m) == m \in Mutant

\* reapAfterMissedPasses
Grace == IF Seeded("reap_after_one") THEN 1 ELSE 2

NoPool == 0

NewPool(a) == [addr |-> a, closed |-> FALSE, idle |-> 0, out |-> 0, total |-> 0]

\* puddle Acquire once a slot is free: an idle connection, or a new one.
Take(r) ==
    IF r.idle > 0 THEN [r EXCEPT !.idle = @ - 1, !.out = @ + 1]
                  ELSE [r EXCEPT !.total = @ + 1, !.out = @ + 1]

\* Release, or Destroy; a connection released into a closed pool is destroyed.
Give(r, destroy) ==
    IF r.closed \/ destroy THEN [r EXCEPT !.out = @ - 1, !.total = @ - 1]
                           ELSE [r EXCEPT !.out = @ - 1, !.idle = @ + 1]

\* puddle Close, before it waits: reject acquires, destroy the idle ones.
Shut(r) == [r EXCEPT !.closed = TRUE, !.total = @ - r.idle, !.idle = 0]

\* checkIdleConnections destroying every idle connection.
DropIdle(r) == [r EXCEPT !.total = @ - r.idle, !.idle = 0]

Range(f) == {f[x] : x \in DOMAIN f}

(* --algorithm Lifecycle

variables
    live = Addrs,                       \* Servers.List()
    byAddr = [a \in Addrs |-> NoPool],  \* serverPools.byAddr (pool ids)
    missed = [a \in Addrs |-> 0],       \* poolEntry.missedPasses
    regClosed = FALSE,                  \* serverPools.closed
    closedEarly = FALSE,                \* serverPools.closedEarly
    pools = <<>>,                       \* every pool ever created, by id
    stop = FALSE,                       \* stopMaintenance closed
    maintDone = FALSE,                  \* maintenanceDone closed
    closeDone = FALSE,                  \* Close has returned
    \* Ghosts for the properties.
    ghostMiss = [a \in Addrs |-> 0],    \* consecutive reaping passes without a
    badAfterClose = FALSE,
    earlyReap = FALSE;

define
    InMap == {a \in Addrs : byAddr[a] # NoPool}
end define;

fair process op \in OpProcs
variables addr = "", pid = NoPool, result = "", afterClose = FALSE,
          attempts = 0, n = 0;
begin
OLoop:
    while n < NOps do
    OStart:
        n := n + 1;
        afterClose := closeDone;
        attempts := 0;
        if closedEarly /\ ~Seeded("route_first") then
            result := "clientclosed";
            goto ODone;
        end if;
    ORoute:
        \* selectServerForKey: ErrNoServers on an empty list.
        if live = {} then
            result := "noservers";
            goto ODone;
        else
            with a \in live do addr := a; end with;
        end if;
    OFast:
        \* getOrCreate, read lock.
        if regClosed then
            result := "clientclosed";
            goto ODone;
        elsif byAddr[addr] # NoPool then
            pid := byAddr[addr];
            goto OAcquire;
        end if;
    OSlow:
        \* getOrCreate, write lock.
        if regClosed then
            result := "clientclosed";
            goto ODone;
        elsif byAddr[addr] # NoPool then
            pid := byAddr[addr];
        else
            pid := Len(pools) + 1;
            pools := Append(pools, NewPool(addr));
            byAddr[addr] := pid;
            missed[addr] := 0;
        end if;
    OAcquire:
        \* The semaphore: a free slot, then the closed check.
        await pools[pid].total < MaxConns \/ pools[pid].idle > 0;
        if pools[pid].closed then
            result := "poolclosed";
            goto ODone;
        else
            pools[pid] := Take(pools[pid]);
            attempts := attempts + 1;
        end if;
    OCheck:
        \* acquireHealthy: a dead or expired connection is destroyed and
        \* another acquired; the last attempt is used whatever it is.
        if attempts < MaxConns + 1 then
            either
                skip;
            or
                pools[pid] := Give(pools[pid], TRUE);
                goto OAcquire;
            end either;
        end if;
    OUse:
        either
            pools[pid] := Give(pools[pid], FALSE);
            result := "ok";
        or
            \* An error that closes the connection.
            pools[pid] := Give(pools[pid], TRUE);
            result := "error";
        or
            \* fn panics: the connection is destroyed (#145), unless seeded.
            if Seeded("leak_on_panic") then
                result := "panic";
            else
                pools[pid] := Give(pools[pid], TRUE);
                result := "panic";
            end if;
        end either;
    ODone:
        if afterClose /\ result # "clientclosed" then
            badAfterClose := TRUE;
        end if;
        \* Forget the finished operation, so equal states compare equal.
        addr := "";
        pid := NoPool;
        result := "";
        afterClose := FALSE;
        attempts := 0;
    end while;
end process;

fair process maint = "maint"
variables snap = {}, departed = {}, passes = 0;
begin
MLoop:
    while passes < MaxPasses do
    MTick:
        either
            await stop;
            goto MDone;
        or
            passes := passes + 1;
            snap := live;
        end either;
    MReap:
        \* reapDepartedPools skips an empty list; reapDeparted skips after
        \* closeAll.
        if snap # {} /\ ~regClosed then
            with gone = {a \in InMap : a \notin snap /\ missed[a] + 1 >= Grace},
                 seen = [a \in Addrs |-> IF a \in snap THEN 0 ELSE ghostMiss[a] + 1] do
                if \E a \in gone : seen[a] < 2 then
                    earlyReap := TRUE;
                end if;
                ghostMiss := seen;
                departed := {byAddr[a] : a \in gone};
                missed := [a \in Addrs |->
                              IF a \in gone \/ byAddr[a] = NoPool \/ a \in snap THEN 0
                              ELSE missed[a] + 1];
                byAddr := [a \in Addrs |-> IF a \in gone THEN NoPool ELSE byAddr[a]];
            end with;
        end if;
    MClose:
        \* closePools on the departed pools, outside the lock.
        if ~Seeded("reap_without_close") then
            pools := [p \in DOMAIN pools |->
                         IF p \in departed THEN Shut(pools[p]) ELSE pools[p]];
        end if;
    MWait:
        await Seeded("reap_without_close") \/ \A p \in departed : pools[p].out = 0;
        departed := {};
    MIdle:
        \* checkIdleConnections on the pools that remain.
        either
            skip;
        or
            pools := [p \in DOMAIN pools |->
                         IF p \in Range(byAddr) /\ ~pools[p].closed
                         THEN DropIdle(pools[p]) ELSE pools[p]];
        end either;
        snap := {};
    end while;
MDone:
    maintDone := TRUE;
end process;

fair process closer = "closer"
variables toClose = {};
begin
C1:
    stop := TRUE;
C2:
    if ~Seeded("no_wait_maintenance") then
        await maintDone;
    end if;
C3:
    \* closeAll, then closePools.
    regClosed := TRUE;
    closedEarly := TRUE;
    toClose := {byAddr[a] : a \in InMap};
    pools := [p \in DOMAIN pools |->
                 IF p \in {byAddr[a] : a \in InMap} THEN Shut(pools[p]) ELSE pools[p]];
C4:
    await \A p \in toClose : pools[p].out = 0;
C5:
    closeDone := TRUE;
end process;

fair process discovery = "discovery"
variables changes = 0;
begin
D:
    while changes < MaxDiscovery do
        with s \in SUBSET Addrs do
            live := s;
        end with;
        changes := changes + 1;
    end while;
end process;

end algorithm; *)
\* BEGIN TRANSLATION
VARIABLES live, byAddr, missed, regClosed, closedEarly, pools, stop, 
          maintDone, closeDone, ghostMiss, badAfterClose, earlyReap, pc

(* define statement *)
InMap == {a \in Addrs : byAddr[a] # NoPool}

VARIABLES addr, pid, result, afterClose, attempts, n, snap, departed, passes, 
          toClose, changes

vars == << live, byAddr, missed, regClosed, closedEarly, pools, stop, 
           maintDone, closeDone, ghostMiss, badAfterClose, earlyReap, pc, 
           addr, pid, result, afterClose, attempts, n, snap, departed, passes, 
           toClose, changes >>

ProcSet == (OpProcs) \cup {"maint"} \cup {"closer"} \cup {"discovery"}

Init == (* Global variables *)
        /\ live = Addrs
        /\ byAddr = [a \in Addrs |-> NoPool]
        /\ missed = [a \in Addrs |-> 0]
        /\ regClosed = FALSE
        /\ closedEarly = FALSE
        /\ pools = <<>>
        /\ stop = FALSE
        /\ maintDone = FALSE
        /\ closeDone = FALSE
        /\ ghostMiss = [a \in Addrs |-> 0]
        /\ badAfterClose = FALSE
        /\ earlyReap = FALSE
        (* Process op *)
        /\ addr = [self \in OpProcs |-> ""]
        /\ pid = [self \in OpProcs |-> NoPool]
        /\ result = [self \in OpProcs |-> ""]
        /\ afterClose = [self \in OpProcs |-> FALSE]
        /\ attempts = [self \in OpProcs |-> 0]
        /\ n = [self \in OpProcs |-> 0]
        (* Process maint *)
        /\ snap = {}
        /\ departed = {}
        /\ passes = 0
        (* Process closer *)
        /\ toClose = {}
        (* Process discovery *)
        /\ changes = 0
        /\ pc = [self \in ProcSet |-> CASE self \in OpProcs -> "OLoop"
                                        [] self = "maint" -> "MLoop"
                                        [] self = "closer" -> "C1"
                                        [] self = "discovery" -> "D"]

OLoop(self) == /\ pc[self] = "OLoop"
               /\ IF n[self] < NOps
                     THEN /\ pc' = [pc EXCEPT ![self] = "OStart"]
                     ELSE /\ pc' = [pc EXCEPT ![self] = "Done"]
               /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, 
                               pools, stop, maintDone, closeDone, ghostMiss, 
                               badAfterClose, earlyReap, addr, pid, result, 
                               afterClose, attempts, n, snap, departed, passes, 
                               toClose, changes >>

OStart(self) == /\ pc[self] = "OStart"
                /\ n' = [n EXCEPT ![self] = n[self] + 1]
                /\ afterClose' = [afterClose EXCEPT ![self] = closeDone]
                /\ attempts' = [attempts EXCEPT ![self] = 0]
                /\ IF closedEarly /\ ~Seeded("route_first")
                      THEN /\ result' = [result EXCEPT ![self] = "clientclosed"]
                           /\ pc' = [pc EXCEPT ![self] = "ODone"]
                      ELSE /\ pc' = [pc EXCEPT ![self] = "ORoute"]
                           /\ UNCHANGED result
                /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, 
                                pools, stop, maintDone, closeDone, ghostMiss, 
                                badAfterClose, earlyReap, addr, pid, snap, 
                                departed, passes, toClose, changes >>

ORoute(self) == /\ pc[self] = "ORoute"
                /\ IF live = {}
                      THEN /\ result' = [result EXCEPT ![self] = "noservers"]
                           /\ pc' = [pc EXCEPT ![self] = "ODone"]
                           /\ addr' = addr
                      ELSE /\ \E a \in live:
                                addr' = [addr EXCEPT ![self] = a]
                           /\ pc' = [pc EXCEPT ![self] = "OFast"]
                           /\ UNCHANGED result
                /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, 
                                pools, stop, maintDone, closeDone, ghostMiss, 
                                badAfterClose, earlyReap, pid, afterClose, 
                                attempts, n, snap, departed, passes, toClose, 
                                changes >>

OFast(self) == /\ pc[self] = "OFast"
               /\ IF regClosed
                     THEN /\ result' = [result EXCEPT ![self] = "clientclosed"]
                          /\ pc' = [pc EXCEPT ![self] = "ODone"]
                          /\ pid' = pid
                     ELSE /\ IF byAddr[addr[self]] # NoPool
                                THEN /\ pid' = [pid EXCEPT ![self] = byAddr[addr[self]]]
                                     /\ pc' = [pc EXCEPT ![self] = "OAcquire"]
                                ELSE /\ pc' = [pc EXCEPT ![self] = "OSlow"]
                                     /\ pid' = pid
                          /\ UNCHANGED result
               /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, 
                               pools, stop, maintDone, closeDone, ghostMiss, 
                               badAfterClose, earlyReap, addr, afterClose, 
                               attempts, n, snap, departed, passes, toClose, 
                               changes >>

OSlow(self) == /\ pc[self] = "OSlow"
               /\ IF regClosed
                     THEN /\ result' = [result EXCEPT ![self] = "clientclosed"]
                          /\ pc' = [pc EXCEPT ![self] = "ODone"]
                          /\ UNCHANGED << byAddr, missed, pools, pid >>
                     ELSE /\ IF byAddr[addr[self]] # NoPool
                                THEN /\ pid' = [pid EXCEPT ![self] = byAddr[addr[self]]]
                                     /\ UNCHANGED << byAddr, missed, pools >>
                                ELSE /\ pid' = [pid EXCEPT ![self] = Len(pools) + 1]
                                     /\ pools' = Append(pools, NewPool(addr[self]))
                                     /\ byAddr' = [byAddr EXCEPT ![addr[self]] = pid'[self]]
                                     /\ missed' = [missed EXCEPT ![addr[self]] = 0]
                          /\ pc' = [pc EXCEPT ![self] = "OAcquire"]
                          /\ UNCHANGED result
               /\ UNCHANGED << live, regClosed, closedEarly, stop, maintDone, 
                               closeDone, ghostMiss, badAfterClose, earlyReap, 
                               addr, afterClose, attempts, n, snap, departed, 
                               passes, toClose, changes >>

OAcquire(self) == /\ pc[self] = "OAcquire"
                  /\ pools[pid[self]].total < MaxConns \/ pools[pid[self]].idle > 0
                  /\ IF pools[pid[self]].closed
                        THEN /\ result' = [result EXCEPT ![self] = "poolclosed"]
                             /\ pc' = [pc EXCEPT ![self] = "ODone"]
                             /\ UNCHANGED << pools, attempts >>
                        ELSE /\ pools' = [pools EXCEPT ![pid[self]] = Take(pools[pid[self]])]
                             /\ attempts' = [attempts EXCEPT ![self] = attempts[self] + 1]
                             /\ pc' = [pc EXCEPT ![self] = "OCheck"]
                             /\ UNCHANGED result
                  /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, 
                                  stop, maintDone, closeDone, ghostMiss, 
                                  badAfterClose, earlyReap, addr, pid, 
                                  afterClose, n, snap, departed, passes, 
                                  toClose, changes >>

OCheck(self) == /\ pc[self] = "OCheck"
                /\ IF attempts[self] < MaxConns + 1
                      THEN /\ \/ /\ TRUE
                                 /\ pc' = [pc EXCEPT ![self] = "OUse"]
                                 /\ pools' = pools
                              \/ /\ pools' = [pools EXCEPT ![pid[self]] = Give(pools[pid[self]], TRUE)]
                                 /\ pc' = [pc EXCEPT ![self] = "OAcquire"]
                      ELSE /\ pc' = [pc EXCEPT ![self] = "OUse"]
                           /\ pools' = pools
                /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, 
                                stop, maintDone, closeDone, ghostMiss, 
                                badAfterClose, earlyReap, addr, pid, result, 
                                afterClose, attempts, n, snap, departed, 
                                passes, toClose, changes >>

OUse(self) == /\ pc[self] = "OUse"
              /\ \/ /\ pools' = [pools EXCEPT ![pid[self]] = Give(pools[pid[self]], FALSE)]
                    /\ result' = [result EXCEPT ![self] = "ok"]
                 \/ /\ pools' = [pools EXCEPT ![pid[self]] = Give(pools[pid[self]], TRUE)]
                    /\ result' = [result EXCEPT ![self] = "error"]
                 \/ /\ IF Seeded("leak_on_panic")
                          THEN /\ result' = [result EXCEPT ![self] = "panic"]
                               /\ pools' = pools
                          ELSE /\ pools' = [pools EXCEPT ![pid[self]] = Give(pools[pid[self]], TRUE)]
                               /\ result' = [result EXCEPT ![self] = "panic"]
              /\ pc' = [pc EXCEPT ![self] = "ODone"]
              /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, 
                              stop, maintDone, closeDone, ghostMiss, 
                              badAfterClose, earlyReap, addr, pid, afterClose, 
                              attempts, n, snap, departed, passes, toClose, 
                              changes >>

ODone(self) == /\ pc[self] = "ODone"
               /\ IF afterClose[self] /\ result[self] # "clientclosed"
                     THEN /\ badAfterClose' = TRUE
                     ELSE /\ TRUE
                          /\ UNCHANGED badAfterClose
               /\ addr' = [addr EXCEPT ![self] = ""]
               /\ pid' = [pid EXCEPT ![self] = NoPool]
               /\ result' = [result EXCEPT ![self] = ""]
               /\ afterClose' = [afterClose EXCEPT ![self] = FALSE]
               /\ attempts' = [attempts EXCEPT ![self] = 0]
               /\ pc' = [pc EXCEPT ![self] = "OLoop"]
               /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, 
                               pools, stop, maintDone, closeDone, ghostMiss, 
                               earlyReap, n, snap, departed, passes, toClose, 
                               changes >>

op(self) == OLoop(self) \/ OStart(self) \/ ORoute(self) \/ OFast(self)
               \/ OSlow(self) \/ OAcquire(self) \/ OCheck(self)
               \/ OUse(self) \/ ODone(self)

MLoop == /\ pc["maint"] = "MLoop"
         /\ IF passes < MaxPasses
               THEN /\ pc' = [pc EXCEPT !["maint"] = "MTick"]
               ELSE /\ pc' = [pc EXCEPT !["maint"] = "MDone"]
         /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, pools, 
                         stop, maintDone, closeDone, ghostMiss, badAfterClose, 
                         earlyReap, addr, pid, result, afterClose, attempts, n, 
                         snap, departed, passes, toClose, changes >>

MTick == /\ pc["maint"] = "MTick"
         /\ \/ /\ stop
               /\ pc' = [pc EXCEPT !["maint"] = "MDone"]
               /\ UNCHANGED <<snap, passes>>
            \/ /\ passes' = passes + 1
               /\ snap' = live
               /\ pc' = [pc EXCEPT !["maint"] = "MReap"]
         /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, pools, 
                         stop, maintDone, closeDone, ghostMiss, badAfterClose, 
                         earlyReap, addr, pid, result, afterClose, attempts, n, 
                         departed, toClose, changes >>

MReap == /\ pc["maint"] = "MReap"
         /\ IF snap # {} /\ ~regClosed
               THEN /\ LET gone == {a \in InMap : a \notin snap /\ missed[a] + 1 >= Grace} IN
                         LET seen == [a \in Addrs |-> IF a \in snap THEN 0 ELSE ghostMiss[a] + 1] IN
                           /\ IF \E a \in gone : seen[a] < 2
                                 THEN /\ earlyReap' = TRUE
                                 ELSE /\ TRUE
                                      /\ UNCHANGED earlyReap
                           /\ ghostMiss' = seen
                           /\ departed' = {byAddr[a] : a \in gone}
                           /\ missed' = [a \in Addrs |->
                                            IF a \in gone \/ byAddr[a] = NoPool \/ a \in snap THEN 0
                                            ELSE missed[a] + 1]
                           /\ byAddr' = [a \in Addrs |-> IF a \in gone THEN NoPool ELSE byAddr[a]]
               ELSE /\ TRUE
                    /\ UNCHANGED << byAddr, missed, ghostMiss, earlyReap, 
                                    departed >>
         /\ pc' = [pc EXCEPT !["maint"] = "MClose"]
         /\ UNCHANGED << live, regClosed, closedEarly, pools, stop, maintDone, 
                         closeDone, badAfterClose, addr, pid, result, 
                         afterClose, attempts, n, snap, passes, toClose, 
                         changes >>

MClose == /\ pc["maint"] = "MClose"
          /\ IF ~Seeded("reap_without_close")
                THEN /\ pools' = [p \in DOMAIN pools |->
                                     IF p \in departed THEN Shut(pools[p]) ELSE pools[p]]
                ELSE /\ TRUE
                     /\ pools' = pools
          /\ pc' = [pc EXCEPT !["maint"] = "MWait"]
          /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, stop, 
                          maintDone, closeDone, ghostMiss, badAfterClose, 
                          earlyReap, addr, pid, result, afterClose, attempts, 
                          n, snap, departed, passes, toClose, changes >>

MWait == /\ pc["maint"] = "MWait"
         /\ Seeded("reap_without_close") \/ \A p \in departed : pools[p].out = 0
         /\ departed' = {}
         /\ pc' = [pc EXCEPT !["maint"] = "MIdle"]
         /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, pools, 
                         stop, maintDone, closeDone, ghostMiss, badAfterClose, 
                         earlyReap, addr, pid, result, afterClose, attempts, n, 
                         snap, passes, toClose, changes >>

MIdle == /\ pc["maint"] = "MIdle"
         /\ \/ /\ TRUE
               /\ pools' = pools
            \/ /\ pools' = [p \in DOMAIN pools |->
                               IF p \in Range(byAddr) /\ ~pools[p].closed
                               THEN DropIdle(pools[p]) ELSE pools[p]]
         /\ snap' = {}
         /\ pc' = [pc EXCEPT !["maint"] = "MLoop"]
         /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, stop, 
                         maintDone, closeDone, ghostMiss, badAfterClose, 
                         earlyReap, addr, pid, result, afterClose, attempts, n, 
                         departed, passes, toClose, changes >>

MDone == /\ pc["maint"] = "MDone"
         /\ maintDone' = TRUE
         /\ pc' = [pc EXCEPT !["maint"] = "Done"]
         /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, pools, 
                         stop, closeDone, ghostMiss, badAfterClose, earlyReap, 
                         addr, pid, result, afterClose, attempts, n, snap, 
                         departed, passes, toClose, changes >>

maint == MLoop \/ MTick \/ MReap \/ MClose \/ MWait \/ MIdle \/ MDone

C1 == /\ pc["closer"] = "C1"
      /\ stop' = TRUE
      /\ pc' = [pc EXCEPT !["closer"] = "C2"]
      /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, pools, 
                      maintDone, closeDone, ghostMiss, badAfterClose, 
                      earlyReap, addr, pid, result, afterClose, attempts, n, 
                      snap, departed, passes, toClose, changes >>

C2 == /\ pc["closer"] = "C2"
      /\ IF ~Seeded("no_wait_maintenance")
            THEN /\ maintDone
            ELSE /\ TRUE
      /\ pc' = [pc EXCEPT !["closer"] = "C3"]
      /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, pools, 
                      stop, maintDone, closeDone, ghostMiss, badAfterClose, 
                      earlyReap, addr, pid, result, afterClose, attempts, n, 
                      snap, departed, passes, toClose, changes >>

C3 == /\ pc["closer"] = "C3"
      /\ regClosed' = TRUE
      /\ closedEarly' = TRUE
      /\ toClose' = {byAddr[a] : a \in InMap}
      /\ pools' = [p \in DOMAIN pools |->
                      IF p \in {byAddr[a] : a \in InMap} THEN Shut(pools[p]) ELSE pools[p]]
      /\ pc' = [pc EXCEPT !["closer"] = "C4"]
      /\ UNCHANGED << live, byAddr, missed, stop, maintDone, closeDone, 
                      ghostMiss, badAfterClose, earlyReap, addr, pid, result, 
                      afterClose, attempts, n, snap, departed, passes, changes >>

C4 == /\ pc["closer"] = "C4"
      /\ \A p \in toClose : pools[p].out = 0
      /\ pc' = [pc EXCEPT !["closer"] = "C5"]
      /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, pools, 
                      stop, maintDone, closeDone, ghostMiss, badAfterClose, 
                      earlyReap, addr, pid, result, afterClose, attempts, n, 
                      snap, departed, passes, toClose, changes >>

C5 == /\ pc["closer"] = "C5"
      /\ closeDone' = TRUE
      /\ pc' = [pc EXCEPT !["closer"] = "Done"]
      /\ UNCHANGED << live, byAddr, missed, regClosed, closedEarly, pools, 
                      stop, maintDone, ghostMiss, badAfterClose, earlyReap, 
                      addr, pid, result, afterClose, attempts, n, snap, 
                      departed, passes, toClose, changes >>

closer == C1 \/ C2 \/ C3 \/ C4 \/ C5

D == /\ pc["discovery"] = "D"
     /\ IF changes < MaxDiscovery
           THEN /\ \E s \in SUBSET Addrs:
                     live' = s
                /\ changes' = changes + 1
                /\ pc' = [pc EXCEPT !["discovery"] = "D"]
           ELSE /\ pc' = [pc EXCEPT !["discovery"] = "Done"]
                /\ UNCHANGED << live, changes >>
     /\ UNCHANGED << byAddr, missed, regClosed, closedEarly, pools, stop, 
                     maintDone, closeDone, ghostMiss, badAfterClose, earlyReap, 
                     addr, pid, result, afterClose, attempts, n, snap, 
                     departed, passes, toClose >>

discovery == D

(* Allow infinite stuttering to prevent deadlock on termination. *)
Terminating == /\ \A self \in ProcSet: pc[self] = "Done"
               /\ UNCHANGED vars

Next == maint \/ closer \/ discovery
           \/ (\E self \in OpProcs: op(self))
           \/ Terminating

Spec == /\ Init /\ [][Next]_vars
        /\ \A self \in OpProcs : WF_vars(op(self))
        /\ WF_vars(maint)
        /\ WF_vars(closer)
        /\ WF_vars(discovery)

Termination == <>(\A self \in ProcSet: pc[self] = "Done")

\* END TRANSLATION

-----------------------------------------------------------------------------
\* Properties. They read process-local variables, so they live here.

\* B1: once Close has returned, every pool ever created is closed and holds
\* no connection.
NoLeak ==
    closeDone => \A p \in DOMAIN pools : pools[p].closed /\ pools[p].total = 0

\* B2: a pool no longer in the map is closed, or is being closed by the
\* maintenance pass that removed it.
NoOrphanPool ==
    \A p \in DOMAIN pools :
        (p \notin Range(byAddr) /\ p \notin departed) => pools[p].closed

\* B3: an operation issued after Close returned fails with ErrClientClosed.
ClosedMeansClosed == ~badAfterClose

\* B5: never more than MaxConns connections in a pool, and the books balance.
Capacity ==
    \A p \in DOMAIN pools :
        /\ pools[p].total <= MaxConns
        /\ pools[p].idle + pools[p].out = pools[p].total

\* B6: a server is reaped only after it was missing from two consecutive
\* reaping passes.
Grace2 == ~earlyReap

\* B4: Close returns (the closer, the maintenance loop and every operation
\* make progress under weak fairness).
CloseReturns == <>closeDone

=============================================================================
