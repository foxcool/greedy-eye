package requestlog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
)

// play records a run of requests: F failed, any other letter answered.
func play(l *Log, run string) {
	for _, c := range run {
		if c == 'F' {
			l.Note(errors.New("status 500"))
		} else {
			l.noteAnswered()
		}
	}
}

func TestTrouble(t *testing.T) {
	for run, failing := range map[string]bool{
		"":                              false,
		"F":                             false,
		"SSSF":                          false,
		"FF":                            true,
		"SSSSFF":                        true,
		"SSSSSSSFF":                     false, // two of nine is an ordinary day
		"SSFFFFS":                       true,  // one answer proves little
		"SSFFFFSS":                      true,
		"SSFFFFSSS":                     false, // three in a row end the outage
		"FFSFFSSS":                      false, // with an answer in the middle of it too
		"FFFFSSSF":                      false, // and one failure after it is a blip
		strings.Repeat("F", 30) + "SSS": false,
		"FSFSSSSSSSSSSSSSSSSSSSSSSSS":   false,
	} {
		l := New(nil)
		play(l, run)
		_, got := l.Trouble()
		assert.Equal(t, failing, got, "%q", run)
	}
}

// TestTrouble_ARepeatingFaultStays: part of every pass fails, so the source is
// failing at whatever point of the pass it is looked at.
func TestTrouble_ARepeatingFaultStays(t *testing.T) {
	for _, pass := range []string{"FS", "FFS", "FFFS", "FFFFS", "FSSS"} {
		l := New(nil)
		play(l, strings.Repeat(pass, 10))
		for _, c := range strings.Repeat(pass, 10) {
			play(l, string(c))
			_, failing := l.Trouble()
			assert.True(t, failing, pass)
		}
	}
}

func TestTrouble_ForgetsADay(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	l := New(func() time.Time { return now })
	play(l, "FF")
	now = now.Add(Window + time.Second)
	got, failing := l.Trouble()
	assert.False(t, failing)
	assert.Zero(t, got.Total)
}

func TestDo(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	hang := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	stallMidway := func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"half":`))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	for name, tc := range map[string]struct {
		answer        http.HandlerFunc
		total, failed int
	}{
		"200":            {status(200), 1, 0},
		"400":            {status(400), 0, 0}, // about the one request
		"404":            {status(404), 0, 0},
		"418":            {status(418), 0, 0}, // the rate limiter's to report
		"429":            {status(429), 0, 0},
		"401":            {status(401), 1, 1},
		"403":            {status(403), 1, 1},
		"451":            {status(451), 1, 1},
		"500":            {status(500), 1, 1},
		"504":            {status(504), 1, 1},
		"no answer":      {hang, 1, 1},
		"half an answer": {stallMidway, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(tc.answer)
			t.Cleanup(srv.Close)
			l := New(nil)
			get(t.Context(), l, &http.Client{Timeout: 100 * time.Millisecond}, srv.URL)
			got, _ := l.Trouble()
			assert.Equal(t, tc.total, got.Total)
			assert.Equal(t, tc.failed, got.Failed)
		})
	}
}

// TestDo_ARefusalDoesNotEndAnOutage: failures on both sides of it are one run.
func TestDo_ARefusalDoesNotEndAnOutage(t *testing.T) {
	var code int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
	t.Cleanup(srv.Close)
	l := New(nil)
	for _, code = range []int{500, 500, 429, 418, 404, 400, 429} {
		get(t.Context(), l, http.DefaultClient, srv.URL)
	}
	got, failing := l.Trouble()
	assert.True(t, failing)
	assert.Equal(t, 2, got.Total)
}

// TestDo_AbandonedMidAnswer: the caller went away while the answer was coming.
func TestDo_AbandonedMidAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("half"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	l := New(nil)
	resp, err := l.Do(http.DefaultClient, req)
	require.NoError(t, err)
	cancel()
	_, err = io.ReadAll(resp.Body)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, resp.Body.Close())
	got, _ := l.Trouble()
	assert.Zero(t, got.Total)
}

// TestDo_NotTheProvidersFault: a caller that gave up and a request the limiter
// never sent are no evidence about the provider.
func TestDo_NotTheProvidersFault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(srv.Close)

	l := New(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	get(ctx, l, http.DefaultClient, srv.URL)

	// One request a minute: the second would wait past the client's timeout.
	limited := ratelimit.NewRegistry().Transport(ratelimit.Credential{
		Provider: "slow", APIKey: "k", Limit: ratelimit.Limit{RPS: 1.0 / 60, Burst: 1},
	}, answering{})
	client := &http.Client{Transport: limited, Timeout: 50 * time.Millisecond}
	get(t.Context(), l, client, srv.URL)
	get(t.Context(), l, client, srv.URL)

	got, _ := l.Trouble()
	assert.Equal(t, 1, got.Total, "only the one that was sent and waited for")
	assert.Zero(t, got.Failed)
}

// TestDo_KeepsTheAddressOut: a key in the address must not reach the record,
// whether the request or the reading of its answer failed.
func TestDo_KeepsTheAddressOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()
	l := New(nil)
	get(t.Context(), l, http.DefaultClient, srv.URL+"/PATHSECRET?api_key=QUERYSECRET")
	got, _ := l.Trouble()
	require.Equal(t, 1, got.Failed)
	assert.NotContains(t, got.LastError, "SECRET")
	assert.Contains(t, got.LastError, "refused", "what happened is still said")
}

type answering struct{}

func (answering) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
}

func get(ctx context.Context, l *Log, c *http.Client, url string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		panic(err)
	}
	resp, err := l.Do(c, req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}
