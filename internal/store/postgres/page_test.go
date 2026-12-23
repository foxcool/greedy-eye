package postgres

import (
	"encoding/base64"
	"math"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPageLimit(t *testing.T) {
	assert.Equal(t, defaultPageSize, pageLimit(0), "unset asks for the default")
	assert.Equal(t, defaultPageSize, pageLimit(-5), "a negative size is unset")
	assert.Equal(t, 7, pageLimit(7))
	assert.Equal(t, maxPageSize, pageLimit(maxPageSize), "the largest internal page passes untouched")
	assert.Equal(t, maxPageSize, pageLimit(math.MaxInt32), "a client cannot size the allocation")
}

func TestPriceCursor(t *testing.T) {
	want := priceCursor{
		Timestamp: time.Date(2026, 1, 2, 12, 0, 0, 123456000, time.UTC),
		ID:        "0197a0de-0000-7000-8000-000000000001",
	}
	got, err := decodePriceCursor(encodePriceCursor(want))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	got, err = decodePriceCursor(encodePriceCursor(priceCursor{Timestamp: want.Timestamp, ID: "urn:uuid:" + want.ID}))
	require.NoError(t, err)
	assert.Equal(t, want, got, "the id reaches the query in the form the database reads")

	for name, token := range map[string]string{
		"not base64":     "???",
		"bare timestamp": base64.StdEncoding.EncodeToString([]byte("2026-01-02T12:00:00Z")),
		"no id":          base64.StdEncoding.EncodeToString([]byte(`{"t":"2026-01-02T12:00:00Z"}`)),
		"no timestamp":   base64.StdEncoding.EncodeToString([]byte(`{"id":"0197a0de-0000-7000-8000-000000000001"}`)),
	} {
		_, err := decodePriceCursor(token)
		assert.ErrorIs(t, err, store.ErrInvalidArgument, name)
	}
}
