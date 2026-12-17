package memcache

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/pior/memcache/internal/testutils"
	"github.com/pior/memcache/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// batchExecutor is an Executor whose ExecuteBatch is a function, to drive
// Commands with whatever a custom executor may return.
type batchExecutor func(reqs []*meta.Request) ([]*meta.Response, error)

func (batchExecutor) Execute(context.Context, *meta.Request, ResponseFunc) error {
	panic("not used")
}

func (f batchExecutor) ExecuteBatch(_ context.Context, reqs []*meta.Request) ([]*meta.Response, error) {
	return f(reqs)
}

// Commands over a bare Connection is a documented setup. When the stream is
// out of step, the replies the Connection read may belong to other requests:
// none may come back as an answer.
func TestCommands_OverConnection_OutOfStepBatchAnswersNothing(t *testing.T) {
	tests := []struct {
		name    string
		replies string
	}{
		{"a reply the command cannot produce", "VA 2\r\nv1\r\n" + "HD\r\n" + "MN\r\n"},
		{"bytes after the marker", "VA 2\r\nv1\r\n" + "EN\r\n" + "MN\r\n" + "EN\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, _ := newMockConnection(tt.replies)
			cmds := NewCommands(conn)

			items, err := cmds.MultiGet(t.Context(), []string{"k1", "k2"})

			assert.Equal(t, "k1=- k2=-", describeItems(items))
			var parseErr *meta.ParseError
			assert.ErrorAs(t, err, &parseErr)
		})
	}
}

func TestCommands_BatchExecutorContract(t *testing.T) {
	keys := []string{"k1", "k2"}
	errDown := errors.New("server down")

	t.Run("a short slice with an error answers nothing", func(t *testing.T) {
		cmds := NewCommands(batchExecutor(func([]*meta.Request) ([]*meta.Response, error) {
			return []*meta.Response{{Status: meta.StatusEN}}, errDown
		}))

		items, err := cmds.MultiGet(t.Context(), keys)
		assert.Equal(t, "k1=- k2=-", describeItems(items))
		assert.Equal(t, errDown, err, "the executor's error, unchanged")
	})

	t.Run("a nil slice with an error answers nothing", func(t *testing.T) {
		cmds := NewCommands(batchExecutor(func([]*meta.Request) ([]*meta.Response, error) {
			return nil, errDown
		}))

		statuses, err := cmds.MultiDelete(t.Context(), keys)
		assert.Equal(t, "- -", describeStatuses(statuses))
		assert.Equal(t, errDown, err)
	})

	t.Run("a short slice without an error answers nothing", func(t *testing.T) {
		cmds := NewCommands(batchExecutor(func([]*meta.Request) ([]*meta.Response, error) {
			return []*meta.Response{{Status: meta.StatusEN}}, nil
		}))

		items, err := cmds.MultiGet(t.Context(), keys)
		assert.Equal(t, "k1=- k2=-", describeItems(items))
		assert.EqualError(t, err, "memcache: got 1 responses for 2 requests")
	})

	t.Run("placeholders for the executor's error are not reported twice", func(t *testing.T) {
		cmds := NewCommands(batchExecutor(func([]*meta.Request) ([]*meta.Response, error) {
			return []*meta.Response{{Status: meta.StatusEN}, {Error: errDown}}, errDown
		}))

		items, err := cmds.MultiGet(t.Context(), keys)
		assert.Equal(t, "k1=NotFound k2=-", describeItems(items))
		assert.Equal(t, errDown, err)
	})

	t.Run("a nil entry with the executor's error adds nothing", func(t *testing.T) {
		cmds := NewCommands(batchExecutor(func([]*meta.Request) ([]*meta.Response, error) {
			return []*meta.Response{{Status: meta.StatusEN}, nil}, errDown
		}))

		items, err := cmds.MultiGet(t.Context(), keys)
		assert.Equal(t, "k1=NotFound k2=-", describeItems(items))
		assert.Equal(t, errDown, err, "the executor's error explains the nil entry")
	})

	// The message names no key, so a misbehaving executor gives one line
	// however many keys it answered wrongly.
	t.Run("unexpected statuses make one error", func(t *testing.T) {
		cmds := NewCommands(batchExecutor(func(reqs []*meta.Request) ([]*meta.Response, error) {
			resps := make([]*meta.Response, len(reqs))
			for i := range resps {
				resps[i] = &meta.Response{Status: meta.StatusHD}
			}
			return resps, nil
		}))

		items, err := cmds.MultiGet(t.Context(), []string{"k1", "k2", "k3"})
		assert.Equal(t, "k1=- k2=- k3=-", describeItems(items))
		assert.EqualError(t, err, "memcache: get: unexpected response status: HD (3 keys)")
	})

	t.Run("a nil entry is no answer", func(t *testing.T) {
		cmds := NewCommands(batchExecutor(func([]*meta.Request) ([]*meta.Response, error) {
			return []*meta.Response{{Status: meta.StatusEN}, nil}, nil
		}))

		items, err := cmds.MultiGet(t.Context(), keys)
		assert.Equal(t, "k1=NotFound k2=-", describeItems(items))
		assert.EqualError(t, err, "memcache: get: memcache: no response from the executor")
	})
}

