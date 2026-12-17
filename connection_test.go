package memcache

import (
	"context"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pior/memcache/internal/testutils"
	"github.com/pior/memcache/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newMockConnection(responses ...string) (*Connection, *testutils.ConnectionMock) {
	mock := testutils.NewConnectionMock(responses...)
	return NewConnection(mock, time.Second), mock
}

// The per-operation cap cannot be disabled on the public building block
// either: a non-positive timeout selects the default instead of leaving the
// connection unbounded.
func TestNewConnection_TimeoutDefault(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{"zero selects the default", 0, DefaultOperationTimeout},
		{"negative selects the default", -time.Second, DefaultOperationTimeout},
		{"explicit value is preserved", 250 * time.Millisecond, 250 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := NewConnection(testutils.NewConnectionMock(), tt.timeout)
			assert.Equal(t, tt.want, conn.defaultTimeout)
		})
	}
}

func getReq(key string) *meta.Request {
	return meta.NewRequest(meta.CmdGet, key, nil).AddReturnValue()
}

// The connection owns one Response for single-request Execute calls, so the
// Data buffer must be reused across operations: that is the allocation win the
// ResponseFunc window exists for.
func TestConnection_Execute_ReusesResponseBuffers(t *testing.T) {
	conn, _ := newMockConnection("VA 5\r\nhello\r\n", "VA 5\r\nworld\r\n")

	var firstAddr *byte
	err := conn.Execute(context.Background(), getReq("k1"), func(resp *meta.Response) {
		require.Equal(t, "hello", string(resp.Data))
		firstAddr = &resp.Data[0]
	})
	require.NoError(t, err)

	err = conn.Execute(context.Background(), getReq("k2"), func(resp *meta.Response) {
		require.Equal(t, "world", string(resp.Data))
		assert.Same(t, firstAddr, &resp.Data[0], "the second response must reuse the connection-owned buffer")
	})
	require.NoError(t, err)
}

// A reply the command cannot produce answers a different request: the stream
// is out of sync, so Execute must fail with an error that closes the
// connection, and must not hand the reply to fn.
func TestConnection_Execute_RejectsReplyTheCommandCannotProduce(t *testing.T) {
	conn, _ := newMockConnection("HD\r\n")

	called := false
	err := conn.Execute(context.Background(), getReq("k"), func(*meta.Response) { called = true })

	var parseErr *meta.ParseError
	require.ErrorAs(t, err, &parseErr)
	assert.True(t, meta.ShouldCloseConnection(err))
	assert.False(t, called, "fn must not see a reply to another request")
}

// Batch responses are retained by callers (e.g. MultiGet stores Data in
// Item.Value), so each response must have independent storage: hoisting the
// per-iteration Response out of the read loop would silently corrupt every
// value in the batch.
func TestConnection_ExecuteBatch_ResponsesAreIndependent(t *testing.T) {
	conn, _ := newMockConnection("VA 2\r\nv1\r\n", "VA 2\r\nv2\r\n", "MN\r\n")

	resps, err := conn.ExecuteBatch(context.Background(), []*meta.Request{getReq("k1"), getReq("k2")})
	require.NoError(t, err)
	require.Len(t, resps, 2)

	assert.Equal(t, "v1", string(resps[0].Data))
	assert.Equal(t, "v2", string(resps[1].Data))
	assert.NotSame(t, &resps[0].Data[0], &resps[1].Data[0],
		"batch responses must not share a backing array")
}

func TestConnection_ExecuteBatch_AllResponses(t *testing.T) {
	conn, mock := newMockConnection("VA 2\r\nv1\r\n", "EN\r\n", "MN\r\n")

	resps, err := conn.ExecuteBatch(context.Background(), []*meta.Request{getReq("k1"), getReq("k2")})
	require.NoError(t, err)
	require.Len(t, resps, 2)
	assert.Equal(t, "v1", string(resps[0].Data))
	assert.Equal(t, string(meta.StatusEN), string(resps[1].Status))
	assert.Equal(t, "mg k1 v\r\nmg k2 v\r\nmn\r\n", mock.GetWrittenRequest())
}

