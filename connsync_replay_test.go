package memcache

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pior/memcache/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConnSyncReplay runs the scenarios of formal/connsync/ConnSync.tla
// against the real ServerPool, Connection and meta parser, and checks the
// model's properties under their names, so that the model and the code cannot
// drift apart unnoticed.
//
// A scenario is one operation, enumerated over request shapes × server
// behaviours × how the replies are split into reads, then a probe on the same
// pool (an mg, or the maintenance Ping) that reads whatever the first one left
// behind. The server is scripted on net.Pipe: one Write is one arrival, and
// the client reads a reply only when it needs it. Every reply carries the id
// of the request it answers, in its opaque and its value. Each scenario runs
// in a testing/synctest bubble, so timeouts cost no real time.
//
// net.Pipe has no raw socket, so netconn.CheckIdle always passes on it: the
// on-acquire probe is disabled here and keeps its own loopback tests.
func TestConnSyncReplay(t *testing.T) {
	scenarios := replayScenarios()
	start := time.Now()

	var mu sync.Mutex
	found := map[string][]string{} // property -> transcripts
	var next atomic.Int64
	t.Run("workers", func(t *testing.T) {
		for w := range runtime.GOMAXPROCS(0) {
			t.Run(strconv.Itoa(w), func(t *testing.T) {
				t.Parallel()
				for i := next.Add(1) - 1; i < int64(len(scenarios)); i = next.Add(1) - 1 {
					for _, v := range runReplay(t, &scenarios[i]) {
						mu.Lock()
						found[v.property] = append(found[v.property], v.transcript)
						mu.Unlock()
					}
				}
			})
		}
	})
	t.Logf("%d scenarios in %v", len(scenarios), time.Since(start).Round(time.Millisecond))

	for _, prop := range []string{"NoMisattribution", "ReleasedIsClean", "BatchBound", "NoFalseReject", "ErrorKept"} {
		if ts := found[prop]; len(ts) > 0 {
			t.Errorf("%s broken in %d scenarios, the shortest:\n%s", prop, len(ts),
				slices.MinFunc(ts, func(a, b string) int { return len(a) - len(b) }))
		}
	}
}

// The replay's timeouts rely on net.Pipe deadlines following the bubble's
// fake clock.
func TestConnSyncReplay_PipeDeadlineInBubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		start := time.Now()
		require.NoError(t, client.SetReadDeadline(start.Add(time.Hour)))

		_, err := client.Read(make([]byte, 1))

		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		assert.Equal(t, time.Hour, time.Since(start))
	})
}

const (
	replayTimeout = time.Second
	// replayLateDelay is past the client's deadline, and before the deadline
	// of the operation that follows a timeout.
	replayLateDelay = replayTimeout * 3 / 2
)

// replayShape is a request shape of the model. codes are the return codes
// memcached's doc/protocol.txt lists for the command and its flags, never
// meta.statusAllowed: a code here that the client refuses is a good reply
// thrown away.
type replayShape struct {
	name     string
	cmd      meta.CmdType
	codes    []string
	quiet    bool
	tooMany  bool // memcached 1.6.39: CLIENT_ERROR, then the value runs as commands
	invalid  bool // rejected by meta.ValidateRequest
	addFlags func(*meta.Request)
}

// rejected reports whether the client refuses the shape before writing it:
// its replies only matter with a seeded bug.
func (sh replayShape) rejected() bool { return sh.quiet || sh.invalid || sh.cmd == meta.CmdNoOp }

// suppressed reports whether the q flag hides code: mg's EN, ms's and md's HD.
func (sh replayShape) suppressed(code string) bool {
	return sh.quiet && (code == "EN" || code == "HD" && sh.cmd != meta.CmdGet)
}

func (sh replayShape) request(id int) *meta.Request {
	if sh.cmd == meta.CmdNoOp {
		return meta.NewRequest(meta.CmdNoOp, "", nil)
	}
	var data []byte
	if sh.cmd == meta.CmdSet {
		data = []byte(replayValue(id))
	}
	req := meta.NewRequest(sh.cmd, "k"+strconv.Itoa(id), data).AddOpaque(strconv.Itoa(id))
	if sh.addFlags != nil {
		sh.addFlags(req)
	}
	if sh.quiet {
		req.AddQuiet()
	}
	return req
}

