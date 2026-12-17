package memcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pior/memcache/internal/testutils"
	"github.com/pior/memcache/meta"
	"github.com/sony/gobreaker/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// discardResponse is a ResponseFunc for tests that only assert on errors.
func discardResponse(*meta.Response) {}

// executeCollect runs req through e and returns an owned copy of the response,
// for tests that assert on response fields after Execute returns.
func executeCollect(ctx context.Context, e Executor, req *meta.Request) (*meta.Response, error) {
	var out *meta.Response
	err := e.Execute(ctx, req, func(resp *meta.Response) {
		out = &meta.Response{
			Status: resp.Status,
			Data:   bytes.Clone(resp.Data),
			Flags:  resp.Flags.Clone(),
			Error:  resp.Error,
		}
	})
	return out, err
}

// tripFastBreaker opens the breaker once 2 operations have been observed and
// all of them failed.
func tripFastBreaker() BreakerConfig {
	return BreakerConfig{
		Enabled:          true,
		TripMinRequests:  2,
		TripFailureRatio: 1,
	}
}

func newBreakerServerPool(t *testing.T, dialer Dialer) *ServerPool {
	t.Helper()
	config := Config{
		MaxConnsPerServer: 2,
		OperationTimeout:  time.Second,
		Dialer:            dialer,
		Breaker:           tripFastBreaker(),
	}
	sp, err := NewServerPool("test:11211", config)
	require.NoError(t, err)
	t.Cleanup(sp.pool.Close)
	return sp
}

func TestServerPool_BreakerOpensOnDialFailures(t *testing.T) {
	dialer := &mockDialer{error: net.ErrClosed}
	sp := newBreakerServerPool(t, dialer)
	req := meta.NewRequest(meta.CmdGet, "key", nil)

	for range 3 {
		err := sp.Execute(context.Background(), req, discardResponse)
		require.Error(t, err)
	}

	assert.Equal(t, gobreaker.StateOpen, sp.breaker.State(),
		"repeated dial failures must open the breaker")

	err := sp.Execute(context.Background(), req, discardResponse)
	assert.ErrorIs(t, err, ErrBreakerOpen)
}

// hangingDialer never connects, like a host that drops packets: the dial ends
// only when its context does, with the error net's dialer gives then.
func hangingDialer() Dialer {
	return dialFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: ctx.Err()}
	})
}

// A dial cut short by DialTimeout is the server's failure, as an I/O timeout
// under OperationTimeout is, so a host that drops packets opens the breaker.
// The caller's own deadline stays excluded.
func TestServerPool_BreakerCountsDialTimeouts(t *testing.T) {
	newPool := func(t *testing.T, dialer Dialer, dialTimeout time.Duration) *ServerPool {
		t.Helper()
		sp, err := NewServerPool("test:11211", Config{
			MaxConnsPerServer: 2,
			OperationTimeout:  time.Second,
			DialTimeout:       dialTimeout,
			Dialer:            dialer,
			Breaker:           tripFastBreaker(),
		})
		require.NoError(t, err)
		t.Cleanup(sp.pool.Close)
		return sp
	}
	req := meta.NewRequest(meta.CmdGet, "key", nil)

	t.Run("DialTimeout counts", func(t *testing.T) {
		sp := newPool(t, hangingDialer(), 10*time.Millisecond)

		for range 2 {
			err := sp.Execute(context.Background(), req, discardResponse)
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			assert.NotErrorIs(t, err, context.DeadlineExceeded, "it would read as the caller's deadline")
		}

		assert.Equal(t, gobreaker.StateOpen, sp.breaker.State())
	})

	t.Run("the caller's deadline does not", func(t *testing.T) {
		sp := newPool(t, hangingDialer(), time.Minute)

		for range 4 {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			err := sp.Execute(ctx, req, discardResponse)
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}

		counts := sp.breaker.Counts()
		assert.Equal(t, "failures=0 exclusions=4",
			fmt.Sprintf("failures=%d exclusions=%d", counts.TotalFailures, counts.TotalExclusions))
	})

	t.Run("other dial errors keep their cause", func(t *testing.T) {
		refused := dialFunc(func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		})
		sp := newPool(t, refused, time.Second)

		err := sp.Execute(context.Background(), req, discardResponse)
		require.ErrorIs(t, err, syscall.ECONNREFUSED)
		assert.NotErrorIs(t, err, os.ErrDeadlineExceeded)
	})
}

