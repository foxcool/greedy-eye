package marketdata

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probe is a cache of numbers over a source that can fail and hang, on a clock
// the test moves.
type probe struct {
	*readCache[int]
	t     *testing.T
	calls atomic.Int32
	err   error
	hang  chan struct{} // when set, a fetch waits for it to close
	begun chan struct{}
	clock time.Time
}

func newProbe(t *testing.T, pause time.Duration) *probe {
	p := &probe{readCache: newReadCache[int](newBackgroundReads(), time.Hour, time.Minute), t: t, begun: make(chan struct{}, 9), clock: yieldNow}
	p.pause = pause
	p.now = func() time.Time { return p.clock }
	return p
}

func (p *probe) fetch(context.Context) (int, error) {
	n := p.calls.Add(1)
	p.begun <- struct{}{}
	if p.hang != nil {
		<-p.hang
	}
	return int(n), p.err
}

func (p *probe) ask(by string) error {
	_, err := p.read(p.t.Context(), "k", by, p.fetch)
	return err
}

var errDown = errors.New("down")

func TestReadCache_PauseAfterFailure(t *testing.T) {
	p := newProbe(t, time.Minute)
	p.err = errDown
	err := p.ask("")
	require.ErrorIs(t, err, errDown)
	assert.NotErrorIs(t, err, errPaused, "the first failure is a failure")

	for range 5 {
		err = p.ask("")
		require.ErrorIs(t, err, errPaused)
		assert.ErrorIs(t, err, errDown, "it still says what is wrong")
	}
	p.clock = p.clock.Add(time.Minute - time.Second)
	assert.ErrorIs(t, p.ask(""), errPaused)
	assert.EqualValues(t, 1, p.calls.Load())

	p.clock = p.clock.Add(time.Second)
	assert.NotErrorIs(t, p.ask(""), errPaused)
	assert.EqualValues(t, 2, p.calls.Load(), "the pause is over")
	assert.ErrorIs(t, p.ask(""), errPaused, "and begins again from the new failure")
}

func TestReadCache_SuccessEndsThePause(t *testing.T) {
	p := newProbe(t, time.Minute)
	p.err = errDown
	require.Error(t, p.ask(""))
	// Somebody else read it meanwhile, as the daily job does.
	p.put("k", cachedRead[int]{value: 7, readAt: p.clock})
	p.expire("k")
	p.err = nil
	require.NoError(t, p.ask(""))
	assert.EqualValues(t, 2, p.calls.Load())
}

func TestReadCache_NoPauseWhenZero(t *testing.T) {
	p := newProbe(t, 0)
	p.err = errDown
	for range 3 {
		assert.NotErrorIs(t, p.ask(""), errPaused)
	}
	assert.EqualValues(t, 3, p.calls.Load())

	// Nor does a retry under way send anybody to the last known value.
	p.put("k", cachedRead[int]{value: 7, readAt: p.clock.Add(-2 * time.Hour)})
	for len(p.begun) > 0 {
		<-p.begun
	}
	p.hang = make(chan struct{})
	answers := make(chan error, 2)
	go func() { answers <- p.ask("") }()
	<-p.begun
	go func() { answers <- p.ask("") }()
	time.Sleep(20 * time.Millisecond)
	assert.Empty(t, answers)
	close(p.hang)
	assert.NotErrorIs(t, <-answers, errPaused)
	assert.NotErrorIs(t, <-answers, errPaused)
}

// TestReadCache_OneUsersFailureIsTheirs: a refused key of one user must not keep
// the source from another whose key works.
func TestReadCache_OneUsersFailureIsTheirs(t *testing.T) {
	p := newProbe(t, time.Minute)
	p.err = errDown
	require.Error(t, p.ask("refused"))
	require.ErrorIs(t, p.ask("refused"), errPaused)
	p.err = nil
	require.NoError(t, p.ask("works"))
	assert.EqualValues(t, 2, p.calls.Load())
}

// TestReadCache_HangingRetryHoldsOneCaller: the source hangs, and the pause after
// its last failure is over. Whoever asks first waits; the others go on with the
// value they have.
func TestReadCache_HangingRetryHoldsOneCaller(t *testing.T) {
	p := newProbe(t, time.Minute)
	p.put("k", cachedRead[int]{value: 7, readAt: p.clock.Add(-2 * time.Hour)})
	p.err = errDown
	require.Error(t, p.ask(""))
	<-p.begun

	p.clock = p.clock.Add(2 * time.Minute)
	p.hang = make(chan struct{})
	first := make(chan error, 1)
	go func() { first <- p.ask("") }()
	<-p.begun
	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		_, err := p.read(ctx, "k", "", p.fetch)
		cancel()
		assert.ErrorIs(t, err, errPaused, "answered while the retry still hangs")
	}
	assert.Empty(t, first)
	close(p.hang)
	assert.ErrorIs(t, <-first, errDown)
	assert.EqualValues(t, 2, p.calls.Load())
	e, known, _ := p.get("k")
	assert.True(t, known)
	assert.Equal(t, 7, e.value, "a failure leaves the last known value")
}

