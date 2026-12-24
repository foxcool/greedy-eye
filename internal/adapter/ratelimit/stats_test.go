package ratelimit

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Every way a request can end is counted once, and what the period counters
// include is told apart from what they do not.
func TestStatsCountsEachOutcomeOnce(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	reg := NewRegistry(WithClock(func() time.Time { return now }))
	var status int // 0 is no answer
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		if status == 0 {
			return nil, errors.New("connection reset")
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody}, nil
	})
	tr := reg.Transport(Credential{Provider: "coingecko", APIKey: "secret-key",
		Limit: Limit{RPS: 1000, Burst: 100, Quota: 7, Period: QuotaMonth}}, base)
	send := func(ctx context.Context) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://provider.test", nil)
		require.NoError(t, err)
		if resp, err := tr.RoundTrip(req); err == nil {
			_ = resp.Body.Close()
		}
	}

	for _, status = range []int{401, 200, 404, 500, 0, 429} {
		send(context.Background())
	}
	st := reg.Stats()
	require.Len(t, st, 1)
	assert.True(t, st[0].Paused, "a 429 pauses the key")
	assert.False(t, st[0].Rejected, "an answer after the 401 took the key")

	// Frozen past the deadline: reserved, never sent. Then the plan is spent.
	ctx, cancel := context.WithDeadline(context.Background(), now.Add(time.Second))
	defer cancel()
	send(ctx)
	send(context.Background())

	st = reg.Stats()
	assert.Equal(t, map[Outcome]int64{
		OutcomeOK: 1, OutcomeError: 2, OutcomeKeyRejected: 1, OutcomeNoAnswer: 1,
		OutcomeRefused: 1, OutcomeNotSent: 1, OutcomePlanSpent: 1,
	}, st[0].Outcomes)
	assert.Equal(t, []PlanSpend{{Period: QuotaMonth, Requests: 7, Limit: 7}}, st[0].Plan)
	assert.NotContains(t, st[0].Fingerprint, "secret-key")
	// The label names the row in provider_usage, so the two must be one value.
	assert.Equal(t, reg.Snapshot()[0].Fingerprint, st[0].Fingerprint)
	assert.Equal(t, fingerprint("secret-key"), st[0].Fingerprint)

	// A new month is a new allowance even when nothing was sent in it.
	now = time.Date(2026, 8, 1, 0, 0, 1, 0, time.UTC)
	st = reg.Stats()
	assert.Zero(t, st[0].Plan[0].Requests)
	assert.Equal(t, int64(1), st[0].Outcomes[OutcomeOK], "outcomes count the process, not the month")
}

// A rejected key stays rejected, and several accounts on one key are held to
// the smallest quota.
func TestStatsRejectedAndTightestPlan(t *testing.T) {
	reg := NewRegistry()
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 401, Header: http.Header{}, Body: http.NoBody}, nil
	})
	reg.Budget(Credential{Provider: "p", APIKey: "k", Account: "a", Limit: Limit{Quota: 100, Period: QuotaMonth}})
	tr := reg.Transport(Credential{Provider: "p", APIKey: "k", Account: "b", Limit: Limit{Quota: 40, Period: QuotaMonth}}, base)
	reg.Budget(Credential{Provider: "p", APIKey: "k", Account: "c", Limit: Limit{Quota: 9, Period: QuotaDay}})
	req, _ := http.NewRequest(http.MethodGet, "http://provider.test", nil)
	_, err := tr.RoundTrip(req)
	require.NoError(t, err)

	st := reg.Stats()
	require.Len(t, st, 1)
	assert.True(t, st[0].Rejected)
	assert.Equal(t, []PlanSpend{{QuotaDay, 1, 9}, {QuotaMonth, 1, 40}}, st[0].Plan)
	assert.Nil(t, (*Registry)(nil).Stats())
}

// Without a key a 401 is about the client, not a credential to replace, and the
// label says keyless.
func TestStatsKeyless401IsNotARejectedKey(t *testing.T) {
	reg := NewRegistry()
	tr := reg.Transport(Credential{Provider: "p"}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 401, Header: http.Header{}, Body: http.NoBody}, nil
	}))
	req, _ := http.NewRequest(http.MethodGet, "http://provider.test", nil)
	_, err := tr.RoundTrip(req)
	require.NoError(t, err)

	st := reg.Stats()[0]
	assert.Equal(t, "keyless", st.Fingerprint)
	assert.Equal(t, int64(1), st.Outcomes[OutcomeError])
	assert.Zero(t, st.Outcomes[OutcomeKeyRejected])
	assert.False(t, st.Rejected)
}
