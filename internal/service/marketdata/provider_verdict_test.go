package marketdata

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
	"github.com/foxcool/greedy-eye/internal/store"
)

// providerRequest is what a TonAPI-backed sync sends for one jetton.
func providerRequest(blacklisted bool) *apiv1.FindOrCreateAssetRequest {
	provider := "tonapi"
	return &apiv1.FindOrCreateAssetRequest{
		Symbol: "BTC", VerdictProvider: &provider, ProviderBlacklisted: &blacklisted,
	}
}

// providerStore resolves BTC to stored and answers its live refs with refs.
func providerStore(stored *entity.Asset, refs []*entity.AssetExternalRef) *mockStore {
	s := &mockStore{}
	s.On("FindAssetByIdentity", mock.Anything, "BTC", "crypto", entity.AssetTypeCryptocurrency).Return(stored, nil)
	s.On("ListAssetExternalRefs", mock.Anything, []string{stored.ID}).Return(refs, nil).Maybe()
	s.On("FindTickerIncumbent", mock.Anything, mock.Anything).Return("", store.ErrNotFound).Maybe()
	expectListed(s)
	return s
}

// TestFindOrCreateAsset_ProviderBlacklistIsTheVerdict: a provider's explicit
// blacklist on an asset that is that one contract becomes the verdict itself,
// provenanced to the provider, so it is told apart from a heuristic guess.
func TestFindOrCreateAsset_ProviderBlacklistIsTheVerdict(t *testing.T) {
	stored := testAsset("id-1")
	s := providerStore(stored, []*entity.AssetExternalRef{{AssetID: "id-1", Source: "onchain:ton", Ref: "0:b1"}})
	s.On("SetAssetVerdict", mock.Anything, "id-1", "scam", (*float64)(nil),
		map[string]float64{signalProviderBlacklist: 1}, "provider:tonapi").Return(true, nil).Once()

	resp, err := newHandler(s).FindOrCreateAsset(syncContext(), connect.NewRequest(providerRequest(true)))
	require.NoError(t, err)
	assert.Equal(t, "scam", resp.Msg.Asset.GetIdentityVerdict(), "the sync derives exclusion from this answer")
	s.AssertExpectations(t)
	s.AssertNotCalled(t, "SetAssetVerdict", mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, rescoreVerdictSource)
}

// TestFindOrCreateAsset_ProviderFlagDowngraded: one provider's word about one
// contract must not condemn a coin seen through several contracts, nor one an
// id names. There it weighs as a provider spam flag, and the log says so.
func TestFindOrCreateAsset_ProviderFlagDowngraded(t *testing.T) {
	cases := map[string][]*entity.AssetExternalRef{
		"two on-chain refs": {
			{AssetID: "id-1", Source: "onchain:ton", Ref: "0:b1"},
			{AssetID: "id-1", Source: "onchain:eth", Ref: "0xb1"},
		},
		"a coin id": {
			{AssetID: "id-1", Source: "onchain:ton", Ref: "0:b1"},
			{AssetID: "id-1", Source: "coingecko", Ref: "bitcoin"},
		},
	}
	for name, refs := range cases {
		t.Run(name, func(t *testing.T) {
			s := providerStore(testAsset("id-1"), refs)
			s.On("SetAssetVerdict", mock.Anything, "id-1", mock.Anything, mock.Anything,
				mock.MatchedBy(func(sig map[string]float64) bool {
					_, spam := sig[scamfilter.SignalProviderSpam]
					return spam
				}), rescoreVerdictSource).Return(true, nil).Once()

			var logs bytes.Buffer
			h := NewHandler(s, slog.New(slog.NewTextHandler(&logs, nil)))
			_, err := h.FindOrCreateAsset(syncContext(), connect.NewRequest(providerRequest(true)))
			require.NoError(t, err)

			s.AssertExpectations(t)
			s.AssertNotCalled(t, "SetAssetVerdict", mock.Anything, mock.Anything, mock.Anything,
				mock.Anything, mock.Anything, "provider:tonapi")
			assert.Contains(t, logs.String(), "provider flag downgraded")
		})
	}
}

