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

// TestCandidateCursorIsAPositionNotACredential pins the page-token contract: a
// malformed token is an invalid argument, while a well-formed token is accepted
// whatever issued it, because it names a position in the listing and is not a
// credential. Saying that any token this store did not issue is refused would
// promise more than the decoder checks, and this test is what keeps the
// documentation and the behaviour from drifting apart.
func TestCandidateCursorIsAPositionNotACredential(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	const a = "019e9814-3656-7800-8975-415d7d39138b"
	const b = "019eb1e6-08fa-7bbd-a924-d59637b60f39"

	// A hand-built token of the right shape is a position too: the decoder
	// checks the shape, not who issued it, so it is not refused as forged.
	out, err := decodeCandidateCursor(enc(`{"s":"USDT","a":"` + a + `","b":"` + b + `"}`))
	require.NoError(t, err, "a well-formed token is a position, not a credential")
	assert.Equal(t, candidateCursor{Symbol: "USDT", A: a, B: b}, out)

	for name, token := range map[string]string{
		"not base64":     "%%%",
		"not json":       enc("cursor"),
		"empty symbol":   enc(`{"s":"","a":"` + a + `","b":"` + b + `"}`),
		"a is not uuid":  enc(`{"s":"USDT","a":"1","b":"` + b + `"}`),
		"b is not uuid":  enc(`{"s":"USDT","a":"` + a + `","b":"x"}`),
		"fields missing": enc(`{}`),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeCandidateCursor(token)
			assert.ErrorIs(t, err, store.ErrInvalidArgument)
		})
	}
}
