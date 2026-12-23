package marketdata

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingReader answers one fixed print and counts how often it is asked.
type countingReader struct {
	calls int
	obs   entity.MacroObservation
	err   error
}

func (r *countingReader) Latest(_ context.Context, _ string) (entity.MacroObservation, error) {
	r.calls++
	return r.obs, r.err
}

type fakeMacroSource map[string]MacroReader

func (f fakeMacroSource) MacroReadersFor(context.Context, string) (map[string]MacroReader, error) {
	return f, nil
}

func obsOn(date, value string) entity.MacroObservation {
	d, err := time.Parse(time.DateOnly, date)
	if err != nil {
		panic(err)
	}
	return entity.MacroObservation{Value: decimal.RequireFromString(value), Date: d}
}

func macroHandler(src MacroSource) *Handler {
	return NewHandler(nil, slog.Default()).WithMacroSource(src)
}

func bySeries(resp *apiv1.GetMacroRatesResponse) map[string]*apiv1.MacroSeries {
	out := map[string]*apiv1.MacroSeries{}
	for _, s := range resp.Series {
		out[s.Series] = s
	}
	return out
}

func TestGetMacroRatesSecondCallWithinTTLMakesNoUpstreamCall(t *testing.T) {
	fred := &countingReader{obs: obsOn("2026-11-12", "3.88")}
	cbr := &countingReader{obs: obsOn("2026-11-13", "14")}
	h := macroHandler(fakeMacroSource{"fred": fred, "cbr": cbr})

	for i := 0; i < 2; i++ {
		_, err := h.GetMacroRates(context.Background(), connect.NewRequest(&apiv1.GetMacroRatesRequest{}))
		require.NoError(t, err)
	}

	assert.Equal(t, 1, fred.calls, "the repeat must be served from memory")
	assert.Equal(t, 1, cbr.calls)
}

func TestGetMacroRatesRereadsAfterTTL(t *testing.T) {
	cbr := &countingReader{obs: obsOn("2026-11-13", "14")}
	h := macroHandler(fakeMacroSource{"cbr": cbr})
	now := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	h.macro.now = func() time.Time { return now }

	req := connect.NewRequest(&apiv1.GetMacroRatesRequest{Series: []string{"cbr_key_rate"}})
	_, err := h.GetMacroRates(context.Background(), req)
	require.NoError(t, err)

	now = now.Add(macroTTL - time.Minute)
	_, err = h.GetMacroRates(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, 1, cbr.calls)

	now = now.Add(2 * time.Minute)
	_, err = h.GetMacroRates(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, 2, cbr.calls, "a read older than the TTL must go back upstream")
}

func TestGetMacroRatesWithoutFredKeyKeepsCBRSeries(t *testing.T) {
	// The resolver offers no "fred" reader when no account carries a key.
	cbr := &countingReader{obs: obsOn("2026-11-13", "14")}
	h := macroHandler(fakeMacroSource{"cbr": cbr})

	resp, err := h.GetMacroRates(context.Background(), connect.NewRequest(&apiv1.GetMacroRatesRequest{}))
	require.NoError(t, err)

	got := bySeries(resp.Msg)
	fed := got["fed_funds"]
	require.NotNil(t, fed)
	assert.False(t, fed.Available)
	assert.NotEmpty(t, fed.GetUnavailableReason())
	assert.Empty(t, fed.Value)

	key := got["cbr_key_rate"]
	require.NotNil(t, key)
	assert.True(t, key.Available)
	assert.Equal(t, "14", key.Value)
	assert.Equal(t, "cbr", key.Source)
}

func TestGetMacroRatesCarriesSourceDateDistinctFromReadTime(t *testing.T) {
	h := macroHandler(fakeMacroSource{"fred": &countingReader{obs: obsOn("2026-11-12", "3.88")}})
	now := time.Date(2026, 11, 13, 9, 30, 0, 0, time.UTC)
	h.macro.now = func() time.Time { return now }

	resp, err := h.GetMacroRates(context.Background(), connect.NewRequest(&apiv1.GetMacroRatesRequest{Series: []string{"fed_funds"}}))
	require.NoError(t, err)

	s := bySeries(resp.Msg)["fed_funds"]
	assert.Equal(t, "2026-11-12", s.ObservationDate)
	assert.True(t, s.GetReadAt().AsTime().Equal(now))
	assert.NotEqual(t, s.ObservationDate, s.GetReadAt().AsTime().Format(time.DateOnly))
}