type behaviourKind int

const (
	replyCode        behaviourKind = iota // one return code
	replyServerError                      // SERVER_ERROR, the stream stays in step
	replyClientError                      // CLIENT_ERROR alone (ma on a non-numeric value)
	// The kinds below end what the server answers in the operation.
	replyServerErrorClose // out of memory reading a request: SERVER_ERROR, close
	replyHangUp           // close without a reply (also a command line over 2048 bytes)
	replyTruncated        // the reply cut short, then close
	replyLate             // the reply comes after the client's deadline
	replyValueRun         // CLIENT_ERROR, then the ms value's command lines answer (inj)
)

type behaviour struct {
	kind behaviourKind
	code string
	inj  []string
}

func (b behaviour) final() bool { return b.kind >= replyServerErrorClose }

func (b behaviour) String() string {
	switch b.kind {
	case replyCode:
		return b.code
	case replyValueRun:
		return fmt.Sprintf("CLIENT_ERROR, then %v to no request", b.inj)
	}
	return [...]string{"", "SERVER_ERROR", "CLIENT_ERROR", "SERVER_ERROR then close", "close", "truncated", "late"}[b.kind]
}

func behavioursFor(sh replayShape) []behaviour {
	var bs []behaviour
	if sh.tooMany {
		injected := []string{"VA", "HD", "MN", "ERROR"}
		bs = append(bs, behaviour{kind: replyValueRun})
		for _, a := range injected {
			bs = append(bs, behaviour{kind: replyValueRun, inj: []string{a}})
			for _, b := range injected {
				bs = append(bs, behaviour{kind: replyValueRun, inj: []string{a, b}})
			}
		}
		return bs
	}
	for _, code := range sh.codes {
		bs = append(bs, behaviour{kind: replyCode, code: code})
	}
	if sh.rejected() {
		return bs
	}
	for _, k := range []behaviourKind{replyServerError, replyServerErrorClose, replyHangUp, replyTruncated, replyLate} {
		bs = append(bs, behaviour{kind: k})
	}
	if sh.cmd != meta.CmdSet { // an ms's CLIENT_ERROR is replyValueRun
		bs = append(bs, behaviour{kind: replyClientError})
	}
	return bs
}

type replySplit int

const (
	splitApart    replySplit = iota // each reply in its own read
	splitTogether                   // the replies to one flush in one read
	splitStray                      // together, then a reply to no request
)

var splitNames = [...]string{"apart", "together", "together, then a stray reply"}

type opKind int

const (
	opExecute      opKind = iota // ServerPool.Execute
	opExecuteBatch               // ServerPool.ExecuteBatch
	opPing                       // ServerPool.checkIdleConnections
)

type replayRequest struct {
	shape replayShape
	b     behaviour
}

type replayOp struct {
	kind  opKind
	reqs  []replayRequest
	split replySplit
}

func (o replayOp) has(f func(replayRequest) bool) bool { return slices.ContainsFunc(o.reqs, f) }

// readsClosingError reports whether the client reads a CLIENT_ERROR the
// server sends for a request: no MN, which it would take for its end marker,
// comes before it.
func (o replayOp) readsClosingError() bool {
	for _, q := range o.reqs {
		switch {
		case q.b.kind == replyClientError || q.b.kind == replyValueRun:
			return true
		case q.shape.cmd == meta.CmdNoOp || slices.Contains(q.b.inj, "MN"):
			return false
		}
	}
	return false
}

type replayScenario struct{ first, probe replayOp }

// request returns request id: ids count from 1 across the two operations.
func (sc *replayScenario) request(id int) replayRequest {
	if id <= len(sc.first.reqs) {
		return sc.first.reqs[id-1]
	}
	return sc.probe.reqs[id-1-len(sc.first.reqs)]
}

