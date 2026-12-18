package memcache

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pior/memcache/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testMemcacheAddr = "127.0.0.1:11211"
)

// skipBeforeMemcached skips a test of server behaviour that the memcached at
// testMemcacheAddr predates. CI runs the suite against older releases too.
func skipBeforeMemcached(t *testing.T, minimum string) {
	t.Helper()

	conn, err := net.DialTimeout("tcp", testMemcacheAddr, time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))

	_, err = conn.Write([]byte("version\r\n"))
	require.NoError(t, err)
	line, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	version, ok := strings.CutPrefix(strings.TrimSpace(line), "VERSION ")
	require.True(t, ok, "unexpected version reply %q", line)

	if slices.Compare(versionNumbers(t, version), versionNumbers(t, minimum)) < 0 {
		t.Skipf("needs memcached %s or later, the server runs %s", minimum, version)
	}
}

// versionNumbers splits "1.6.47" into [1 6 47], ignoring a "-suffix".
func versionNumbers(t *testing.T, version string) []int {
	t.Helper()
	version, _, _ = strings.Cut(version, "-")
	var numbers []int
	for part := range strings.SplitSeq(version, ".") {
		n, err := strconv.Atoi(part)
		require.NoError(t, err, "version %q", version)
		numbers = append(numbers, n)
	}
	return numbers
}

// storeErr keeps a store's error for call sites that assert only on it.
func storeErr(_ StoreResult, err error) error { return err }

// assertCounter checks a counter result's key, value and status; the CAS token
// is server-assigned and not compared.
func assertCounter(t *testing.T, got Counter, key string, value uint64, status Status, msgAndArgs ...any) {
	t.Helper()
	assert.Equal(t, key, got.Key, msgAndArgs...)
	assert.Equal(t, value, got.Value, msgAndArgs...)
	assert.Equal(t, status.String(), got.Status.String(), msgAndArgs...)
}

func createTestClient(t *testing.T) *Client {
	t.Helper()

	config := Config{
		MaxConnsPerServer:   10,
		MaxConnLifetime:     5 * time.Minute,
		MaxConnIdleTime:     1 * time.Minute,
		MaintenanceInterval: 10 * time.Second,
	}

	servers := StaticServers(testMemcacheAddr)
	client := NewClient(servers, config)

	t.Cleanup(func() {
		client.Close()
	})

	return client
}

func TestIntegration_GetSet(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	tests := []struct {
		name  string
		key   string
		value []byte
		ttl   TTL
	}{
		{
			name:  "simple string value",
			key:   "test:simple",
			value: []byte("hello world"),
			ttl:   NoTTL,
		},
		{
			name:  "with TTL",
			key:   "test:ttl",
			value: []byte("expires"),
			ttl:   ExpiresIn(60 * time.Second),
		},
		{
			name:  "empty value",
			key:   "test:empty",
			value: []byte{},
			ttl:   NoTTL,
		},
		{
			name:  "binary data",
			key:   "test:binary",
			value: []byte{0x00, 0x01, 0x02, 0xFF, 0xFE},
			ttl:   NoTTL,
		},
		{
			name:  "large value",
			key:   "test:large",
			value: make([]byte, 10000),
			ttl:   NoTTL,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set the item
			_, err := client.Set(ctx, tt.key, tt.value, StoreOptions{TTL: tt.ttl})
			require.NoError(t, err)

			// Get the item back
			item, err := client.Get(ctx, tt.key)
			require.NoError(t, err)
			assert.True(t, item.Status.OK())
			assert.Equal(t, tt.key, item.Key)
			assert.Equal(t, tt.value, item.Value)

			// Clean up
			_, err = client.Delete(ctx, tt.key)
			require.NoError(t, err)
		})
	}
}

func TestIntegration_GetMiss(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	// Try to get a non-existent key
	item, err := client.Get(ctx, "nonexistent:key")
	require.NoError(t, err)
	assert.False(t, item.Status.OK())
	assert.Equal(t, "nonexistent:key", item.Key)
	assert.Nil(t, item.Value)
}

func TestIntegration_Add(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	key := "test:add"

	// Ensure key doesn't exist
	_, _ = client.Delete(ctx, key)

	// First add should succeed
	_, err := client.Add(ctx, key, []byte("first"))
	require.NoError(t, err)

	// Verify it was stored
	item, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.True(t, item.Status.OK())
	assert.Equal(t, []byte("first"), item.Value)

	// Second add is not applied (key exists)
	res, err := client.Add(ctx, key, []byte("second"))
	require.NoError(t, err)
	assert.Equal(t, StatusExists, res.Status)

	// Value should still be "first"
	item, err = client.Get(ctx, key)
	require.NoError(t, err)
	assert.True(t, item.Status.OK())
	assert.Equal(t, []byte("first"), item.Value)

	// Clean up
	_, _ = client.Delete(ctx, key)
}

func TestIntegration_Delete(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	key := "test:delete"

	// Set a key
	_, err := client.Set(ctx, key, []byte("to be deleted"))
	require.NoError(t, err)

	// Verify it exists
	item, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.True(t, item.Status.OK())

	// Delete it
	_, err = client.Delete(ctx, key)
	require.NoError(t, err)

	// Verify it's gone
	item, err = client.Get(ctx, key)
	require.NoError(t, err)
	assert.False(t, item.Status.OK())

	// Delete non-existent key should not error
	_, err = client.Delete(ctx, "nonexistent:key")
	require.NoError(t, err)
}

func TestIntegration_Increment(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	key := "test:counter"

	// Clean up first
	_, _ = client.Delete(ctx, key)

	tests := []struct {
		name          string
		delta         uint64
		expectedValue uint64
	}{
		{
			name:          "first increment creates with delta",
			delta:         1,
			expectedValue: 1,
		},
		{
			name:          "increment by 5",
			delta:         5,
			expectedValue: 6,
		},
		{
			name:          "increment by 10",
			delta:         10,
			expectedValue: 16,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := client.Increment(ctx, key, tt.delta, CounterOptions{Create: true, Initial: tt.delta})
			require.NoError(t, err)
			assertCounter(t, value, key, tt.expectedValue, StatusApplied)
		})
	}

	// Clean up
	_, _ = client.Delete(ctx, key)
}

func TestIntegration_Decrement(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	key := "test:counter:negative"

	// Clean up first
	_, _ = client.Delete(ctx, key)

	tests := []struct {
		name           string
		decrement      bool
		delta          uint64
		expectedValue  uint64
		expectedStatus Status
		description    string
	}{
		{
			name:           "missing counter",
			decrement:      true,
			delta:          5,
			expectedValue:  0,
			expectedStatus: StatusNotFound,
			description:    "Decrement does not initialize a missing counter",
		},
		{
			name:           "increment by 10",
			delta:          10,
			expectedValue:  10,
			expectedStatus: StatusApplied,
			description:    "Positive delta increases counter normally",
		},
		{
			name:           "decrement by 3",
			decrement:      true,
			delta:          3,
			expectedValue:  7,
			expectedStatus: StatusApplied,
			description:    "Decrement reduces a positive value",
		},
		{
			name:           "decrement by 10 (wraps to 0)",
			decrement:      true,
			delta:          10,
			expectedValue:  0,
			expectedStatus: StatusApplied,
			description:    "Decrementing below 0 wraps to 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var value Counter
			var err error
			if tt.decrement {
				value, err = client.Decrement(ctx, key, tt.delta)
			} else {
				value, err = client.Increment(ctx, key, tt.delta, CounterOptions{Create: true, Initial: tt.delta})
			}
			require.NoError(t, err, tt.description)
			assertCounter(t, value, key, tt.expectedValue, tt.expectedStatus, tt.description)
		})
	}

	// Clean up
	_, _ = client.Delete(ctx, key)
}