// A caller canceling its context says nothing about the server: it must not
// count as a failure and open the breaker.
func TestServerPool_BreakerIgnoresCanceledContext(t *testing.T) {
	dialer := &mockDialer{error: net.ErrClosed} // dial would fail, but we never get there
	sp := newBreakerServerPool(t, dialer)
	req := meta.NewRequest(meta.CmdGet, "key", nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for range 5 {
		err := sp.Execute(ctx, req, discardResponse)
		require.ErrorIs(t, err, context.Canceled)
	}

	assert.Equal(t, gobreaker.StateClosed, sp.breaker.State(),
		"canceled contexts must not open the breaker")
}

// A caller's own deadline expiring (e.g. while waiting for a connection from a
// saturated pool) is client-side and must not count as a server failure.
func TestServerPool_BreakerIgnoresCallerDeadline(t *testing.T) {
	dialer := &mockDialer{error: net.ErrClosed} // dial would fail, but we never get there
	sp := newBreakerServerPool(t, dialer)
	req := meta.NewRequest(meta.CmdGet, "key", nil)

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	for range 5 {
		err := sp.Execute(ctx, req, discardResponse)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}

	assert.Equal(t, gobreaker.StateClosed, sp.breaker.State(),
		"expired caller deadlines must not open the breaker")
}

type acquireFuncPool struct {
	acquire func(context.Context) (poolResource, error)
}

func (p *acquireFuncPool) Acquire(ctx context.Context) (poolResource, error) {
	return p.acquire(ctx)
}

func (*acquireFuncPool) AcquireAllIdle() []poolResource { return nil }
func (*acquireFuncPool) Close()                         {}
func (*acquireFuncPool) Metrics() ConnPoolMetrics       { return ConnPoolMetrics{} }

func newBreakerServerPoolWithAcquire(t *testing.T, breaker BreakerConfig, acquire func(context.Context) (poolResource, error)) *ServerPool {
	t.Helper()
	sp, err := NewServerPool("test:11211", Config{
		MaxConnsPerServer: 1,
		OperationTimeout:  time.Second,
		Dialer:            &mockDialer{error: net.ErrClosed},
		Breaker:           breaker,
	})
	require.NoError(t, err)
	sp.pool.Close()
	sp.pool = &acquireFuncPool{acquire: acquire}
	return sp
}

func TestServerPool_BreakerExclusionsPreserveFailureCounts(t *testing.T) {
	call := 0
	sp := newBreakerServerPoolWithAcquire(t, tripFastBreaker(), func(ctx context.Context) (poolResource, error) {
		call++
		if call == 2 {
			return nil, ctx.Err()
		}
		return nil, net.ErrClosed
	})
	req := getReq("key")

	require.ErrorIs(t, sp.Execute(context.Background(), req, discardResponse), net.ErrClosed)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, sp.Execute(canceled, req, discardResponse), context.Canceled)

	require.ErrorIs(t, sp.Execute(context.Background(), req, discardResponse), net.ErrClosed)
	assert.Equal(t, gobreaker.StateOpen, sp.breaker.State(),
		"an excluded request must not dilute the failure counts")
}