// TestReadCache_FirstSlowRereadHoldsOneCaller: nothing has failed yet, the value
// is merely past its TTL. Those who did not start the read get it at once, and
// not as a failure.
func TestReadCache_FirstSlowRereadHoldsOneCaller(t *testing.T) {
	p := newProbe(t, time.Minute)
	old := p.clock.Add(-2 * time.Hour)
	p.put("k", cachedRead[int]{value: 7, readAt: old})
	p.hang = make(chan struct{})
	first := make(chan error, 1)
	go func() { first <- p.ask("a") }()
	<-p.begun
	for _, by := range []string{"a", "b"} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		e, err := p.read(ctx, "k", by, p.fetch)
		cancel()
		require.NoError(t, err, "answered while the read still hangs")
		assert.Equal(t, 7, e.value)
		assert.Equal(t, old, e.readAt, "with its own time")
	}
	assert.Empty(t, first)
	close(p.hang)
	require.NoError(t, <-first)
	assert.EqualValues(t, 1, p.calls.Load())
	e, _, fresh := p.get("k")
	assert.True(t, fresh)
	assert.Equal(t, 1, e.value)
}

// joinRead has two users ask with nothing known, the second while the read of the
// first is under way. The first is answered err, the second would get 42.
func joinRead(t *testing.T, err error) (second int, asked int32, secondErr error) {
	t.Helper()
	p := newProbe(t, time.Minute)
	p.err, p.hang = err, make(chan struct{})
	first := make(chan error, 1)
	go func() { first <- p.ask("first") }()
	<-p.begun
	var own atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		var e cachedRead[int]
		e, secondErr = p.read(t.Context(), "k", "second", func(context.Context) (int, error) { own.Add(1); return 42, nil })
		second = e.value
	}()
	time.Sleep(20 * time.Millisecond)
	assert.Zero(t, own.Load(), "one read at a time")
	close(p.hang)
	assert.ErrorIs(t, <-first, err)
	<-done
	return second, own.Load(), secondErr
}

// TestReadCache_JoinedRefusalIsNotShared: the account of the first user is
// refused, which says nothing about the second one's.
func TestReadCache_JoinedRefusalIsNotShared(t *testing.T) {
	value, asked, err := joinRead(t, errDown)
	require.NoError(t, err)
	assert.Equal(t, 42, value)
	assert.EqualValues(t, 1, asked)
}

func TestReadCache_JoinedSuccessAndTimeoutAreShared(t *testing.T) {
	value, asked, err := joinRead(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, value)
	assert.Zero(t, asked)

	_, asked, err = joinRead(t, context.DeadlineExceeded)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Zero(t, asked, "a source that hangs is not waited out twice")
}

// TestReadCache_NothingKnownWaits: with no value to go on with, the retry under
// way is the only answer there can be, so the callers share it.
func TestReadCache_NothingKnownWaits(t *testing.T) {
	p := newProbe(t, time.Minute)
	p.err = errDown
	require.Error(t, p.ask(""))
	<-p.begun
	p.clock = p.clock.Add(2 * time.Minute)
	p.err, p.hang = nil, make(chan struct{})
	answers := make(chan error, 2)
	go func() { answers <- p.ask("") }()
	<-p.begun
	go func() { answers <- p.ask("") }()
	time.Sleep(20 * time.Millisecond)
	assert.Empty(t, answers)
	close(p.hang)
	assert.NoError(t, <-answers)
	assert.NoError(t, <-answers)
	assert.EqualValues(t, 2, p.calls.Load())
}

// TestReadCache_CallerWhoLeavesIsNoFailure: the read goes on without them.
func TestReadCache_CallerWhoLeavesIsNoFailure(t *testing.T) {
	p := newProbe(t, time.Minute)
	p.hang = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() { _, err := p.read(ctx, "k", "", p.fetch); left <- err }()
	<-p.begun
	cancel()
	require.ErrorIs(t, <-left, context.Canceled)
	close(p.hang)
	require.NoError(t, p.ask(""))
	assert.EqualValues(t, 1, p.calls.Load())
}