func replayScenarios() []replayScenario {
	addV := func(r *meta.Request) { r.AddReturnValue() }
	var (
		mg     = replayShape{name: "mg v", cmd: meta.CmdGet, codes: []string{"VA", "EN"}, addFlags: addV}
		mgCAS  = replayShape{name: "mg C v", cmd: meta.CmdGet, codes: []string{"VA", "HD", "EN"}, addFlags: func(r *meta.Request) { r.AddCAS(1).AddReturnValue() }}
		ms     = replayShape{name: "ms", cmd: meta.CmdSet, codes: []string{"HD", "NS", "EX", "NF"}}
		md     = replayShape{name: "md", cmd: meta.CmdDelete, codes: []string{"HD", "NF", "EX"}}
		ma     = replayShape{name: "ma v", cmd: meta.CmdArithmetic, codes: []string{"VA", "NF", "NS", "EX"}, addFlags: addV}
		mn     = replayShape{name: "mn", cmd: meta.CmdNoOp, codes: []string{"MN"}}
		mgQ    = replayShape{name: "mg v q", cmd: meta.CmdGet, codes: []string{"VA", "EN"}, quiet: true, addFlags: addV}
		msQ    = replayShape{name: "ms q", cmd: meta.CmdSet, codes: []string{"HD", "NS", "EX", "NF"}, quiet: true}
		mdQ    = replayShape{name: "md q", cmd: meta.CmdDelete, codes: []string{"HD", "NF", "EX"}, quiet: true}
		msMany = replayShape{name: "ms T0×17", cmd: meta.CmdSet, tooMany: true, addFlags: func(r *meta.Request) {
			for range 17 {
				r.AddTTL(0)
			}
		}}
		mgBad = replayShape{name: "mg !", cmd: meta.CmdGet, codes: []string{"VA"}, invalid: true, addFlags: func(r *meta.Request) { r.Flags.Add('!') }}
	)
	// Execute gets what Commands sends and what a caller can build (mn alone
	// is Ping, run as a probe); ExecuteBatch also gets quiet requests and mn.
	singleShapes := []replayShape{mg, mgCAS, ms, md, ma, mgQ, msMany, mgBad}
	batchShapes := []replayShape{mg, mgCAS, ms, md, ma, mn, mgQ, msQ, mdQ, msMany, mgBad}

	var firsts []replayOp
	add := func(kind opKind, reqs []replayRequest, splits ...replySplit) {
		for _, sp := range splits {
			if sp != splitStray || !slices.ContainsFunc(reqs, func(q replayRequest) bool { return q.b.final() }) {
				firsts = append(firsts, replayOp{kind: kind, reqs: reqs, split: sp})
			}
		}
	}
	for _, sh := range singleShapes {
		for _, b := range behavioursFor(sh) {
			splits := []replySplit{splitApart, splitStray}
			if len(b.inj) > 0 { // the only way one request gets several replies
				splits = append(splits, splitTogether)
			}
			add(opExecute, []replayRequest{{sh, b}}, splits...)
		}
	}
	// In a batch the client rejects, only the codes matter (under a seeded
	// bug). After a final behaviour, the second request's does not.
	options := func(sh replayShape, rejected bool) []behaviour {
		bs := behavioursFor(sh)
		if rejected && !sh.tooMany {
			bs = slices.DeleteFunc(bs, func(b behaviour) bool { return b.kind != replyCode })
		}
		return bs
	}
	all := []replySplit{splitApart, splitTogether, splitStray}
	for _, s1 := range batchShapes {
		for _, b1 := range options(s1, s1.rejected()) {
			add(opExecuteBatch, []replayRequest{{s1, b1}}, all...)
		}
		for _, s2 := range batchShapes {
			rejected := s1.rejected() || s2.rejected()
			for _, b1 := range options(s1, rejected) {
				b2s := options(s2, rejected)
				if b1.final() {
					b2s = b2s[:1]
				}
				for _, b2 := range b2s {
					add(opExecuteBatch, []replayRequest{{s1, b1}, {s2, b2}}, all...)
				}
			}
		}
	}

	probes := []replayOp{
		{kind: opExecute, reqs: []replayRequest{{mg, behaviour{kind: replyCode, code: "VA"}}}},
		{kind: opPing},
	}
	var scenarios []replayScenario
	for _, first := range firsts {
		for _, probe := range probes {
			scenarios = append(scenarios, replayScenario{first: first, probe: probe})
		}
	}
	return scenarios
}