func TestServerPool_BreakerExclusionDoesNotCloseHalfOpenState(t *testing.T) {
	breaker := BreakerConfig{
		Enabled:          true,
		TripMinRequests:  1,
		TripFailureRatio: 1,
		OpenDuration:     20 * time.Millisecond,
	}
	sp := newBreakerServerPoolWithAcquire(t, breaker, func(ctx context.Context) (poolResource, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, net.ErrClosed
	})
	req := getReq("key")

	require.ErrorIs(t, sp.Execute(context.Background(), req, discardResponse), net.ErrClosed)
	require.Equal(t, gobreaker.StateOpen, sp.breaker.State())
	require.Eventually(t, func() bool {
		return sp.breaker.State() == gobreaker.StateHalfOpen
	}, time.Second, time.Millisecond)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, sp.Execute(canceled, req, discardResponse), context.Canceled)

	assert.Equal(t, gobreaker.StateHalfOpen, sp.breaker.State(),
		"an excluded request must not count as the success that closes a half-open breaker")
	counts := sp.breaker.Counts()
	assert.Zero(t, counts.TotalSuccesses)
	assert.Zero(t, counts.TotalFailures)
	assert.Zero(t, counts.ConsecutiveSuccesses)
	assert.Zero(t, counts.ConsecutiveFailures)
}

func TestServerPool_BreakerAttributesIOTimeout(t *testing.T) {
	tests := []struct {
		name              string
		newContext        func(t *testing.T) context.Context
		connectionTimeout time.Duration
		wantContextError  bool
		wantFailures      uint32
	}{
		{
			name: "caller deadline is excluded",
			newContext: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			connectionTimeout: time.Second,
			wantContextError:  true,
			wantFailures:      0,
		},
		{
			name: "operator timeout is a failure",
			newContext: func(*testing.T) context.Context {
				return context.Background()
			},
			connectionTimeout: 20 * time.Millisecond,
			wantContextError:  false,
			wantFailures:      1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, server := net.Pipe()
			t.Cleanup(func() {
				_ = client.Close()
				_ = server.Close()
			})
			// A trip volume no test can reach: only the counts are asserted.
			neverTrips := BreakerConfig{Enabled: true, TripMinRequests: math.MaxUint32}
			sp, err := NewServerPool("test:11211", Config{
				MaxConnsPerServer: 1,
				OperationTimeout:  tt.connectionTimeout,
				Dialer:            &mockDialer{conn: client},
				Breaker:           neverTrips,
			})
			require.NoError(t, err)
			t.Cleanup(sp.pool.Close)

			err = sp.Execute(tt.newContext(t), getReq("key"), discardResponse)

			require.Error(t, err)
			assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
			assert.Equal(t, tt.wantContextError, errors.Is(err, context.DeadlineExceeded))
			assert.Equal(t, tt.wantFailures, sp.breaker.Counts().TotalFailures)
		})
	}
}

// An invalid request is rejected client-side: not a server failure.
func TestServerPool_BreakerIgnoresInvalidRequest(t *testing.T) {
	dialer := &mockDialer{conn: newPingableMockConn()}
	sp := newBreakerServerPool(t, dialer)
	req := meta.NewRequest(meta.CmdGet, "bad key", nil)

	for range 5 {
		err := sp.Execute(context.Background(), req, discardResponse)
		var invalidRequest *meta.InvalidRequestError
		require.ErrorAs(t, err, &invalidRequest)
	}

	assert.Equal(t, gobreaker.StateClosed, sp.breaker.State(),
		"invalid requests must not open the breaker")
}

// A reply the command cannot produce means the connection is out of sync. Like
// an unknown status, it destroys the connection and counts as a breaker
// failure, for single requests and batches alike.
func TestServerPool_ReplyTheCommandCannotProduce(t *testing.T) {
	getReq := meta.NewRequest(meta.CmdGet, "k", nil).AddReturnValue()

	tests := []struct {
		name  string
		reply string
		run   func(sp *ServerPool) error
	}{
		{"execute", "HD\r\n", func(sp *ServerPool) error {
			return sp.Execute(context.Background(), getReq, discardResponse)
		}},
		{"batch", "HD\r\nMN\r\n", func(sp *ServerPool) error {
			_, err := sp.ExecuteBatch(context.Background(), []*meta.Request{getReq})
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp := newBreakerServerPool(t, dialFunc(func(context.Context, string, string) (net.Conn, error) {
				return testutils.NewConnectionMock(tt.reply), nil
			}))

			err := tt.run(sp)

			var parseErr *meta.ParseError
			require.ErrorAs(t, err, &parseErr)
			assert.Equal(t, uint32(1), sp.breaker.Counts().TotalFailures)
			assert.Eventually(t, func() bool { return sp.Metrics().Conns.DestroyedConns == 1 },
				time.Second, time.Millisecond, "the connection must be destroyed")
		})
	}
}