// A protocol error response must not stop the batch: the remaining responses
// have to be drained so the stream stays synchronized.
func TestConnection_ExecuteBatch_DrainsAfterErrorResponse(t *testing.T) {
	conn, _ := newMockConnection("CLIENT_ERROR boom\r\n", "EN\r\n", "MN\r\n")

	resps, err := conn.ExecuteBatch(context.Background(), []*meta.Request{getReq("k1"), getReq("k2")})
	require.NoError(t, err)
	require.Len(t, resps, 2)

	var clientErr *meta.ClientError
	require.ErrorAs(t, resps[0].Error, &clientErr)
	assert.Equal(t, string(meta.StatusEN), string(resps[1].Status))
}

// Fewer responses than requests without quiet mode means the connection is
// desynchronized: ExecuteBatch must report it instead of returning short.
func TestConnection_ExecuteBatch_ResponseCountMismatch(t *testing.T) {
	conn, _ := newMockConnection("EN\r\n", "MN\r\n") // one response for two requests

	resps, err := conn.ExecuteBatch(context.Background(), []*meta.Request{getReq("k1"), getReq("k2")})

	var parseErr *meta.ParseError
	require.ErrorAs(t, err, &parseErr)
	assert.Nil(t, resps, "no reply of an out-of-step stream is returned")
}

// More responses than requests means the connection is desynchronized. The
// error must not be accompanied by the surplus response: callers size their
// result slices from the request count, so a longer slice is an index out of
// range waiting to happen.
func TestConnection_ExecuteBatch_MoreResponsesThanRequests(t *testing.T) {
	conn, _ := newMockConnection("EN\r\n", "EN\r\n", "EN\r\n", "MN\r\n") // three for two

	reqs := []*meta.Request{getReq("k1"), getReq("k2")}
	resps, err := conn.ExecuteBatch(context.Background(), reqs)

	var parseErr *meta.ParseError
	require.ErrorAs(t, err, &parseErr)
	assert.True(t, meta.ShouldCloseConnection(err))
	assert.LessOrEqual(t, len(resps), len(reqs),
		"ExecuteBatch must never return more responses than requests")
}

// Without quiet requests, response i answers request i, so each one is checked
// against its request's command.
func TestConnection_ExecuteBatch_RejectsReplyTheCommandCannotProduce(t *testing.T) {
	conn, _ := newMockConnection("VA 2\r\nv1\r\n", "HD\r\n", "EN\r\n", "MN\r\n")

	_, err := conn.ExecuteBatch(context.Background(), []*meta.Request{getReq("k1"), getReq("k2"), getReq("k3")})

	var parseErr *meta.ParseError
	require.ErrorAs(t, err, &parseErr)
	assert.EqualError(t, err, "parse error: unexpected HD reply to mg")
}

// unframeableRequests are the requests Execute and ExecuteBatch cannot match
// to exactly one single-line reply: a quiet request may get no reply at all,
// an mn gets the same MN as the batch's end marker, and stats gets several
// lines.
func unframeableRequests() []struct {
	name string
	req  *meta.Request
} {
	return []struct {
		name string
		req  *meta.Request
	}{
		{"quiet mg", getReq("k1").AddQuiet()},
		{"quiet ms", meta.NewRequest(meta.CmdSet, "k1", []byte("v")).AddQuiet()},
		{"quiet md", meta.NewRequest(meta.CmdDelete, "k1", nil).AddQuiet()},
		{"mn", meta.NewRequest(meta.CmdNoOp, "", nil)},
		{"stats", &meta.Request{Command: meta.CmdStats}},
	}
}

// assertConnectionUsable checks that conn still answers a request with the
// next scripted reply, "VA 2\r\nv2\r\n": nothing was left on the stream.
func assertConnectionUsable(t *testing.T, conn *Connection, mock *testutils.ConnectionMock) {
	t.Helper()
	var value string
	err := conn.Execute(t.Context(), getReq("k2"), func(resp *meta.Response) { value = string(resp.Data) })
	require.NoError(t, err)
	assert.Equal(t, "v2", value)
	assert.Equal(t, "mg k2 v\r\n", mock.GetWrittenRequest())
}

