//go:build smoke

package smoke_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHousehold takes two users through a household against the built binary.
func TestHousehold(t *testing.T) {
	resetDB(t)
	ctx := context.Background()
	first, second := newPortfolioClient(smokeTestUserID), newPortfolioClient(smokeTestOtherUserID)

	_, err := second.GetHousehold(ctx, connect.NewRequest(&v1.GetHouseholdRequest{}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = first.CreateHousehold(ctx, connect.NewRequest(&v1.CreateHouseholdRequest{}))
	require.NoError(t, err)
	invitation, err := first.CreateHouseholdInvitation(ctx, connect.NewRequest(&v1.CreateHouseholdInvitationRequest{}))
	require.NoError(t, err)
	seen, err := second.PreviewHouseholdInvitation(ctx, connect.NewRequest(&v1.PreviewHouseholdInvitationRequest{Code: invitation.Msg.GetCode()}))
	require.NoError(t, err)
	assert.NotEmpty(t, seen.Msg.GetAdminNotice())
	joined, err := second.JoinHousehold(ctx, connect.NewRequest(&v1.JoinHouseholdRequest{Code: invitation.Msg.GetCode(), AdminAccessAcknowledged: true}))
	require.NoError(t, err)
	assert.Len(t, joined.Msg.GetMembers(), 2)

	created, err := first.CreatePortfolio(ctx, connect.NewRequest(&v1.CreatePortfolioRequest{Portfolio: &v1.Portfolio{Name: "Together"}}))
	require.NoError(t, err)
	id := created.Msg.GetId()
	shared, err := first.SharePortfolio(ctx, connect.NewRequest(&v1.SharePortfolioRequest{PortfolioId: id, AdminAccessAcknowledged: true}))
	require.NoError(t, err)
	assert.True(t, shared.Msg.GetSharedWithHousehold())
	_, err = second.GetPortfolio(ctx, connect.NewRequest(&v1.GetPortfolioRequest{Id: id}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "the mark opens no read yet")

	_, err = first.LeaveHousehold(ctx, connect.NewRequest(&v1.LeaveHouseholdRequest{}))
	require.NoError(t, err)
	left, err := first.GetPortfolio(ctx, connect.NewRequest(&v1.GetPortfolioRequest{Id: id}))
	require.NoError(t, err)
	assert.False(t, left.Msg.GetSharedWithHousehold())
}
