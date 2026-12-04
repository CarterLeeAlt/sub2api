//go:build unit

package admin

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSnapshotCache_SetAndGet(t *testing.T) {
	c := newSnapshotCache(5 * time.Second)

	entry := c.Set("key1", map[string]string{"hello": "world"})
	require.NotEmpty(t, entry.ETag)
	require.NotNil(t, entry.Payload)

	got, ok := c.Get("key1")
	require.True(t, ok)
	require.Equal(t, entry.ETag, got.ETag)
}

func TestSnapshotCache_Expiration(t *testing.T) {
	c := newSnapshotCache(1 * time.Millisecond)

	c.Set("key1", "value")
	time.Sleep(5 * time.Millisecond)

	_, ok := c.Get("key1")
	require.False(t, ok, "expired entry should not be returned")
}

func TestSnapshotCache_GetEmptyKey(t *testing.T) {
	c := newSnapshotCache(5 * time.Second)
	_, ok := c.Get("")
	require.False(t, ok)
}

func TestSnapshotCache_GetMiss(t *testing.T) {
	c := newSnapshotCache(5 * time.Second)
	_, ok := c.Get("nonexistent")
	require.False(t, ok)
}

func TestSnapshotCache_NilReceiver(t *testing.T) {
	var c *snapshotCache
	_, ok := c.Get("key")
	require.False(t, ok)

	entry := c.Set("key", "value")
	require.Empty(t, entry.ETag)
}

func TestSnapshotCache_SetEmptyKey(t *testing.T) {
	c := newSnapshotCache(5 * time.Second)

	// Set with empty key should return entry but not store it
	entry := c.Set("", "value")
	require.NotEmpty(t, entry.ETag)

	_, ok := c.Get("")
	require.False(t, ok)
}

func TestSnapshotCache_DefaultTTL(t *testing.T) {
	c := newSnapshotCache(0)
	require.Equal(t, 30*time.Second, c.ttl)

	c2 := newSnapshotCache(-1 * time.Second)
	require.Equal(t, 30*time.Second, c2.ttl)
}

func TestSnapshotCache_ETagDeterministic(t *testing.T) {
	c := newSnapshotCache(5 * time.Second)
	payload := map[string]int{"a": 1, "b": 2}

	entry1 := c.Set("k1", payload)
	entry2 := c.Set("k2", payload)
	require.Equal(t, entry1.ETag, entry2.ETag, "same payload should produce same ETag")
}

func TestSnapshotCache_ETagFormat(t *testing.T) {
	c := newSnapshotCache(5 * time.Second)
	entry := c.Set("k", "test")
	// ETag should be quoted hex string: "abcdef..."
	require.True(t, len(entry.ETag) > 2)
	require.Equal(t, byte('"'), entry.ETag[0])
	require.Equal(t, byte('"'), entry.ETag[len(entry.ETag)-1])
}

func TestBuildETagFromAny_UnmarshalablePayload(t *testing.T) {
	// channels are not JSON-serializable
	etag := buildETagFromAny(make(chan int))
	require.Empty(t, etag)
}

func TestSnapshotCache_GetOrLoad_MissThenHit(t *testing.T) {
	c := newSnapshotCache(5 * time.Second)
	var loads atomic.Int32

	entry, hit, err := c.GetOrLoad(t.Context(), "key1", func(context.Context) (any, error) {
		loads.Add(1)
		return map[string]string{"hello": "world"}, nil
	})
	require.NoError(t, err)
	require.False(t, hit)
	require.NotEmpty(t, entry.ETag)
	require.Equal(t, int32(1), loads.Load())

	entry2, hit, err := c.GetOrLoad(t.Context(), "key1", func(context.Context) (any, error) {
		loads.Add(1)
		return map[string]string{"unexpected": "value"}, nil
	})
	require.NoError(t, err)
	require.True(t, hit)
	require.Equal(t, entry.ETag, entry2.ETag)
	require.Equal(t, int32(1), loads.Load())
}

func TestSnapshotCache_GetOrLoad_ConcurrentSingleflight(t *testing.T) {
	c := newSnapshotCache(5 * time.Second)
	var loads atomic.Int32
	start := make(chan struct{})
	const callers = 8
	errCh := make(chan error, callers)

	var wg sync.WaitGroup
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			_, _, err := c.GetOrLoad(t.Context(), "shared", func(context.Context) (any, error) {
				loads.Add(1)
				time.Sleep(20 * time.Millisecond)
				return "value", nil
			})
			errCh <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		require.NoError(t, err)
	}

	require.Equal(t, int32(1), loads.Load())
}

type snapshotWaitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *snapshotWaitingContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestSnapshotCache_GetOrLoad_CancelOnlyOneCaller(t *testing.T) {
	c := newSnapshotCache(time.Minute)
	testCtx, cancelTest := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelTest()
	firstCtx, cancelFirst := context.WithCancel(testCtx)
	defer cancelFirst()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	firstErr := make(chan error, 1)
	go func() {
		_, _, err := c.GetOrLoad(firstCtx, "shared", func(loadCtx context.Context) (any, error) {
			started <- loadCtx
			select {
			case <-release:
				return "value", nil
			case <-loadCtx.Done():
				return nil, loadCtx.Err()
			case <-testCtx.Done():
				return nil, testCtx.Err()
			}
		})
		firstErr <- err
	}()
	var loadCtx context.Context
	select {
	case loadCtx = <-started:
	case <-testCtx.Done():
		t.Fatal("shared load did not start")
	}
	deadline, ok := loadCtx.Deadline()
	require.True(t, ok)
	require.Greater(t, time.Until(deadline), 20*time.Second)
	require.LessOrEqual(t, time.Until(deadline), snapshotCacheLoadTimeout)

	secondCtx := &snapshotWaitingContext{Context: testCtx, waiting: make(chan struct{})}
	type result struct {
		entry snapshotCacheEntry
		err   error
	}
	second := make(chan result, 1)
	go func() {
		entry, _, err := c.GetOrLoad(secondCtx, "shared", func(context.Context) (any, error) {
			return nil, errors.New("second caller unexpectedly loaded again")
		})
		second <- result{entry: entry, err: err}
	}()
	select {
	case <-secondCtx.waiting:
	case <-testCtx.Done():
		t.Fatal("second caller did not join shared load")
	}
	cancelFirst()
	select {
	case err := <-firstErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-testCtx.Done():
		t.Fatal("canceled caller did not return before shared load was released")
	}
	require.NoError(t, loadCtx.Err())
	close(release)
	select {
	case got := <-second:
		require.NoError(t, got.err)
		require.Equal(t, "value", got.entry.Payload)
		cached, ok := c.Get("shared")
		require.True(t, ok)
		require.Equal(t, got.entry, cached)
	case <-testCtx.Done():
		t.Fatal("second caller did not receive the shared result")
	}
}

func TestSnapshotCache_GetOrLoad_RecoversLoaderPanic(t *testing.T) {
	c := newSnapshotCache(time.Minute)
	_, _, err := c.GetOrLoad(t.Context(), "shared", func(context.Context) (any, error) {
		panic("loader panic")
	})
	require.ErrorContains(t, err, "loader panic")
	_, hit := c.Get("shared")
	require.False(t, hit)
}

func TestSnapshotCache_StopCancelsAndDrainsSharedLoad(t *testing.T) {
	c := newSnapshotCache(time.Minute)
	c.loads = newSnapshotCacheLoads()
	testCtx, cancelTest := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelTest()
	callerCtx, disconnect := context.WithCancel(testCtx)
	defer disconnect()
	started, canceled := make(chan context.Context, 1), make(chan error, 1)
	release := make(chan struct{})
	defer close(release)
	callerErr := make(chan error, 1)
	go func() {
		_, _, err := c.GetOrLoad(callerCtx, "shared", func(ctx context.Context) (any, error) {
			started <- ctx
			select {
			case <-ctx.Done():
				canceled <- ctx.Err()
			case <-testCtx.Done():
				return nil, testCtx.Err()
			}
			<-release
			return nil, ctx.Err()
		})
		callerErr <- err
	}()
	var loadCtx context.Context
	select {
	case loadCtx = <-started:
	case <-testCtx.Done():
		t.Fatal("shared load did not start")
	}
	disconnect()
	require.ErrorIs(t, <-callerErr, context.Canceled)
	require.NoError(t, loadCtx.Err())
	stopped := make(chan struct{})
	go func() { c.loads.stop(); close(stopped) }()
	select {
	case err := <-canceled:
		require.ErrorIs(t, err, context.Canceled)
	case <-testCtx.Done():
		t.Fatal("shutdown did not cancel the shared load")
	}
	require.Empty(t, stopped, "shutdown must wait for loader cleanup")
	_, _, err := c.GetOrLoad(t.Context(), "another key", func(context.Context) (any, error) {
		return nil, errors.New("new load started during shutdown")
	})
	require.ErrorIs(t, err, context.Canceled)
	// Release the loader, then wait for the shutdown goroutine before leaving the test.
	release <- struct{}{}
	select {
	case <-stopped:
	case <-testCtx.Done():
		t.Fatal("shutdown did not return after the loader exited")
	}
}

func TestParseBoolQueryWithDefault(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		def  bool
		want bool
	}{
		{"empty returns default true", "", true, true},
		{"empty returns default false", "", false, false},
		{"1", "1", false, true},
		{"true", "true", false, true},
		{"TRUE", "TRUE", false, true},
		{"yes", "yes", false, true},
		{"on", "on", false, true},
		{"0", "0", true, false},
		{"false", "false", true, false},
		{"FALSE", "FALSE", true, false},
		{"no", "no", true, false},
		{"off", "off", true, false},
		{"whitespace trimmed", "  true  ", false, true},
		{"unknown returns default true", "maybe", true, true},
		{"unknown returns default false", "maybe", false, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseBoolQueryWithDefault(tc.raw, tc.def)
			require.Equal(t, tc.want, got)
		})
	}
}
