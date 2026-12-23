package cbr

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func serveKeyRate(t *testing.T, status int, fixture string) (*Client, *string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", fixture))
	require.NoError(t, err)

	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, seriesPath, r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, userAgent, r.Header.Get("User-Agent"))
		assert.Equal(t, `"http://web.cbr.ru/KeyRate"`, r.Header.Get("SOAPAction"))
		raw, _ := io.ReadAll(r.Body)
		sent = string(raw)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return NewClient(Config{BaseURL: srv.URL}), &sent
}

func TestLatestKeyRateReadsTheNewestPrint(t *testing.T) {
	c, sent := serveKeyRate(t, http.StatusOK, "keyrate_soap.xml")

	obs, err := c.Latest(context.Background(), SeriesKeyRate)
	require.NoError(t, err)

	assert.Equal(t, "14", obs.Value.String())
	// The newest row of the recorded response, as the publisher dates it.
	assert.Equal(t, "2026-11-13T00:00:00+03:00", obs.Date.Format("2006-01-02T15:04:05Z07:00"))
	assert.Contains(t, *sent, "<fromDate>")
	assert.Contains(t, *sent, "<ToDate>")
}

// TestLatestRUONIA: the answer recorded on 2026-12-22, whose newest print is of
// the business day before.
func TestLatestRUONIA(t *testing.T) {
	body, err := os.ReadFile("testdata/ruonia_soap.xml")
	require.NoError(t, err)
	var action, sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		action, sent = r.Header.Get("SOAPAction"), string(raw)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	obs, err := NewClient(Config{BaseURL: srv.URL}).Latest(t.Context(), SeriesRUONIA)
	require.NoError(t, err)
	assert.Equal(t, "13.8", obs.Value.String())
	assert.Equal(t, "2026-12-21", obs.Date.Format("2006-01-02"))
	assert.Equal(t, `"http://web.cbr.ru/Ruonia"`, action)
	assert.Contains(t, sent, `<Ruonia xmlns="http://web.cbr.ru/"><fromDate>`)
	assert.Contains(t, sent, `</Ruonia>`)
}

func TestLatestRejectsAnUnknownSeries(t *testing.T) {
	c, _ := serveKeyRate(t, http.StatusOK, "keyrate_soap.xml")

	_, err := c.Latest(context.Background(), "usd_rub")
	require.Error(t, err)
}

func TestLatestKeyRateServerErrorIsAnError(t *testing.T) {
	c, _ := serveKeyRate(t, http.StatusInternalServerError, "keyrate_soap.xml")

	_, err := c.Latest(context.Background(), SeriesKeyRate)
	require.Error(t, err)
}

func TestLatestKeyRateEmptyWindowIsAnError(t *testing.T) {
	c, _ := serveKeyRate(t, http.StatusOK, "keyrate_empty.xml")

	_, err := c.Latest(context.Background(), SeriesKeyRate)
	require.Error(t, err)
}

// TestLatestBoundsTheExponent: the refused exponent is far smaller than an attack would use, so that a
// regression fails this test instead of exhausting the machine.
func TestLatestBoundsTheExponent(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "keyrate_soap.xml"))
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Replace(fixture, []byte("<Rate>14.00</Rate>"), []byte("<Rate>1e100000</Rate>"), 1))
	}))
	defer srv.Close()

	obs, err := NewClient(Config{BaseURL: srv.URL}).Latest(t.Context(), SeriesKeyRate)
	require.NoError(t, err)
	assert.Equal(t, "14", obs.Value.String())
	assert.Equal(t, "2026-11-12", obs.Date.Format("2006-01-02"), "the unreadable newest print is passed over")
}
