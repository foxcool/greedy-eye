package marketdata

import (
	"context"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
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
				AssetID: "member", UnderlyingID: "canon", RefusedVerdicts: scamfilter.QuarantineVerdicts(), DryRun: tc.want,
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
			s.On("LinkAsset", mock.Anything, LinkAssetOpts{AssetID: "member", DryRun: tc.want}).
				Return(&LinkAssetResult{Asset: &entity.Asset{ID: "member"}, PreviousUnderlying: "canon", Changed: true}, nil)
			resp, err := newHandler(s).UnlinkAsset(adminCtx(), connect.NewRequest(&apiv1.UnlinkAssetRequest{AssetId: "member", DryRun: tc.dryRun}))
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.Msg.DryRun)
			assert.Equal(t, "canon", resp.Msg.GetPreviousUnderlyingAssetId())
			s.AssertExpectations(t)
		})
	}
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
// the read tells the canonical asset from the members by each returned row's
// own link, both on a member and on a canonical asset.
func TestGetAsset_SplitsLinkedAssets(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	const canon = "22222222-2222-2222-2222-222222222222"
	const memberA = "33333333-3333-3333-3333-333333333333"
	const memberB = "44444444-4444-4444-4444-444444444444"

	for _, tc := range []struct {
		name        string
		asset       *entity.Asset
		linked      []*entity.Asset
		wantUnder   string
		wantMembers []string
	}{
		{
			name:      "a member read shows its canonical asset",
			asset:     &entity.Asset{ID: id, Symbol: "ETH", UnderlyingAssetID: canon},
			linked:    []*entity.Asset{{ID: canon, Symbol: "ETH"}},
			wantUnder: canon,
		},
		{
			name:        "a canonical read shows its members",
			asset:       &entity.Asset{ID: id, Symbol: "ETH"},
			linked:      []*entity.Asset{{ID: memberA, Symbol: "ETH", UnderlyingAssetID: id}, {ID: memberB, Symbol: "WETH", UnderlyingAssetID: id}},
			wantMembers: []string{memberA, memberB},
		},
		{
			// The linked list is a later snapshot than the asset read: the
			// classification must follow the row's own link, so a link written
			// between the two reads is not misfiled. Here the outer asset was
			// read unlinked, but the later list shows it now has a canonical.
			name:      "classification follows the row, not the stale asset",
			asset:     &entity.Asset{ID: id, Symbol: "ETH"},
			linked:    []*entity.Asset{{ID: canon, Symbol: "ETH"}},
			wantUnder: canon,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &mockStore{}
			expectRiskFlags(s)
			s.On("GetAsset", mock.Anything, id).Return(tc.asset, nil)
			s.On("ListAssetExternalRefs", mock.Anything, []string{id}).Return(nil, nil)
			s.On("ListLinkedAssets", mock.Anything, id).Return(tc.linked, nil)

			resp, err := newHandler(s).GetAsset(context.Background(), connect.NewRequest(&apiv1.GetAssetRequest{Id: id}))
			require.NoError(t, err)
			if tc.wantUnder == "" {
				assert.Nil(t, resp.Msg.Underlying)
			} else {
				require.NotNil(t, resp.Msg.Underlying)
				assert.Equal(t, tc.wantUnder, resp.Msg.Underlying.Id)
			}
			assert.ElementsMatch(t, tc.wantMembers, linkedIDs(resp.Msg.Members))
		})
	}
}

func linkedIDs(list []*apiv1.LinkedAsset) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.Id)
	}
	return out
}
