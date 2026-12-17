package memcache

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An operation that passed the Client's entry check before Close reaches
// getOrCreate after closeAll. The pools stay in the map, so the closed check
// is what keeps such an operation from getting a closed pool.
func TestServerPools_AfterCloseAll(t *testing.T) {
	const addr = "a:11211"

	closedPools := func(t *testing.T) *serverPools {
		t.Helper()
		p := newServerPools()
		_, err := p.getOrCreate(addr, func() (*ServerPool, error) { return &ServerPool{addr: addr}, nil })
		require.NoError(t, err)
		require.Len(t, p.closeAll(), 1)
		return p
	}
	mustNotCreate := func() (*ServerPool, error) {
		t.Fatal("no pool may be created after closeAll")
		return nil, nil
	}

	t.Run("getOrCreate refuses a pool still in the map", func(t *testing.T) {
		_, err := closedPools(t).getOrCreate(addr, mustNotCreate)
		assert.ErrorIs(t, err, ErrClientClosed)
	})

	t.Run("getOrCreate refuses a new pool", func(t *testing.T) {
		_, err := closedPools(t).getOrCreate("b:11211", mustNotCreate)
		assert.ErrorIs(t, err, ErrClientClosed)
	})

	// closeAll already returned every pool for closing: reaping one again
	// would close it twice.
	t.Run("reapDeparted leaves the pools to closeAll", func(t *testing.T) {
		p := closedPools(t)
		for range reapAfterMissedPasses + 1 {
			assert.Empty(t, p.reapDeparted(map[string]struct{}{}))
		}
	})
}
