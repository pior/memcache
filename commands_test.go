package memcache

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pior/memcache/internal/testutils"
	"github.com/pior/memcache/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTTL_Expiration(t *testing.T) {
	// ref is only a base for constructing absolute-time TTLs; their encoding
	// depends on the embedded time, not the current clock.
	ref := time.Date(2026, 6, 12, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		ttl  TTL
		want string
	}{
		{name: "NoTTL means no expiration", ttl: NoTTL, want: "0"},
		{name: "zero duration means no expiration", ttl: ExpiresIn(0), want: "0"},
		{name: "negative duration means no expiration", ttl: ExpiresIn(-time.Hour), want: "0"},
		{name: "sub-second rounds up to 1s", ttl: ExpiresIn(500 * time.Millisecond), want: "1"},
		{name: "1.5s rounds up to 2s", ttl: ExpiresIn(1500 * time.Millisecond), want: "2"},
		{name: "exact seconds unchanged", ttl: ExpiresIn(time.Hour), want: "3600"},
		{name: "30 days is still relative", ttl: ExpiresIn(30 * 24 * time.Hour), want: strconv.Itoa(30 * 24 * 3600)},
		{name: "absolute time becomes a unix timestamp", ttl: ExpiresAt(ref.Add(time.Hour)), want: strconv.FormatInt(ref.Add(time.Hour).Unix(), 10)},
		{name: "absolute time in the past stays absolute (expired)", ttl: ExpiresAt(ref.Add(-time.Hour)), want: strconv.FormatInt(ref.Add(-time.Hour).Unix(), 10)},
		{name: "absolute time near the epoch is clamped to the absolute range", ttl: ExpiresAt(time.Unix(60, 0)), want: strconv.FormatInt(minAbsoluteExptime, 10)},
		{name: "zero time means no expiration", ttl: ExpiresAt(time.Time{}), want: "0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strconv.Itoa(tt.ttl.Expiration())
			assert.Equal(t, tt.want, got)
		})
	}

	// Relative durations beyond 30 days read the clock. synctest freezes it so
	// the two time.Now calls agree, no clock injection needed.
	t.Run("beyond 30 days becomes an absolute unix timestamp", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			want := strconv.FormatInt(time.Now().Unix()+31*24*3600, 10)
			got := strconv.Itoa(ExpiresIn(31 * 24 * time.Hour).Expiration())
			assert.Equal(t, want, got)
		})
	})
}

// Get must hand the caller an owned value: the connection reuses its response
// buffers, so a second operation on the same connection would otherwise
// overwrite the value returned by the first.
func TestGet_ValueOwnedAfterConnectionReuse(t *testing.T) {
	// The second value is smaller, so it lands in the same backing array.
	mock := testutils.NewConnectionMock("VA 5\r\nhello\r\n", "VA 2\r\nhi\r\n")
	client := newTestClient(t, mock)

	first, err := client.Get(context.Background(), "k1")
	require.NoError(t, err)
	require.Equal(t, "hello", string(first.Value))

	second, err := client.Get(context.Background(), "k2")
	require.NoError(t, err)
	require.Equal(t, "hi", string(second.Value))

	assert.Equal(t, "hello", string(first.Value),
		"connection buffer reuse must not mutate a previously returned Item.Value")
}

// Client rejects unframeable requests too: a quiet Execute used to wait for
// the whole operation timeout on a miss, whose reply the server suppresses.
func TestClient_RejectsUnframeableRequests(t *testing.T) {
	for _, tt := range unframeableRequests() {
		t.Run("Execute "+tt.name, func(t *testing.T) {
			mockConn := testutils.NewConnectionMock()
			client := newTestClient(t, mockConn)

			called := false
			err := client.Execute(t.Context(), tt.req, func(*meta.Response) { called = true })

			var invalidRequest *InvalidRequestError
			require.ErrorAs(t, err, &invalidRequest)
			assert.False(t, called, "fn must not be called")
			assert.Empty(t, mockConn.GetWrittenRequest(), "no bytes must reach the connection")
		})

		t.Run("ExecuteBatch "+tt.name, func(t *testing.T) {
			mockConn := testutils.NewConnectionMock()
			client := newTestClient(t, mockConn)

			resps, err := client.ExecuteBatch(t.Context(), []*meta.Request{getReq("k0"), tt.req})

			var invalidRequest *InvalidRequestError
			require.ErrorAs(t, err, &invalidRequest)
			assert.Nil(t, resps)
			assert.Empty(t, mockConn.GetWrittenRequest(), "nothing must be written for a rejected batch")
		})

		// ExecuteBatch checks before routing, so a batch that can never run
		// does not open a connection.
		t.Run("ExecuteBatch "+tt.name+" without dialing", func(t *testing.T) {
			client := NewClient(StaticServers("localhost:11211"), Config{
				Dialer: &mockDialer{error: errors.New("dial must not happen")},
			})
			t.Cleanup(client.Close)

			_, err := client.ExecuteBatch(t.Context(), []*meta.Request{getReq("k0"), tt.req})

			var invalidRequest *InvalidRequestError
			require.ErrorAs(t, err, &invalidRequest)
		})
	}
}