func TestIntegration_IncrementWithTTL(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow test in short mode")
	}

	client := createTestClient(t)
	ctx := context.Background()

	key := "test:counter:ttl"
	_, _ = client.Delete(ctx, key)

	// Increment with 2 second TTL
	value, err := client.Increment(ctx, key, 5, CounterOptions{TTL: ExpiresIn(2 * time.Second), Create: true, Initial: 5})
	require.NoError(t, err)
	assertCounter(t, value, key, 5, StatusApplied)

	// Should exist immediately
	value, err = client.Increment(ctx, key, 3, CounterOptions{TTL: ExpiresIn(2 * time.Second), Create: true, Initial: 3})
	require.NoError(t, err)
	assertCounter(t, value, key, 8, StatusApplied)

	// Wait for expiration
	time.Sleep(3 * time.Second)

	// Should be gone and recreated with delta
	value, err = client.Increment(ctx, key, 10, CounterOptions{TTL: ExpiresIn(2 * time.Second), Create: true, Initial: 10})
	require.NoError(t, err)
	assertCounter(t, value, key, 10, StatusApplied, "After expiration, should create new counter with initial value = delta")

	// Clean up
	_, _ = client.Delete(ctx, key)
}

func TestIntegration_SetOverwrite(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	key := "test:overwrite"

	// Set initial value
	_, err := client.Set(ctx, key, []byte("first"))
	require.NoError(t, err)

	// Overwrite with new value
	_, err = client.Set(ctx, key, []byte("second"))
	require.NoError(t, err)

	// Verify new value
	item, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.True(t, item.Status.OK())
	assert.Equal(t, []byte("second"), item.Value)

	// Clean up
	_, _ = client.Delete(ctx, key)
}

func TestIntegration_TTLExpiration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow test in short mode")
	}

	client := createTestClient(t)
	ctx := context.Background()

	key := "test:expire"

	// Set with 2 second TTL
	_, err := client.Set(ctx, key, []byte("expires soon"), StoreOptions{TTL: ExpiresIn(2 * time.Second)})
	require.NoError(t, err)

	// Should exist immediately
	item, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.True(t, item.Status.OK())

	// Wait for expiration
	time.Sleep(3 * time.Second)

	// Should be gone now
	item, err = client.Get(ctx, key)
	require.NoError(t, err)
	assert.False(t, item.Status.OK())
}

func TestIntegration_ErrorCases(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	t.Run("set with invalid key too long", func(t *testing.T) {
		_, err := client.Set(ctx, strings.Repeat("k", 251), []byte("value"))
		assert.ErrorContains(t, err, "key exceeds maximum length of 250 bytes")
		var wantErr *meta.InvalidRequestError
		assert.ErrorAs(t, err, &wantErr)
	})

	t.Run("get with empty key", func(t *testing.T) {
		_, err := client.Get(ctx, "")
		assert.ErrorContains(t, err, "key is empty")

		var opErr *OpError
		require.ErrorAs(t, err, &opErr)
		assert.Equal(t, OpGet, opErr.Op)
		assert.Equal(t, testMemcacheAddr, opErr.Address)
	})

	t.Run("increment non-numeric value", func(t *testing.T) {
		key := "test:nonnumeric"
		_, _ = client.Delete(ctx, key)

		// Set a non-numeric value
		_, err := client.Set(ctx, key, []byte("not a number"))
		require.NoError(t, err)

		// Try to increment - memcache should return CLIENT_ERROR
		_, err = client.Increment(ctx, key, 1, CounterOptions{Create: true, Initial: 1})
		assert.EqualError(t, err, "CLIENT_ERROR: cannot increment or decrement non-numeric value")
	})
}