// Unframeable requests are rejected before anything is written, so the
// connection stays in sync and usable.
func TestConnection_RejectsUnframeableRequests(t *testing.T) {
	for _, tt := range unframeableRequests() {
		t.Run("Execute "+tt.name, func(t *testing.T) {
			conn, mock := newMockConnection("VA 2\r\nv2\r\n")

			called := false
			err := conn.Execute(t.Context(), tt.req, func(*meta.Response) { called = true })

			var invalidRequest *meta.InvalidRequestError
			require.ErrorAs(t, err, &invalidRequest)
			assert.False(t, called, "fn must not be called")
			assert.Empty(t, mock.GetWrittenRequest(), "no bytes must reach the connection")
			assertConnectionUsable(t, conn, mock)
		})

		t.Run("ExecuteBatch "+tt.name, func(t *testing.T) {
			conn, mock := newMockConnection("VA 2\r\nv2\r\n")

			resps, err := conn.ExecuteBatch(t.Context(), []*meta.Request{getReq("k0"), tt.req})

			var invalidRequest *meta.InvalidRequestError
			require.ErrorAs(t, err, &invalidRequest)
			assert.Nil(t, resps)
			assert.Zero(t, conn.Writer.Buffered())
			assert.Empty(t, mock.GetWrittenRequest(), "no bytes must reach the connection")
			assertConnectionUsable(t, conn, mock)
		})
	}
}

// An invalid request anywhere in the batch must be rejected before any write.
func TestConnection_ExecuteBatch_InvalidRequestBuffersNothing(t *testing.T) {
	tests := []struct {
		name       string
		invalidReq *meta.Request
	}{
		{"invalid key", getReq("bad key")},
		{"oversized opaque", getReq("valid2").AddOpaque(strings.Repeat("x", meta.MaxOpaqueLength+1))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, mock := newMockConnection()
			reqs := []*meta.Request{getReq("valid"), tt.invalidReq}

			_, err := conn.ExecuteBatch(context.Background(), reqs)

			var invalidRequest *meta.InvalidRequestError
			require.ErrorAs(t, err, &invalidRequest)
			assert.Zero(t, conn.Writer.Buffered())
			assert.Empty(t, mock.GetWrittenRequest(), "no bytes must reach the connection")
		})
	}
}

func TestConnection_ExecuteBatch_Empty(t *testing.T) {
	conn, mock := newMockConnection()

	resps, err := conn.ExecuteBatch(context.Background(), nil)
	require.NoError(t, err)
	assert.Nil(t, resps)
	assert.Empty(t, mock.GetWrittenRequest())
}

func TestConnection_ExecuteStats(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		conn, mock := newMockConnection("STAT pid 1\r\nSTAT uptime 2\r\nEND\r\n")

		stats, err := conn.ExecuteStats(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "1", stats["pid"])
		assert.Equal(t, "2", stats["uptime"])
		assert.Equal(t, "stats\r\n", mock.GetWrittenRequest())
	})

	t.Run("with argument", func(t *testing.T) {
		conn, mock := newMockConnection("END\r\n")

		_, err := conn.ExecuteStats(context.Background(), "items")
		require.NoError(t, err)
		assert.Equal(t, "stats items\r\n", mock.GetWrittenRequest())
	})

	// memcached sub-commands like cachedump take parameters; every token the
	// caller passes must reach the wire, not just the first.
	t.Run("with multiple arguments", func(t *testing.T) {
		conn, mock := newMockConnection("END\r\n")

		_, err := conn.ExecuteStats(context.Background(), "cachedump", "1", "100")
		require.NoError(t, err)
		assert.Equal(t, "stats cachedump 1 100\r\n", mock.GetWrittenRequest())
	})

	t.Run("empty argument is rejected", func(t *testing.T) {
		conn, mock := newMockConnection("END\r\n")

		_, err := conn.ExecuteStats(context.Background(), "cachedump", "", "100")
		require.ErrorAs(t, err, new(*meta.InvalidRequestError))
		assert.Empty(t, mock.GetWrittenRequest(), "nothing may reach the wire")
	})

	t.Run("server error", func(t *testing.T) {
		conn, _ := newMockConnection("SERVER_ERROR busy\r\n")

		_, err := conn.ExecuteStats(context.Background())
		var serverErr *meta.ServerError
		require.ErrorAs(t, err, &serverErr)
	})
}

