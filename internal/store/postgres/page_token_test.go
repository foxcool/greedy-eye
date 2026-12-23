package postgres

import (
	"encoding/base64"
	"testing"

	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIDPageToken(t *testing.T) {
	const id = "0197a0de-0000-7000-8000-000000000001"
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	for name, token := range map[string]string{
		"own token": idPageToken(id),
		// The parser takes spellings the database's cast refuses.
		"urn spelling": encode("urn:uuid:" + id),
	} {
		got, err := parseIDPageToken(token)
		require.NoError(t, err, name)
		assert.Equal(t, id, got, name)
	}
	for name, token := range map[string]string{
		"not base64": "???",
		"not an id":  encode("page 2"),
		"empty":      encode(""),
	} {
		_, err := parseIDPageToken(token)
		assert.ErrorIs(t, err, store.ErrInvalidArgument, name)
	}
}
