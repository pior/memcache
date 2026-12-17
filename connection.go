package memcache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/pior/memcache/internal/netconn"
	"github.com/pior/memcache/meta"
)

// NewConnection creates a connection with a per-operation timeout.
// The timeout is a per-operation upper bound: each operation's deadline is the
// earlier of the context deadline and now+timeout (see setDeadline). The cap
// cannot be disabled — a non-positive timeout selects DefaultOperationTimeout,
// so a Connection is never left unbounded against a hung-but-connected peer;
// pass a large explicit value when a long budget is genuinely needed.
func NewConnection(conn net.Conn, timeout time.Duration) *Connection {
	if timeout <= 0 {
		timeout = DefaultOperationTimeout
	}
	return &Connection{
		conn: conn,
		// The reader's buffer size bounds response line reads (see meta.MaxLineSize).
		Reader:         bufio.NewReaderSize(conn, meta.MaxLineSize),
		Writer:         bufio.NewWriter(conn),
		defaultTimeout: timeout,
	}
}

// Connection wraps a network connection with buffered reader and writer for efficient I/O.
type Connection struct {
	conn   net.Conn
	Reader *bufio.Reader
	Writer *bufio.Writer

	// defaultTimeout is a per-operation upper bound on the deadline, capping
	// even a context that has a later (or no) deadline. Always positive:
	// NewConnection resolves non-positive values to DefaultOperationTimeout.
	defaultTimeout time.Duration

	// response is the connection-owned destination for single-request Execute
	// calls. Decoding every response into it lets ReadResponse reuse the Data
	// and Flags buffers across operations. It is safe because a connection
	// serves one operation at a time and Execute only exposes it to fn
	// while the operation is in flight.
	response meta.Response
}

func (c *Connection) Close() error {
	return c.conn.Close()
}

// setDeadline sets the connection deadline to the earlier of the context
// deadline and now+defaultTimeout, so defaultTimeout is a per-operation upper
// bound rather than a fallback that any context deadline disables. This matters
// for a hung-but-connected server: with a long-lived context (e.g. a request-
// or job-scoped one), using the context deadline verbatim would leave the read
// effectively unbounded and let a single unresponsive backend stall the client.
// An operation issued with an already-canceled context is rejected before any
// byte is written. Returns the deadline that was set (always non-zero:
// defaultTimeout is always positive).
func (c *Connection) setDeadline(ctx context.Context) (time.Time, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}

	deadline := time.Now().Add(c.defaultTimeout)

	// A context deadline that is sooner than the default-timeout cap wins; a
	// later one is capped at now+defaultTimeout.
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	if err := c.conn.SetDeadline(deadline); err != nil {
		return time.Time{}, err
	}

	return deadline, nil
}

// checkExecutable rejects the requests Execute and ExecuteBatch cannot frame.
// Both read exactly one single-line reply per request, and ExecuteBatch ends
// its pipeline with its own mn:
//   - a quiet request may get no reply at all, so Execute would wait for the
//     timeout and ExecuteBatch could not match replies to requests;
//   - a caller's mn would answer with the same MN as the batch's end marker;
//   - stats answers with several lines.
func checkExecutable(req *meta.Request) error {
	switch {
	case req.Command == meta.CmdNoOp:
		return &meta.InvalidRequestError{Message: "mn is not supported: the connection sends its own (use Connection.Ping for a health check)"}
	case req.Command == meta.CmdStats:
		return &meta.InvalidRequestError{Message: "stats is not supported: use ExecuteStats"}
	case req.HasFlag(meta.FlagQuiet):
		return &meta.InvalidRequestError{Message: "quiet flag is not supported: every request must get a reply"}
	}
	return nil
}

