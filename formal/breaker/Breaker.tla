------------------------------ MODULE Breaker ------------------------------
(***************************************************************************)
(* Circuit breaker attribution and liveness.                               *)
(*                                                                         *)
(* Is every failure blamed on the right party, and does the breaker always *)
(* open on a dead server and close after recovery?                         *)
(*                                                                         *)
(* Models:                                                                 *)
(*   ServerPool.Execute, exchange (the breaker around roundTrip) and       *)
(*   roundTrip, Connection.roundTrip, newBreaker                           *)
(*   (ReadyToTrip, MaxRequests), isBreakerExcluded, Connection.setDeadline *)
(*   with netconn.AttributeIOTimeout (which deadline binds, and whether    *)
(*   the caller's context error is wrapped), the dial constructor in       *)
(*   NewServerPool (DialTimeout, dialError from #202), puddle v2.2.4       *)
(*   Pool.Acquire / initResourceValue (the constructor runs under the      *)
(*   pool's context, not the caller's: a caller who gives up gets its own  *)
(*   context error, and the dial's result never reaches the breaker).      *)
(* From gobreaker v2.4.0 (gobreaker.go, counter.go): Execute,              *)
(*   beforeRequest, afterRequest, onSuccess, onFailure, onExclusion,       *)
(*   currentState, setState, toNewGeneration, and validRequests.           *)
(*                                                                         *)
(* Abstractions:                                                           *)
(*   - No clock. Each operation goroutine has a budget class: "loose"      *)
(*     (its deadline is later than OperationTimeout), "equal" (the same    *)
(*     duration, set earlier, so it binds the socket deadline and races    *)
(*     the dial's DialTimeout) or "tight" (shorter). DialTimeout is its    *)
(*     default, OperationTimeout. The server mode decides which deadline   *)
(*     fires (Outcomes).                                                   *)
(*   - Counts: s = TotalSuccesses (which equals ConsecutiveSuccesses in    *)
(*     half-open, where one failure reopens), f = TotalFailures, i = the   *)
(*     admitted operations not yet reported. Requests - TotalExclusions is *)
(*     s + f + i. s saturates at SCap: a window holding more successes     *)
(*     trips later in the code than in the model. i saturates at ICap,     *)
(*     which only operations lost to Goexit can reach (NoSaturation).      *)
(*   - Generations: an operation admitted before a state change is in      *)
(*     staleGen and afterRequest ignores it. Window ageing (Age) clears    *)
(*     the whole window at once (rollingCounts.grow by a full window):     *)
(*     operations still in flight land in staleWin and their results are   *)
(*     ignored. Partial ageing (one bucket) is left out.                   *)
(*   - OpenDuration expiry (Expire) is a separate step; gobreaker applies  *)
(*     it lazily in the next currentState, which is the same.              *)
(*   - Server modes: healthy (answers before any deadline), slow (answers  *)
(*     within OperationTimeout but after a tight budget), refusing (dial   *)
(*     refused), blackholed (dial hangs), hung (accepts, never answers).   *)
(*     A pooled connection to a blackholed server behaves as hung; pools   *)
(*     are otherwise left out (every operation gets a connection or a      *)
(*     dial), as are MaxConnsPerServer waits.                              *)
(*   - Callbacks: each goroutine's ResponseFunc may return, panic or call  *)
(*     runtime.Goexit (Callback), only after a reply arrived. It touches   *)
(*     no shared state, so it shares the ORun step with the I/O.           *)
(*   - Left out: batches and stats (the same Execute wrapper), invalid     *)
(*     requests (excluded like a caller deadline), caller cancellation,    *)
(*     connection resets on a live server, OnStateChange, metrics.         *)
(*                                                                         *)
(* Fairness (for C3 and C5; no symmetry sets):                             *)
(*   - op: strong. Every goroutine keeps issuing operations, which is the  *)
(*     traffic both properties assume, and one that finds the half-open    *)
(*     slot free infinitely often is eventually admitted: the scheduler    *)
(*     does not hand the slot to another goroutine forever. Weak fairness  *)
(*     would let a tight goroutine take every half-open slot.              *)
(*   - timer (Expire): weak. OpenDuration elapses.                         *)
(*   - maint, ticker (designs only): weak. The maintenance ticker fires;   *)
(*     time passes.                                                        *)
(*   - server, ager: none. The server may change mode and the window may   *)
(*     age at any time or never; C3 and C5 say in their antecedent which   *)
(*     mode the server ends in, and C3 that ageing stops.                  *)
(*                                                                         *)
(* Mutant {} is the code with two fixes (see README.md): a dial cut short  *)
(* by DialTimeout counts as a failure (#202), and the outcome is recorded  *)
(* once the reply is read, before the ResponseFunc runs outside the        *)
(* breaker (#205). The code before them is Mutant =                        *)
(* {"dial_timeout_excluded", "panic_counted", "goexit_lost"}. Each         *)
(* Breaker.mutant-*.cfg must be caught:                                    *)
(*   "dial_timeout_excluded" a DialTimeout expiry matches                  *)
(*                         context.DeadlineExceeded and is excluded        *)
(*   "panic_counted"       gobreaker recovers a panicking ResponseFunc and *)
(*                         counts it as a failure                          *)
(*   "goexit_lost"         runtime.Goexit in the ResponseFunc skips        *)
(*                         afterRequest: the slot is never returned        *)
(*   "excluded_as_success" excluded errors counted as successes            *)
(*   "stale_accepted"      afterRequest drops the generation check         *)
(*   "admit_by_requests"   half-open admission compares Requests, not      *)
(*                         Requests - TotalExclusions                      *)
(*                                                                         *)
(* Design is a hung-server shedding variant, "none" for the code. See      *)
(* README.md: "bursts" (#138), "marker" (#142), "silence" (no probes).     *)
(***************************************************************************)
EXTENDS Naturals, Integers, FiniteSets

CONSTANTS
    Ops,            \* operation goroutines
    LooseOps,       \* their budget class: the others are "tight"
    EqualOps,
    PanicOps,       \* whose ResponseFunc may panic
    GoexitOps,      \* whose ResponseFunc may call runtime.Goexit
    Modes,          \* the server modes the environment may pick
    TripMin,        \* TripMinRequests
    TripNum,        \* TripFailureRatio = TripNum / TripDen
    TripDen,
    MaxHalf,        \* HalfOpenMaxRequests
    SCap,           \* saturation of s
    ICap,           \* saturation of i
    HungConfirm,    \* #142: timeouts in a row that set the marker
    Design,
    Mutant

MutantNames == {"dial_timeout_excluded", "panic_counted", "goexit_lost",
                "excluded_as_success", "stale_accepted", "admit_by_requests"}
AllModes == {"healthy", "slow", "refusing", "blackholed", "hung"}
ASSUME Mutant \subseteq MutantNames
ASSUME Modes \subseteq AllModes
ASSUME Design \in {"none", "bursts", "marker", "silence"}
ASSUME LooseOps \cup EqualOps \cup PanicOps \cup GoexitOps \subseteq Ops
ASSUME LooseOps \cap EqualOps = {}
ASSUME "maint" \notin Ops

Seeded(m) == m \in Mutant

Budget(o) == CASE o \in LooseOps -> "loose"
               [] o \in EqualOps -> "equal"
               [] OTHER -> "tight"

\* Every ResponseFunc may return normally.
Callback(o) == {"returns"} \cup (IF o \in PanicOps THEN {"panics"} ELSE {})
                          \cup (IF o \in GoexitOps THEN {"goexits"} ELSE {})

Up == {"healthy", "slow"}           \* answering within OperationTimeout
Dead == {"blackholed", "hung"}      \* never answering

Min(a, b) == IF a < b THEN a ELSE b

\* Which deadline fires first, and what the ResponseFunc does.
\*   "ok", "panic", "goexit"  a reply arrived and the callback ran
\*   "refused"                the dial was refused
\*   "dialtimeout"            DialTimeout fired while the caller waited
\*   "optimeout"              OperationTimeout bound the socket deadline
\*   "callerdl"               the caller's deadline fired first (in
\*                            Acquire, or bound the socket deadline)
CallbackOutcomes(cbs) ==
    {CASE c = "returns" -> "ok"
       [] c = "panics" -> "panic"
       [] c = "goexits" -> "goexit" : c \in cbs}

Outcomes(m, b, cbs) ==
    CASE m = "healthy" -> CallbackOutcomes(cbs)
      [] m = "slow" -> IF b = "tight" THEN {"callerdl"} ELSE CallbackOutcomes(cbs)
      [] m = "refusing" -> {"refused"}
      \* puddle's select on the caller's ctx and the constructor's result
      \* picks either when the two deadlines are equal.
      [] m = "blackholed" -> (CASE b = "loose" -> {"dialtimeout"}
                                [] b = "equal" -> {"dialtimeout", "callerdl"}
                                [] b = "tight" -> {"callerdl"})
      \* setDeadline keeps the context deadline unless now+OperationTimeout
      \* is strictly earlier: an equal budget binds.
      [] m = "hung" -> IF b = "loose" THEN {"optimeout"} ELSE {"callerdl"}

\* A maintenance probe (#138, #142): every deadline is the operator's.
ProbeOutcome(m) ==
    CASE m \in Up -> "ok"
      [] m = "refusing" -> "refused"
      [] m = "blackholed" -> "dialtimeout"
      [] m = "hung" -> "optimeout"

Answered == {"ok", "panic", "goexit"}
Timeouts == {"dialtimeout", "optimeout"}

Excl == IF Seeded("excluded_as_success") THEN "success" ELSE "excluded"

\* isBreakerExcluded, gobreaker's default IsSuccessful, and Execute's
\* handling of a callback that does not return.
Classify(o) ==
    CASE o = "ok" -> "success"
      [] o = "refused" -> "failure"
      [] o = "optimeout" -> "failure"
      [] o = "dialtimeout" ->
            IF Seeded("dial_timeout_excluded") THEN Excl ELSE "failure"
      [] o = "callerdl" -> Excl
      \* Design "silence": a caller deadline on a server silent for long.
      [] o = "silentdl" -> "failure"
      \* The fix records the outcome once the reply is read and validated,
      \* then runs the ResponseFunc outside the breaker: whatever the
      \* callback does, the server answered.
      [] o = "panic" -> IF Seeded("panic_counted") THEN "failure" ELSE "success"
      [] o = "goexit" -> IF Seeded("goexit_lost") THEN "lost" ELSE "success"

\* #138 recasts a probe's dial timeout itself, whatever the live path does.
ClassifyProbe(o) == IF o = "ok" THEN "success" ELSE "failure"

\* newBreaker's ReadyToTrip, with gobreaker's counts after onFailure.
ReadyToTrip(n, f) == n >= TripMin /\ f * TripDen >= TripNum * n

Fresh(st) == [st |-> st, s |-> 0, f |-> 0, i |-> 0, r |-> 0]

\* Requests - TotalExclusions
N(b) == b.s + b.f + b.i

\* gobreaker afterRequest for a result of the current generation.
After(b, cls) ==
    CASE cls = "excluded" -> [b EXCEPT !.i = @ - 1]
      [] cls = "success" /\ b.st = "closed" -> [b EXCEPT !.i = @ - 1, !.s = Min(@ + 1, SCap)]
      [] cls = "success" /\ b.st = "half" ->
            IF b.s + 1 >= MaxHalf THEN Fresh("closed") ELSE [b EXCEPT !.i = @ - 1, !.s = @ + 1]
      [] cls = "failure" /\ b.st = "closed" ->
            IF ReadyToTrip(N(b), b.f + 1) THEN Fresh("open") ELSE [b EXCEPT !.i = @ - 1, !.f = @ + 1]
      [] cls = "failure" /\ b.st = "half" -> Fresh("open")
      \* open: onSuccess and onFailure do nothing. Only stale_accepted
      \* reports here; onExclusion still counts.
      [] OTHER -> b

(* --algorithm Breaker

variables
    mode \in Modes,
    \* gobreaker state and counts; r is Requests in half-open (for
    \* admit_by_requests only), saturated at MaxHalf.
    brk = Fresh("closed"),
    fresh = {},         \* admitted in this generation and window, unreported
    staleGen = {},      \* admitted in an older generation, unreported
    staleWin = {},      \* admitted in this generation, window aged since
    running = {},       \* waiting for the server (for Tick)
    marker = FALSE,     \* Design "marker": ServerPool.hung
    silent = "no";      \* Design "silence": "no", "pending" (a request is
                        \* unanswered), "long" (unanswered for the threshold)

define

    \* gobreaker beforeRequest, behind the #142 marker check.
    Admits ==
        /\ ~(Design = "marker" /\ marker)
        /\ brk.st # "open"
        /\ brk.st = "half" =>
             IF Seeded("admit_by_requests") THEN brk.r < MaxHalf
             ELSE N(brk) < MaxHalf

    \* Every operation fails fast with ErrBreakerOpen: the breaker is open,
    \* the #142 marker is set, or half-open has no probe in flight and no
    \* free slot (a lost slot: every operation is rejected for good).
    Shedding ==
        \/ brk.st = "open"
        \/ Design = "marker" /\ marker
        \/ brk.st = "half" /\ fresh = {} /\ ~Admits
end define;

macro Admit(who) begin
    brk := [brk EXCEPT !.i = Min(@ + 1, ICap),
                       !.r = IF brk.st = "half" THEN Min(@ + 1, MaxHalf) ELSE @];
    fresh := fresh \cup {who};
end macro;

\* gobreaker afterRequest: results of an older generation are ignored, and
\* so are results whose window bucket aged out.
macro Report(who, cls) begin
    with counts = who \in fresh \/ (who \in staleGen /\ Seeded("stale_accepted")),
         nb = IF counts /\ cls # "lost" THEN After(brk, cls) ELSE brk,
         moved = nb.st # brk.st do
        brk := nb;
        if moved then
            staleGen := (staleGen \cup fresh) \ {who};
            fresh := {};
        else
            staleGen := staleGen \ {who};
            fresh := fresh \ {who};
        end if;
        staleWin := staleWin \ {who};
    end with;
end macro;

\* An operation goroutine, issuing one operation after another.
\* Strong fairness: every goroutine keeps issuing operations (the traffic
\* the liveness properties need), and one that finds the half-open slot free
\* infinitely often is eventually admitted (the scheduler does not hand the
\* slot to the same other goroutine forever).
fair+ process op \in Ops
variables outcome = "none", up = FALSE;
begin
OBefore:
    \* ServerPool.Execute -> gobreaker beforeRequest. A rejection
    \* (ErrBreakerOpen) changes nothing, so it is not a step.
    await Admits;
    Admit(self);
    running := running \cup {self};
    if Design = "silence" /\ silent = "no" then
        silent := "pending";
    end if;
ORun:
    \* ServerPool.roundTrip: Acquire (dial) and the exchange; then fn,
    \* which ServerPool.Execute runs outside the breaker.
    with o \in Outcomes(mode, Budget(self), Callback(self)) do
        outcome := IF o = "callerdl" /\ Design = "silence" /\ silent = "long"
                   THEN "silentdl" ELSE o;
        if Design = "silence" /\ o \in Answered then
            silent := "no";
        end if;
    end with;
    up := mode \in Up;
    running := running \ {self};
OAfter:
    \* gobreaker afterRequest (from Execute, or its deferred recover).
    Report(self, Classify(outcome));
    outcome := "none";
    up := FALSE;
    goto OBefore;
end process;

\* OpenDuration elapses: open -> half-open, a new generation.
\* Weak fairness: the timer fires.
fair process timer = "timer"
begin
Expire:
    while TRUE do
        await brk.st = "open";
        brk := Fresh("half");
        staleGen := staleGen \cup fresh;
        fresh := {};
    end while;
end process;

\* TripWindow ages the closed-state counts. No fairness: traffic may be
\* faster or slower than the window.
process ager = "ager"
begin
Age:
    while TRUE do
        await brk.st = "closed";
        brk := [brk EXCEPT !.s = 0, !.f = 0, !.i = 0];
        staleWin := staleWin \cup fresh;
        fresh := {};
    end while;
end process;

\* The server changes mode at any time. No fairness: the liveness
\* properties say which mode it ends in.
process server = "server"
begin
Change:
    while TRUE do
        with m \in Modes do
            mode := m;
        end with;
    end while;
end process;

\* Design "silence": the server has left a request unanswered for the
\* operator's threshold, which is longer than OperationTimeout, so it cannot
\* elapse while an operation that will be answered is waiting.
\* Weak fairness: time passes.
fair process ticker = "ticker"
begin
Tick:
    while TRUE do
        await /\ Design = "silence"
              /\ silent = "pending"
              /\ \A q \in running : ~(\E o \in Outcomes(mode, Budget(q), Callback(q)) : o \in Answered);
        silent := "long";
    end while;
end process;

\* Designs "bursts" (#138) and "marker" (#142): the maintenance pass.
\* Weak fairness: the maintenance ticker fires.
fair process maint = "maint"
variables mout = "none", left = 0, confirm = 0;
begin
MPass:
    await Design \in {"bursts", "marker"};
    if Design = "marker" then
        goto MProbe;
    end if;
MBefore:
    \* #138 reportedProbe: a rejection ends the pass.
    if Admits then
        Admit("maint");
    else
        left := 0;
        goto MPass;
    end if;
MRun:
    mout := ProbeOutcome(mode);
MAfter:
    Report("maint", ClassifyProbe(mout));
    \* healthCheck: a first probe that timed out starts a burst of
    \* TripMinRequests probes (confirmHungServer), run here one by one.
    if left = 0 /\ mout \in Timeouts then
        left := TripMin;
    elsif left > 0 then
        left := left - 1;
    end if;
    mout := "none";
    if left > 0 then
        goto MBefore;
    else
        goto MPass;
    end if;
MProbe:
    \* #142 healthCheck: an answered probe clears the marker; HungConfirm
    \* timeouts in a row set it; a marked server gets one probe per pass.
    if ProbeOutcome(mode) = "ok" then
        marker := FALSE;
        confirm := 0;
        goto MPass;
    elsif ProbeOutcome(mode) \in Timeouts /\ ~marker then
        if confirm + 1 = HungConfirm then
            marker := TRUE;
            confirm := 0;
            goto MPass;
        else
            confirm := confirm + 1;
            goto MProbe;
        end if;
    else
        confirm := 0;
        goto MPass;
    end if;
end process;

end algorithm; *)
\* BEGIN TRANSLATION
VARIABLES mode, brk, fresh, staleGen, staleWin, running, marker, silent, pc

(* define statement *)
Admits ==
    /\ ~(Design = "marker" /\ marker)
    /\ brk.st # "open"
    /\ brk.st = "half" =>
         IF Seeded("admit_by_requests") THEN brk.r < MaxHalf
         ELSE N(brk) < MaxHalf




Shedding ==
    \/ brk.st = "open"
    \/ Design = "marker" /\ marker
    \/ brk.st = "half" /\ fresh = {} /\ ~Admits

VARIABLES outcome, up, mout, left, confirm

vars == << mode, brk, fresh, staleGen, staleWin, running, marker, silent, pc, 
           outcome, up, mout, left, confirm >>

ProcSet == (Ops) \cup {"timer"} \cup {"ager"} \cup {"server"} \cup {"ticker"} \cup {"maint"}

Init == (* Global variables *)
        /\ mode \in Modes
        /\ brk = Fresh("closed")
        /\ fresh = {}
        /\ staleGen = {}
        /\ staleWin = {}
        /\ running = {}
        /\ marker = FALSE
        /\ silent = "no"
        (* Process op *)
        /\ outcome = [self \in Ops |-> "none"]
        /\ up = [self \in Ops |-> FALSE]
        (* Process maint *)
        /\ mout = "none"
        /\ left = 0
        /\ confirm = 0
        /\ pc = [self \in ProcSet |-> CASE self \in Ops -> "OBefore"
                                        [] self = "timer" -> "Expire"
                                        [] self = "ager" -> "Age"
                                        [] self = "server" -> "Change"
                                        [] self = "ticker" -> "Tick"
                                        [] self = "maint" -> "MPass"]

OBefore(self) == /\ pc[self] = "OBefore"
                 /\ Admits
                 /\ brk' = [brk EXCEPT !.i = Min(@ + 1, ICap),
                                       !.r = IF brk.st = "half" THEN Min(@ + 1, MaxHalf) ELSE @]
                 /\ fresh' = (fresh \cup {self})
                 /\ running' = (running \cup {self})
                 /\ IF Design = "silence" /\ silent = "no"
                       THEN /\ silent' = "pending"
                       ELSE /\ TRUE
                            /\ UNCHANGED silent
                 /\ pc' = [pc EXCEPT ![self] = "ORun"]
                 /\ UNCHANGED << mode, staleGen, staleWin, marker, outcome, up, 
                                 mout, left, confirm >>

ORun(self) == /\ pc[self] = "ORun"
              /\ \E o \in Outcomes(mode, Budget(self), Callback(self)):
                   /\ outcome' = [outcome EXCEPT ![self] = IF o = "callerdl" /\ Design = "silence" /\ silent = "long"
                                                           THEN "silentdl" ELSE o]
                   /\ IF Design = "silence" /\ o \in Answered
                         THEN /\ silent' = "no"
                         ELSE /\ TRUE
                              /\ UNCHANGED silent
              /\ up' = [up EXCEPT ![self] = mode \in Up]
              /\ running' = running \ {self}
              /\ pc' = [pc EXCEPT ![self] = "OAfter"]
              /\ UNCHANGED << mode, brk, fresh, staleGen, staleWin, marker, 
                              mout, left, confirm >>

OAfter(self) == /\ pc[self] = "OAfter"
                /\ LET counts == self \in fresh \/ (self \in staleGen /\ Seeded("stale_accepted")) IN
                     LET nb == IF counts /\ (Classify(outcome[self])) # "lost" THEN After(brk, (Classify(outcome[self]))) ELSE brk IN
                       LET moved == nb.st # brk.st IN
                         /\ brk' = nb
                         /\ IF moved
                               THEN /\ staleGen' = (staleGen \cup fresh) \ {self}
                                    /\ fresh' = {}
                               ELSE /\ staleGen' = staleGen \ {self}
                                    /\ fresh' = fresh \ {self}
                         /\ staleWin' = staleWin \ {self}
                /\ outcome' = [outcome EXCEPT ![self] = "none"]
                /\ up' = [up EXCEPT ![self] = FALSE]
                /\ pc' = [pc EXCEPT ![self] = "OBefore"]
                /\ UNCHANGED << mode, running, marker, silent, mout, left, 
                                confirm >>

op(self) == OBefore(self) \/ ORun(self) \/ OAfter(self)

Expire == /\ pc["timer"] = "Expire"
          /\ brk.st = "open"
          /\ brk' = Fresh("half")
          /\ staleGen' = (staleGen \cup fresh)
          /\ fresh' = {}
          /\ pc' = [pc EXCEPT !["timer"] = "Expire"]
          /\ UNCHANGED << mode, staleWin, running, marker, silent, outcome, up, 
                          mout, left, confirm >>

timer == Expire

Age == /\ pc["ager"] = "Age"
       /\ brk.st = "closed"
       /\ brk' = [brk EXCEPT !.s = 0, !.f = 0, !.i = 0]
       /\ staleWin' = (staleWin \cup fresh)
       /\ fresh' = {}
       /\ pc' = [pc EXCEPT !["ager"] = "Age"]
       /\ UNCHANGED << mode, staleGen, running, marker, silent, outcome, up, 
                       mout, left, confirm >>

ager == Age

Change == /\ pc["server"] = "Change"
          /\ \E m \in Modes:
               mode' = m
          /\ pc' = [pc EXCEPT !["server"] = "Change"]
          /\ UNCHANGED << brk, fresh, staleGen, staleWin, running, marker, 
                          silent, outcome, up, mout, left, confirm >>

server == Change

Tick == /\ pc["ticker"] = "Tick"
        /\ /\ Design = "silence"
           /\ silent = "pending"
           /\ \A q \in running : ~(\E o \in Outcomes(mode, Budget(q), Callback(q)) : o \in Answered)
        /\ silent' = "long"
        /\ pc' = [pc EXCEPT !["ticker"] = "Tick"]
        /\ UNCHANGED << mode, brk, fresh, staleGen, staleWin, running, marker, 
                        outcome, up, mout, left, confirm >>

ticker == Tick

MPass == /\ pc["maint"] = "MPass"
         /\ Design \in {"bursts", "marker"}
         /\ IF Design = "marker"
               THEN /\ pc' = [pc EXCEPT !["maint"] = "MProbe"]
               ELSE /\ pc' = [pc EXCEPT !["maint"] = "MBefore"]
         /\ UNCHANGED << mode, brk, fresh, staleGen, staleWin, running, marker, 
                         silent, outcome, up, mout, left, confirm >>

MBefore == /\ pc["maint"] = "MBefore"
           /\ IF Admits
                 THEN /\ brk' = [brk EXCEPT !.i = Min(@ + 1, ICap),
                                            !.r = IF brk.st = "half" THEN Min(@ + 1, MaxHalf) ELSE @]
                      /\ fresh' = (fresh \cup {"maint"})
                      /\ pc' = [pc EXCEPT !["maint"] = "MRun"]
                      /\ left' = left
                 ELSE /\ left' = 0
                      /\ pc' = [pc EXCEPT !["maint"] = "MPass"]
                      /\ UNCHANGED << brk, fresh >>
           /\ UNCHANGED << mode, staleGen, staleWin, running, marker, silent, 
                           outcome, up, mout, confirm >>

MRun == /\ pc["maint"] = "MRun"
        /\ mout' = ProbeOutcome(mode)
        /\ pc' = [pc EXCEPT !["maint"] = "MAfter"]
        /\ UNCHANGED << mode, brk, fresh, staleGen, staleWin, running, marker, 
                        silent, outcome, up, left, confirm >>

MAfter == /\ pc["maint"] = "MAfter"
          /\ LET counts == "maint" \in fresh \/ ("maint" \in staleGen /\ Seeded("stale_accepted")) IN
               LET nb == IF counts /\ (ClassifyProbe(mout)) # "lost" THEN After(brk, (ClassifyProbe(mout))) ELSE brk IN
                 LET moved == nb.st # brk.st IN
                   /\ brk' = nb
                   /\ IF moved
                         THEN /\ staleGen' = (staleGen \cup fresh) \ {"maint"}
                              /\ fresh' = {}
                         ELSE /\ staleGen' = staleGen \ {"maint"}
                              /\ fresh' = fresh \ {"maint"}
                   /\ staleWin' = staleWin \ {"maint"}
          /\ IF left = 0 /\ mout \in Timeouts
                THEN /\ left' = TripMin
                ELSE /\ IF left > 0
                           THEN /\ left' = left - 1
                           ELSE /\ TRUE
                                /\ left' = left
          /\ mout' = "none"
          /\ IF left' > 0
                THEN /\ pc' = [pc EXCEPT !["maint"] = "MBefore"]
                ELSE /\ pc' = [pc EXCEPT !["maint"] = "MPass"]
          /\ UNCHANGED << mode, running, marker, silent, outcome, up, confirm >>

MProbe == /\ pc["maint"] = "MProbe"
          /\ IF ProbeOutcome(mode) = "ok"
                THEN /\ marker' = FALSE
                     /\ confirm' = 0
                     /\ pc' = [pc EXCEPT !["maint"] = "MPass"]
                ELSE /\ IF ProbeOutcome(mode) \in Timeouts /\ ~marker
                           THEN /\ IF confirm + 1 = HungConfirm
                                      THEN /\ marker' = TRUE
                                           /\ confirm' = 0
                                           /\ pc' = [pc EXCEPT !["maint"] = "MPass"]
                                      ELSE /\ confirm' = confirm + 1
                                           /\ pc' = [pc EXCEPT !["maint"] = "MProbe"]
                                           /\ UNCHANGED marker
                           ELSE /\ confirm' = 0
                                /\ pc' = [pc EXCEPT !["maint"] = "MPass"]
                                /\ UNCHANGED marker
          /\ UNCHANGED << mode, brk, fresh, staleGen, staleWin, running, 
                          silent, outcome, up, mout, left >>

maint == MPass \/ MBefore \/ MRun \/ MAfter \/ MProbe

Next == timer \/ ager \/ server \/ ticker \/ maint
           \/ (\E self \in Ops: op(self))

Spec == /\ Init /\ [][Next]_vars
        /\ \A self \in Ops : SF_vars(op(self))
        /\ WF_vars(timer)
        /\ WF_vars(ticker)
        /\ WF_vars(maint)

\* END TRANSLATION

-----------------------------------------------------------------------------
\* Properties. They read process-local variables, so they live here.

\* The result op is about to report will be counted.
WillCount(p) ==
    /\ pc[p] = "OAfter"
    /\ \/ p \in fresh
       \/ p \in staleGen /\ Seeded("stale_accepted")

\* C1: a timeout caused by the caller's deadline is never counted, in either
\* direction.
C1 == \A p \in Ops :
        WillCount(p) /\ outcome[p] = "callerdl" => Classify(outcome[p]) = "excluded"

\* C2: a timeout caused by OperationTimeout or DialTimeout while the caller
\* was still waiting is counted as a failure.
C2 == \A p \in Ops :
        WillCount(p) /\ outcome[p] \in Timeouts => Classify(outcome[p]) = "failure"

\* C4: half-open never has more than HalfOpenMaxRequests probes unfinished
\* or counted.
C4 == brk.st = "half" => Cardinality(fresh) + brk.s <= MaxHalf

\* C6: a ResponseFunc that panics or exits is never counted against the
\* server.
C6 == \A p \in Ops :
        WillCount(p) /\ outcome[p] \in {"panic", "goexit"} => Classify(outcome[p]) # "failure"

\* D1: a failure is counted only for an operation that found the server down
\* (the design comparison; C6 covers callbacks).
D1 == \A p \in Ops :
        WillCount(p) /\ up[p] /\ outcome[p] \notin {"panic", "goexit"}
            => Classify(outcome[p]) # "failure"

\* The counts never reach their saturation bound in the real configs.
NoSaturation == brk.i < ICap

\* C3: if the server stays dead and the window stops ageing, the breaker
\* keeps shedding it. The configs say how much loose traffic there is.
C3 == (<>[](mode \in Dead) /\ <>[][~Age]_vars) => []<>Shedding

\* C5: if the server stays up (healthy or slow), the breaker closes and the
\* #142 marker clears, for good.
C5 == <>[](mode \in Up) => <>[](brk.st = "closed" /\ ~(Design = "marker" /\ marker))

=============================================================================
