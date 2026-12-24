package marks

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	want := Marks{"p-1": {InTotal: true, Basis: "own"}}
	raw, err := want.Format()
	require.NoError(t, err)
	got, err := Parse([]byte(raw))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	empty, err := Parse([]byte(`{}`))
	require.NoError(t, err)
	assert.Equal(t, Marks{}, empty)
	for _, bad := range []string{`null`, `[]`, `{"portfolio": {}}`, `{"portfolios": {"p-1": {"in_totals": true}}}`} {
		_, err := Parse([]byte(bad))
		assert.Error(t, err, bad)
	}
}