func TestIntegration_ContextCancellation(t *testing.T) {
	client := createTestClient(t)

	t.Run("cancelled context on get", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // Cancel immediately

		_, err := client.Get(ctx, "test:key")
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("timeout context on get", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
		defer cancel()

		time.Sleep(10 * time.Millisecond) // Ensure timeout occurs

		_, err := client.Get(ctx, "test:key")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestIntegration_ConnectionPooling(t *testing.T) {
	// Create client with small pool
	config := Config{
		MaxConnsPerServer:   2,
		MaxConnLifetime:     5 * time.Minute,
		MaxConnIdleTime:     1 * time.Minute,
		MaintenanceInterval: time.Hour, // keep the background loop dormant for this test
	}

	servers := StaticServers(testMemcacheAddr)
	client := NewClient(servers, config)
	defer client.Close()

	ctx := context.Background()

	// Perform multiple operations - should reuse connections
	for i := range 10 {
		key := fmt.Sprintf("test:pool:%d", i)
		_, err := client.Set(ctx, key, fmt.Appendf(nil, "value%d", i))
		require.NoError(t, err)

		item, err := client.Get(ctx, key)
		require.NoError(t, err)
		assert.True(t, item.Status.OK())

		_, err = client.Delete(ctx, key)
		require.NoError(t, err)
	}
}

func TestIntegration_Concurrency(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	numGoroutines := 50
	numOperations := 20

	var wg sync.WaitGroup
	errors := make(chan error, numGoroutines*numOperations)

	// Launch concurrent goroutines
	for i := range numGoroutines {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()

			for j := range numOperations {
				key := fmt.Sprintf("test:concurrent:%d:%d", workerID, j)

				// Set
				_, err := client.Set(ctx, key, fmt.Appendf(nil, "value-%d-%d", workerID, j))
				if err != nil {
					errors <- fmt.Errorf("set failed: %w", err)
					continue
				}

				// Get
				item, err := client.Get(ctx, key)
				if err != nil {
					errors <- fmt.Errorf("get failed: %w", err)
					continue
				}
				if !item.Status.OK() {
					errors <- fmt.Errorf("item not found: %s", key)
					continue
				}

				// Delete
				_, err = client.Delete(ctx, key)
				if err != nil {
					errors <- fmt.Errorf("delete failed: %w", err)
					continue
				}
			}
		}(i)
	}

	wg.Wait()
	close(errors)

	// Check for errors
	var errorList []error
	for err := range errors {
		errorList = append(errorList, err)
	}

	if len(errorList) > 0 {
		t.Errorf("Got %d errors during concurrent operations:", len(errorList))
		for _, err := range errorList {
			t.Logf("  - %v", err)
		}
	}
}

func TestIntegration_ConcurrentCounters(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	key := "test:shared:counter"
	_, _ = client.Delete(ctx, key)

	numGoroutines := 10
	incrementsPerGoroutine := 10

	var wg sync.WaitGroup

	// Launch concurrent increment loops
	for range numGoroutines {
		wg.Go(func() {

			for range incrementsPerGoroutine {
				_, err := client.Increment(ctx, key, 1, CounterOptions{Create: true, Initial: 1})
				if err != nil {
					t.Errorf("increment failed: %v", err)
				}
			}
		})
	}

	wg.Wait()

	// Final value should be numGoroutines * incrementsPerGoroutine
	expectedValue := uint64(numGoroutines * incrementsPerGoroutine)
	finalValue, err := client.Increment(ctx, key, 0, CounterOptions{Create: true, Initial: 0})
	require.NoError(t, err)
	assertCounter(t, finalValue, key, expectedValue, StatusApplied)

	// Clean up
	_, _ = client.Delete(ctx, key)
}

func TestIntegration_Maintenance(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow test in short mode")
	}

	// Create client with short maintenance interval
	config := Config{
		MaxConnsPerServer:   5,
		MaxConnLifetime:     10 * time.Second,
		MaxConnIdleTime:     5 * time.Second,
		MaintenanceInterval: 1 * time.Second,
	}

	servers := StaticServers(testMemcacheAddr)
	client := NewClient(servers, config)
	defer client.Close()

	ctx := context.Background()

	// Create some connections
	key := "test:maintenance"
	_, err := client.Set(ctx, key, []byte("value"))
	require.NoError(t, err)

	// Wait for a maintenance pass to run
	time.Sleep(2 * time.Second)

	// Connections should still work
	item, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.True(t, item.Status.OK())

	// Clean up
	_, _ = client.Delete(ctx, key)
}

func TestIntegration_Load(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping load test in short mode")
	}

	client := createTestClient(t)
	ctx := context.Background()

	numOperations := 10000

	t.Run("sequential load", func(t *testing.T) {
		start := time.Now()

		for i := range numOperations {
			key := fmt.Sprintf("test:load:seq:%d", i)

			_, err := client.Set(ctx, key, []byte(strconv.Itoa(i)))
			require.NoError(t, err)

			item, err := client.Get(ctx, key)
			require.NoError(t, err)
			assert.True(t, item.Status.OK())

			_, err = client.Delete(ctx, key)
			require.NoError(t, err)
		}

		duration := time.Since(start)
		opsPerSec := float64(numOperations*3) / duration.Seconds() // 3 ops per iteration
		t.Logf("Sequential: %d operations in %v (%.0f ops/sec)", numOperations*3, duration, opsPerSec)
	})

	t.Run("concurrent load", func(t *testing.T) {
		numWorkers := 20
		opsPerWorker := numOperations / numWorkers

		start := time.Now()

		var wg sync.WaitGroup
		for i := range numWorkers {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()

				for j := range opsPerWorker {
					key := fmt.Sprintf("test:load:conc:%d:%d", workerID, j)

					_, err := client.Set(ctx, key, []byte(strconv.Itoa(j)))
					if err != nil {
						t.Errorf("set failed: %v", err)
						return
					}

					item, err := client.Get(ctx, key)
					if err != nil {
						t.Errorf("get failed: %v", err)
						return
					}
					if !item.Status.OK() {
						t.Errorf("item not found: %s", key)
						return
					}

					_, err = client.Delete(ctx, key)
					if err != nil {
						t.Errorf("delete failed: %v", err)
						return
					}
				}
			}(i)
		}

		wg.Wait()

		duration := time.Since(start)
		totalOps := numOperations * 3 // 3 ops per iteration
		opsPerSec := float64(totalOps) / duration.Seconds()
		t.Logf("Concurrent (%d workers): %d operations in %v (%.0f ops/sec)", numWorkers, totalOps, duration, opsPerSec)
	})

	t.Run("mixed operations load", func(t *testing.T) {
		numWorkers := 10
		opsPerWorker := numOperations / numWorkers

		start := time.Now()

		var wg sync.WaitGroup
		for i := range numWorkers {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()

				for j := range opsPerWorker {
					key := fmt.Sprintf("test:load:mixed:%d:%d", workerID, j)

					switch j % 5 {
					case 0: // Set
						_, err := client.Set(ctx, key, []byte(strconv.Itoa(j)))
						if err != nil {
							t.Errorf("set failed: %v", err)
						}
					case 1: // Get
						_, err := client.Get(ctx, key)
						if err != nil {
							t.Errorf("get failed: %v", err)
						}
					case 2: // Add
						_, _ = client.Add(ctx, key, []byte(strconv.Itoa(j)))
					case 3: // Increment
						counterKey := fmt.Sprintf("test:load:counter:%d", workerID)
						_, err := client.Increment(ctx, counterKey, 1, CounterOptions{Create: true, Initial: 1})
						if err != nil {
							t.Errorf("increment failed: %v", err)
						}
					case 4: // Delete
						_, err := client.Delete(ctx, key)
						if err != nil {
							t.Errorf("delete failed: %v", err)
						}
					}
				}
			}(i)
		}

		wg.Wait()

		duration := time.Since(start)
		opsPerSec := float64(numOperations) / duration.Seconds()
		t.Logf("Mixed operations (%d workers): %d operations in %v (%.0f ops/sec)", numWorkers, numOperations, duration, opsPerSec)

		// Clean up counters
		for i := range numWorkers {
			counterKey := fmt.Sprintf("test:load:counter:%d", i)
			_, _ = client.Delete(ctx, counterKey)
		}
	})
}

