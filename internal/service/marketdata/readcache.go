package marketdata

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// readCache remembers successful reads of an outside publisher. In memory only:
// a restart costs one re-read per key.
//
// An entry past its TTL is kept, not dropped: it is the last known answer and
// is served, marked, when the re-read fails. Reads of one key are collapsed
// into one upstream request however many callers miss at once.
type readCache[T any] struct {
	ttl time.Duration
	// timeout bounds a shared read. It runs detached from the caller that
	// started it, so it needs its own limit.
	timeout time.Duration
	now     func() time.Time

	mu      sync.Mutex
	entries map[string]cachedRead[T]
	flight  singleflight.Group
}

type cachedRead[T any] struct {
	value  T
	readAt time.Time
	// expired ends the TTL early (see expire).
	expired bool
}

func newReadCache[T any](ttl, timeout time.Duration) *readCache[T] {
	return &readCache[T]{ttl: ttl, timeout: timeout, now: time.Now, entries: map[string]cachedRead[T]{}}
}

// get returns the last known read of key and whether it is still within the TTL.
func (c *readCache[T]) get(key string) (e cachedRead[T], known, fresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, known = c.entries[key]
	return e, known, known && !e.expired && c.withinTTL(e)
}

// withinTTL reports whether e is still young enough to rely on. An entry expired
// early is: it was asked to be read again for what it lacks, not for its age.
func (c *readCache[T]) withinTTL(e cachedRead[T]) bool { return c.now().Sub(e.readAt) < c.ttl }

// expire makes the next read of key ask again. The entry stays, to be served if
// that read fails.
func (c *readCache[T]) expire(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, known := c.entries[key]; known {
		e.expired = true
		c.entries[key] = e
	}
}

func (c *readCache[T]) put(key string, e cachedRead[T]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = e
}

// read returns a fresh entry for key, calling fetch at most once per concurrent
// burst of misses. The shared read is detached from any one caller: a caller
// that gives up stops waiting, but does not fail the read for the others.
func (c *readCache[T]) read(ctx context.Context, key string, fetch func(context.Context) (T, error)) (cachedRead[T], error) {
	ch := c.flight.DoChan(key, func() (any, error) {
		// A caller that missed just before the previous flight stored its read
		// joins no flight; this check keeps it from asking again.
		if e, _, fresh := c.get(key); fresh {
			return e, nil
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
		defer cancel()
		value, err := fetch(rctx)
		if err != nil {
			return nil, err
		}
		e := cachedRead[T]{value: value, readAt: c.now()}
		c.put(key, e)
		return e, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return cachedRead[T]{}, res.Err
		}
		return res.Val.(cachedRead[T]), nil
	case <-ctx.Done():
		return cachedRead[T]{}, ctx.Err()
	}
}
