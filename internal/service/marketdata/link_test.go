package marketdata

import (
	"context"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestLinkAsset_DryRunUnlessExplicitlyFalse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dryRun *bool
		want   bool
	}{
		{"absent", nil, true},
		{"true", new(true), true},
		{"false", new(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &mockStore{}
			s.On("LinkAsset", mock.Anything, LinkAssetOpts{
				AssetID: "member", UnderlyingID: "canon", RefusedVerdicts: quarantineVerdicts, DryRun: tc.want,
			}).Return(&LinkAssetResult{
				Asset:      &entity.Asset{ID: "member", Symbol: "ETH", UnderlyingAssetID: "canon"},
				Underlying: &entity.Asset{ID: "canon", Symbol: "ETH"},
				Changed:    true,
			}, nil)
			resp, err := newHandler(s).LinkAsset(adminCtx(), connect.NewRequest(&apiv1.LinkAssetRequest{
				AssetId: "member", UnderlyingAssetId: "canon", DryRun: tc.dryRun,
			}))
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.Msg.DryRun)
			assert.True(t, resp.Msg.Changed)
			assert.Equal(t, "canon", resp.Msg.Underlying.Id)
			s.AssertExpectations(t)
		})
	}
}

func TestUnlinkAsset_DryRunUnlessExplicitlyFalse(t *testing.T) {
	s := &mockStore{}
	s.On("LinkAsset", mock.Anything, LinkAssetOpts{AssetID: "member", DryRun: true}).
		Return(&LinkAssetResult{Asset: &entity.Asset{ID: "member"}, PreviousUnderlying: "canon", Changed: true}, nil)
	resp, err := newHandler(s).UnlinkAsset(adminCtx(), connect.NewRequest(&apiv1.UnlinkAssetRequest{AssetId: "member"}))
	require.NoError(t, err)
	assert.True(t, resp.Msg.DryRun)
	assert.Equal(t, "canon", resp.Msg.GetPreviousUnderlyingAssetId())
	s.AssertExpectations(t)
}

func TestLinkAsset_IsAdminOnly(t *testing.T) {
	s := &mockStore{}
	h := newHandler(s)
	plain := middleware.ContextWithUser(context.Background(), &entity.User{ID: "user-1"})

	_, err := h.LinkAsset(plain, connect.NewRequest(&apiv1.LinkAssetRequest{AssetId: "a", UnderlyingAssetId: "b"}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = h.UnlinkAsset(plain, connect.NewRequest(&apiv1.UnlinkAssetRequest{AssetId: "a"}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = h.LinkAsset(context.Background(), connect.NewRequest(&apiv1.LinkAssetRequest{AssetId: "a", UnderlyingAssetId: "b"}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	s.AssertNotCalled(t, "LinkAsset", mock.Anything, mock.Anything)
}

func TestLinkAsset_RequiresIDs(t *testing.T) {
	h := newHandler(&mockStore{})
	for _, msg := range []*apiv1.LinkAssetRequest{{AssetId: "a"}, {UnderlyingAssetId: "b"}} {
		_, err := h.LinkAsset(adminCtx(), connect.NewRequest(msg))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
	_, err := h.UnlinkAsset(adminCtx(), connect.NewRequest(&apiv1.UnlinkAssetRequest{}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestLinkAsset_RefusalIsFailedPrecondition(t *testing.T) {
	s := &mockStore{}
	s.On("LinkAsset", mock.Anything, mock.Anything).
		Return(nil, fmt.Errorf("%w: already linked", store.ErrConstraint))
	_, err := newHandler(s).LinkAsset(adminCtx(), connect.NewRequest(&apiv1.LinkAssetRequest{AssetId: "a", UnderlyingAssetId: "b"}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

// TestGetAsset_SplitsLinkedAssets: the linked rows come back as one list, and
// the read tells the canonical asset from the members by the row's own link.
func TestGetAsset_SplitsLinkedAssets(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	s := &mockStore{}
	expectRiskFlags(s)
	s.On("GetAsset", mock.Anything, id).Return(&entity.Asset{ID: id, Symbol: "ETH", UnderlyingAssetID: "canon"}, nil)
	s.On("ListAssetExternalRefs", mock.Anything, []string{id}).Return(nil, nil)
	s.On("ListLinkedAssets", mock.Anything, id).Return([]*entity.Asset{
		{ID: "canon", Symbol: "ETH"},
	}, nil)

	resp, err := newHandler(s).GetAsset(context.Background(), connect.NewRequest(&apiv1.GetAssetRequest{Id: id}))
	require.NoError(t, err)
	assert.Equal(t, "canon", resp.Msg.GetUnderlyingAssetId())
	require.NotNil(t, resp.Msg.Underlying)
	assert.Equal(t, "canon", resp.Msg.Underlying.Id)
	assert.Empty(t, resp.Msg.Members)
}