func TestIntegration_MultiOperations(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	t.Run("multiget_mixed_hits_and_misses", func(t *testing.T) {
		// Test MultiGet with a mix of existing and missing keys
		numKeys := 20
		keys := make([]string, numKeys)
		for i := range keys {
			keys[i] = fmt.Sprintf("batch:get:%d", i)
			// Set every other key, leaving some missing to test mixed hits/misses
			if i%2 == 0 {
				_, err := client.Set(ctx, keys[i], fmt.Appendf(nil, "value-%d", i))
				require.NoError(t, err)
			}
		}

		// Execute MultiGet
		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)
		require.Len(t, results, numKeys)

		// Verify each result
		for i, result := range results {
			assert.Equal(t, keys[i], result.Key)
			if i%2 == 0 {
				// Even indices should be found
				assert.True(t, result.Status.OK(), "Key %s should be found", keys[i])
				assert.Equal(t, fmt.Appendf(nil, "value-%d", i), result.Value)
			} else {
				// Odd indices should be missing
				assert.False(t, result.Status.OK(), "Key %s should be missing", keys[i])
			}
		}

		// Clean up
		for _, key := range keys {
			_, _ = client.Delete(ctx, key)
		}
	})

	t.Run("multiset_various_sizes", func(t *testing.T) {
		// Test MultiSet with items of various value sizes
		items := []SetItem{
			{Key: "batch:set:empty", Value: []byte{}},
			{Key: "batch:set:small", Value: []byte("small")},
			{Key: "batch:set:medium", Value: []byte(strings.Repeat("m", 100))},
			{Key: "batch:set:large", Value: []byte(strings.Repeat("L", 10000))},
			{Key: "batch:set:ttl", Value: []byte("with-ttl"), Options: StoreOptions{TTL: ExpiresIn(60 * time.Second)}},
		}

		// Execute MultiSet
		_, err := client.MultiSet(ctx, items)
		require.NoError(t, err)

		// Verify all items were set correctly
		for _, item := range items {
			result, err := client.Get(ctx, item.Key)
			require.NoError(t, err, "Failed to get key %s", item.Key)
			assert.True(t, result.Status.OK())
			assert.Equal(t, item.Value, result.Value)
		}

		// Clean up
		for _, item := range items {
			_, _ = client.Delete(ctx, item.Key)
		}
	})

	t.Run("multidelete_mixed_states", func(t *testing.T) {
		// Test MultiDelete with both existing and non-existing keys
		keys := []string{
			"batch:delete:exists1",
			"batch:delete:missing1",
			"batch:delete:exists2",
			"batch:delete:missing2",
			"batch:delete:exists3",
		}

		// Set only some keys
		_, _ = client.Set(ctx, keys[0], []byte("value1"))
		_, _ = client.Set(ctx, keys[2], []byte("value2"))
		_, _ = client.Set(ctx, keys[4], []byte("value3"))

		// Verify they exist
		result, _ := client.Get(ctx, keys[0])
		assert.True(t, result.Status.OK())

		// MultiDelete should succeed even for missing keys
		_, err := client.MultiDelete(ctx, keys)
		require.NoError(t, err)

		// Verify all keys are gone
		for _, key := range keys {
			result, err := client.Get(ctx, key)
			require.NoError(t, err)
			assert.False(t, result.Status.OK(), "Key %s should be deleted", key)
		}
	})

	t.Run("large_batch_operations", func(t *testing.T) {
		// Test batch commands with larger number of items
		numKeys := 100
		keys := make([]string, numKeys)
		items := make([]SetItem, numKeys)

		for i := range keys {
			keys[i] = fmt.Sprintf("batch:large:%d", i)
			items[i] = SetItem{
				Key:   keys[i],
				Value: fmt.Appendf(nil, "largevalue-%d", i),
			}
		}

		// Test large MultiSet
		_, err := client.MultiSet(ctx, items)
		require.NoError(t, err)

		// Test large MultiGet
		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)
		require.Len(t, results, numKeys)

		// Verify all items
		for i, result := range results {
			assert.Equal(t, keys[i], result.Key)
			assert.True(t, result.Status.OK())
			assert.Equal(t, items[i].Value, result.Value)
		}

		// Test large MultiDelete
		_, err = client.MultiDelete(ctx, keys)
		require.NoError(t, err)

		// Verify all deleted
		results, err = client.MultiGet(ctx, keys)
		require.NoError(t, err)
		for _, result := range results {
			assert.False(t, result.Status.OK())
		}
	})

	t.Run("batch_with_special_characters", func(t *testing.T) {
		// Test batch commands with keys containing special characters
		items := []SetItem{
			{Key: "batch:special:dots.key", Value: []byte("value1")},
			{Key: "batch:special:dashes-key", Value: []byte("value2")},
			{Key: "batch:special:underscores_key", Value: []byte("value3")},
			{Key: "batch:special:numbers123", Value: []byte("value4")},
			{Key: "batch:special:mixed-123_key.test", Value: []byte("value5")},
		}

		_, err := client.MultiSet(ctx, items)
		require.NoError(t, err)

		keys := make([]string, len(items))
		for i, item := range items {
			keys[i] = item.Key
		}

		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)

		for i, result := range results {
			assert.Equal(t, items[i].Key, result.Key)
			assert.True(t, result.Status.OK())
			assert.Equal(t, items[i].Value, result.Value)
		}

		// Clean up
		_, _ = client.MultiDelete(ctx, keys)
	})

	t.Run("batch_overwrite_existing", func(t *testing.T) {
		// Test that MultiSet correctly overwrites existing values
		keys := []string{"batch:overwrite:1", "batch:overwrite:2", "batch:overwrite:3"}

		// Set initial values
		initialItems := []SetItem{
			{Key: keys[0], Value: []byte("initial1")},
			{Key: keys[1], Value: []byte("initial2")},
			{Key: keys[2], Value: []byte("initial3")},
		}
		_, err := client.MultiSet(ctx, initialItems)
		require.NoError(t, err)

		// Overwrite with new values
		newItems := []SetItem{
			{Key: keys[0], Value: []byte("updated1")},
			{Key: keys[1], Value: []byte("updated2")},
			{Key: keys[2], Value: []byte("updated3")},
		}
		_, err = client.MultiSet(ctx, newItems)
		require.NoError(t, err)

		// Verify updated values
		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)
		for i, result := range results {
			assert.Equal(t, newItems[i].Value, result.Value)
		}

		// Clean up
		_, _ = client.MultiDelete(ctx, keys)
	})

	t.Run("multiget_all_missing", func(t *testing.T) {
		// Test MultiGet when all keys are missing
		keys := []string{
			"batch:allmissing:1",
			"batch:allmissing:2",
			"batch:allmissing:3",
		}

		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)
		require.Len(t, results, len(keys))

		for _, result := range results {
			assert.False(t, result.Status.OK())
		}
	})

	t.Run("multiget_all_found", func(t *testing.T) {
		// Test MultiGet when all keys exist
		items := []SetItem{
			{Key: "batch:allfound:1", Value: []byte("value1")},
			{Key: "batch:allfound:2", Value: []byte("value2")},
			{Key: "batch:allfound:3", Value: []byte("value3")},
		}

		_, err := client.MultiSet(ctx, items)
		require.NoError(t, err)

		keys := []string{items[0].Key, items[1].Key, items[2].Key}
		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)
		require.Len(t, results, len(keys))

		for i, result := range results {
			assert.True(t, result.Status.OK())
			assert.Equal(t, items[i].Value, result.Value)
		}

		// Clean up
		_, _ = client.MultiDelete(ctx, keys)
	})

	t.Run("empty_inputs", func(t *testing.T) {
		// Test all batch operations with empty inputs
		// MultiGet with nil
		results, err := client.MultiGet(ctx, nil)
		require.NoError(t, err)
		assert.Nil(t, results)

		// MultiGet with empty slice
		results, err = client.MultiGet(ctx, []string{})
		require.NoError(t, err)
		assert.Nil(t, results)

		// MultiSet with nil
		_, err = client.MultiSet(ctx, nil)
		require.NoError(t, err)

		// MultiSet with empty slice
		_, err = client.MultiSet(ctx, []SetItem{})
		require.NoError(t, err)

		// MultiDelete with nil
		_, err = client.MultiDelete(ctx, nil)
		require.NoError(t, err)

		// MultiDelete with empty slice
		_, err = client.MultiDelete(ctx, []string{})
		require.NoError(t, err)
	})
}

