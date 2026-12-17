----------------------------- MODULE ConnSync -----------------------------
(***************************************************************************)
(* Stream synchronisation on one pooled connection.                       *)
(*                                                                         *)
(* Can a caller receive a reply the server produced for another request,  *)
(* can a connection go back to the pool with a reply still owed, and,     *)
(* the other way, can the client throw away a good reply or the server's  *)
(* error?                                                                  *)
(*                                                                         *)
(* Models, as one client process running operations one after another on *)
(* the same connection (the pool hands a connection to one operation at a *)
(* time):                                                                  *)
(*   Connection.Execute / roundTrip and ServerPool.Execute, exchange,      *)
(*   roundTrip (single request);                                           *)
(*   Connection.ExecuteBatch and ServerPool.execBatchDirect (pipeline),    *)
(*   with abortsBatch (an ms answered with CLIENT_ERROR or ERROR ends it);  *)
(*   Commands.executeBatch (keeps the replies of a batch by position, an  *)
(*   error reply leaving only its own request unanswered);                 *)
(*   checkExecutable (no quiet request, no mn in a batch);               *)
(*   meta.ValidateRequest (including the flag first-byte check),          *)
(*   meta.ValidateResponse, meta.ShouldCloseConnection;                    *)
(*   ServerPool.acquireHealthy's checkAlive probe (Buffered or readable);  *)
(*   Connection.checkDrained (bytes already buffered after a reply fail    *)
(*   the operation, unless a reply's error closes the connection anyway;   *)
(*   bytes still in flight go unseen, so it may or may not fire).          *)
(* The bufio.Writer is modelled (wbuf): requests written but not flushed  *)
(* go out with the next flush. The bufio.Reader is not: s2c is everything *)
(* the client can read.                                                    *)
(*                                                                         *)
(* The server process follows memcached 1.6.39 (proto_text.c, memcached.c) *)
(* as catalogued in the "Server behaviours" table of README.md. 1.6.39 is  *)
(* the worst case: from 1.6.40 an ms with too many flags has its data      *)
(* swallowed. 1.6.40+ still runs the data of an ms whose flag starts with  *)
(* a byte that is neither a letter nor a digit; the client rejects that    *)
(* flag (an "invalid" request).                                            *)
(*   - one reply per request, any return code doc/protocol.txt lists for  *)
(*     the command and its flags (Produces); the q flag suppresses the     *)
(*     nominal one (mg: EN, ms: HD, md: HD); errors are never suppressed;  *)
(*   - SERVER_ERROR as the single reply (ms swallows its data block);      *)
(*   - SERVER_ERROR then close, dropping unread input (out of memory       *)
(*     reading a request);                                                 *)
(*   - an ms with 17+ flag tokens: CLIENT_ERROR, then the data block is    *)
(*     run as command lines, producing replies to no request;              *)
(*   - a command line over 2048 bytes: close without a reply;              *)
(*   - an mg with b and k, up to 1.6.45: the key returned raw, which can   *)
(*     hold a CRLF and split the reply in two (SPLIT, then a fragment that *)
(*     reads as a reply to no request);                                    *)
(*   - the peer going away at any time, possibly mid-reply (truncated);    *)
(*   - any delay: the client's deadline can fire whenever it waits.        *)
(* Not modelled: flush_all, stats (ExecuteStats destroys the              *)
(* connection on any error), extstore, TLS.                                *)
(*                                                                         *)
(* Mutant is a set of seeded bugs ({} for the real code); each           *)
(* ConnSync.mutant-*.cfg must be caught. A guard that only backs up another *)
(* is checked with that other guard seeded away too.                       *)
(*   "parse_error_reusable"  a *ParseError keeps the connection           *)
(*   "client_error_reusable" a *ClientError keeps the connection          *)
(*   "release_on_timeout"    a socket timeout keeps the connection         *)
(*   "no_batch_bound"        ExecuteBatch appends past len(reqs)           *)
(*   "lazy_batch_validation" ExecuteBatch validates each request as it     *)
(*                           writes it, not all of them first              *)
(*   "accept_unframeable"    quiet requests and a caller's mn are sent, as *)
(*                           before the F1 fix                             *)
(*   "read_past_ms_error"    ExecuteBatch reads on after an ms answered    *)
(*                           with CLIENT_ERROR or ERROR, as before the F5  *)
(*                           fix                                           *)
(*   "drain_hides_error"     checkDrained also runs after a reply whose    *)
(*                           error closes the connection, as before #196's *)
(*                           review fix                                    *)
(*   "mg_cas_rejects_hd"     an mg with C and v does not accept HD, as     *)
(*                           before #200                                   *)
(*   "keep_on_parse_error"   a server's batch that fails still hands over  *)
(*                           the replies it read: per-server salvage, the  *)
(*                           choice partial batch results did not make     *)
(*   "accept_raw_key"        a raw key returned for a base64-key request   *)
(*                           is accepted, as before #195                   *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    MaxOps,       \* operations run on the connection
    MaxBatch,     \* requests per batch
    MaxInjected,  \* replies to no request after a too_many ms
    Mutant        \* a set of seeded bugs, see above

MutantNames == {"parse_error_reusable", "client_error_reusable",
                "release_on_timeout", "no_batch_bound", "lazy_batch_validation",
                "accept_unframeable", "read_past_ms_error",
                "drain_hides_error", "mg_cas_rejects_hd",
                "keep_on_parse_error", "accept_raw_key"}
ASSUME Mutant \subseteq MutantNames

Seeded(m) == m \in Mutant

(***************************************************************************)
(* Requests. flaw is what is unusual about one:                           *)
(*   "none"     well formed                                                *)
(*   "invalid"  rejected by meta.ValidateRequest, nothing written          *)
(*   "too_many" an ms with 17+ flag tokens (nothing in the client stops it) *)
(*   "long"     a command line over 2048 bytes (nothing stops it either)   *)
(* cmd is the command with the flags that change its replies:            *)
(*   "mg"  mg with v, as Get and MultiGet send it                          *)
(*   "mgc" mg with C and v, through Execute (Commands never sends it)      *)
(*   "ma"  ma with v, as Increment and Decrement send it                   *)
(*   "mgb" mg with b, k and v, through Execute (Commands never sends b)    *)
(***************************************************************************)
Shape(c, q, f) == [cmd |-> c, quiet |-> q, flaw |-> f]

\* Commands.Get/Set/Delete/Increment, ServerPool.Execute, and Ping (mn,
\* which skips checkExecutable). A caller can build a quiet request; it is
\* rejected.
SingleShapes ==
    { Shape("mg", FALSE, "none"), Shape("ms", FALSE, "none"),
      Shape("md", FALSE, "none"), Shape("mn", FALSE, "none"),
      Shape("mgc", FALSE, "none"), Shape("ma", FALSE, "none"),
      Shape("mgb", FALSE, "none"), Shape("mg", TRUE, "none"),
      Shape("ms", FALSE, "too_many"), Shape("mg", FALSE, "long"),
      Shape("mg", FALSE, "invalid") }

\* What Commands.MultiGet/MultiSet/MultiDelete build.
CommandsBatchShapes ==
    { Shape("mg", FALSE, "none"), Shape("ms", FALSE, "none"),
      Shape("md", FALSE, "none") }

\* What a caller can pass to ServerPool.ExecuteBatch: anything, quiet requests
\* and mn included. checkExecutable rejects those two before writing.
PoolBatchShapes ==
    SingleShapes \cup { Shape("ms", TRUE, "none"), Shape("md", TRUE, "none") }

Req(s, id) == [cmd |-> s.cmd, quiet |-> s.quiet, flaw |-> s.flaw, id |-> id]

\* ExecuteBatch's end-of-batch marker. Request ids start at 1.
\* No request gets NoRequest: ids stay below it.
Marker == Req(Shape("mn", FALSE, "none"), 0)
NoRequest == MaxOps * MaxBatch + 1

SeqsUpTo(S, lo, hi) == UNION {[1..k -> S] : k \in lo..hi}

(***************************************************************************)
(* Replies: for is the id of the request that produced it, 0 for the    *)
(* marker, NoRequest for a reply to no request.                            *)
(***************************************************************************)
\* ABORTED is not a server reply: ExecuteBatch gives it (ErrBatchAborted) to
\* each request after an ms answered with CLIENT_ERROR or ERROR.
Errors == {"CLIENT_ERROR", "SERVER_ERROR", "ERROR", "ABORTED"}

\* Return codes doc/protocol.txt gives for a well-formed request. Written
\* from the document, not from the client: Allowed is the client's side, and
\* a code here that Allowed lacks is a good reply the client throws away.
\*   mg:  VA with v, EN on a miss; with C, "do not send value if matches"
\*        (HD, memcached 1.6.40+);
\*   ms:  HD, NS, EX, NF;
\*   md:  HD, NF, EX;
\*   ma:  VA with v, NF, NS (not created after a miss), EX;
\*   mn:  MN.
Produces(cmd) ==
    CASE cmd = "mg"  -> {"VA", "EN"}
      [] cmd = "mgb" -> {"VA", "EN"}
      [] cmd = "mgc" -> {"VA", "HD", "EN"}
      [] cmd = "ms"  -> {"HD", "NS", "EX", "NF"}
      [] cmd = "md"  -> {"HD", "NF", "EX"}
      [] cmd = "ma"  -> {"VA", "NF", "NS", "EX"}
      [] cmd = "mn"  -> {"MN"}

\* Nominal statuses the q flag suppresses.
Suppressed(cmd) ==
    CASE cmd = "mg"  -> {"EN"}
      [] cmd = "mgb" -> {"EN"}
      [] cmd = "mgc" -> {"EN"}
      [] cmd = "ms"  -> {"HD"}
      [] cmd = "md"  -> {"HD"}
      [] cmd = "ma"  -> {"HD"}
      [] cmd = "mn"  -> {}

\* meta.statusAllowed, read from the Go code.
Allowed(cmd) ==
    CASE cmd = "mg"  -> {"VA", "EN"}
      [] cmd = "mgb" -> IF Seeded("accept_raw_key") THEN {"VA", "EN", "SPLIT"}
                                                  ELSE {"VA", "EN"}
      [] cmd = "mgc" -> IF Seeded("mg_cas_rejects_hd") THEN {"VA", "EN"}
                                                     ELSE {"HD", "VA", "EN"}
      [] cmd = "ms"  -> {"HD", "NS", "EX", "NF"}
      [] cmd = "md"  -> {"HD", "NF", "EX", "NS"}
      [] cmd = "ma"  -> {"VA", "NF", "NS", "EX"}
      [] cmd = "mn"  -> {"MN"}

\* What running a data block as command lines can answer.
InjectedStatuses == {"VA", "HD", "MN", "ERROR"}

\* What the rest of a raw key after its CRLF can read as (S12).
SplitTails == {"VA", "EN"}

(***************************************************************************)
(* Client errors and the reuse decision.                                  *)
(***************************************************************************)
ErrKind(st) ==
    CASE st = "CLIENT_ERROR" -> "client"
      [] st = "SERVER_ERROR" -> "server"
      [] st = "ERROR"        -> "generic"
      [] st = "ABORTED"      -> "aborted"

\* meta.ShouldCloseConnection, and its conservative true for untyped errors
\* (io.EOF, net timeouts).
ShouldClose(e) ==
    CASE e = "none"    -> FALSE
      [] e = "invalid" -> FALSE
      [] e = "server"  -> FALSE
      [] e = "client"  -> ~Seeded("client_error_reusable")
      [] e = "generic" -> TRUE
      [] e = "parse"   -> ~Seeded("parse_error_reusable")
      [] e = "timeout" -> ~Seeded("release_on_timeout")
      [] e = "eof"     -> TRUE
      [] e = "aborted" -> TRUE

\* An error reply r that closes the connection, produced for a request in qs.
ClosingErrorFor(r, qs) ==
    r.st \in Errors /\ ShouldClose(ErrKind(r.st)) /\ \E k \in DOMAIN qs : r.for = qs[k].id

\* Reply r, read at position p of a batch of qs, is not the one produced for
\* the request at p.
\* A SPLIT reply is the first half of one: the rest follows as another.
Skewed(r, p, qs) == p > Len(qs) \/ r.for # qs[p].id \/ r.st = "SPLIT"

\* A reply in rs carries an error that closes the connection.
ClosingReply(rs) == \E k \in DOMAIN rs : rs[k].st \in Errors /\ ShouldClose(ErrKind(rs[k].st))

HasQuiet(rs) == \E k \in DOMAIN rs : rs[k].quiet

\* checkExecutable: requests that cannot be matched to exactly one reply.
Unframeable(r) == r.quiet \/ r.cmd = "mn"
Checked == ~Seeded("accept_unframeable")

\* abortsBatch: reply r to request q ends the batch.
AbortsBatch(q, r) ==
    ~Seeded("read_past_ms_error") /\ q.cmd = "ms" /\ r.st \in {"CLIENT_ERROR", "ERROR"}

\* The ErrBatchAborted placeholders for the n requests left unread.
Aborted(n) == [k \in 1..n |-> [for |-> NoRequest, st |-> "ABORTED"]]

(* --algorithm ConnSync

variables
    wbuf = <<>>,         \* written, not flushed (bufio.Writer)
    c2s = <<>>,          \* flushed, not yet read by the server
    s2c = <<>>,          \* sent by the server, not yet read by the client
    peerClosed = FALSE,  \* the server side is gone
    nextId = 1,
    ops = 0,
    \* Non-error replies handed to a caller, with the request they answered.
    delivered = {};

define
    \* The connection owes nothing: safe to hand to the next operation.
    Clean == wbuf = <<>> /\ c2s = <<>> /\ s2c = <<>>
end define;

macro destroy() begin
    wbuf := <<>>;
    c2s := <<>>;
    s2c := <<>>;
    peerClosed := FALSE;
end macro;

process client = "client"
variables
    layer = "none",
    reqs = <<>>,
    resps = <<>>,
    i = 1,
    err = "none",
    \* Ghosts for A4 and A5, per operation: a reply read was not produced
    \* for the request it was matched to, or bytes followed the last one
    \* (skew); a reply was cut short (cut); a reply read while the stream
    \* was in step was an error that closes the connection (closingErr).
    skew = FALSE,
    cut = FALSE,
    closingErr = FALSE;
begin
Loop:
    while ops < MaxOps do
    Acquire:
        \* acquireHealthy probes a connection idle for IdleConnCheckAfter;
        \* one that cycled recently is trusted without a probe.
        either
            skip;
        or
            if s2c # <<>> \/ peerClosed then
                destroy();
            end if;
        end either;
    Choose:
        ops := ops + 1;
        err := "none";
        resps := <<>>;
        skew := FALSE;
        cut := FALSE;
        closingErr := FALSE;
        either
            with s \in SingleShapes do
                reqs := <<Req(s, nextId)>>;
            end with;
            layer := "single";
        or
            with b \in SeqsUpTo(CommandsBatchShapes, 1, MaxBatch) do
                reqs := [k \in DOMAIN b |-> Req(b[k], nextId + k - 1)];
            end with;
            layer := "commands_batch";
        or
            with b \in SeqsUpTo(PoolBatchShapes, 1, MaxBatch) do
                reqs := [k \in DOMAIN b |-> Req(b[k], nextId + k - 1)];
            end with;
            layer := "pool_batch";
        end either;
    Assign:
        nextId := nextId + Len(reqs);
        if layer = "single" then
            goto SValidate;
        else
            goto BValidate;
        end if;

    \* ---- Connection.Execute ------------------------------------------
    SValidate:
        \* checkExecutable and meta.WriteRequest reject before writing
        \* anything (the single mn is Ping, which skips checkExecutable).
        if reqs[1].flaw = "invalid" \/ (Checked /\ reqs[1].quiet) then
            err := "invalid";
            goto Finish;
        end if;
    SWrite:
        wbuf := Append(wbuf, reqs[1]);
    SFlush:
        c2s := c2s \o wbuf;
        wbuf := <<>>;
    SRead:
        either
            await s2c # <<>>;
            with r = Head(s2c), arrived \in BOOLEAN do
                s2c := Tail(s2c);
                \* Nothing else is owed on the connection: bytes that follow
                \* the reply are out of step.
                skew := Skewed(r, 1, reqs) \/ (arrived /\ s2c # <<>>);
                cut := r.st = "TRUNC";
                closingErr := ClosingErrorFor(r, reqs);
                if r.st = "TRUNC" then
                    err := "parse";
                elsif r.st \in Errors then
                    \* resp.Error: fn runs, connErr is the protocol error.
                    \* checkDrained is skipped when that error closes the
                    \* connection anyway.
                    if (Seeded("drain_hides_error") \/ ~ShouldClose(ErrKind(r.st)))
                       /\ arrived /\ s2c # <<>> then
                        err := "parse";
                    else
                        err := ErrKind(r.st);
                    end if;
                elsif r.st \notin Allowed(reqs[1].cmd) then
                    err := "parse"; \* meta.ValidateResponse
                elsif arrived /\ s2c # <<>> then
                    err := "parse"; \* checkDrained, before fn
                else
                    delivered := delivered \cup {[req |-> reqs[1].id, rep |-> r]};
                end if;
            end with;
        or
            await s2c = <<>> /\ peerClosed;
            err := "eof";
        or
            await s2c = <<>>;
            err := "timeout";
        end either;
        goto Finish;

    \* ---- Connection.ExecuteBatch -------------------------------------
    BValidate:
        if Checked /\ \E k \in DOMAIN reqs : Unframeable(reqs[k]) then
            err := "invalid";
            goto Finish;
        elsif ~Seeded("lazy_batch_validation") /\ \E k \in DOMAIN reqs : reqs[k].flaw = "invalid" then
            err := "invalid";
            goto Finish;
        else
            i := 1;
        end if;
    BWrite:
        while i <= Len(reqs) do
            if reqs[i].flaw = "invalid" then
                \* Only reachable with lazy_batch_validation.
                err := "invalid";
                goto Finish;
            else
                wbuf := Append(wbuf, reqs[i]);
                i := i + 1;
            end if;
        end while;
    BMarker:
        wbuf := Append(wbuf, Marker);
    BFlush:
        c2s := c2s \o wbuf;
        wbuf := <<>>;
    BRead:
        either
            await s2c # <<>>;
            with r = Head(s2c), arrived \in BOOLEAN do
                s2c := Tail(s2c);
                \* An error reply counts for A5 only while the stream is
                \* still in step: read before skew is updated.
                closingErr := closingErr \/ (ClosingErrorFor(r, reqs) /\ ~skew
                                             /\ ~Skewed(r, Len(resps) + 1, reqs));
                \* The marker answers the mn the client added (id 0); bytes
                \* after it are out of step.
                skew := skew \/ IF r.st = "MN" THEN r.for # 0 \/ (arrived /\ s2c # <<>>)
                                               ELSE Skewed(r, Len(resps) + 1, reqs);
                cut := r.st = "TRUNC";
                if r.st = "TRUNC" then
                    err := "parse";
                    goto Finish;
                elsif r.st = "MN" then
                    if arrived /\ s2c # <<>>
                       /\ (Seeded("drain_hides_error") \/ ~ClosingReply(resps)) then
                        err := "parse"; \* checkDrained
                        goto Finish;
                    else
                        goto BCheck;
                    end if;
                elsif Len(resps) = Len(reqs) /\ ~Seeded("no_batch_bound") then
                    err := "parse";
                    goto Finish;
                elsif Len(resps) < Len(reqs) /\ AbortsBatch(reqs[Len(resps) + 1], r) then
                    \* The rest of the stream may answer the ms value's
                    \* commands: it is left unread. Like the marker, the abort
                    \* reaches checkDrained, which a closing reply skips.
                    resps := Append(resps, r) \o Aborted(Len(reqs) - Len(resps) - 1);
                    if arrived /\ s2c # <<>>
                       /\ (Seeded("drain_hides_error") \/ ~ClosingReply(resps)) then
                        err := "parse"; \* checkDrained
                        goto Finish;
                    else
                        goto BCheck;
                    end if;
                else
                    resps := Append(resps, r);
                    goto BRead;
                end if;
            end with;
        or
            await s2c = <<>> /\ peerClosed;
            err := "eof";
            goto Finish;
        or
            await s2c = <<>>;
            err := "timeout";
            goto Finish;
        end either;
    BCheck:
        if ~HasQuiet(reqs) then
            if Len(resps) # Len(reqs) then
                err := "parse";
                goto Finish;
            elsif \E k \in DOMAIN resps :
                    resps[k].st \notin Errors /\ resps[k].st \notin Allowed(reqs[k].cmd) then
                err := "parse";
                goto Finish;
            end if;
        end if;
    BConsume:
        \* execBatchDirect: destroy when a reply carries a closing error.
        with closing = {ErrKind(resps[k].st) : k \in {k \in DOMAIN resps : resps[k].st \in Errors}} do
            if \E e \in closing : ShouldClose(e) then
                err := CHOOSE e \in closing : ShouldClose(e);
            end if;
        end with;
        \* Positional results, as promised without quiet requests. Commands
        \* keeps them too: an error reply leaves only its request unanswered.
        if ~HasQuiet(reqs) then
            delivered := delivered \cup
                {[req |-> reqs[k].id, rep |-> resps[k]] :
                    k \in {k \in DOMAIN resps : resps[k].st \notin Errors}};
        end if;

    \* ---- ServerPool.Execute / execBatchDirect: release or destroy -----
    Finish:
        \* A failed server batch hands over nothing (no per-server
        \* salvage): its replies may belong to other requests.
        if Seeded("keep_on_parse_error") /\ layer # "single" /\ err # "none" then
            delivered := delivered \cup
                {[req |-> reqs[k].id, rep |-> resps[k]] :
                    k \in {k \in DOMAIN resps : resps[k].st \notin Errors}};
        end if;
        if ShouldClose(err) then
            destroy();
            goto Loop;
        end if;
    Release:
        skip;
    end while;
end process;

process server = "server"
begin
Serve:
    while TRUE do
        either
            await c2s # <<>> /\ ~peerClosed;
            with r = Head(c2s) do
                if r.flaw = "long" then
                    \* No newline within 2048 bytes: memcached closes.
                    c2s := <<>>;
                    peerClosed := TRUE;
                elsif r.flaw = "too_many" then
                    \* CLIENT_ERROR without swallowing the data block, which
                    \* memcached then reads as command lines.
                    c2s := Tail(c2s);
                    with inj \in SeqsUpTo(InjectedStatuses, 0, MaxInjected) do
                        s2c := s2c \o <<[for |-> r.id, st |-> "CLIENT_ERROR"]>>
                                   \o [k \in DOMAIN inj |-> [for |-> NoRequest, st |-> inj[k]]];
                    end with;
                else
                    either
                        c2s := Tail(c2s);
                        with st \in Produces(r.cmd) do
                            if ~(r.quiet /\ st \in Suppressed(r.cmd)) then
                                s2c := Append(s2c, [for |-> r.id, st |-> st]);
                            end if;
                        end with;
                    or
                        \* S12: a raw key with a CRLF splits the reply.
                        await r.cmd = "mgb";
                        c2s := Tail(c2s);
                        with tl \in SplitTails do
                            s2c := s2c \o <<[for |-> r.id, st |-> "SPLIT"], [for |-> NoRequest, st |-> tl]>>;
                        end with;
                    or
                        await r.cmd # "mn";
                        c2s := Tail(c2s);
                        s2c := Append(s2c, [for |-> r.id, st |-> "SERVER_ERROR"]);
                    or
                        \* Out of memory reading the request: reply, close,
                        \* drop the unread input.
                        await r.cmd # "mn";
                        c2s := <<>>;
                        s2c := Append(s2c, [for |-> r.id, st |-> "SERVER_ERROR"]);
                        peerClosed := TRUE;
                    end either;
                end if;
            end with;
        or
            \* The peer goes away (crash, reset, idle timeout). When it was
            \* answering a request, the reply can be cut short.
            await ~peerClosed;
            either
                skip;
            or
                await c2s # <<>>;
                s2c := Append(s2c, [for |-> Head(c2s).id, st |-> "TRUNC"]);
            end either;
            c2s := <<>>;
            peerClosed := TRUE;
        end either;
    end while;
end process;

end algorithm; *)
\* BEGIN TRANSLATION
VARIABLES wbuf, c2s, s2c, peerClosed, nextId, ops, delivered, pc

(* define statement *)
Clean == wbuf = <<>> /\ c2s = <<>> /\ s2c = <<>>

VARIABLES layer, reqs, resps, i, err, skew, cut, closingErr

vars == << wbuf, c2s, s2c, peerClosed, nextId, ops, delivered, pc, layer, 
           reqs, resps, i, err, skew, cut, closingErr >>

ProcSet == {"client"} \cup {"server"}

Init == (* Global variables *)
        /\ wbuf = <<>>
        /\ c2s = <<>>
        /\ s2c = <<>>
        /\ peerClosed = FALSE
        /\ nextId = 1
        /\ ops = 0
        /\ delivered = {}
        (* Process client *)
        /\ layer = "none"
        /\ reqs = <<>>
        /\ resps = <<>>
        /\ i = 1
        /\ err = "none"
        /\ skew = FALSE
        /\ cut = FALSE
        /\ closingErr = FALSE
        /\ pc = [self \in ProcSet |-> CASE self = "client" -> "Loop"
                                        [] self = "server" -> "Serve"]

Loop == /\ pc["client"] = "Loop"
        /\ IF ops < MaxOps
              THEN /\ pc' = [pc EXCEPT !["client"] = "Acquire"]
              ELSE /\ pc' = [pc EXCEPT !["client"] = "Done"]
        /\ UNCHANGED << wbuf, c2s, s2c, peerClosed, nextId, ops, delivered, 
                        layer, reqs, resps, i, err, skew, cut, closingErr >>

Acquire == /\ pc["client"] = "Acquire"
           /\ \/ /\ TRUE
                 /\ UNCHANGED <<wbuf, c2s, s2c, peerClosed>>
              \/ /\ IF s2c # <<>> \/ peerClosed
                       THEN /\ wbuf' = <<>>
                            /\ c2s' = <<>>
                            /\ s2c' = <<>>
                            /\ peerClosed' = FALSE
                       ELSE /\ TRUE
                            /\ UNCHANGED << wbuf, c2s, s2c, peerClosed >>
           /\ pc' = [pc EXCEPT !["client"] = "Choose"]
           /\ UNCHANGED << nextId, ops, delivered, layer, reqs, resps, i, err, 
                           skew, cut, closingErr >>

Choose == /\ pc["client"] = "Choose"
          /\ ops' = ops + 1
          /\ err' = "none"
          /\ resps' = <<>>
          /\ skew' = FALSE
          /\ cut' = FALSE
          /\ closingErr' = FALSE
          /\ \/ /\ \E s \in SingleShapes:
                     reqs' = <<Req(s, nextId)>>
                /\ layer' = "single"
             \/ /\ \E b \in SeqsUpTo(CommandsBatchShapes, 1, MaxBatch):
                     reqs' = [k \in DOMAIN b |-> Req(b[k], nextId + k - 1)]
                /\ layer' = "commands_batch"
             \/ /\ \E b \in SeqsUpTo(PoolBatchShapes, 1, MaxBatch):
                     reqs' = [k \in DOMAIN b |-> Req(b[k], nextId + k - 1)]
                /\ layer' = "pool_batch"
          /\ pc' = [pc EXCEPT !["client"] = "Assign"]
          /\ UNCHANGED << wbuf, c2s, s2c, peerClosed, nextId, delivered, i >>

Assign == /\ pc["client"] = "Assign"
          /\ nextId' = nextId + Len(reqs)
          /\ IF layer = "single"
                THEN /\ pc' = [pc EXCEPT !["client"] = "SValidate"]
                ELSE /\ pc' = [pc EXCEPT !["client"] = "BValidate"]
          /\ UNCHANGED << wbuf, c2s, s2c, peerClosed, ops, delivered, layer, 
                          reqs, resps, i, err, skew, cut, closingErr >>

SValidate == /\ pc["client"] = "SValidate"
             /\ IF reqs[1].flaw = "invalid" \/ (Checked /\ reqs[1].quiet)
                   THEN /\ err' = "invalid"
                        /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                   ELSE /\ pc' = [pc EXCEPT !["client"] = "SWrite"]
                        /\ err' = err
             /\ UNCHANGED << wbuf, c2s, s2c, peerClosed, nextId, ops, 
                             delivered, layer, reqs, resps, i, skew, cut, 
                             closingErr >>

SWrite == /\ pc["client"] = "SWrite"
          /\ wbuf' = Append(wbuf, reqs[1])
          /\ pc' = [pc EXCEPT !["client"] = "SFlush"]
          /\ UNCHANGED << c2s, s2c, peerClosed, nextId, ops, delivered, layer, 
                          reqs, resps, i, err, skew, cut, closingErr >>

SFlush == /\ pc["client"] = "SFlush"
          /\ c2s' = c2s \o wbuf
          /\ wbuf' = <<>>
          /\ pc' = [pc EXCEPT !["client"] = "SRead"]
          /\ UNCHANGED << s2c, peerClosed, nextId, ops, delivered, layer, reqs, 
                          resps, i, err, skew, cut, closingErr >>

SRead == /\ pc["client"] = "SRead"
         /\ \/ /\ s2c # <<>>
               /\ LET r == Head(s2c) IN
                    \E arrived \in BOOLEAN:
                      /\ s2c' = Tail(s2c)
                      /\ skew' = (Skewed(r, 1, reqs) \/ (arrived /\ s2c' # <<>>))
                      /\ cut' = (r.st = "TRUNC")
                      /\ closingErr' = ClosingErrorFor(r, reqs)
                      /\ IF r.st = "TRUNC"
                            THEN /\ err' = "parse"
                                 /\ UNCHANGED delivered
                            ELSE /\ IF r.st \in Errors
                                       THEN /\ IF (Seeded("drain_hides_error") \/ ~ShouldClose(ErrKind(r.st)))
                                                  /\ arrived /\ s2c' # <<>>
                                                  THEN /\ err' = "parse"
                                                  ELSE /\ err' = ErrKind(r.st)
                                            /\ UNCHANGED delivered
                                       ELSE /\ IF r.st \notin Allowed(reqs[1].cmd)
                                                  THEN /\ err' = "parse"
                                                       /\ UNCHANGED delivered
                                                  ELSE /\ IF arrived /\ s2c' # <<>>
                                                             THEN /\ err' = "parse"
                                                                  /\ UNCHANGED delivered
                                                             ELSE /\ delivered' = (delivered \cup {[req |-> reqs[1].id, rep |-> r]})
                                                                  /\ err' = err
            \/ /\ s2c = <<>> /\ peerClosed
               /\ err' = "eof"
               /\ UNCHANGED <<s2c, delivered, skew, cut, closingErr>>
            \/ /\ s2c = <<>>
               /\ err' = "timeout"
               /\ UNCHANGED <<s2c, delivered, skew, cut, closingErr>>
         /\ pc' = [pc EXCEPT !["client"] = "Finish"]
         /\ UNCHANGED << wbuf, c2s, peerClosed, nextId, ops, layer, reqs, 
                         resps, i >>

BValidate == /\ pc["client"] = "BValidate"
             /\ IF Checked /\ \E k \in DOMAIN reqs : Unframeable(reqs[k])
                   THEN /\ err' = "invalid"
                        /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                        /\ i' = i
                   ELSE /\ IF ~Seeded("lazy_batch_validation") /\ \E k \in DOMAIN reqs : reqs[k].flaw = "invalid"
                              THEN /\ err' = "invalid"
                                   /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                                   /\ i' = i
                              ELSE /\ i' = 1
                                   /\ pc' = [pc EXCEPT !["client"] = "BWrite"]
                                   /\ err' = err
             /\ UNCHANGED << wbuf, c2s, s2c, peerClosed, nextId, ops, 
                             delivered, layer, reqs, resps, skew, cut, 
                             closingErr >>

BWrite == /\ pc["client"] = "BWrite"
          /\ IF i <= Len(reqs)
                THEN /\ IF reqs[i].flaw = "invalid"
                           THEN /\ err' = "invalid"
                                /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                                /\ UNCHANGED << wbuf, i >>
                           ELSE /\ wbuf' = Append(wbuf, reqs[i])
                                /\ i' = i + 1
                                /\ pc' = [pc EXCEPT !["client"] = "BWrite"]
                                /\ err' = err
                ELSE /\ pc' = [pc EXCEPT !["client"] = "BMarker"]
                     /\ UNCHANGED << wbuf, i, err >>
          /\ UNCHANGED << c2s, s2c, peerClosed, nextId, ops, delivered, layer, 
                          reqs, resps, skew, cut, closingErr >>

BMarker == /\ pc["client"] = "BMarker"
           /\ wbuf' = Append(wbuf, Marker)
           /\ pc' = [pc EXCEPT !["client"] = "BFlush"]
           /\ UNCHANGED << c2s, s2c, peerClosed, nextId, ops, delivered, layer, 
                           reqs, resps, i, err, skew, cut, closingErr >>

BFlush == /\ pc["client"] = "BFlush"
          /\ c2s' = c2s \o wbuf
          /\ wbuf' = <<>>
          /\ pc' = [pc EXCEPT !["client"] = "BRead"]
          /\ UNCHANGED << s2c, peerClosed, nextId, ops, delivered, layer, reqs, 
                          resps, i, err, skew, cut, closingErr >>

BRead == /\ pc["client"] = "BRead"
         /\ \/ /\ s2c # <<>>
               /\ LET r == Head(s2c) IN
                    \E arrived \in BOOLEAN:
                      /\ s2c' = Tail(s2c)
                      /\ closingErr' = (closingErr \/ (ClosingErrorFor(r, reqs) /\ ~skew
                                                       /\ ~Skewed(r, Len(resps) + 1, reqs)))
                      /\ skew' = (skew \/ IF r.st = "MN" THEN r.for # 0 \/ (arrived /\ s2c' # <<>>)
                                                         ELSE Skewed(r, Len(resps) + 1, reqs))
                      /\ cut' = (r.st = "TRUNC")
                      /\ IF r.st = "TRUNC"
                            THEN /\ err' = "parse"
                                 /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                                 /\ resps' = resps
                            ELSE /\ IF r.st = "MN"
                                       THEN /\ IF arrived /\ s2c' # <<>>
                                                  /\ (Seeded("drain_hides_error") \/ ~ClosingReply(resps))
                                                  THEN /\ err' = "parse"
                                                       /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                                                  ELSE /\ pc' = [pc EXCEPT !["client"] = "BCheck"]
                                                       /\ err' = err
                                            /\ resps' = resps
                                       ELSE /\ IF Len(resps) = Len(reqs) /\ ~Seeded("no_batch_bound")
                                                  THEN /\ err' = "parse"
                                                       /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                                                       /\ resps' = resps
                                                  ELSE /\ IF Len(resps) < Len(reqs) /\ AbortsBatch(reqs[Len(resps) + 1], r)
                                                             THEN /\ resps' = Append(resps, r) \o Aborted(Len(reqs) - Len(resps) - 1)
                                                                  /\ IF arrived /\ s2c' # <<>>
                                                                        /\ (Seeded("drain_hides_error") \/ ~ClosingReply(resps'))
                                                                        THEN /\ err' = "parse"
                                                                             /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                                                                        ELSE /\ pc' = [pc EXCEPT !["client"] = "BCheck"]
                                                                             /\ err' = err
                                                             ELSE /\ resps' = Append(resps, r)
                                                                  /\ pc' = [pc EXCEPT !["client"] = "BRead"]
                                                                  /\ err' = err
            \/ /\ s2c = <<>> /\ peerClosed
               /\ err' = "eof"
               /\ pc' = [pc EXCEPT !["client"] = "Finish"]
               /\ UNCHANGED <<s2c, resps, skew, cut, closingErr>>
            \/ /\ s2c = <<>>
               /\ err' = "timeout"
               /\ pc' = [pc EXCEPT !["client"] = "Finish"]
               /\ UNCHANGED <<s2c, resps, skew, cut, closingErr>>
         /\ UNCHANGED << wbuf, c2s, peerClosed, nextId, ops, delivered, layer, 
                         reqs, i >>

BCheck == /\ pc["client"] = "BCheck"
          /\ IF ~HasQuiet(reqs)
                THEN /\ IF Len(resps) # Len(reqs)
                           THEN /\ err' = "parse"
                                /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                           ELSE /\ IF \E k \in DOMAIN resps :
                                        resps[k].st \notin Errors /\ resps[k].st \notin Allowed(reqs[k].cmd)
                                      THEN /\ err' = "parse"
                                           /\ pc' = [pc EXCEPT !["client"] = "Finish"]
                                      ELSE /\ pc' = [pc EXCEPT !["client"] = "BConsume"]
                                           /\ err' = err
                ELSE /\ pc' = [pc EXCEPT !["client"] = "BConsume"]
                     /\ err' = err
          /\ UNCHANGED << wbuf, c2s, s2c, peerClosed, nextId, ops, delivered, 
                          layer, reqs, resps, i, skew, cut, closingErr >>

BConsume == /\ pc["client"] = "BConsume"
            /\ LET closing == {ErrKind(resps[k].st) : k \in {k \in DOMAIN resps : resps[k].st \in Errors}} IN
                 IF \E e \in closing : ShouldClose(e)
                    THEN /\ err' = (CHOOSE e \in closing : ShouldClose(e))
                    ELSE /\ TRUE
                         /\ err' = err
            /\ IF ~HasQuiet(reqs)
                  THEN /\ delivered' = (         delivered \cup
                                        {[req |-> reqs[k].id, rep |-> resps[k]] :
                                            k \in {k \in DOMAIN resps : resps[k].st \notin Errors}})
                  ELSE /\ TRUE
                       /\ UNCHANGED delivered
            /\ pc' = [pc EXCEPT !["client"] = "Finish"]
            /\ UNCHANGED << wbuf, c2s, s2c, peerClosed, nextId, ops, layer, 
                            reqs, resps, i, skew, cut, closingErr >>

Finish == /\ pc["client"] = "Finish"
          /\ IF Seeded("keep_on_parse_error") /\ layer # "single" /\ err # "none"
                THEN /\ delivered' = (         delivered \cup
                                      {[req |-> reqs[k].id, rep |-> resps[k]] :
                                          k \in {k \in DOMAIN resps : resps[k].st \notin Errors}})
                ELSE /\ TRUE
                     /\ UNCHANGED delivered
          /\ IF ShouldClose(err)
                THEN /\ wbuf' = <<>>
                     /\ c2s' = <<>>
                     /\ s2c' = <<>>
                     /\ peerClosed' = FALSE
                     /\ pc' = [pc EXCEPT !["client"] = "Loop"]
                ELSE /\ pc' = [pc EXCEPT !["client"] = "Release"]
                     /\ UNCHANGED << wbuf, c2s, s2c, peerClosed >>
          /\ UNCHANGED << nextId, ops, layer, reqs, resps, i, err, skew, cut, 
                          closingErr >>

Release == /\ pc["client"] = "Release"
           /\ TRUE
           /\ pc' = [pc EXCEPT !["client"] = "Loop"]
           /\ UNCHANGED << wbuf, c2s, s2c, peerClosed, nextId, ops, delivered, 
                           layer, reqs, resps, i, err, skew, cut, closingErr >>

client == Loop \/ Acquire \/ Choose \/ Assign \/ SValidate \/ SWrite
             \/ SFlush \/ SRead \/ BValidate \/ BWrite \/ BMarker \/ BFlush
             \/ BRead \/ BCheck \/ BConsume \/ Finish \/ Release

Serve == /\ pc["server"] = "Serve"
         /\ \/ /\ c2s # <<>> /\ ~peerClosed
               /\ LET r == Head(c2s) IN
                    IF r.flaw = "long"
                       THEN /\ c2s' = <<>>
                            /\ peerClosed' = TRUE
                            /\ s2c' = s2c
                       ELSE /\ IF r.flaw = "too_many"
                                  THEN /\ c2s' = Tail(c2s)
                                       /\ \E inj \in SeqsUpTo(InjectedStatuses, 0, MaxInjected):
                                            s2c' = s2c \o <<[for |-> r.id, st |-> "CLIENT_ERROR"]>>
                                                       \o [k \in DOMAIN inj |-> [for |-> NoRequest, st |-> inj[k]]]
                                       /\ UNCHANGED peerClosed
                                  ELSE /\ \/ /\ c2s' = Tail(c2s)
                                             /\ \E st \in Produces(r.cmd):
                                                  IF ~(r.quiet /\ st \in Suppressed(r.cmd))
                                                     THEN /\ s2c' = Append(s2c, [for |-> r.id, st |-> st])
                                                     ELSE /\ TRUE
                                                          /\ s2c' = s2c
                                             /\ UNCHANGED peerClosed
                                          \/ /\ r.cmd = "mgb"
                                             /\ c2s' = Tail(c2s)
                                             /\ \E tl \in SplitTails:
                                                  s2c' = s2c \o <<[for |-> r.id, st |-> "SPLIT"], [for |-> NoRequest, st |-> tl]>>
                                             /\ UNCHANGED peerClosed
                                          \/ /\ r.cmd # "mn"
                                             /\ c2s' = Tail(c2s)
                                             /\ s2c' = Append(s2c, [for |-> r.id, st |-> "SERVER_ERROR"])
                                             /\ UNCHANGED peerClosed
                                          \/ /\ r.cmd # "mn"
                                             /\ c2s' = <<>>
                                             /\ s2c' = Append(s2c, [for |-> r.id, st |-> "SERVER_ERROR"])
                                             /\ peerClosed' = TRUE
            \/ /\ ~peerClosed
               /\ \/ /\ TRUE
                     /\ s2c' = s2c
                  \/ /\ c2s # <<>>
                     /\ s2c' = Append(s2c, [for |-> Head(c2s).id, st |-> "TRUNC"])
               /\ c2s' = <<>>
               /\ peerClosed' = TRUE
         /\ pc' = [pc EXCEPT !["server"] = "Serve"]
         /\ UNCHANGED << wbuf, nextId, ops, delivered, layer, reqs, resps, i, 
                         err, skew, cut, closingErr >>

server == Serve

Next == client \/ server

Spec == Init /\ [][Next]_vars

\* END TRANSLATION

\* A1: every non-error reply a caller receives was produced for its request.
NoMisattribution == \A d \in delivered : d.rep.for = d.req

\* A2: a connection goes back to the pool owing nothing.
ReleasedIsClean == pc["client"] = "Release" => Clean

\* A3: a batch never holds more replies than it sent requests.
BatchBound == Len(resps) <= Len(reqs)

\* A1 to A3 only check that nothing wrong gets through. A4 and A5 check the
\* other way: that the client's guards do not throw away what is right.

\* A4: on a stream in step, a reply the protocol allows for the request never
\* becomes a parse error. Every reply the server produces for a request is in
\* Produces, so a parse error without skew or a cut reply rejected a good one.
NoFalseReject == pc["client"] = "Finish" /\ err = "parse" => skew \/ cut

\* A5: when the server answers a request with an error that closes the
\* connection, and the stream was in step up to that reply, the caller gets
\* that error, not a parse error, unless a reply was cut short. An error reply
\* read after the stream went out of step is not known to be the request's
\* own. (An error that keeps the connection, followed by stray bytes, does
\* become a parse error: it is what closes the connection.)
ErrorKept == pc["client"] = "Finish" /\ err = "parse" /\ closingErr => cut

=============================================================================