func TestConnection_Ping(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		conn, mock := newMockConnection("MN\r\n")
		require.NoError(t, conn.Ping(context.Background()))
		assert.Equal(t, "mn\r\n", mock.GetWrittenRequest())
	})

	t.Run("a reply mn cannot produce", func(t *testing.T) {
		conn, _ := newMockConnection("HD\r\n")
		var parseErr *meta.ParseError
		require.ErrorAs(t, conn.Ping(context.Background()), &parseErr)
	})

	t.Run("error reply", func(t *testing.T) {
		conn, _ := newMockConnection("ERROR\r\n")
		require.ErrorContains(t, conn.Ping(context.Background()), "health check failed")
	})

	t.Run("connection closed", func(t *testing.T) {
		conn, _ := newMockConnection() // empty read buffer -> EOF
		require.Error(t, conn.Ping(context.Background()))
	})
}

func TestConnection_AttributesIOTimeoutToCallerDeadline(t *testing.T) {
	tests := []struct {
		name string
		run  func(context.Context, *Connection) error
	}{
		{
			name: "execute",
			run: func(ctx context.Context, conn *Connection) error {
				return conn.Execute(ctx, getReq("key"), discardResponse)
			},
		},
		{
			name: "execute batch",
			run: func(ctx context.Context, conn *Connection) error {
				_, err := conn.ExecuteBatch(ctx, []*meta.Request{getReq("key")})
				return err
			},
		},
		{
			name: "execute stats",
			run: func(ctx context.Context, conn *Connection) error {
				_, err := conn.ExecuteStats(ctx)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, server := net.Pipe()
			t.Cleanup(func() {
				_ = client.Close()
				_ = server.Close()
			})

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()

			err := tt.run(ctx, NewConnection(client, time.Second))

			require.Error(t, err)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
		})
	}
}

func TestConnection_OperatorTimeoutIsNotAttributedToContext(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	err := NewConnection(client, 20*time.Millisecond).Execute(
		context.Background(), getReq("key"), discardResponse,
	)

	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
}

func TestConnection_AlreadyCanceledContextWritesNothing(t *testing.T) {
	conn, mock := newMockConnection("EN\r\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := conn.Execute(ctx, getReq("key"), discardResponse)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, mock.GetWrittenRequest())
}

type cancelOnReadConn struct {
	*testutils.ConnectionMock
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelOnReadConn) Read(b []byte) (int, error) {
	n, err := c.ConnectionMock.Read(b)
	c.once.Do(c.cancel)
	return n, err
}

func TestConnection_ExecuteBatch_DoesNotRearmAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	mock := &cancelOnReadConn{
		ConnectionMock: testutils.NewConnectionMock("EN\r\n", "EN\r\n", "MN\r\n"),
		cancel:         cancel,
	}
	conn := NewConnection(mock, time.Second)

	responses, err := conn.ExecuteBatch(ctx, []*meta.Request{getReq("k1"), getReq("k2")})

	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, responses, "a reply read before the failure is not validated yet")
}

// f5Batch is a batch whose ms memcached rejects before reading the data block
// (up to 1.6.39 for more than 20 tokens): the server then runs the value as
// commands. The ms carries 17 flags, as on the wire in the F5 probe.
func f5Batch() []*meta.Request {
	set := meta.NewRequest(meta.CmdSet, "k1", []byte("mg evil v\r\nmn"))
	for range 17 {
		set.AddTTL(0)
	}
	return []*meta.Request{getReq("k0"), set, getReq("k2")}
}

// f5Replies are memcached's replies to f5Batch when it rejects the ms line with
// rejection: the value's commands answer before the real reply to k2.
func f5Replies(rejection string) string {
	return "VA 2\r\nv0\r\n" +
		rejection +
		"VA 4\r\nEVIL\r\n" + "MN\r\n" + // the value, run as commands
		"VA 2\r\nv2\r\n" + "MN\r\n"
}

