package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const snapshotCacheLoadTimeout = 30 * time.Second

var adminSnapshotLoads = newSnapshotCacheLoads()

type snapshotCacheLoads struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newSnapshotCacheLoads() *snapshotCacheLoads {
	ctx, cancel := context.WithCancel(context.Background())
	return &snapshotCacheLoads{ctx: ctx, cancel: cancel}
}

func (l *snapshotCacheLoads) stop() {
	l.mu.Lock()
	l.cancel()
	l.mu.Unlock()
	l.wg.Wait()
}

// StopSnapshotCaches cancels shared admin cache loads and waits for them to exit.
func StopSnapshotCaches() { adminSnapshotLoads.stop() }

type snapshotCacheEntry struct {
	ETag      string
	Payload   any
	ExpiresAt time.Time
}

type snapshotCache struct {
	mu    sync.RWMutex
	ttl   time.Duration
	items map[string]snapshotCacheEntry
	sf    singleflight.Group
	loads *snapshotCacheLoads
}

type snapshotCacheLoadResult struct {
	Entry snapshotCacheEntry
	Hit   bool
}

func newSnapshotCache(ttl time.Duration) *snapshotCache {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &snapshotCache{
		ttl:   ttl,
		items: make(map[string]snapshotCacheEntry),
		loads: adminSnapshotLoads,
	}
}

func (c *snapshotCache) Get(key string) (snapshotCacheEntry, bool) {
	if c == nil || key == "" {
		return snapshotCacheEntry{}, false
	}
	now := time.Now()

	c.mu.RLock()
	entry, ok := c.items[key]
	c.mu.RUnlock()
	if !ok {
		return snapshotCacheEntry{}, false
	}
	if now.After(entry.ExpiresAt) {
		c.mu.Lock()
		defer c.mu.Unlock()
		entry, ok = c.items[key]
		if !ok || now.After(entry.ExpiresAt) {
			delete(c.items, key)
			return snapshotCacheEntry{}, false
		}
	}
	return entry, true
}

func (c *snapshotCache) Set(key string, payload any) snapshotCacheEntry {
	if c == nil {
		return snapshotCacheEntry{}
	}
	entry := snapshotCacheEntry{
		ETag:      buildETagFromAny(payload),
		Payload:   payload,
		ExpiresAt: time.Now().Add(c.ttl),
	}
	if key == "" {
		return entry
	}
	c.mu.Lock()
	c.items[key] = entry
	c.mu.Unlock()
	return entry
}

func (c *snapshotCache) GetOrLoad(ctx context.Context, key string, load func(context.Context) (any, error)) (snapshotCacheEntry, bool, error) {
	if err := ctx.Err(); err != nil {
		return snapshotCacheEntry{}, false, err
	}
	if load == nil {
		return snapshotCacheEntry{}, false, nil
	}
	if entry, ok := c.Get(key); ok {
		return entry, true, nil
	}
	if c == nil || key == "" {
		payload, err := load(ctx)
		if err != nil {
			return snapshotCacheEntry{}, false, err
		}
		return c.Set(key, payload), false, nil
	}

	loaded := c.sf.DoChan(key, func() (value any, err error) {
		// This goroutine runs outside Gin's request recovery middleware.
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("snapshot cache loader panicked: %v", recovered)
			}
		}()
		if entry, ok := c.Get(key); ok {
			return snapshotCacheLoadResult{Entry: entry, Hit: true}, nil
		}
		c.loads.mu.Lock()
		if err := c.loads.ctx.Err(); err != nil {
			c.loads.mu.Unlock()
			return nil, err
		}
		c.loads.wg.Add(1)
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotCacheLoadTimeout)
		stopCancel := context.AfterFunc(c.loads.ctx, cancel)
		c.loads.mu.Unlock()
		defer c.loads.wg.Done()
		defer cancel()
		defer stopCancel()
		payload, err := load(loadCtx)
		if err != nil {
			return nil, err
		}
		return snapshotCacheLoadResult{Entry: c.Set(key, payload), Hit: false}, nil
	})
	select {
	case <-ctx.Done():
		return snapshotCacheEntry{}, false, ctx.Err()
	case result := <-loaded:
		if err := ctx.Err(); err != nil {
			return snapshotCacheEntry{}, false, err
		}
		if result.Err != nil {
			return snapshotCacheEntry{}, false, result.Err
		}
		value, ok := result.Val.(snapshotCacheLoadResult)
		if !ok {
			return snapshotCacheEntry{}, false, fmt.Errorf("unexpected snapshot load result %T", result.Val)
		}
		return value.Entry, value.Hit, nil
	}
}

func buildETagFromAny(payload any) string {
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "\"" + hex.EncodeToString(sum[:]) + "\""
}

func parseBoolQueryWithDefault(raw string, def bool) bool {
	value := strings.TrimSpace(strings.ToLower(raw))
	if value == "" {
		return def
	}
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}
