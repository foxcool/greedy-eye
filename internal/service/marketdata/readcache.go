package marketdata

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// readCache remembers successful reads of an outside publisher. In memory only:
// a restart costs one re-read per key.
//
// An entry past its TTL is kept, not dropped: it is the last known answer. It is
// served, marked, when the re-read fails, and as it is while one is under way.
// Reads of one key are collapsed into one upstream request however many callers
// miss at once.
type readCache[T any] struct {
	ttl time.Duration
	// timeout bounds a shared read. It runs detached from the caller that
	// started it, so it needs its own limit.
	timeout time.Duration
	// reads runs the shared reads, and ends them at shutdown.
	reads *backgroundReads
	now   func() time.Time
	// lesser, when set, reports that late lacks something held has. Two reads can
	// overlap, and the lesser one, ending last, must not replace a current entry.
	lesser func(late, held T) bool

	mu      sync.Mutex
	entries map[string]cachedRead[T]

	// pause is how long a failed read is not repeated; zero repeats it on every
	// call. failures is by key and by whose sources were asked, flights holds the
	// reads under way by key.
	pause    time.Duration
	failures map[string]map[string]readFailed
	flights  map[string]*flight[T]
}

// flight is one read under way. entry and err are set before done is closed.
type flight[T any] struct {
	by    string
	done  chan struct{}
	entry cachedRead[T]
	err   error
}

// readFailed is the last failed read of a key.
type readFailed struct {
	at  time.Time
	err error
}

// backgroundReads are the reads that outlive the calls that started them.
type backgroundReads struct {
	ctx    context.Context
	cancel context.CancelFunc
	// mu keeps a read from starting while stop begins to wait.
	mu sync.Mutex
	wg sync.WaitGroup
}

func newBackgroundReads() *backgroundReads {
	ctx, cancel := context.WithCancel(context.Background())
	return &backgroundReads{ctx: ctx, cancel: cancel}
}

// start runs read with a context that ends at stop, or reports false after it.
func (b *backgroundReads) start(read func(stopped context.Context)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx.Err() != nil {
		return false
	}
	b.wg.Go(func() { read(b.ctx) })
	return true
}

// stop ends the reads under way and waits for them, for as long as ctx lasts.
func (b *backgroundReads) stop(ctx context.Context) error {
	b.mu.Lock()
	b.cancel()
	b.mu.Unlock()
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("reads of publishers still under way: %w", ctx.Err())
	}
}

// errUnderWay is a caller who stopped waiting for a read that goes on. It wraps
// why the caller stopped and says nothing about the source.
var errUnderWay = errors.New("the read is still under way")

// errStopped is a read not made, because the server is shutting down.
var errStopped = errors.New("shutting down")

// errPaused is a read not made, because the last one failed a moment ago or is
// being repeated by somebody else. It wraps that failure.
var errPaused = errors.New("not asked again yet")

type cachedRead[T any] struct {
	value  T
	readAt time.Time
	// expired ends the TTL early (see expire).
	expired bool
}

func newReadCache[T any](reads *backgroundReads, ttl, timeout time.Duration) *readCache[T] {
	return &readCache[T]{reads: reads, ttl: ttl, timeout: timeout, now: time.Now, entries: map[string]cachedRead[T]{},
		failures: map[string]map[string]readFailed{}, flights: map[string]*flight[T]{}}
}

// get returns the last known read of key and whether it is still within the TTL.
func (c *readCache[T]) get(key string) (e cachedRead[T], known, fresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookup(key)
}

// lookup is get for a caller that holds mu.
func (c *readCache[T]) lookup(key string) (e cachedRead[T], known, fresh bool) {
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

// failing reports whether the last finished read of key failed.
func (c *readCache[T]) failing(key, by string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, failed := c.failures[key][by]
	return failed
}

// reading reports whether a read of key is under way.
func (c *readCache[T]) reading(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flights[key] != nil
}

func (c *readCache[T]) put(key string, e cachedRead[T]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store(key, e)
}

// store keeps e, unless it is the lesser, and returns the entry now held. The caller
// holds mu.
func (c *readCache[T]) store(key string, e cachedRead[T]) cachedRead[T] {
	delete(c.failures, key)
	if held, _, fresh := c.lookup(key); fresh && c.lesser != nil && c.lesser(e.value, held.value) {
		return held
	}
	c.entries[key] = e
	return e
}

// read returns a fresh entry for key, calling fetch at most once per concurrent
// burst of misses. The shared read is detached from any one caller: a caller
// that gives up stops waiting, with errUnderWay, but does not fail the read for
// the others.
//
// While a read is under way, the callers who did not start it get the last known
// entry at once, as old as it is: a source that hangs then holds one caller, not
// all of them. With nothing known they wait, and with no pause they always do.
//
// by names whose sources fetch asks: a user whose own account is refused must not
// fail or pause the read for a user whose account works. Empty is for a source
// that is the same for everybody.
func (c *readCache[T]) read(ctx context.Context, key, by string, fetch func(context.Context) (T, error)) (cachedRead[T], error) {
	for {
		f, e, err := c.join(ctx, key, by, fetch)
		if f == nil {
			return e, err
		}
		select {
		case <-f.done:
		case <-ctx.Done():
			return cachedRead[T]{}, fmt.Errorf("%w: %w", errUnderWay, ctx.Err())
		}
		// Somebody else's refusal is no answer to this caller, who asks in turn. A
		// timeout is: it speaks of the source, and asking again would double the wait.
		if f.err != nil && f.by != by && !errors.Is(f.err, context.DeadlineExceeded) {
			continue
		}
		return f.entry, f.err
	}
}

// join returns the read of key to wait for, starting it when there is none. A nil
// flight means there is nothing to wait for, and the rest is the answer.
func (c *readCache[T]) join(ctx context.Context, key, by string, fetch func(context.Context) (T, error)) (*flight[T], cachedRead[T], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Somebody may have read it since this caller missed.
	e, known, fresh := c.lookup(key)
	if fresh {
		return nil, e, nil
	}
	f, failed := c.failures[key][by]
	failed = failed && c.pause > 0
	running := c.flights[key]
	served := running != nil && known && c.pause > 0
	switch {
	case failed && (served || c.now().Sub(f.at) < c.pause):
		return nil, cachedRead[T]{}, fmt.Errorf("%w: %w", errPaused, f.err)
	case served:
		// Nothing has failed, so this is an answer and not an error.
		return nil, e, nil
	case running != nil:
		return running, cachedRead[T]{}, nil
	}
	started := &flight[T]{by: by, done: make(chan struct{})}
	if !c.reads.start(func(stopped context.Context) { c.run(context.WithoutCancel(ctx), stopped, key, started, fetch) }) {
		return nil, cachedRead[T]{}, errStopped
	}
	c.flights[key] = started
	return started, cachedRead[T]{}, nil
}

// run makes the read of f and records how it ended. The read ends early with stopped.
func (c *readCache[T]) run(ctx, stopped context.Context, key string, f *flight[T], fetch func(context.Context) (T, error)) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	defer context.AfterFunc(stopped, cancel)()
	value, err := fetch(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(f.done)
	delete(c.flights, key)
	if err != nil {
		f.err = err
		if c.failures[key] == nil {
			c.failures[key] = map[string]readFailed{}
		}
		c.failures[key][f.by] = readFailed{at: c.now(), err: err}
		return
	}
	f.entry = c.store(key, cachedRead[T]{value: value, readAt: c.now()})
}
