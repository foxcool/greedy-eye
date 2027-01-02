package tinvest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/adapter/requestlog"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/spend"
)

// script answers the n-th request with the n-th handler; past the end the last
// one repeats. requests counts what arrived.
type script struct {
	answers []http.HandlerFunc

	mu       sync.Mutex
	requests int
}

func (s *script) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	h := s.answers[min(s.requests, len(s.answers)-1)]
	s.requests++
	s.mu.Unlock()
	h(w, r)
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func body(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(text)) }
}

// cutBody promises more than it sends, as the gateway did on 2026-12-22.
func cutBody(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "1000")
	_, _ = w.Write([]byte(`{"instruments":[`))
}

func dropped(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func gatewayClient(t *testing.T, g *Gateway, answers ...http.HandlerFunc) (*Client, *script) {
	t.Helper()
	s := &script{answers: answers}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{Token: "t", BaseURL: srv.URL, Transport: srv.Client().Transport, Gateway: g})
	require.NoError(t, err)
	return c, s
}

func TestPost_RetriesOnlyAStall(t *testing.T) {
	ok := body(`{"instruments":[{"figi":"F"}]}`)
	for name, tc := range map[string]struct {
		first    http.HandlerFunc
		requests int
		succeeds bool
	}{
		"504":            {status(http.StatusGatewayTimeout), 2, true},
		"503":            {status(http.StatusServiceUnavailable), 2, true},
		"502":            {status(http.StatusBadGateway), 2, true},
		"cut body":       {cutBody, 2, true},
		"dropped":        {dropped, 2, true},
		"401":            {status(http.StatusUnauthorized), 1, false},
		"429":            {status(http.StatusTooManyRequests), 1, false},
		"400":            {status(http.StatusBadRequest), 1, false},
		"500":            {status(http.StatusInternalServerError), 1, false},
		"unreadable 200": {body(`<html>`), 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, s := gatewayClient(t, NewGateway(RetryPolicy{PerRequest: 1, PerHour: 4}), tc.first, ok)
			got, err := c.Shares(t.Context())
			assert.Equal(t, tc.requests, s.requests)
			if tc.succeeds {
				require.NoError(t, err)
				assert.Len(t, got, 1)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// TestPost_RetryBounds: one per request, the hour's total per token whichever
// client asks, and none when either number is zero.
func TestPost_RetryBounds(t *testing.T) {
	stall := status(http.StatusGatewayTimeout)

	g := NewGateway(RetryPolicy{PerRequest: 1, PerHour: 4})
	now := time.Now()
	g.now = func() time.Time { return now }
	a, sa := gatewayClient(t, g, stall)
	b, sb := gatewayClient(t, g, stall)
	for range 5 {
		_, err := a.Shares(t.Context())
		require.Error(t, err)
		_, err = b.Shares(t.Context())
		require.Error(t, err)
	}
	assert.Equal(t, 10+4, sa.requests+sb.requests, "ten requests and the four retries of the hour")

	now = now.Add(time.Hour)
	before := sa.requests
	_, err := a.Shares(t.Context())
	require.Error(t, err)
	assert.Equal(t, 2, sa.requests-before, "an hour later there is allowance again, one per request")

	for _, off := range []RetryPolicy{{}, {PerRequest: 1}, {PerHour: 4}} {
		c, s := gatewayClient(t, NewGateway(off), stall)
		_, err := c.Shares(t.Context())
		require.Error(t, err)
		assert.Equal(t, 1, s.requests, "%+v", off)
	}
}

// TestPost_NoRetryPastTheDeadline: a retry may take as long as a request may,
// and what it was for still has to be written before the sync's deadline.
func TestPost_NoRetryPastTheDeadline(t *testing.T) {
	for left, want := range map[time.Duration]int{optionalRoom - time.Second: 1, optionalRoom + time.Minute: 2} {
		c, s := gatewayClient(t, NewGateway(RetryPolicy{PerRequest: 1, PerHour: 4}), status(http.StatusGatewayTimeout))
		ctx, cancel := context.WithTimeout(t.Context(), left)
		_, err := c.Shares(ctx)
		cancel()
		require.Error(t, err)
		assert.Equal(t, want, s.requests, "%s left", left)
	}
}

// TestPost_ClientTimeoutIsAStall: the client gives up as early as the gateway
// does, so its own timeout is how most stalls arrive.
func TestPost_ClientTimeoutIsAStall(t *testing.T) {
	release := make(chan struct{})
	c, s := gatewayClient(t, NewGateway(RetryPolicy{PerRequest: 1, PerHour: 4}),
		func(http.ResponseWriter, *http.Request) { <-release }, body(`{"instruments":[]}`))
	c.httpClient.Timeout = 100 * time.Millisecond
	t.Cleanup(func() { close(release) })
	_, err := c.Shares(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, s.requests)
}

func TestGateway_Trouble(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	g := NewGateway(RetryPolicy{})
	g.now = func() time.Time { return now }
	failing := func() bool { _, ok := g.Trouble(); return ok }
	note := func(n int, err error) {
		for range n {
			g.note(err)
		}
	}
	stall := errors.New("status 504")

	assert.False(t, failing(), "no evidence is not trouble")
	note(1, stall)
	assert.False(t, failing(), "one failure is a blip")
	note(1, stall)
	got, ok := g.Trouble()
	require.True(t, ok)
	assert.Equal(t, entity.ProviderTrouble{Failed: 2, Total: 2, Asked: true, Since: now, LastError: "status 504"}, got)

	note(6, nil)
	assert.True(t, failing(), "two of eight is a quarter")
	note(1, nil)
	assert.False(t, failing(), "two of nine is an ordinary day")

	note(10, stall)
	assert.True(t, failing())
	note(requestlog.Calls, nil)
	assert.False(t, failing(), "a recovery clears it")

	note(10, stall)
	now = now.Add(requestlog.Window + time.Second)
	assert.False(t, failing(), "a day later nothing is known")
}

// TestTrouble_CountsWhatTheGatewayDid: a caller that gave up says nothing about
// the gateway, and a refused key does.
func TestTrouble_CountsWhatTheGatewayDid(t *testing.T) {
	g := NewGateway(RetryPolicy{})
	c, _ := gatewayClient(t, g, status(http.StatusUnauthorized))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := c.Shares(cancelled)
	require.Error(t, err)
	got, _ := g.Trouble()
	assert.Zero(t, got.Total)

	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	for range 5 {
		_, err = c.Shares(expired)
		require.Error(t, err)
	}
	got, _ = g.Trouble()
	assert.Zero(t, got.Total, "a caller out of time never reached the gateway")

	for range 2 {
		_, err = c.Shares(t.Context())
		require.ErrorIs(t, err, spend.ErrCredentialRejected)
	}
	got, ok := NewBrokerSyncer(c, "acc").Trouble()
	assert.True(t, ok)
	assert.Equal(t, 2, got.Failed)
}

// TestTrouble_OnlyTheGatewaysOwnFailures: a refusal of one request is an
// answer, and our own timeout is not.
func TestTrouble_OnlyTheGatewaysOwnFailures(t *testing.T) {
	for code, failed := range map[int]int{400: 0, 404: 0, 429: 0, 401: 2, 500: 2, 504: 2} {
		g := NewGateway(RetryPolicy{})
		c, _ := gatewayClient(t, g, status(code))
		for range 2 {
			_, err := c.Shares(t.Context())
			require.Error(t, err)
		}
		got, _ := g.Trouble()
		assert.Equal(t, 2, got.Total, "status %d", code)
		assert.Equal(t, failed, got.Failed, "status %d", code)
	}

	g := NewGateway(RetryPolicy{})
	release := make(chan struct{})
	c, _ := gatewayClient(t, g, func(http.ResponseWriter, *http.Request) { <-release })
	c.httpClient.Timeout = 50 * time.Millisecond
	t.Cleanup(func() { close(release) })
	_, err := c.Shares(t.Context())
	require.Error(t, err)
	got, _ := g.Trouble()
	assert.Equal(t, 1, got.Failed)
}

// TestTrouble_KeepsTheAddressOut: the host may be the account's own base_url.
func TestTrouble_KeepsTheAddressOut(t *testing.T) {
	g := NewGateway(RetryPolicy{})
	c, _ := gatewayClient(t, g, dropped)
	_, err := c.Shares(t.Context())
	require.Error(t, err)
	got, _ := g.Trouble()
	require.Equal(t, 1, got.Failed)
	assert.NotContains(t, got.LastError, c.baseURL)
	assert.Contains(t, got.LastError, "EOF", "what happened is still said")
}

// TestTrouble_LeavesOutWhatOurLimiterHeld: a request given up while it waited for
// the rate budget never reached the gateway, whoever ran out of time first. It is
// neither recorded nor asked again.
func TestTrouble_LeavesOutWhatOurLimiterHeld(t *testing.T) {
	for name, tc := range map[string]struct {
		caller, timeout time.Duration
	}{
		"the caller's deadline is too short": {50 * time.Millisecond, requestTimeout},
		"the client's own timeout is":        {time.Hour, 50 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGateway(RetryPolicy{PerRequest: 1, PerHour: 4})
			c, s := gatewayClient(t, g, body(`{"instruments":[]}`))
			c.httpClient.Transport = ratelimit.NewRegistry().Transport(ratelimit.Credential{
				Provider: "slow", APIKey: "t", Limit: ratelimit.Limit{RPS: 1.0 / 60, Burst: 1},
			}, c.httpClient.Transport)
			c.httpClient.Timeout = tc.timeout
			_, err := c.Shares(t.Context())
			require.NoError(t, err)
			for range 2 {
				ctx, cancel := context.WithTimeout(t.Context(), tc.caller)
				_, err = c.Shares(ctx)
				cancel()
				require.ErrorIs(t, err, ratelimit.ErrNotSent)
			}
			got, failing := g.Trouble()
			assert.False(t, failing)
			assert.Equal(t, 1, got.Total)
			assert.Equal(t, 1, s.requests)
			assert.Empty(t, g.retries, "no retry is spent on it")
		})
	}
}

// TestStalledTransport_NotOurOwnWait: a wait for the budget cut by a deadline looks
// like a timeout, and the gateway had no part in it.
func TestStalledTransport_NotOurOwnWait(t *testing.T) {
	assert.True(t, stalledTransport(context.DeadlineExceeded))
	assert.False(t, stalledTransport(fmt.Errorf("%w: %w", ratelimit.ErrNotSent, context.DeadlineExceeded)))
}