func TestIntegration_CircuitBreakerWithBatch(t *testing.T) {
	// This test verifies that batch operations work correctly when a circuit breaker is configured.
	// It creates a client with circuit breaker enabled and performs batch operations
	// to ensure the circuit breaker integration doesn't break batch functionality.

	ctx := context.Background()

	// Create client with circuit breaker
	servers := StaticServers(testMemcacheAddr)
	client := NewClient(servers, Config{
		MaxConnLifetime:     5 * time.Minute,
		MaxConnIdleTime:     1 * time.Minute,
		MaintenanceInterval: time.Hour, // keep the background loop dormant for this test
		Breaker:             BreakerConfig{Enabled: true},
	})
	defer client.Close()

	t.Run("multiget_with_circuit_breaker", func(t *testing.T) {
		// Set up test data
		items := []SetItem{
			{Key: "test:cb:multiget:1", Value: []byte("value1")},
			{Key: "test:cb:multiget:2", Value: []byte("value2")},
			{Key: "test:cb:multiget:3", Value: []byte("value3")},
		}

		// Set items individually first
		for _, item := range items {
			_, err := client.Set(ctx, item.Key, item.Value, item.Options)
			require.NoError(t, err)
		}

		// Perform MultiGet with circuit breaker enabled
		keys := []string{items[0].Key, items[1].Key, items[2].Key}
		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)
		require.Len(t, results, 3)

		for i, result := range results {
			assert.True(t, result.Status.OK(), "Key %s should be found", keys[i])
			assert.Equal(t, items[i].Value, result.Value)
		}

		// Clean up
		for _, key := range keys {
			_, _ = client.Delete(ctx, key)
		}
	})

	t.Run("multiset_with_circuit_breaker", func(t *testing.T) {
		// Perform MultiSet with circuit breaker enabled
		items := []SetItem{
			{Key: "test:cb:multiset:1", Value: []byte("value1")},
			{Key: "test:cb:multiset:2", Value: []byte("value2")},
			{Key: "test:cb:multiset:3", Value: []byte("value3")},
		}

		_, err := client.MultiSet(ctx, items)
		require.NoError(t, err)

		// Verify all items were set
		keys := []string{items[0].Key, items[1].Key, items[2].Key}
		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)

		for i, result := range results {
			assert.True(t, result.Status.OK())
			assert.Equal(t, items[i].Value, result.Value)
		}

		// Clean up
		_, _ = client.MultiDelete(ctx, keys)
	})

	t.Run("multidelete_with_circuit_breaker", func(t *testing.T) {
		// Set up test data
		items := []SetItem{
			{Key: "test:cb:multidelete:1", Value: []byte("value1")},
			{Key: "test:cb:multidelete:2", Value: []byte("value2")},
			{Key: "test:cb:multidelete:3", Value: []byte("value3")},
		}

		_, err := client.MultiSet(ctx, items)
		require.NoError(t, err)

		// Perform MultiDelete with circuit breaker enabled
		keys := []string{items[0].Key, items[1].Key, items[2].Key}
		_, err = client.MultiDelete(ctx, keys)
		require.NoError(t, err)

		// Verify all items were deleted
		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)

		for _, result := range results {
			assert.False(t, result.Status.OK(), "Key %s should not be found after delete", result.Key)
		}
	})

	t.Run("large_batch_with_circuit_breaker", func(t *testing.T) {
		// Test larger batch operations with circuit breaker
		const batchSize = 50

		items := make([]SetItem, batchSize)
		keys := make([]string, batchSize)
		for i := range batchSize {
			key := fmt.Sprintf("test:cb:large:%d", i)
			items[i] = SetItem{Key: key, Value: fmt.Appendf(nil, "value%d", i)}
			keys[i] = key
		}

		// MultiSet large batch
		_, err := client.MultiSet(ctx, items)
		require.NoError(t, err)

		// MultiGet large batch
		results, err := client.MultiGet(ctx, keys)
		require.NoError(t, err)
		require.Len(t, results, batchSize)

		for i, result := range results {
			assert.True(t, result.Status.OK())
			assert.Equal(t, items[i].Value, result.Value)
		}

		// MultiDelete large batch
		_, err = client.MultiDelete(ctx, keys)
		require.NoError(t, err)

		// Verify deletion
		results, err = client.MultiGet(ctx, keys)
		require.NoError(t, err)
		for _, result := range results {
			assert.False(t, result.Status.OK())
		}
	})
}

func TestIntegration_Stats(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	// Get general stats
	results, err := client.Stats(ctx)
	require.NoError(t, err)
	require.Len(t, results, 1, "Should have stats from one server")

	serverStats := results[0]
	assert.Equal(t, testMemcacheAddr, serverStats.Address)
	assert.NoError(t, serverStats.Error)
	assert.NotEmpty(t, serverStats.Stats, "Should have stats")

	// Verify common stats are present
	assert.Contains(t, serverStats.Stats, "pid")
	assert.Contains(t, serverStats.Stats, "uptime")
	assert.Contains(t, serverStats.Stats, "version")
	assert.Contains(t, serverStats.Stats, "curr_connections")

	t.Logf("Server version: %s", serverStats.Stats["version"])
	t.Logf("Uptime: %s seconds", serverStats.Stats["uptime"])
}

func TestIntegration_Stats_MultipleServers(t *testing.T) {
	// This test requires multiple memcache servers running
	// For now, we'll just test with one server multiple times
	servers := StaticServers(testMemcacheAddr)
	client := NewClient(servers, Config{MaxConnsPerServer: 5})
	defer client.Close()

	ctx := context.Background()

	results, err := client.Stats(ctx)
	require.NoError(t, err)
	assert.Len(t, results, 1)

	for _, serverStats := range results {
		t.Logf("Server: %s", serverStats.Address)
		if serverStats.Error != nil {
			t.Logf("  Error: %v", serverStats.Error)
		} else {
			t.Logf("  Stats count: %d", len(serverStats.Stats))
		}
	}
}

// =============================================================================
// Regression tests: connection state safety
// =============================================================================

// A protocol error in the middle of a pipelined batch must not desynchronize
// the connection: responses to the remaining requests have to be drained
// before the connection can be reused.
func TestIntegration_BatchClientError_NoDesync(t *testing.T) {
	// MaxConnsPerServer=1 guarantees the follow-up request reuses the same connection
	// slot, surfacing any leftover unread responses.
	client := NewClient(StaticServers(testMemcacheAddr), Config{MaxConnsPerServer: 1, OperationTimeout: 2 * time.Second})
	t.Cleanup(client.Close)
	ctx := context.Background()

	// Arithmetic on a non-numeric value yields a per-request CLIENT_ERROR.
	require.NoError(t, storeErr(client.Set(ctx, "desync:str", []byte("abc"))))
	require.NoError(t, storeErr(client.Set(ctx, "desync:real", []byte("realvalue"))))

	reqs := []*meta.Request{
		meta.NewRequest(meta.CmdArithmetic, "desync:str", nil).AddReturnValue(),
		meta.NewRequest(meta.CmdGet, "desync:missing1", nil).AddReturnValue(),
		meta.NewRequest(meta.CmdGet, "desync:missing2", nil).AddReturnValue(),
	}
	resps, err := client.ExecuteBatch(ctx, reqs)
	require.NoError(t, err)
	require.Len(t, resps, len(reqs), "one response per request")

	var clientErr *meta.ClientError
	require.ErrorAs(t, resps[0].Error, &clientErr)
	assert.Equal(t, string(meta.StatusEN), string(resps[1].Status))
	assert.Equal(t, string(meta.StatusEN), string(resps[2].Status))

	// The next operation must see clean protocol state.
	item, err := client.Get(ctx, "desync:real")
	require.NoError(t, err)
	require.True(t, item.Status.OK(), "existing key must not be reported as a miss")
	assert.Equal(t, "realvalue", string(item.Value))
}

// A CLIENT_ERROR response means the connection state cannot be trusted: the
// connection must be destroyed, not returned to the pool.
func TestIntegration_ClientErrorDestroysConnection(t *testing.T) {
	client := NewClient(StaticServers(testMemcacheAddr), Config{MaxConnsPerServer: 1, OperationTimeout: 2 * time.Second})
	t.Cleanup(client.Close)
	ctx := context.Background()

	require.NoError(t, storeErr(client.Set(ctx, "destroy:str", []byte("abc"))))

	req := meta.NewRequest(meta.CmdArithmetic, "destroy:str", nil).AddReturnValue()
	resp, err := executeCollect(ctx, client, req)
	require.NoError(t, err)

	var clientErr *meta.ClientError
	require.ErrorAs(t, resp.Error, &clientErr)

	// The pool destroys resources asynchronously: poll the counter.
	assert.Eventually(t, func() bool {
		for _, pm := range client.PoolMetrics() {
			if pm.Conns.DestroyedConns != 1 {
				return false
			}
		}
		return true
	}, 2*time.Second, 10*time.Millisecond, "connection with CLIENT_ERROR must be destroyed")

	// The client recovers with a fresh connection.
	item, err := client.Get(ctx, "destroy:str")
	require.NoError(t, err)
	assert.True(t, item.Status.OK())
}