func TestClient_OperationsAfterClose(t *testing.T) {
	t.Run("before any pool is created", func(t *testing.T) {
		mockConn := testutils.NewConnectionMock()
		client := newTestClient(t, mockConn)

		client.Close()
		client.Close() // must not panic

		_, err := client.Get(context.Background(), "key")
		require.ErrorIs(t, err, ErrClientClosed)
	})

	// Closed pools stay in the pool map after Close: an operation routed to
	// an address that already has a pool must still fail with ErrClientClosed,
	// not the ErrPoolClosed of the underlying closed pool.
	t.Run("against a previously created pool", func(t *testing.T) {
		mockConn := testutils.NewConnectionMock("VA 5\r\nhello\r\n")
		client := newTestClient(t, mockConn)

		_, err := client.Get(context.Background(), "key")
		require.NoError(t, err)

		client.Close()

		_, err = client.Get(context.Background(), "key")
		require.ErrorIs(t, err, ErrClientClosed)
	})
}

// executorFunc adapts a function to Executor, for driving Commands without a
// connection. Only the single-request path is exercised.
type executorFunc func(ctx context.Context, req *meta.Request, fn ResponseFunc) error

func (f executorFunc) Execute(ctx context.Context, req *meta.Request, fn ResponseFunc) error {
	return f(ctx, req, fn)
}

func (executorFunc) ExecuteBatch(context.Context, []*meta.Request) ([]*meta.Response, error) {
	return nil, errors.New("executorFunc: no batch support")
}

// A touch sends no v flag, so only HD and EN are replies it can get. Anything
// else is an error, not a status. A Client's connection rejects such a reply
// before the command sees it, so this drives Commands directly.
func TestCommands_Touch_UnexpectedStatus(t *testing.T) {
	cmds := NewCommands(executorFunc(func(_ context.Context, _ *meta.Request, fn ResponseFunc) error {
		fn(&meta.Response{Status: meta.StatusNS})
		return nil
	}))

	status, err := cmds.Touch(context.Background(), "k", ExpiresIn(time.Minute))

	require.ErrorContains(t, err, "touch failed with status: NS")
	assert.Equal(t, "Status(0)", status.String(), "a failed touch reports no status")
}

// F5 through the high-level batch: the value's injected reply must not reach
// the request after the rejected ms.
func TestClient_ExecuteBatch_StopsAtRejectedSet(t *testing.T) {
	mockConn := testutils.NewConnectionMock(f5Replies("CLIENT_ERROR options flags are too long\r\n"))
	client := newTestClient(t, mockConn)

	resps, err := client.ExecuteBatch(t.Context(), f5Batch())
	require.NoError(t, err)
	require.Len(t, resps, 3)
	assert.Equal(t, "v0", string(resps[0].Data))
	assert.ErrorIs(t, resps[2].Error, ErrBatchAborted)
	assert.Empty(t, resps[2].Data)
}

// A flag that does not start with a letter is rejected before anything is
// written: memcached 1.6.40+ answers such an ms before reading its data block,
// then runs the value as commands.
func TestClient_RejectsFlagNotStartingWithLetter(t *testing.T) {
	set := meta.NewRequest(meta.CmdSet, "k1", []byte("md victim\r\n"))
	set.Flags.AddTokenString(meta.FlagType('!'), "x")

	t.Run("Execute", func(t *testing.T) {
		mockConn := testutils.NewConnectionMock()
		client := newTestClient(t, mockConn)

		err := client.Execute(t.Context(), set, func(*meta.Response) {})

		var invalidRequest *InvalidRequestError
		require.ErrorAs(t, err, &invalidRequest)
		assert.Empty(t, mockConn.GetWrittenRequest(), "no bytes must reach the connection")
	})

	t.Run("ExecuteBatch", func(t *testing.T) {
		mockConn := testutils.NewConnectionMock()
		client := newTestClient(t, mockConn)

		_, err := client.ExecuteBatch(t.Context(), []*meta.Request{getReq("k0"), set})

		var invalidRequest *InvalidRequestError
		require.ErrorAs(t, err, &invalidRequest)
		assert.Empty(t, mockConn.GetWrittenRequest(), "no bytes must reach the connection")
	})
}