func TestGetMacroRatesUpstreamFailureIsPerSeriesAndNotCached(t *testing.T) {
	fred := &countingReader{err: errors.New("fred: status 500")}
	cbr := &countingReader{obs: obsOn("2026-11-13", "14")}
	h := macroHandler(fakeMacroSource{"fred": fred, "cbr": cbr})

	for i := 0; i < 2; i++ {
		resp, err := h.GetMacroRates(context.Background(), connect.NewRequest(&apiv1.GetMacroRatesRequest{}))
		require.NoError(t, err)
		got := bySeries(resp.Msg)
		assert.False(t, got["fed_funds"].Available)
		assert.NotEmpty(t, got["fed_funds"].GetUnavailableReason())
		assert.True(t, got["cbr_key_rate"].Available)
	}
	assert.Equal(t, 2, fred.calls, "a failure must not be remembered as an answer")
	assert.Equal(t, 1, cbr.calls)
}

// gatedReader holds every read until release is closed, so concurrent callers
// overlap for certain.
type gatedReader struct {
	calls   atomic.Int32
	release chan struct{}
	obs     entity.MacroObservation
}

func (r *gatedReader) Latest(ctx context.Context, _ string) (entity.MacroObservation, error) {
	r.calls.Add(1)
	select {
	case <-r.release:
		return r.obs, nil
	case <-ctx.Done():
		return entity.MacroObservation{}, ctx.Err()
	}
}

func TestGetMacroRatesConcurrentColdCallsMakeOneUpstreamRequest(t *testing.T) {
	fred := &gatedReader{release: make(chan struct{}), obs: obsOn("2026-11-12", "3.88")}
	h := macroHandler(fakeMacroSource{"fred": fred})
	req := &apiv1.GetMacroRatesRequest{Series: []string{"fed_funds"}}

	const callers = 8
	var started, done sync.WaitGroup
	started.Add(callers)
	done.Add(callers)
	results := make([]*apiv1.MacroSeries, callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer done.Done()
			started.Done()
			resp, err := h.GetMacroRates(context.Background(), connect.NewRequest(req))
			if assert.NoError(t, err) {
				results[i] = bySeries(resp.Msg)["fed_funds"]
			}
		}()
	}
	started.Wait()
	// Give every caller time to miss the cache and queue on the first read.
	time.Sleep(100 * time.Millisecond)
	close(fred.release)
	done.Wait()

	assert.Equal(t, int32(1), fred.calls.Load(), "concurrent misses must share one upstream read")
	for _, s := range results {
		require.NotNil(t, s)
		assert.True(t, s.Available)
		assert.Equal(t, "3.88", s.Value)
	}
}

func TestGetMacroRatesCanceledLeaderDoesNotFailJoinedCaller(t *testing.T) {
	fred := &gatedReader{release: make(chan struct{}), obs: obsOn("2026-11-12", "3.88")}
	h := macroHandler(fakeMacroSource{"fred": fred})
	req := &apiv1.GetMacroRatesRequest{Series: []string{"fed_funds"}}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _ = h.GetMacroRates(leaderCtx, connect.NewRequest(req))
	}()
	require.Eventually(t, func() bool { return fred.calls.Load() == 1 }, time.Second, time.Millisecond)

	joined := make(chan *apiv1.MacroSeries, 1)
	go func() {
		resp, err := h.GetMacroRates(context.Background(), connect.NewRequest(req))
		if assert.NoError(t, err) {
			joined <- bySeries(resp.Msg)["fed_funds"]
		} else {
			joined <- nil
		}
	}()
	// Let the second caller queue on the leader's read before the leader leaves.
	time.Sleep(100 * time.Millisecond)
	cancelLeader()
	<-leaderDone
	close(fred.release)

	s := <-joined
	require.NotNil(t, s)
	assert.True(t, s.Available, "the leader's cancel must not fail a caller that is still waiting")
	assert.Equal(t, "3.88", s.Value)
	assert.Equal(t, int32(1), fred.calls.Load())
}