// idleNetConn is a net.Conn stub whose Read blocks forever, for pool tests
// that never perform I/O.
type idleNetConn struct{}

func (idleNetConn) Read(b []byte) (int, error)         { select {} }
func (idleNetConn) Write(b []byte) (int, error)        { return len(b), nil }
func (idleNetConn) Close() error                       { return nil }
func (idleNetConn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (idleNetConn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (idleNetConn) SetDeadline(t time.Time) error      { return nil }
func (idleNetConn) SetReadDeadline(t time.Time) error  { return nil }
func (idleNetConn) SetWriteDeadline(t time.Time) error { return nil }

func newPingableMockConn() net.Conn {
	return idleNetConn{}
}

func TestServerPool_Address(t *testing.T) {
	sp, err := NewServerPool("host:11211", Config{MaxConnsPerServer: 1, Dialer: &net.Dialer{}})
	require.NoError(t, err)
	t.Cleanup(sp.pool.Close)
	assert.Equal(t, "host:11211", sp.Address())
}

func TestServerPool_ExecuteBatch_WithBreaker(t *testing.T) {
	t.Run("empty batch", func(t *testing.T) {
		sp := newBreakerServerPool(t, &mockDialer{conn: idleNetConn{}})
		resps, err := sp.ExecuteBatch(context.Background(), nil)
		require.NoError(t, err)
		assert.Nil(t, resps)
	})

	t.Run("dial failures open the breaker", func(t *testing.T) {
		sp := newBreakerServerPool(t, &mockDialer{error: net.ErrClosed})
		reqs := []*meta.Request{meta.NewRequest(meta.CmdGet, "key", nil)}

		for range 3 {
			_, err := sp.ExecuteBatch(context.Background(), reqs)
			require.Error(t, err)
		}
		assert.Equal(t, gobreaker.StateOpen, sp.breaker.State())

		_, err := sp.ExecuteBatch(context.Background(), reqs)
		assert.ErrorIs(t, err, ErrBreakerOpen)
	})
}

func TestOpError_Message(t *testing.T) {
	tests := []struct {
		name string
		err  *OpError
		want string
	}{
		{
			name: "op with server",
			err:  &OpError{Op: OpGet, Address: "cache1:11211", Err: errors.New("timeout")},
			want: "memcache: get on cache1:11211: timeout",
		},
		{
			name: "batch",
			err:  &OpError{Op: OpBatch, Address: "cache1:11211", Err: errors.New("timeout")},
			want: "memcache: batch on cache1:11211: timeout",
		},
		{
			name: "no server",
			err:  &OpError{Op: OpGet, Err: errors.New("boom")},
			want: "memcache: get: boom",
		},
		{
			// Keys often carry PII and have unbounded cardinality: they are
			// available in the Key field but kept out of the message.
			name: "key is not part of the message",
			err:  &OpError{Op: OpSet, Key: "user:42:email", Address: "s:1", Err: errors.New("x")},
			want: "memcache: set on s:1: x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.err.Error())
		})
	}
}

func TestOpError_Wrapping(t *testing.T) {
	t.Run("server and op context on dial failure", func(t *testing.T) {
		dialer := &mockDialer{error: net.ErrClosed}
		sp := newBreakerServerPool(t, dialer)

		req := meta.NewRequest(meta.CmdGet, "key", nil).AddReturnValue()
		err := sp.Execute(context.Background(), req, discardResponse)

		var opErr *OpError
		require.ErrorAs(t, err, &opErr)
		assert.Equal(t, OpGet, opErr.Op, "the error names the operation, not the mg carrying it")
		assert.Equal(t, "key", opErr.Key)
		assert.Equal(t, "test:11211", opErr.Address)
		assert.ErrorIs(t, err, net.ErrClosed, "the cause must stay reachable")
	})

	t.Run("breaker rejection carries server context", func(t *testing.T) {
		dialer := &mockDialer{error: net.ErrClosed}
		sp := newBreakerServerPool(t, dialer)
		req := meta.NewRequest(meta.CmdGet, "key", nil)

		for range 3 {
			_ = sp.Execute(context.Background(), req, discardResponse)
		}
		err := sp.Execute(context.Background(), req, discardResponse)
		require.ErrorIs(t, err, ErrBreakerOpen)

		var opErr *OpError
		require.ErrorAs(t, err, &opErr)
		assert.Equal(t, "test:11211", opErr.Address)
	})

	t.Run("no double wrapping", func(t *testing.T) {
		dialer := &mockDialer{error: net.ErrClosed}
		sp := newBreakerServerPool(t, dialer)

		err := sp.Execute(context.Background(), meta.NewRequest(meta.CmdGet, "key", nil), discardResponse)

		var opErr *OpError
		require.ErrorAs(t, err, &opErr)
		_, stillWrapped := errors.AsType[*OpError](opErr.Err)
		assert.False(t, stillWrapped, "the cause must not be another OpError")
	})
}

// dialFunc adapts a function to the Dialer interface, for tests that need a
// fresh connection per dial.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

// TestServerPool_ResponseFuncPanicReleasesSlot guards against a panic in fn
// leaking the pool slot: with MaxConnsPerServer 1, the operation after the panic must
// still get a connection rather than wait on the pool forever.
func TestServerPool_ResponseFuncPanicReleasesSlot(t *testing.T) {
	newPool := func(t *testing.T, breaker BreakerConfig) (*ServerPool, *atomic.Int32) {
		t.Helper()
		var dials atomic.Int32
		dialer := dialFunc(func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return testutils.NewConnectionMock("HD\r\n", "HD\r\n"), nil
		})
		sp, err := NewServerPool("test:11211", Config{
			MaxConnsPerServer: 1,
			OperationTimeout:  time.Second,
			Dialer:            dialer,
			Breaker:           breaker,
		})
		require.NoError(t, err)
		// pool.Close blocks until every slot is back; on a leaked slot that
		// would hang the test run instead of reporting the failure.
		t.Cleanup(func() {
			if !t.Failed() {
				sp.pool.Close()
			}
		})
		return sp, &dials
	}

	run := func(t *testing.T, sp *ServerPool, dials *atomic.Int32) {
		t.Helper()
		req := meta.NewRequest(meta.CmdSet, "key", []byte("value"))

		panicked := func() (recovered any) {
			defer func() { recovered = recover() }()
			_ = sp.Execute(context.Background(), req, func(*meta.Response) {
				panic("fn failed")
			})
			return nil
		}()
		assert.Equal(t, "fn failed", panicked, "the panic must propagate to the caller")

		// A leaked slot makes this acquire block until the deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		err := sp.Execute(ctx, req, discardResponse)
		require.NoError(t, err)

		// The connection fn panicked on is in an unknown state: it must have
		// been destroyed, so the second operation dialed a fresh one.
		assert.Equal(t, int32(2), dials.Load(), "dials")
	}

	t.Run("without breaker", func(t *testing.T) {
		sp, dials := newPool(t, BreakerConfig{})
		run(t, sp, dials)
	})

	t.Run("with breaker", func(t *testing.T) {
		sp, dials := newPool(t, BreakerConfig{Enabled: true})
		run(t, sp, dials)
	})
}