// Execute implements the Executor interface.
// Executes a single request and calls fn with the decoded response.
// The deadline is the earlier of the context deadline and now+defaultTimeout.
//
// The response passed to fn is owned by the connection and reused by the
// next Execute call: it and its Data/Flags storage are only valid until fn
// returns. fn must clone anything it retains.
//
// A reply the command cannot produce (see meta.ValidateResponse) means the
// connection is out of sync: Execute returns a *meta.ParseError without
// calling fn, since the reply answers a different request.
//
// Requests with the quiet flag, mn and stats are rejected with a
// *meta.InvalidRequestError before anything is written: each must get
// exactly one single-line reply. Use Ping and ExecuteStats instead.
func (c *Connection) Execute(ctx context.Context, req *meta.Request, fn ResponseFunc) error {
	if err := checkExecutable(req); err != nil {
		return err
	}
	return c.execute(ctx, req, fn)
}

func (c *Connection) execute(ctx context.Context, req *meta.Request, fn ResponseFunc) error {
	resp, err := c.roundTrip(ctx, req)
	if err != nil {
		return err
	}
	fn(resp)
	return nil
}

// roundTrip sends req and reads its reply, as Execute does but without calling
// a ResponseFunc and without the checkExecutable gate. The response returned is
// the connection's own storage: it stays valid until the next operation on the
// connection.
func (c *Connection) roundTrip(ctx context.Context, req *meta.Request) (*meta.Response, error) {
	// Set deadline from context or default timeout
	deadline, err := c.setDeadline(ctx)
	if err != nil {
		return nil, err
	}
	// Clear deadline when done to avoid stale deadlines when connection is reused from pool
	defer c.conn.SetDeadline(time.Time{})

	// Write request to buffered writer
	if err := meta.WriteRequest(c.Writer, req); err != nil {
		return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
	}

	// Flush the buffered writer
	if err := c.Writer.Flush(); err != nil {
		return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
	}

	if err := meta.ReadResponse(c.Reader, &c.response); err != nil {
		return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
	}
	if err := meta.ValidateResponse(req, &c.response); err != nil {
		return nil, err
	}
	// A reply whose error closes the connection may be followed by the
	// server's answer to the rest of the request: memcached 1.6.39 and earlier
	// follow the CLIENT_ERROR for an ms with too many flags with an ERROR for
	// its value line. The connection is destroyed anyway, so those bytes are
	// not a desync, and the caller must see the server's error.
	if !meta.ShouldCloseConnection(c.response.Error) {
		if err := c.checkDrained(); err != nil {
			return nil, err
		}
	}
	return &c.response, nil
}

// checkDrained fails when bytes already sit in the read buffer after the reply
// an operation waited for. memcached sends nothing unasked, so they mean the
// stream is out of step: a reply split in two (such as a raw key with a CRLF,
// from memcached before 1.6.46), or one the server or a proxy added. The bytes
// would otherwise be read as the reply to the next operation on the
// connection. This only sees bytes that arrived with the reply; later ones go
// unnoticed until the next read.
func (c *Connection) checkDrained() error {
	if n := c.Reader.Buffered(); n > 0 {
		return &meta.ParseError{Message: fmt.Sprintf("%d bytes left after the reply: the connection is out of step", n)}
	}
	return nil
}