// TestFindOrCreateAsset_ProviderWriteRefusedFallsBackToWeight: a contract bound
// between the handler's check and the write makes the store refuse the
// provider verdict; the flag then counts as a weight, as in any downgrade.
func TestFindOrCreateAsset_ProviderWriteRefusedFallsBackToWeight(t *testing.T) {
	s := providerStore(testAsset("id-1"), []*entity.AssetExternalRef{{AssetID: "id-1", Source: "onchain:ton", Ref: "0:b1"}})
	s.On("SetAssetVerdict", mock.Anything, "id-1", "scam", mock.Anything, mock.Anything,
		"provider:tonapi").Return(false, nil).Once()
	s.On("SetAssetVerdict", mock.Anything, "id-1", mock.Anything, mock.Anything,
		mock.MatchedBy(func(sig map[string]float64) bool {
			_, spam := sig[scamfilter.SignalProviderSpam]
			return spam
		}), rescoreVerdictSource).Return(true, nil).Once()

	var logs bytes.Buffer
	h := NewHandler(s, slog.New(slog.NewTextHandler(&logs, nil)))
	resp, err := h.FindOrCreateAsset(syncContext(), connect.NewRequest(providerRequest(true)))
	require.NoError(t, err)
	assert.NotEmpty(t, resp.Msg.Asset.GetIdentityVerdict())
	assert.Contains(t, logs.String(), "provider flag downgraded")
	s.AssertExpectations(t)
}

// TestFindOrCreateAsset_ProviderSilenceRetractsItsVerdict: the provider that
// wrote the verdict reporting the asset unflagged hands it back to the scorer.
// The heuristic write alone would be refused by the store's precedence.
func TestFindOrCreateAsset_ProviderSilenceRetractsItsVerdict(t *testing.T) {
	stored := testAsset("id-1")
	stored.IdentityVerdict, stored.VerdictSource = "scam", "provider:tonapi"
	s := providerStore(stored, nil)
	s.On("RetractAssetVerdict", mock.Anything, "id-1", "provider:tonapi", "legit",
		mock.Anything, mock.Anything, rescoreVerdictSource).Return(true, nil).Once()

	resp, err := newHandler(s).FindOrCreateAsset(syncContext(), connect.NewRequest(providerRequest(false)))
	require.NoError(t, err)
	assert.Equal(t, "legit", resp.Msg.Asset.GetIdentityVerdict())
	s.AssertExpectations(t)
	s.AssertNotCalled(t, "SetAssetVerdict", mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything)
}

