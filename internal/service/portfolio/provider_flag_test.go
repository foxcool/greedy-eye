package portfolio

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
)

func tonAccount() *entity.Account {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "EQabc", "chain": "ton"}
	return acct
}

// tonBalance is one jetton as the TonAPI adapter reports it.
func tonBalance(holderFlagged bool) entity.WalletBalance {
	return entity.WalletBalance{
		Symbol: "FAKE", Amount: "2", Decimals: 9, ContractAddress: "0:f2", Chain: "ton",
		VerdictProvider: "tonapi", HolderFlagged: holderFlagged,
	}
}

func syncTon(t *testing.T, s *mockStore, md *mockMDClient, balances ...entity.WalletBalance) {
	t.Helper()
	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "EQabc", []string{"ton"}).Return(balances, nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)
	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)
	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.NoError(t, err)
}

// TestSyncAccount_HolderFlagExcludesOnlyThatHolding: is_scam judges the holder's
// own jetton wallet, so it excludes this position under the provider's name and
// sends nothing about the jetton to the catalogue.
func TestSyncAccount_HolderFlagExcludesOnlyThatHolding(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(tonAccount(), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	var created *entity.Holding
	s.On("CreateHolding", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { created = args.Get(1).(*entity.Holding) }).
		Return(&entity.Holding{ID: "h-1"}, nil)

	md := &mockMDClient{}
	legit := "legit"
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.GetVerdictProvider() == "tonapi" && r.Msg.ProviderBlacklisted != nil && !r.Msg.GetProviderBlacklisted()
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-FAKE", IdentityVerdict: &legit}, Created: true,
	}), nil).Once()

	syncTon(t, s, md, tonBalance(true))

	require.NotNil(t, created)
	assert.True(t, created.Excluded())
	assert.Equal(t, entity.ExcludedByProvider, created.ExcludedSource())
	md.AssertExpectations(t)
}

// TestSyncAccount_HolderFlagLiftsWhenTheProviderStops: the provider's flag is
// the only reason behind the exclusion, so its absence releases the row, while
// a verdict that now stands re-authors it rather than leaving "provider" on it.
func TestSyncAccount_HolderFlagLiftsWhenTheProviderStops(t *testing.T) {
	cases := []struct {
		name        string
		verdict     string
		flagged     bool
		before      entity.ExclusionSource
		wantExclude bool
		wantSource  entity.ExclusionSource
	}{
		{"flag gone, no verdict: released", "legit", false, entity.ExcludedByProvider, false, entity.ExclusionUnrecorded},
		{"flag gone, verdict stands: re-authored", "scam", false, entity.ExcludedByProvider, true, entity.ExcludedByQuarantine},
		{"verdict gone, flag stands: re-authored", "legit", true, entity.ExcludedByQuarantine, true, entity.ExcludedByProvider},
		{"a person's exclusion stands", "legit", false, entity.ExcludedByUser, true, entity.ExcludedByUser},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := entitytest.Holding(entity.Holding{
				ID: "h-fake", AssetID: "asset-FAKE", AccountID: testAccountID,
				Amount: decimal.RequireFromString("2"), Decimals: 9, Chain: "ton",
			}, entitytest.HoldingState{Source: entity.SourceSync, Excluded: true, ExcludedSource: tc.before})

			s := &mockStore{}
			s.On("GetAccount", mock.Anything, testAccountID).Return(tonAccount(), nil)
			s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{row}, "", nil)
			s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).Return(&entity.Holding{}, nil)

			md := &mockMDClient{}
			verdict := tc.verdict
			md.On("FindOrCreateAsset", mock.Anything, mock.Anything).Return(connect.NewResponse(
				&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: "asset-FAKE", IdentityVerdict: &verdict}}), nil)

			syncTon(t, s, md, tonBalance(tc.flagged))

			assert.Equal(t, tc.wantExclude, row.Excluded())
			assert.Equal(t, tc.wantSource, row.ExcludedSource())
		})
	}
}