// ExecuteBatch implements the Executor interface.
// Executes multiple requests in a pipeline using the NoOp marker strategy.
// Sends all requests followed by a NoOp command, then reads responses until the NoOp response.
//
// Returns responses in the same order as requests. Each response and its
// buffers are freshly allocated and owned by the caller (the Executor
// contract); only Execute reuses the connection's response storage.
// Individual request errors are captured in Response.Error (protocol errors).
// I/O errors or connection failures are returned as Go errors.
//
// On any error the responses are nil, even those read before it: the error
// can mean the stream is out of step, and a reply read before the failure was
// not validated yet, so none is known to belong to its request.
//
// A successful batch returns exactly one response per request, and response
// i is a reply request i's command can produce (see meta.ValidateResponse); a
// mismatch of either is reported as a *meta.ParseError since it means the
// connection is desynchronized. Requests with the quiet flag, mn and stats
// are rejected with a *meta.InvalidRequestError before anything is written,
// as in Execute: the by-position matching needs exactly one single-line reply
// per request.
//
// An ms answered with CLIENT_ERROR or ERROR ends the batch: the replies after
// it are not read, and each later request gets ErrBatchAborted as its
// Response.Error. Such a rejection can make the server run the ms value as
// commands, whose replies would otherwise be taken for the later requests'.
// The connection must then be closed, as after any CLIENT_ERROR.
//
// Deadline handling: The deadline is extended before reading each response to prevent
// timeout due to cumulative time across multiple responses (inspired by Grafana PR #16).
func (c *Connection) ExecuteBatch(ctx context.Context, reqs []*meta.Request) ([]*meta.Response, error) {
	if len(reqs) == 0 {
		return nil, nil
	}

	// Validate all requests before writing anything, so a rejected request cannot
	// leave earlier requests of the batch sitting in the write buffer.
	for _, req := range reqs {
		if err := checkExecutable(req); err != nil {
			return nil, err
		}
		if err := meta.ValidateRequest(req); err != nil {
			return nil, err
		}
	}

	// Set initial deadline for writing all requests
	deadline, err := c.setDeadline(ctx)
	if err != nil {
		return nil, err
	}
	// Clear deadline when done to avoid stale deadlines when connection is reused from pool
	defer c.conn.SetDeadline(time.Time{})

	// Write all requests
	for _, req := range reqs {
		if err := meta.WriteRequest(c.Writer, req); err != nil {
			return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
		}
	}

	// Write NoOp marker to signal end of batch
	noopReq := meta.NewRequest(meta.CmdNoOp, "", nil)
	if err := meta.WriteRequest(c.Writer, noopReq); err != nil {
		return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
	}

	// Flush all writes
	if err := c.Writer.Flush(); err != nil {
		return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
	}

	// Read responses until the NoOp marker. Protocol errors (stored in
	// Response.Error) do not stop the loop: the server keeps processing the
	// pipelined requests that follow. The exception is an ms rejected with
	// CLIENT_ERROR or ERROR, see abortsBatch.
	responses := make([]*meta.Response, 0, len(reqs))

	for {
		// Extend deadline before each read to prevent cumulative timeout
		// This is critical for large batches - each response gets a full timeout window
		deadline, err = c.setDeadline(ctx)
		if err != nil {
			return nil, err
		}

		// A fresh Response per iteration: the caller owns them, see the doc.
		var resp meta.Response
		if err := meta.ReadResponse(c.Reader, &resp); err != nil {
			return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
		}

		// Stop at the end marker (not part of the results). No request of the
		// batch is an mn (checkExecutable), so this MN can only be the marker.
		if resp.Status == meta.StatusMN {
			break
		}

		// This response has no request left to answer: the connection is out
		// of sync. Report it without adding the extra response, so the
		// returned slice never exceeds one response per request.
		if len(responses) == len(reqs) {
			return nil, &meta.ParseError{Message: "received more responses than requests in batch"}
		}

		responses = append(responses, &resp)

		if abortsBatch(reqs[len(responses)-1], &resp) {
			for range len(reqs) - len(responses) {
				responses = append(responses, &meta.Response{Error: ErrBatchAborted})
			}
			break
		}
	}

	// As in execute, bytes left behind only matter on a connection that goes
	// back to the pool: a reply with a closing error gets it destroyed, and
	// an aborted batch leaves the rest of the stream unread on purpose.
	if !slices.ContainsFunc(responses, closesConnection) {
		if err := c.checkDrained(); err != nil {
			return nil, err
		}
	}

	if len(responses) != len(reqs) {
		return nil, &meta.ParseError{
			Message: fmt.Sprintf("received %d responses for %d requests in batch", len(responses), len(reqs)),
		}
	}
	for i, resp := range responses {
		if err := meta.ValidateResponse(reqs[i], resp); err != nil {
			return nil, err
		}
	}

	return responses, nil
}