// =============================================================================
// Regression tests: TTL conversion
// =============================================================================

func TestIntegration_TTL_SubSecond(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	require.NoError(t, storeErr(client.Set(ctx, "ttl:subsecond", []byte("v"), StoreOptions{TTL: ExpiresIn(500 * time.Millisecond)})))

	req := meta.NewRequest(meta.CmdGet, "ttl:subsecond", nil).AddReturnTTL()
	resp, err := executeCollect(ctx, client, req)
	require.NoError(t, err)

	ttl, ok := resp.TTL()
	require.True(t, ok)
	assert.NotEqual(t, -1, ttl, "sub-second TTL must not be stored as infinite")
	assert.LessOrEqual(t, ttl, 1)
}

// serverClockSkew returns the memcached server's clock minus the host clock,
// read from the "time" stat. Absolute-exptime TTLs (ExpiresAt, and ExpiresIn
// beyond 30 days) are encoded on the wire as a host-clock unix timestamp, but
// the server reports the remaining TTL against its own clock, so the two differ
// by this skew. Production servers run NTP and the skew is ~0, but Docker
// Desktop's Linux VM drifts from macOS (notably after the host sleeps), which
// would otherwise make the absolute-TTL assertions below flaky. Subtracting the
// skew compares server-side quantities and keeps them deterministic; on a
// well-synced host (e.g. CI) it is a no-op.
func serverClockSkew(t *testing.T, client *Client) time.Duration {
	t.Helper()
	results, err := client.Stats(context.Background())
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)

	serverUnix, err := strconv.ParseInt(results[0].Stats["time"], 10, 64)
	require.NoError(t, err, "memcached stats must expose the 'time' field")
	return time.Duration(serverUnix-time.Now().Unix()) * time.Second
}

func TestIntegration_TTL_Beyond30Days(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	ttl := 31 * 24 * time.Hour
	require.NoError(t, storeErr(client.Set(ctx, "ttl:beyond30d", []byte("v"), StoreOptions{TTL: ExpiresIn(ttl)})))

	req := meta.NewRequest(meta.CmdGet, "ttl:beyond30d", nil).AddReturnValue().AddReturnTTL()
	resp, err := executeCollect(ctx, client, req)
	require.NoError(t, err)
	require.Equal(t, string(meta.StatusVA), string(resp.Status), "item must not expire immediately")

	storedTTL, ok := resp.TTL()
	require.True(t, ok)
	// The wire exptime is host-now + ttl; the server reports it as exptime minus
	// server-now, i.e. ttl minus the host/server skew.
	skew := serverClockSkew(t, client)
	assert.InDelta(t, ttl.Seconds()-skew.Seconds(), float64(storedTTL), 5)
}

func TestIntegration_TTL_ExpiresAt(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	at := time.Now().Add(time.Hour)
	require.NoError(t, storeErr(client.Set(ctx, "ttl:expiresat", []byte("v"), StoreOptions{TTL: ExpiresAt(at)})))

	req := meta.NewRequest(meta.CmdGet, "ttl:expiresat", nil).AddReturnValue().AddReturnTTL()
	resp, err := executeCollect(ctx, client, req)
	require.NoError(t, err)
	require.Equal(t, string(meta.StatusVA), string(resp.Status), "item must not expire immediately")

	storedTTL, ok := resp.TTL()
	require.True(t, ok)
	// at.Unix() is a host-clock timestamp; the server reports it minus server-now,
	// so the host-relative remaining time must be offset by the host/server skew.
	skew := serverClockSkew(t, client)
	assert.InDelta(t, time.Until(at).Seconds()-skew.Seconds(), float64(storedTTL), 5)
}

// MaxConnLifetime must be enforced even when connections are never idle:
// the lifetime check happens when a connection is released after an
// operation, not only in the maintenance loop.
func TestIntegration_MaxConnLifetime_EnforcedUnderLoad(t *testing.T) {
	client := NewClient(StaticServers(testMemcacheAddr), Config{
		MaxConnsPerServer: 1,
		OperationTimeout:  2 * time.Second,
		MaxConnLifetime:   50 * time.Millisecond,
		// A long interval keeps the background loop dormant, so only
		// release-time enforcement is at work.
		MaintenanceInterval: time.Hour,
	})
	t.Cleanup(client.Close)
	ctx := context.Background()

	require.NoError(t, storeErr(client.Set(ctx, "lifetime:key", []byte("v"))))

	// Keep the connection busy past its lifetime: it must be replaced.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, err := client.Get(ctx, "lifetime:key")
		require.NoError(t, err)
	}

	for _, pm := range client.PoolMetrics() {
		assert.Greater(t, pm.Conns.CreatedConns, int64(5),
			"expired connections must be replaced under sustained load")
	}
}

func uniqueKey(prefix string) string {
	return fmt.Sprintf("%s:%d", prefix, time.Now().UnixNano())
}

func TestIntegration_SetGet(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()
	key := uniqueKey("it:setget")

	res, err := client.Set(ctx, key, []byte("hello"), StoreOptions{Flags: 42})
	require.NoError(t, err)
	require.True(t, res.Status.OK())
	require.NotZero(t, res.CAS)

	got, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got.Value))
	assert.Equal(t, uint32(42), got.Flags)
	assert.Equal(t, res.CAS, got.CAS)
	assert.True(t, got.Status.OK())

	miss, err := client.Get(ctx, uniqueKey("it:absent"))
	require.NoError(t, err)
	assert.False(t, miss.Status.OK())
}

func TestIntegration_AddReplace(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()
	key := uniqueKey("it:addrepl")

	// Replace before the key exists reports NotFound.
	r, err := client.Replace(ctx, key, []byte("v1"))
	require.NoError(t, err)
	assert.Equal(t, StatusNotFound, r.Status)

	// Add creates it.
	r, err = client.Add(ctx, key, []byte("v1"))
	require.NoError(t, err)
	assert.True(t, r.Status.OK())

	// Add again reports Exists.
	r, err = client.Add(ctx, key, []byte("v2"))
	require.NoError(t, err)
	assert.Equal(t, StatusExists, r.Status)

	// Replace now succeeds.
	r, err = client.Replace(ctx, key, []byte("v2"))
	require.NoError(t, err)
	assert.True(t, r.Status.OK())

	got, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "v2", string(got.Value))
}

func TestIntegration_AppendPrepend(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()
	key := uniqueKey("it:concat")

	// Append to a missing key reports NotFound.
	r, err := client.Append(ctx, key, []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, StatusNotFound, r.Status)

	// CreateOnMiss seeds it.
	r, err = client.Append(ctx, key, []byte("mid"),
		ConcatOptions{CreateOnMiss: true, TTL: ExpiresIn(time.Minute)})
	require.NoError(t, err)
	require.True(t, r.Status.OK())

	_, err = client.Append(ctx, key, []byte("-after"))
	require.NoError(t, err)
	_, err = client.Prepend(ctx, key, []byte("before-"))
	require.NoError(t, err)

	got, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "before-mid-after", string(got.Value))
}