type violation struct{ property, transcript string }

// replay is one scenario's run: the pool under test, and the scripted server
// behind each connection it dials.
type replay struct {
	sc      *replayScenario
	sp      *ServerPool
	split   atomic.Int32 // of the operation in progress
	reads   atomic.Int32 // replies the client read, counted when they come apart
	wg      sync.WaitGroup
	mu      sync.Mutex
	conns   []*trackedConn
	servers []*scriptedServer
	wire    []string
	nextID  int
	dirty   bool // a connection went back to the pool owing something
	log     strings.Builder
	found   []violation
}

func runReplay(t *testing.T, sc *replayScenario) []violation {
	t.Helper()
	r := &replay{sc: sc, nextID: 1}
	synctest.Test(t, func(t *testing.T) {
		sp, err := NewServerPool("replay:11211", Config{
			MaxConnsPerServer:  1,
			OperationTimeout:   replayTimeout,
			IdleConnCheckAfter: -1,
			Dialer:             dialFunc(r.dial),
		})
		require.NoError(t, err)
		r.sp = sp
		r.run("op1", sc.first)
		r.run("op2", sc.probe)
		sp.Close()
		for _, s := range r.servers {
			_ = s.conn.Close()
		}
		r.wg.Wait() // a late reply may still be on its way
	})
	for i := range r.found {
		r.found[i].transcript = r.log.String() + "  => " + r.found[i].transcript
	}
	return r.found
}

func (r *replay) fail(property, format string, args ...any) {
	r.found = append(r.found, violation{property, property + ": " + fmt.Sprintf(format, args...)})
}

func (r *replay) dial(context.Context, string, string) (net.Conn, error) {
	client, server := net.Pipe()
	s := &scriptedServer{r: r, conn: server, queue: make(chan []int, 16)}
	c := &trackedConn{Conn: client}
	r.mu.Lock()
	r.conns = append(r.conns, c)
	r.servers = append(r.servers, s)
	r.mu.Unlock()
	r.wg.Go(s.read)
	r.wg.Go(s.serve)
	return c, nil
}

// current returns the last connection dialed and its server, if it is open.
func (r *replay) current() (*trackedConn, *scriptedServer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.conns) == 0 || r.conns[len(r.conns)-1].closed.Load() {
		return nil, nil
	}
	return r.conns[len(r.conns)-1], r.servers[len(r.servers)-1]
}