func TestConnection_ExecuteBatch_StopsAtRejectedSet(t *testing.T) {
	rejections := []struct {
		name  string
		reply string
		want  string
	}{
		{"CLIENT_ERROR", "CLIENT_ERROR options flags are too long\r\n", "CLIENT_ERROR: options flags are too long"},
		{"ERROR", "ERROR\r\n", "ERROR"},
	}

	for _, tt := range rejections {
		t.Run(tt.name, func(t *testing.T) {
			conn, _ := newMockConnection(f5Replies(tt.reply))

			resps, err := conn.ExecuteBatch(t.Context(), f5Batch())
			require.NoError(t, err)
			require.Len(t, resps, 3)

			assert.Equal(t, "v0", string(resps[0].Data), "a reply read before the rejection is kept")
			require.Error(t, resps[1].Error)
			assert.Equal(t, tt.want, resps[1].Error.Error())
			assert.ErrorIs(t, resps[2].Error, ErrBatchAborted)
			assert.Empty(t, resps[2].Data, "the reply to the value's mg must not reach k2")
			assert.True(t, meta.ShouldCloseConnection(resps[1].Error))
		})
	}

	t.Run("rejected ms is the last request", func(t *testing.T) {
		reqs := f5Batch()[:2]
		conn, _ := newMockConnection("VA 2\r\nv0\r\n" + "CLIENT_ERROR bad command line format\r\n" + "VA 4\r\nEVIL\r\n" + "MN\r\n" + "MN\r\n")

		resps, err := conn.ExecuteBatch(t.Context(), reqs)
		require.NoError(t, err)
		require.Len(t, resps, 2)
		assert.Equal(t, "v0", string(resps[0].Data))
		require.Error(t, resps[1].Error)
		assert.Equal(t, "CLIENT_ERROR: bad command line format", resps[1].Error.Error())
	})
}

// Only an ms can have its data block run as commands. An error reply to
// another command, or SERVER_ERROR to an ms (sent after the data block was
// read), leaves the stream in step, so the batch goes on.
func TestConnection_ExecuteBatch_ErrorRepliesThatKeepTheBatch(t *testing.T) {
	tests := []struct {
		name  string
		first *meta.Request
		reply string
	}{
		{"CLIENT_ERROR to ma", meta.NewRequest(meta.CmdArithmetic, "k1", nil), "CLIENT_ERROR cannot increment or decrement non-numeric value\r\n"},
		{"CLIENT_ERROR to mg", getReq("k1"), "CLIENT_ERROR bad command line format\r\n"},
		{"ERROR to md", meta.NewRequest(meta.CmdDelete, "k1", nil), "ERROR\r\n"},
		{"SERVER_ERROR to ms", meta.NewRequest(meta.CmdSet, "k1", []byte("x")), "SERVER_ERROR out of memory storing object\r\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, _ := newMockConnection(tt.reply + "VA 2\r\nv2\r\n" + "MN\r\n")

			resps, err := conn.ExecuteBatch(t.Context(), []*meta.Request{tt.first, getReq("k2")})
			require.NoError(t, err)
			require.Len(t, resps, 2)
			assert.Error(t, resps[0].Error)
			assert.NoError(t, resps[1].Error)
			assert.Equal(t, "v2", string(resps[1].Data))
		})
	}
}

// memcached 1.6.45 and earlier return the raw key, without b, for an item a
// request created: a CRLF in the key splits the reply into several lines, and
// the next request on the connection would read one of them as its reply.
func TestConnection_Execute_RejectsRawKeyForBase64Request(t *testing.T) {
	conn, _ := newMockConnection("HD ka b\r\nEN\r\nx\r\n", "VA 2\r\nv2\r\n")
	req := meta.NewRequest(meta.CmdGet, "YSBiDQpFTg0KeA==", nil).AddBase64Key().AddReturnKey()

	called := false
	err := conn.Execute(t.Context(), req, func(*meta.Response) { called = true })

	var parseErr *meta.ParseError
	require.ErrorAs(t, err, &parseErr)
	assert.True(t, meta.ShouldCloseConnection(err), "the rest of the split reply is still on the connection")
	assert.False(t, called, "fn must not see a reply that is out of step")
}

