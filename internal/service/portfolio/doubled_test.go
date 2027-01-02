package portfolio

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
)

// TestSyncOutcomeMerge_NamesTheDoubledAccount: one broker token syncs several
// accounts, and a warning about a position says on which of them it is.
func TestSyncOutcomeMerge_NamesTheDoubledAccount(t *testing.T) {
	var total syncOutcome
	for _, name := range []string{"first", "second"} {
		total.merge(syncOutcome{doubled: []*apiv1.DoubledPosition{{AccountId: name + "-id", Message: "AAA twice"}}}, name)
	}
	require.Len(t, total.doubled, 2)
	assert.Equal(t, "first: AAA twice", total.doubled[0].Message)
	assert.Equal(t, "second-id", total.doubled[1].AccountId)
	assert.Equal(t, "second: AAA twice", total.doubled[1].Message)
}