func TestCommands_BatchErrorReplies(t *testing.T) {
	setItems := func(keys ...string) []SetItem {
		items := make([]SetItem, len(keys))
		for i, key := range keys {
			items[i] = SetItem{Key: key, Value: []byte("v")}
		}
		return items
	}

	// A server out of memory must not turn a large MultiSet into one line
	// per key: the statuses already say which keys.
	t.Run("identical error replies make one error", func(t *testing.T) {
		const oom = "SERVER_ERROR out of memory\r\n"
		bc, _ := newBatchTestClient(t, oom, "HD\r\n", oom, oom, "MN\r\n")

		results, err := bc.MultiSet(t.Context(), setItems("k1", "k2", "k3", "k4"))

		assert.Equal(t, "- Applied - -", describeStatuses(storeStatuses(results)))
		assert.EqualError(t, err, "memcache: set: SERVER_ERROR: out of memory (3 keys)")
		assert.Empty(t, opErrorKey(t, err), "no single key to name")
		var serverErr *meta.ServerError
		assert.ErrorAs(t, err, &serverErr)
	})

	t.Run("an aborted batch reports the rejection and the abort once", func(t *testing.T) {
		bc, _ := newBatchTestClient(t, "CLIENT_ERROR bad command line format\r\n")

		results, err := bc.MultiSet(t.Context(), setItems("k1", "k2", "k3"))

		assert.Equal(t, "- - -", describeStatuses(storeStatuses(results)))
		assert.EqualError(t, err, "memcache: set: CLIENT_ERROR: bad command line format\n"+
			"memcache: set: memcache: batch aborted after the server rejected an ms request (2 keys)")
		assert.ErrorIs(t, err, ErrBatchAborted)
	})
}

// Failures found before anything is sent leave every entry unanswered, so a
// caller looping over the results to find the misses still sees every key.
func TestCommands_BatchFailsBeforeSending(t *testing.T) {
	t.Run("an invalid key", func(t *testing.T) {
		bc, mock := newBatchTestClient(t)

		items, err := bc.MultiGet(t.Context(), []string{"k1", "bad key"})

		assert.Equal(t, "k1=- bad key=-", describeItems(items))
		var invalid *meta.InvalidRequestError
		assert.ErrorAs(t, err, &invalid)
		assert.Empty(t, mock.GetWrittenRequest())
	})

	t.Run("a closed client", func(t *testing.T) {
		client := newTestClient(t, testutils.NewConnectionMock())
		client.Close()

		statuses, err := client.MultiDelete(t.Context(), []string{"k1", "k2"})

		assert.Equal(t, "- -", describeStatuses(statuses))
		assert.ErrorIs(t, err, ErrClientClosed)
	})
}

// partialTestClient routes each key to the server named by its first letter
// ("a1" to a:11211). Servers in down fail to dial with their error; the others
// answer with their replies.
func partialTestClient(t *testing.T, replies map[string]string, down map[string]error) (*Client, *atomic.Int32) {
	t.Helper()
	var dials atomic.Int32
	conns := make(map[string]net.Conn)
	for addr, r := range replies {
		conns[addr] = testutils.NewConnectionMock(r)
	}
	dialer := &addressDialer{conns: conns, errors: down}
	client := NewClient(StaticServers("a:11211", "b:11211", "c:11211"), Config{
		Dialer: dialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			dials.Add(1)
			return dialer.DialContext(ctx, network, address)
		}),
		ServerSelector: func(key string, _ []Server) Server { return Server{Address: key[:1] + ":11211"} },
	})
	t.Cleanup(client.Close)
	return client, &dials
}