func TestIntegration_TouchAndGetAndTouch(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()
	key := uniqueKey("it:touch")

	status, err := client.Touch(ctx, key, ExpiresIn(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, "NotFound", status.String(), "touch on a missing key")

	_, err = client.Set(ctx, key, []byte("v"))
	require.NoError(t, err)

	status, err = client.Touch(ctx, key, ExpiresIn(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, "Applied", status.String())

	// Get with a TTL touches while reading.
	got, err := client.Get(ctx, key, GetOptions{TTL: ExpiresIn(time.Minute)})
	require.NoError(t, err)
	assert.Equal(t, "v", string(got.Value))
}

func TestIntegration_CAS(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()
	key := uniqueKey("it:cas")

	set, err := client.Set(ctx, key, []byte("v1"))
	require.NoError(t, err)

	// Update with the live token advances the CAS.
	upd, err := client.Set(ctx, key, []byte("v2"), StoreOptions{CAS: set.CAS})
	require.NoError(t, err)
	require.True(t, upd.Status.OK())
	assert.NotEqual(t, set.CAS, upd.CAS)

	// Reusing the stale token is a mismatch, not an error.
	stale, err := client.Set(ctx, key, []byte("v3"), StoreOptions{CAS: set.CAS})
	require.NoError(t, err)
	assert.Equal(t, StatusCASMismatch, stale.Status)

	got, err := client.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "v2", string(got.Value))
}

func TestIntegration_DeleteOutcomes(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()
	key := uniqueKey("it:del")

	set, err := client.Set(ctx, key, []byte("v"))
	require.NoError(t, err)

	// Wrong CAS is rejected as a mismatch.
	st, err := client.Delete(ctx, key, DeleteOptions{CAS: set.CAS + 1})
	require.NoError(t, err)
	assert.Equal(t, StatusCASMismatch, st)

	st, err = client.Delete(ctx, key, DeleteOptions{CAS: set.CAS})
	require.NoError(t, err)
	assert.Equal(t, StatusApplied, st)

	st, err = client.Delete(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, StatusNotFound, st)
}

func TestIntegration_Counters(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()
	key := uniqueKey("it:ctr")

	// Increment a missing key without Initial reports NotFound.
	c, err := client.Increment(ctx, key, 1)
	require.NoError(t, err)
	assert.Equal(t, StatusNotFound, c.Status)

	// With Create it is created seeded with Initial.
	c, err = client.Increment(ctx, key, 1, CounterOptions{Create: true, Initial: 5})
	require.NoError(t, err)
	require.True(t, c.Status.OK())
	assert.Equal(t, uint64(5), c.Value)

	c, err = client.Increment(ctx, key, 10)
	require.NoError(t, err)
	assert.Equal(t, uint64(15), c.Value)

	c, err = client.Decrement(ctx, key, 3)
	require.NoError(t, err)
	assert.Equal(t, uint64(12), c.Value)
}

func TestIntegration_BatchOptions(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()
	keys := []string{uniqueKey("it:batch:a"), uniqueKey("it:batch:b"), uniqueKey("it:batch:c")}
	t.Cleanup(func() { _, _ = client.MultiDelete(ctx, keys) })

	// Per-item options: flags on one item, plain set on the others.
	results, err := client.MultiSet(ctx, []SetItem{
		{Key: keys[0], Value: []byte("a"), Options: StoreOptions{Flags: 42, TTL: ExpiresIn(time.Minute)}},
		{Key: keys[1], Value: []byte("b")},
	})
	require.NoError(t, err)
	require.Len(t, results, 2)
	for i, r := range results {
		assert.True(t, r.Status.OK(), "item %d", i)
		assert.NotZero(t, r.CAS, "item %d", i)
	}

	// MultiGet reports flags and CAS, and the CAS matches the one returned by the write.
	items, err := client.MultiGet(ctx, keys)
	require.NoError(t, err)
	require.Len(t, items, 3)
	assert.Equal(t, uint32(42), items[0].Flags)
	assert.Equal(t, results[0].CAS, items[0].CAS)
	assert.Equal(t, results[1].CAS, items[1].CAS)
	assert.False(t, items[2].Status.OK())

	// Per-item outcomes: a stale CAS is reported for that item only.
	results, err = client.MultiSet(ctx, []SetItem{
		{Key: keys[0], Value: []byte("a2"), Options: StoreOptions{CAS: items[0].CAS}},
		{Key: keys[1], Value: []byte("b2"), Options: StoreOptions{CAS: items[1].CAS + 1}},
	})
	require.NoError(t, err)
	assert.Equal(t, StatusApplied, results[0].Status)
	assert.Equal(t, StatusCASMismatch, results[1].Status)

	// Per-key delete outcomes.
	statuses, err := client.MultiDelete(ctx, keys)
	require.NoError(t, err)
	assert.Equal(t, []Status{StatusApplied, StatusApplied, StatusNotFound}, statuses)
}

func TestIntegration_FlushAll(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	key := uniqueKey("it:flush")
	_, err := client.Set(ctx, key, []byte("v"))
	require.NoError(t, err)

	got, err := client.Get(ctx, key)
	require.NoError(t, err)
	require.True(t, got.Status.OK())

	require.NoError(t, client.FlushAll(ctx))

	got, err = client.Get(ctx, key)
	require.NoError(t, err)
	assert.False(t, got.Status.OK(), "flush_all must invalidate existing items")
}

// TestIntegration_ReplyStatuses sends raw requests to the real server and
// checks each status meta.ValidateResponse allows, one subtest per status the
// server can be made to send. A status missing from ValidateResponse fails its
// subtest with a parse error; in production it would destroy a connection and
// count as a breaker failure on every such reply.
//
// Not covered here:
//   - ma NS and md NS: memcached sends them only when storing the item created
//     by ma N, or emptied by md x, fails while it holds the item lock, which
//     cannot be triggered.
//   - flush_all OK: covered by TestIntegration_FlushAll, which empties the
//     server.
func TestIntegration_ReplyStatuses(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	// target is the item a request is sent for: its key, and its CAS when it
	// is stored.
	type target struct {
		key string
		cas uint64
	}
	stored := func(t *testing.T) target {
		t.Helper()
		key := uniqueKey("it:status")
		result, err := client.Set(ctx, key, []byte("1"))
		require.NoError(t, err)
		return target{key: key, cas: uint64(result.CAS)}
	}
	missing := func(*testing.T) target {
		return target{key: uniqueKey("it:status")}
	}

	mg := func(key string) *meta.Request { return meta.NewRequest(meta.CmdGet, key, nil) }
	ms := func(key string) *meta.Request { return meta.NewRequest(meta.CmdSet, key, []byte("v")) }
	md := func(key string) *meta.Request { return meta.NewRequest(meta.CmdDelete, key, nil) }
	ma := func(key string) *meta.Request { return meta.NewRequest(meta.CmdArithmetic, key, nil) }

	tests := []struct {
		name   string
		target func(t *testing.T) target
		req    func(tg target) *meta.Request
		want   meta.StatusType
	}{
		{"mg v hit", stored, func(tg target) *meta.Request { return mg(tg.key).AddReturnValue() }, meta.StatusVA},
		{"mg v miss", missing, func(tg target) *meta.Request { return mg(tg.key).AddReturnValue() }, meta.StatusEN},
		{"mg hit", stored, func(tg target) *meta.Request { return mg(tg.key) }, meta.StatusHD},
		{"mg miss", missing, func(tg target) *meta.Request { return mg(tg.key) }, meta.StatusEN},
		{"mg v N30 miss", missing, func(tg target) *meta.Request { return mg(tg.key).AddReturnValue().AddVivify(30) }, meta.StatusVA},
		{"mg N30 miss", missing, func(tg target) *meta.Request { return mg(tg.key).AddVivify(30) }, meta.StatusHD},

		{"ms", missing, func(tg target) *meta.Request { return ms(tg.key) }, meta.StatusHD},
		{"ms ME on a stored key", stored, func(tg target) *meta.Request { return ms(tg.key).AddModeAdd() }, meta.StatusNS},
		{"ms C mismatch", stored, func(tg target) *meta.Request { return ms(tg.key).AddCAS(tg.cas + 1) }, meta.StatusEX},
		{"ms C on a missing key", missing, func(tg target) *meta.Request { return ms(tg.key).AddCAS(1) }, meta.StatusNF},
		{"ms MA on a missing key", missing, func(tg target) *meta.Request { return ms(tg.key).AddModeAppend() }, meta.StatusNS},

		{"md hit", stored, func(tg target) *meta.Request { return md(tg.key) }, meta.StatusHD},
		{"md miss", missing, func(tg target) *meta.Request { return md(tg.key) }, meta.StatusNF},
		{"md C mismatch", stored, func(tg target) *meta.Request { return md(tg.key).AddCAS(tg.cas + 1) }, meta.StatusEX},

		{"ma v hit", stored, func(tg target) *meta.Request { return ma(tg.key).AddReturnValue() }, meta.StatusVA},
		{"ma hit", stored, func(tg target) *meta.Request { return ma(tg.key) }, meta.StatusHD},
		{"ma miss", missing, func(tg target) *meta.Request { return ma(tg.key) }, meta.StatusNF},
		{"ma v N30 miss", missing, func(tg target) *meta.Request { return ma(tg.key).AddReturnValue().AddVivify(30) }, meta.StatusVA},
		{"ma C mismatch", stored, func(tg target) *meta.Request { return ma(tg.key).AddCAS(tg.cas + 1) }, meta.StatusEX},

		{"me hit", stored, func(tg target) *meta.Request { return meta.NewRequest(meta.CmdDebug, tg.key, nil) }, meta.StatusME},
		{"me miss", missing, func(tg target) *meta.Request { return meta.NewRequest(meta.CmdDebug, tg.key, nil) }, meta.StatusEN},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := executeCollect(ctx, client, tt.req(tt.target(t)))
			require.NoError(t, err)
			require.NoError(t, resp.Error)
			assert.Equal(t, string(tt.want), string(resp.Status))
		})
	}
}