// Bytes that arrive with a reply and belong to no request mean the stream is
// out of step: the next operation would read them as its reply. Each case's
// mock reply carries the stray bytes in the same read.
func TestConnection_RejectsBytesLeftAfterReply(t *testing.T) {
	const stray = "EN\r\n"

	t.Run("Execute", func(t *testing.T) {
		conn, _ := newMockConnection("VA 2\r\nv1\r\n" + stray)

		called := false
		err := conn.Execute(t.Context(), getReq("k1"), func(*meta.Response) { called = true })

		var parseErr *meta.ParseError
		require.ErrorAs(t, err, &parseErr)
		assert.True(t, meta.ShouldCloseConnection(err))
		assert.False(t, called, "fn must not see a reply from a stream that is out of step")
	})

	t.Run("ExecuteBatch", func(t *testing.T) {
		conn, _ := newMockConnection("VA 2\r\nv1\r\n" + "MN\r\n" + stray)

		_, err := conn.ExecuteBatch(t.Context(), []*meta.Request{getReq("k1")})

		var parseErr *meta.ParseError
		require.ErrorAs(t, err, &parseErr)
	})

	t.Run("a single byte", func(t *testing.T) {
		conn, _ := newMockConnection("VA 2\r\nv1\r\n" + "E")

		var parseErr *meta.ParseError
		require.ErrorAs(t, conn.Execute(t.Context(), getReq("k1"), func(*meta.Response) {}), &parseErr)
	})

	t.Run("Ping", func(t *testing.T) {
		conn, _ := newMockConnection("MN\r\n" + stray)

		var parseErr *meta.ParseError
		require.ErrorAs(t, conn.Ping(t.Context()), &parseErr)
	})

	t.Run("ExecuteStats", func(t *testing.T) {
		conn, _ := newMockConnection("STAT pid 1\r\nEND\r\n" + stray)

		stats, err := conn.ExecuteStats(t.Context())

		var parseErr *meta.ParseError
		require.ErrorAs(t, err, &parseErr)
		assert.Nil(t, stats)
	})

	// The aborted batch leaves the value's replies unread on purpose: the
	// rejected ms already gets the connection closed.
	t.Run("aborted batch", func(t *testing.T) {
		conn, _ := newMockConnection(f5Replies("CLIENT_ERROR options flags are too long\r\n"))

		resps, err := conn.ExecuteBatch(t.Context(), f5Batch())
		require.NoError(t, err)
		assert.ErrorIs(t, resps[2].Error, ErrBatchAborted)
	})

	// memcached 1.6.39 follows the CLIENT_ERROR for an ms with too many flags
	// with an ERROR for its value line, in the same read. The server's error
	// must reach the caller: the connection is destroyed anyway.
	t.Run("not after a reply that closes the connection", func(t *testing.T) {
		const replies = "CLIENT_ERROR options flags too long\r\nERROR\r\n"
		conn, _ := newMockConnection(replies)

		var got error
		err := conn.Execute(t.Context(), meta.NewRequest(meta.CmdSet, "k1", []byte("hi")), func(resp *meta.Response) { got = resp.Error })
		require.NoError(t, err)
		require.Error(t, got)
		assert.Equal(t, "CLIENT_ERROR: options flags too long", got.Error())
	})

	t.Run("after a reply that keeps the connection", func(t *testing.T) {
		conn, _ := newMockConnection("SERVER_ERROR out of memory\r\n" + stray)

		var parseErr *meta.ParseError
		require.ErrorAs(t, conn.Execute(t.Context(), getReq("k1"), func(*meta.Response) {}), &parseErr)
	})

	t.Run("not after a batch reply that closes the connection", func(t *testing.T) {
		conn, _ := newMockConnection("CLIENT_ERROR bad command line format\r\n" + "VA 2\r\nv2\r\n" + "MN\r\n" + stray)

		resps, err := conn.ExecuteBatch(t.Context(), []*meta.Request{getReq("k1"), getReq("k2")})
		require.NoError(t, err)
		require.Error(t, resps[0].Error)
		assert.Equal(t, "CLIENT_ERROR: bad command line format", resps[0].Error.Error())
	})

	t.Run("after a batch whose replies keep the connection", func(t *testing.T) {
		conn, _ := newMockConnection("VA 2\r\nv1\r\n" + "SERVER_ERROR out of memory\r\n" + "MN\r\n" + stray)

		_, err := conn.ExecuteBatch(t.Context(), []*meta.Request{getReq("k1"), getReq("k2")})
		var parseErr *meta.ParseError
		require.ErrorAs(t, err, &parseErr)
	})

	t.Run("replies read one at a time are fine", func(t *testing.T) {
		conn, _ := newMockConnection("VA 2\r\nv1\r\n", "VA 2\r\nv2\r\n")

		for _, want := range []string{"v1", "v2"} {
			var got string
			require.NoError(t, conn.Execute(t.Context(), getReq("k"), func(resp *meta.Response) { got = string(resp.Data) }))
			assert.Equal(t, want, got)
		}
	})
}