// abortsBatch reports whether resp, the reply to req, makes the rest of the
// batch's replies untrustworthy. memcached answers an ms with CLIENT_ERROR or
// ERROR when it rejects the command line, and some of those rejections happen
// before it reads the data block: up to 1.6.39 for a line of more than 20
// tokens, and still for a flag that starts with a byte that is neither a
// letter nor a digit. The server then runs the value as command lines, and
// their replies would be matched to the requests that follow. The other
// commands carry no data block, so an error reply to them leaves the stream
// in step, and SERVER_ERROR on an ms comes after the data block was read.
func abortsBatch(req *meta.Request, resp *meta.Response) bool {
	if req.Command != meta.CmdSet {
		return false
	}
	if _, ok := errors.AsType[*meta.ClientError](resp.Error); ok {
		return true
	}
	_, ok := errors.AsType[*meta.GenericError](resp.Error)
	return ok
}

func closesConnection(resp *meta.Response) bool {
	return meta.ShouldCloseConnection(resp.Error)
}

// ExecuteStats implements the StatsExecutor interface.
// Executes the stats command and returns the stats as a map.
//
// args are the sub-command tokens sent after "stats", space-separated and
// verbatim: none for the general statistics, one for a named sub-command
// ("items", "slabs", "settings"), several for the ones that take parameters
// ("cachedump", "1", "100"). An empty token is rejected, because joining it
// would send a different command than the caller wrote.
func (c *Connection) ExecuteStats(ctx context.Context, args ...string) (map[string]string, error) {
	if slices.Contains(args, "") {
		return nil, &meta.InvalidRequestError{Message: "empty stats argument"}
	}

	// Set deadline from context or default timeout
	deadline, err := c.setDeadline(ctx)
	if err != nil {
		return nil, err
	}
	// Clear deadline when done to avoid stale deadlines when connection is reused from pool
	defer c.conn.SetDeadline(time.Time{})

	req := &meta.Request{
		Command: meta.CmdStats,
		Key:     strings.Join(args, " "), // stats uses Key field for its arguments
	}

	// Send stats request
	if err := meta.WriteRequest(c.Writer, req); err != nil {
		return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
	}

	// Flush the buffered writer
	if err := c.Writer.Flush(); err != nil {
		return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
	}

	// Read stats response
	stats, err := meta.ReadStatsResponse(c.Reader)
	if err != nil {
		return nil, netconn.AttributeIOTimeout(ctx, deadline, err)
	}
	if err := c.checkDrained(); err != nil {
		return nil, err
	}

	return stats, nil
}

// Ping performs a simple health check on a connection using the noop command.
// The check is bounded by the earlier of the context deadline and the
// connection's default timeout.
func (c *Connection) Ping(ctx context.Context) error {
	req := meta.NewRequest(meta.CmdNoOp, "", nil)

	var status meta.StatusType
	if err := c.execute(ctx, req, func(resp *meta.Response) { status = resp.Status }); err != nil {
		return err
	}
	if status != meta.StatusMN {
		return fmt.Errorf("health check failed: %s", status)
	}
	return nil
}

// checkAlive reports whether an idle pooled connection is still usable, without
// issuing a command or blocking. It returns nil for a healthy connection and an
// error for one that must be discarded.
//
// The check is only meaningful between operations, when the memcache protocol
// guarantees the server sends nothing unsolicited: any readable byte then means
// the peer closed the connection (EOF), reset it, or left protocol garbage
// behind. It first rejects a connection with buffered, undrained bytes, then
// does a non-blocking one-byte peek on the raw socket (see netconn.CheckIdle).
//
// It cannot see through TLS (the raw bytes are encrypted) and platforms without
// syscall.Conn support skip the peek, so on those a dead idle connection is
// still only detected on the next real operation.
func (c *Connection) checkAlive() error {
	// Leftover buffered bytes mean the previous response was not fully drained:
	// the connection is desynchronized and must not be handed out again. This
	// peek bypasses the bufio.Reader, so it has to be checked separately.
	if c.Reader.Buffered() > 0 {
		return netconn.ErrUnexpectedRead
	}
	return netconn.CheckIdle(c.conn)
}