// TestFindOrCreateAsset_OtherProviderVerdictStands: silence is only the word of
// the provider that spoke; it does not retract another provider's verdict.
func TestFindOrCreateAsset_OtherProviderVerdictStands(t *testing.T) {
	stored := testAsset("id-1")
	stored.IdentityVerdict, stored.VerdictSource = "scam", "provider:other"
	s := providerStore(stored, nil)
	s.On("SetAssetVerdict", mock.Anything, "id-1", mock.Anything, mock.Anything, mock.Anything,
		rescoreVerdictSource).Return(false, nil).Once()

	resp, err := newHandler(s).FindOrCreateAsset(syncContext(), connect.NewRequest(providerRequest(false)))
	require.NoError(t, err)
	assert.Equal(t, "scam", resp.Msg.Asset.GetIdentityVerdict(), "the store refused the heuristic; what stands is reported")
	s.AssertNotCalled(t, "RetractAssetVerdict", mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

// TestFindOrCreateAsset_ProviderVerdictFieldsAreSyncOnly: the verdict lands on a
// shared row, so a caller who heard nothing from the provider may not send it,
// and a statement without a speaker is malformed.
func TestFindOrCreateAsset_ProviderVerdictFieldsAreSyncOnly(t *testing.T) {
	s := &mockStore{}
	h := newHandler(s)

	for who, ctx := range map[string]context.Context{
		"user":  middleware.ContextWithUser(context.Background(), &entity.User{ID: "user-1"}),
		"admin": adminContext(),
	} {
		_, err := h.FindOrCreateAsset(ctx, connect.NewRequest(providerRequest(true)))
		require.Error(t, err, who)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), who)
	}

	blacklisted := true
	_, err := h.FindOrCreateAsset(syncContext(), connect.NewRequest(&apiv1.FindOrCreateAssetRequest{
		Symbol: "BTC", ProviderBlacklisted: &blacklisted,
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "SetAssetVerdict", mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything)
}

// TestFindOrCreateAsset_UnreadRefsKeepTheProviderVerdict: a failed ref read says
// nothing about the asset, so while the provider still flags it the verdict that
// stands is neither retracted nor rewritten, and the log names the error.
func TestFindOrCreateAsset_UnreadRefsKeepTheProviderVerdict(t *testing.T) {
	stored := testAsset("id-1")
	stored.IdentityVerdict, stored.VerdictSource = "scam", "provider:tonapi"
	s := &mockStore{}
	s.On("FindAssetByIdentity", mock.Anything, "BTC", "crypto", entity.AssetTypeCryptocurrency).Return(stored, nil)
	s.On("ListAssetExternalRefs", mock.Anything, []string{"id-1"}).Return(nil, assert.AnError)
	s.On("FindTickerIncumbent", mock.Anything, mock.Anything).Return("", store.ErrNotFound).Maybe()
	s.On("RetractAssetVerdict", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything).Return(true, nil).Maybe()
	expectListed(s)

	var logs bytes.Buffer
	h := NewHandler(s, slog.New(slog.NewTextHandler(&logs, nil)))
	resp, err := h.FindOrCreateAsset(syncContext(), connect.NewRequest(providerRequest(true)))
	require.NoError(t, err)
	assert.Equal(t, "scam", resp.Msg.Asset.GetIdentityVerdict())
	s.AssertNotCalled(t, "RetractAssetVerdict", mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	s.AssertNotCalled(t, "SetAssetVerdict", mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything)
	assert.Contains(t, logs.String(), assert.AnError.Error())
	assert.NotContains(t, logs.String(), "more than one contract", "nobody read how many contracts it is")
}

// TestFindOrCreateAsset_UnreadRefsStillWeighTheFlag: with no provider verdict to
// protect, the flag weighs as spam as before, or a failed read would leave a new
// asset unjudged until the next sync.
func TestFindOrCreateAsset_UnreadRefsStillWeighTheFlag(t *testing.T) {
	s := &mockStore{}
	s.On("FindAssetByIdentity", mock.Anything, "BTC", "crypto", entity.AssetTypeCryptocurrency).Return(testAsset("id-1"), nil)
	s.On("ListAssetExternalRefs", mock.Anything, []string{"id-1"}).Return(nil, assert.AnError)
	s.On("FindTickerIncumbent", mock.Anything, mock.Anything).Return("", store.ErrNotFound).Maybe()
	expectListed(s)
	s.On("SetAssetVerdict", mock.Anything, "id-1", mock.Anything, mock.Anything,
		mock.MatchedBy(func(sig map[string]float64) bool {
			_, spam := sig[scamfilter.SignalProviderSpam]
			return spam
		}), rescoreVerdictSource).Return(true, nil).Once()

	var logs bytes.Buffer
	h := NewHandler(s, slog.New(slog.NewTextHandler(&logs, nil)))
	_, err := h.FindOrCreateAsset(syncContext(), connect.NewRequest(providerRequest(true)))
	require.NoError(t, err)
	s.AssertExpectations(t)
	assert.NotContains(t, logs.String(), "more than one contract")
}