func (r *replay) run(name string, o replayOp) {
	r.split.Store(int32(o.split))
	r.reads.Store(0)
	r.mu.Lock()
	wireStart := len(r.wire)
	r.mu.Unlock()

	ids := make([]int, len(o.reqs))
	reqs := make([]*meta.Request, len(o.reqs))
	desc := make([]string, len(o.reqs))
	for i, q := range o.reqs {
		ids[i], reqs[i] = r.nextID, q.shape.request(r.nextID)
		desc[i] = fmt.Sprintf("%s k%d: %v", q.shape.name, ids[i], q.b)
		r.nextID++
	}
	// The model's ghost variables, over-approximated from the script: the
	// stream is out of step (skew) when the server sends anything but one
	// reply per request; a reply is cut short (cut); the client reads a
	// CLIENT_ERROR produced for a request of this operation (closingErr).
	skew := r.dirty || o.split == splitStray || o.has(func(q replayRequest) bool {
		return len(q.b.inj) > 0 || q.shape.quiet || q.shape.cmd == meta.CmdNoOp
	})
	cut := o.has(func(q replayRequest) bool { return q.b.kind == replyTruncated })
	closingErr := !r.dirty && o.readsClosingError()

	var err error
	var got []string
	switch o.kind {
	case opExecute:
		fmt.Fprintf(&r.log, "%s Execute %s, replies %s\n", name, desc[0], splitNames[o.split])
		err = r.sp.Execute(context.Background(), reqs[0], func(resp *meta.Response) {
			got = append(got, describeResponse(resp))
			if resp.Error == nil && !answersRequest(resp, ids[0]) {
				r.fail("NoMisattribution", "expected the reply to request %d, got %s", ids[0], got[0])
			}
		})
	case opExecuteBatch:
		fmt.Fprintf(&r.log, "%s ExecuteBatch [%s], replies %s\n", name, strings.Join(desc, " | "), splitNames[o.split])
		var resps []*meta.Response
		resps, err = r.sp.ExecuteBatch(context.Background(), reqs)
		for _, resp := range resps {
			got = append(got, describeResponse(resp))
		}
		if len(resps) > len(reqs) {
			r.fail("BatchBound", "expected at most %d responses, got %d", len(reqs), len(resps))
		}
		if n := int(r.reads.Load()); o.split == splitApart && n > len(reqs)+1 {
			r.fail("BatchBound", "expected at most %d replies read (one per request, and the end marker), the client read %d", len(reqs)+1, n)
		}
		// Quiet replies are not positional: the model delivers none.
		if err == nil && !o.has(func(q replayRequest) bool { return q.shape.quiet }) {
			for i, resp := range resps {
				if resp.Error == nil && !answersRequest(resp, ids[i]) {
					r.fail("NoMisattribution", "expected the reply to request %d, got %s", ids[i], got[i])
				}
			}
		}
	case opPing:
		conn, server := r.current()
		fmt.Fprintf(&r.log, "%s maintenance Ping, on an idle connection: %t\n", name, conn != nil)
		serverUp := server != nil && !server.closed.Load()
		r.sp.checkIdleConnections()
		synctest.Wait()
		if conn != nil && conn.closed.Load() && serverUp && !r.dirty {
			r.fail("NoFalseReject", "expected the Ping to keep a connection in step whose server answered MN, it closed it")
		}
	}
	synctest.Wait()

	conn, server := r.current()
	fate := "closed"
	if conn != nil {
		fate = "back in the pool"
	}
	r.mu.Lock()
	fmt.Fprintf(&r.log, "  wire: %s\n  got:  %v err=%v; connection %s\n", strings.Join(r.wire[wireStart:], " "), got, err, fate)
	r.mu.Unlock()

	if _, ok := errors.AsType[*meta.ParseError](err); ok {
		if !skew && !cut {
			r.fail("NoFalseReject", "expected the replies, got a parse error on a stream in step: %v", err)
		}
		if closingErr && !cut {
			r.fail("ErrorKept", "expected the server's CLIENT_ERROR, got a parse error: %v", err)
		}
	}
	if conn != nil {
		if owed := r.owed(server); owed != "" {
			r.fail("ReleasedIsClean", "expected a connection owing nothing back in the pool, it has %s", owed)
			r.dirty = true
		}
	}
}

// owed describes what the idle connection still owes: unflushed or unread
// bytes, or replies the server has yet to send. A server that closed owes
// nothing: the next read gets EOF.
func (r *replay) owed(server *scriptedServer) string {
	var owed []string
	for _, res := range r.sp.pool.AcquireAllIdle() {
		c := res.Value()
		if n := c.Writer.Buffered(); n > 0 {
			owed = append(owed, fmt.Sprintf("%d bytes not flushed", n))
		}
		if n := c.Reader.Buffered(); n > 0 {
			owed = append(owed, fmt.Sprintf("%d bytes unread", n))
		}
		res.ReleaseUnused()
	}
	if !server.closed.Load() && (server.busy.Load() || len(server.queue) > 0) {
		owed = append(owed, "replies still to come")
	}
	return strings.Join(owed, ", ")
}

func replayValue(id int) string { return "v" + strconv.Itoa(id) }

// answersRequest reports whether resp is the reply the server produced for
// request id.
func answersRequest(resp *meta.Response, id int) bool {
	opaque, _ := resp.Flags.Get(meta.FlagOpaque)
	return string(opaque) == strconv.Itoa(id) && (resp.Status != meta.StatusVA || string(resp.Data) == replayValue(id))
}

func describeResponse(resp *meta.Response) string {
	if resp.Error != nil {
		return resp.Error.Error()
	}
	return strings.Join(strings.Fields(fmt.Sprintf("%s %s %s", resp.Status, resp.Flags.String(), resp.Data)), " ")
}