func TestGetMacroRatesRefreshFailureServesLastReadMarked(t *testing.T) {
	cbr := &countingReader{obs: obsOn("2026-11-13", "14")}
	h := macroHandler(fakeMacroSource{"cbr": cbr})
	firstRead := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	now := firstRead
	h.macro.now = func() time.Time { return now }
	req := connect.NewRequest(&apiv1.GetMacroRatesRequest{Series: []string{"cbr_key_rate"}})

	resp, err := h.GetMacroRates(context.Background(), req)
	require.NoError(t, err)
	assert.False(t, bySeries(resp.Msg)["cbr_key_rate"].RefreshFailed)

	now = now.Add(macroTTL + time.Minute)
	cbr.err = errors.New("cbr: status 503")
	resp, err = h.GetMacroRates(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, 2, cbr.calls, "a stale entry must still be re-read")

	s := bySeries(resp.Msg)["cbr_key_rate"]
	require.NotNil(t, s)
	assert.True(t, s.Available, "a known print must not turn the series unavailable")
	assert.True(t, s.RefreshFailed)
	assert.Nil(t, s.UnavailableReason)
	assert.Equal(t, "14", s.Value)
	assert.Equal(t, "2026-11-13", s.ObservationDate)
	assert.True(t, s.GetReadAt().AsTime().Equal(firstRead), "read_at must stay the time of the successful read")

	cbr.err = nil
	cbr.obs = obsOn("2026-11-14", "13.5")
	resp, err = h.GetMacroRates(context.Background(), req)
	require.NoError(t, err)
	s = bySeries(resp.Msg)["cbr_key_rate"]
	assert.False(t, s.RefreshFailed, "a successful re-read clears the marker")
	assert.Equal(t, "13.5", s.Value)
	assert.True(t, s.GetReadAt().AsTime().Equal(now))
}

func TestGetMacroRatesRejectsUnknownSeries(t *testing.T) {
	h := macroHandler(fakeMacroSource{})

	_, err := h.GetMacroRates(context.Background(), connect.NewRequest(&apiv1.GetMacroRatesRequest{Series: []string{"nope"}}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// refusedReader is a key the publisher refuses, once release is closed.
type refusedReader struct{ *gatedReader }

func (r refusedReader) Latest(ctx context.Context, series string) (entity.MacroObservation, error) {
	_, _ = r.gatedReader.Latest(ctx, series)
	return entity.MacroObservation{}, errors.New("fred: status 403")
}

// TestGetMacroRatesRefusedKeyIsNotSharedWithAnotherUser: two users ask at once
// with nothing in memory, and the key of the first is refused.
func TestGetMacroRatesRefusedKeyIsNotSharedWithAnotherUser(t *testing.T) {
	refused := refusedReader{&gatedReader{release: make(chan struct{})}}
	works := &countingReader{obs: obsOn("2026-11-12", "3.88")}
	h := macroHandler(macroByUser{"a": fakeMacroSource{"fred": refused}, "b": fakeMacroSource{"fred": works}}).WithRetryPause(time.Minute)
	ask := func(user string) <-chan *apiv1.MacroSeries {
		out := make(chan *apiv1.MacroSeries, 1)
		go func() {
			ctx := middleware.ContextWithUser(context.Background(), &entity.User{ID: user})
			resp, err := h.GetMacroRates(ctx, connect.NewRequest(&apiv1.GetMacroRatesRequest{Series: []string{"fed_funds"}}))
			if !assert.NoError(t, err) {
				out <- nil
				return
			}
			out <- bySeries(resp.Msg)["fed_funds"]
		}()
		return out
	}
	first := ask("a")
	require.Eventually(t, func() bool { return refused.calls.Load() == 1 }, time.Second, time.Millisecond)
	second := ask("b")
	time.Sleep(50 * time.Millisecond) // let the second queue on the first's read
	close(refused.release)

	assert.False(t, (<-first).GetAvailable())
	got := <-second
	assert.True(t, got.GetAvailable())
	assert.Equal(t, "3.88", got.GetValue())
	assert.EqualValues(t, 1, refused.calls.Load())
	assert.Equal(t, 1, works.calls)
}