// TestNewServerPool_AppliesDefaults guards the exported constructor against
// a zero-value Config: without defaults a zero MaxConnsPerServer is rejected
// by the pool and a zero OperationTimeout leaves pings unbounded.
func TestNewServerPool_AppliesDefaults(t *testing.T) {
	sp, err := NewServerPool("host:11211", Config{})
	require.NoError(t, err)
	t.Cleanup(sp.pool.Close)

	assert.Equal(t, DefaultMaxConnsPerServer, sp.maxSize, "maxSize")
	assert.Equal(t, DefaultOperationTimeout, sp.pingTimeout, "pingTimeout")
	assert.Equal(t, DefaultIdleConnCheckAfter, sp.idleConnCheck, "idleConnCheck")
}

func TestConfig_SetDefaultsIsIdempotent(t *testing.T) {
	var config Config
	config.setDefaults()
	once := fmt.Sprintf("%+v", config) // as a string: Config holds funcs, which DeepEqual never equates
	config.setDefaults()
	assert.Equal(t, once, fmt.Sprintf("%+v", config))
}

// A batch carrying its own mn used to end at that mn's reply, leaving the
// rest of its replies on the connection for the next operation to read as its
// own (found by formal/connsync). It is now rejected before anything is
// written, and the connection stays in the pool.
func TestServerPool_ExecuteBatch_RejectsNoOpRequest(t *testing.T) {
	conn := testutils.NewConnectionMock("VA 2\r\nv2\r\n")
	sp, err := NewServerPool("host:11211", Config{
		MaxConnsPerServer: 1,
		Dialer:            &mockDialer{conn: conn},
	})
	require.NoError(t, err)
	t.Cleanup(sp.Close)

	_, err = sp.ExecuteBatch(t.Context(), []*meta.Request{
		meta.NewRequest(meta.CmdNoOp, "", nil),
		meta.NewRequest(meta.CmdGet, "k1", nil).AddReturnValue(),
	})
	var invalidRequest *meta.InvalidRequestError
	require.ErrorAs(t, err, &invalidRequest)
	assert.Empty(t, conn.GetWrittenRequest(), "no bytes must reach the connection")

	var value string
	err = sp.Execute(t.Context(), meta.NewRequest(meta.CmdGet, "k2", nil).AddReturnValue(), func(resp *meta.Response) {
		value = string(resp.Data)
	})
	require.NoError(t, err)
	assert.Equal(t, "v2", value)
	assert.Equal(t, "0", strconv.FormatInt(sp.Metrics().Conns.DestroyedConns, 10), "the rejected batch must not destroy the connection")
}