// TestIntegration_ControlCharacterKey pins the behaviour of a key carrying a
// control character. memcached truncates such a key at a NUL byte and answers
// the malformed command twice (CLIENT_ERROR then ERROR), which leaves an
// unread reply on the connection. The client rejects the key before writing
// anything, so the connection is never put in that state.
func TestIntegration_ControlCharacterKey(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	for name, key := range map[string]string{
		"NUL":          "it:ctl\x00key",
		"vertical tab": "it:ctl\vkey",
		"form feed":    "it:ctl\fkey",
		"DEL":          "it:ctl\x7fkey",
		"SOH":          "it:ctl\x01key",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := client.Set(ctx, key, []byte("value"), StoreOptions{})
			require.Error(t, err, "a key with a control character must be rejected client-side")
			require.Contains(t, err.Error(), "control character")

			// The connection must still be usable: a rejected request writes
			// nothing, so nothing is left on the wire.
			good := uniqueKey("it:ctlok")
			_, err = client.Set(ctx, good, []byte("value"), StoreOptions{})
			require.NoError(t, err)
			item, err := client.Get(ctx, good)
			require.NoError(t, err)
			require.True(t, item.Status.OK())
		})
	}
}

// TestIntegration_FarFutureTTL pins the behaviour of an expiration beyond what
// memcached can represent. The server truncates exptime to 32 bits and reads
// the result as a signed time, so an unclamped encoding is accepted with a
// success status and the item is immediately unreadable: silent data loss on a
// write the caller was told had succeeded.
func TestIntegration_FarFutureTTL(t *testing.T) {
	client := createTestClient(t)
	ctx := context.Background()

	cases := map[string]TTL{
		"one century":       ExpiresIn(100 * 365 * 24 * time.Hour),
		"maximum duration":  ExpiresIn(math.MaxInt64),
		"year 3000":         ExpiresAt(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)),
		"far past 2^32":     ExpiresAt(time.Unix(1<<33, 0)),
		"exactly 2^32":      ExpiresAt(time.Unix(1<<32, 0)),
		"just beyond 2^31":  ExpiresAt(time.Unix(1<<31, 0)),
		"just below 2^31":   ExpiresAt(time.Unix(1<<31-1, 0)),
		"ordinary one hour": ExpiresIn(time.Hour),
	}

	for name, ttl := range cases {
		t.Run(name, func(t *testing.T) {
			key := uniqueKey("it:farttl")
			value := []byte("must survive")

			result, err := client.Set(ctx, key, value, StoreOptions{TTL: ttl})
			require.NoError(t, err)
			require.Equal(t, StatusApplied.String(), result.Status.String())

			item, err := client.Get(ctx, key)
			require.NoError(t, err)
			require.True(t, item.Status.OK(), "item stored with a future expiration was immediately unreadable")
			require.Equal(t, string(value), string(item.Value))
		})
	}
}

// A key returned for a base64-key request comes back base64 encoded with the b
// flag, including for an item the request itself created. memcached 1.6.45 and
// earlier returned that one raw, which the client rejects.
func TestIntegration_ReturnedBase64Key(t *testing.T) {
	skipBeforeMemcached(t, "1.6.46")
	client := createTestClient(t)
	ctx := context.Background()

	rawKey := []byte(uniqueKey("it:b64") + " \r\nEN\r\n")
	key := base64.StdEncoding.EncodeToString(rawKey)

	create := meta.NewRequest(meta.CmdArithmetic, key, nil).AddBase64Key().AddVivify(0).AddInitialValue(5).AddReturnKey()
	get := meta.NewRequest(meta.CmdGet, key, nil).AddBase64Key().AddReturnKey().AddReturnValue()

	for _, req := range []*meta.Request{create, get} {
		var returned string
		err := client.Execute(ctx, req, func(resp *meta.Response) {
			token, _ := resp.Flags.Get(meta.FlagReturnKey)
			returned = string(token)
		})
		require.NoError(t, err)
		assert.Equal(t, key, returned)
	}
}

// With C and v, mg sends the value only when the item's CAS differs from the
// caller's: memcached 1.6.40 and later answer HD when it matches.
func TestIntegration_GetUnlessCASMatches(t *testing.T) {
	skipBeforeMemcached(t, "1.6.40")
	client := createTestClient(t)
	ctx := context.Background()
	key := uniqueKey("it:mgC")

	var cas uint64
	set := meta.NewRequest(meta.CmdSet, key, []byte("v1")).AddReturnCAS()
	require.NoError(t, client.Execute(ctx, set, func(resp *meta.Response) {
		token, _ := resp.Flags.Get(meta.FlagReturnCAS)
		cas, _ = strconv.ParseUint(string(token), 10, 64)
	}))
	require.NotZero(t, cas)

	getUnless := func(cas uint64) string {
		var got string
		req := meta.NewRequest(meta.CmdGet, key, nil).AddReturnValue().AddCAS(cas)
		require.NoError(t, client.Execute(ctx, req, func(resp *meta.Response) {
			got = string(resp.Status) + " " + string(resp.Data)
		}))
		return got
	}

	assert.Equal(t, "HD ", getUnless(cas), "the CAS matches: no value")
	assert.Equal(t, "VA v1", getUnless(cas+1), "the CAS differs: the value")
}
