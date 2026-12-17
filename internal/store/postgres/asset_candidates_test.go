package postgres

import (
	"encoding/base64"
	"testing"

	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCandidateCursorRoundTrip(t *testing.T) {
	in := candidateCursor{
		Symbol: "USDT",
		A:      "019e9814-3656-7800-8975-415d7d39138b",
		B:      "019eb1e6-08fa-7bbd-a924-d59637b60f39",
	}
	out, err := decodeCandidateCursor(encodeCandidateCursor(in))
	require.NoError(t, err)
	assert.Equal(t, in, out)
}

// A page token is client input: anything that is not a cursor this store
// issued is refused as an invalid argument, never passed on to the query.
func TestCandidateCursorRefusesForgedTokens(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	const id = "019e9814-3656-7800-8975-415d7d39138b"
	for name, token := range map[string]string{
		"not base64":     "%%%",
		"not json":       enc("cursor"),
		"empty symbol":   enc(`{"s":"","a":"` + id + `","b":"` + id + `"}`),
		"a is not uuid":  enc(`{"s":"USDT","a":"1","b":"` + id + `"}`),
		"b is not uuid":  enc(`{"s":"USDT","a":"` + id + `","b":"x"}`),
		"fields missing": enc(`{}`),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeCandidateCursor(token)
			assert.ErrorIs(t, err, store.ErrInvalidArgument)
		})
	}
}