func TestServerPool_ExecuteBatch_DestroysConnectionAfterRejectedSet(t *testing.T) {
	conn := testutils.NewConnectionMock(f5Replies("CLIENT_ERROR options flags are too long\r\n"))
	sp, err := NewServerPool("host:11211", Config{
		MaxConnsPerServer: 1,
		Dialer:            &mockDialer{conn: conn},
	})
	require.NoError(t, err)
	t.Cleanup(sp.Close)

	resps, err := sp.ExecuteBatch(t.Context(), f5Batch())
	require.NoError(t, err)
	require.Len(t, resps, 3)
	assert.ErrorIs(t, resps[2].Error, ErrBatchAborted)
	assert.Eventually(t, func() bool { return sp.Metrics().Conns.DestroyedConns == 1 },
		time.Second, time.Millisecond, "the connection holds unread replies and must be destroyed")
}

func TestServerPool_Execute_DestroysConnectionWithBytesLeft(t *testing.T) {
	conn := testutils.NewConnectionMock("VA 2\r\nv1\r\nEN\r\n")
	sp, err := NewServerPool("host:11211", Config{
		MaxConnsPerServer: 1,
		Dialer:            &mockDialer{conn: conn},
	})
	require.NoError(t, err)
	t.Cleanup(sp.Close)

	err = sp.Execute(t.Context(), meta.NewRequest(meta.CmdGet, "k1", nil).AddReturnValue(), func(*meta.Response) {})

	var parseErr *meta.ParseError
	require.ErrorAs(t, err, &parseErr)
	assert.Eventually(t, func() bool { return sp.Metrics().Conns.DestroyedConns == 1 },
		time.Second, time.Millisecond, "the stray reply must not reach the next operation")
}