func TestClient_BatchWithAServerDown(t *testing.T) {
	errB := errors.New("b unreachable")
	down := map[string]error{"b:11211": errB}

	t.Run("MultiGet keeps the other servers' items", func(t *testing.T) {
		client, _ := partialTestClient(t, map[string]string{
			"a:11211": "VA 2\r\nva\r\nEN\r\nMN\r\n",
			"c:11211": "VA 2\r\nvc\r\nMN\r\n",
		}, down)

		items, err := client.MultiGet(t.Context(), []string{"a1", "b1", "c1", "a2", "b2"})

		assert.Equal(t, "a1=Applied b1=- c1=Applied a2=NotFound b2=-", describeItems(items))
		assert.Equal(t, "va vc", string(items[0].Value)+" "+string(items[2].Value))
		assert.ErrorIs(t, err, errB)
		opErr, ok := errors.AsType[*OpError](err)
		require.True(t, ok)
		assert.Equal(t, "batch b:11211", opErr.Op+" "+opErr.Address)
	})

	t.Run("MultiSet", func(t *testing.T) {
		client, _ := partialTestClient(t, map[string]string{
			"a:11211": "HD\r\nMN\r\n",
			"c:11211": "NS\r\nMN\r\n",
		}, down)

		results, err := client.MultiSet(t.Context(), []SetItem{
			{Key: "a1", Value: []byte("v")},
			{Key: "b1", Value: []byte("v")},
			{Key: "c1", Value: []byte("v"), Options: StoreOptions{CAS: 1}},
		})

		assert.Equal(t, "Applied - -", describeStatuses(storeStatuses(results)),
			"c1's NS is unexpected for a set: an error, reported with b's failure")
		assert.ErrorIs(t, err, errB)
		assert.ErrorContains(t, err, "unexpected store status: NS")
	})

	t.Run("MultiDelete", func(t *testing.T) {
		client, _ := partialTestClient(t, map[string]string{
			"a:11211": "HD\r\nMN\r\n",
			"c:11211": "NF\r\nMN\r\n",
		}, down)

		statuses, err := client.MultiDelete(t.Context(), []string{"c1", "b1", "a1"})

		assert.Equal(t, "NotFound - Applied", describeStatuses(statuses))
		assert.ErrorIs(t, err, errB)
	})

	t.Run("ExecuteBatch gives the failed server's requests a placeholder", func(t *testing.T) {
		client, _ := partialTestClient(t, map[string]string{"a:11211": "EN\r\nMN\r\n"}, down)

		resps, err := client.ExecuteBatch(t.Context(), []*meta.Request{getReq("b1"), getReq("a1")})

		require.Len(t, resps, 2)
		assert.Equal(t, "EN", string(resps[1].Status))
		require.NotNil(t, resps[0], "a placeholder, never a nil pointer")
		opErr, ok := errors.AsType[*OpError](resps[0].Error)
		require.True(t, ok)
		assert.Equal(t, "b:11211", opErr.Address)
		assert.ErrorIs(t, err, errB)
	})
}

func TestClient_BatchWithEveryServerDown(t *testing.T) {
	errA, errB := errors.New("a unreachable"), errors.New("b unreachable")

	t.Run("every entry is unanswered and every cause reported", func(t *testing.T) {
		client, _ := partialTestClient(t, nil, map[string]error{"a:11211": errA, "b:11211": errB})

		items, err := client.MultiGet(t.Context(), []string{"b1", "a1"})

		assert.Equal(t, "b1=- a1=-", describeItems(items))
		assert.ErrorIs(t, err, errA)
		assert.ErrorIs(t, err, errB)
	})

	t.Run("ExecuteBatch still returns one placeholder per request", func(t *testing.T) {
		client, _ := partialTestClient(t, nil, map[string]error{"a:11211": errA, "b:11211": errB})

		resps, err := client.ExecuteBatch(t.Context(), []*meta.Request{getReq("b1"), getReq("a1")})

		require.Len(t, resps, 2)
		assert.ErrorIs(t, resps[0].Error, errB)
		assert.ErrorIs(t, resps[1].Error, errA)
		assert.EqualError(t, err, "memcache: batch on a:11211: acquire: a unreachable\n"+
			"memcache: batch on b:11211: acquire: b unreachable", "one line per server, in address order")
	})

	t.Run("a cancelled context", func(t *testing.T) {
		client, _ := partialTestClient(t, map[string]string{"a:11211": "EN\r\nMN\r\n"}, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		items, err := client.MultiGet(ctx, []string{"a1"})

		assert.Equal(t, "a1=-", describeItems(items))
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestClient_ExecuteBatchRejectsInvalidRequestsBeforeSending(t *testing.T) {
	client, dials := partialTestClient(t, map[string]string{"a:11211": "EN\r\nMN\r\n"}, nil)

	resps, err := client.ExecuteBatch(t.Context(), []*meta.Request{getReq("a1"), getReq("b bad")})

	assert.Nil(t, resps)
	var invalid *meta.InvalidRequestError
	assert.ErrorAs(t, err, &invalid)
	assert.Equal(t, int32(0), dials.Load(), "no server may be contacted")
}
