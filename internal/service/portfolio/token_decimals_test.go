package portfolio

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// absurdScale is what a refused token states here. Far below what an attack
// would use, so that a regression fails the test instead of exhausting memory.
const absurdScale = 5000

func syncBalances(t *testing.T, rows []*entity.Holding, balances []entity.WalletBalance, md *mockMDClient) (*apiv1.SyncAccountResponse, map[string]decimal.Decimal, *mockStore) {
	t.Helper()
	s, acct, updated := scopeStore(rows)
	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth", "arbitrum"}).Return(balances, nil)
	resp, _ := scopeHarnessWith(t, s, acct, ws, md, updated)
	return resp, updated, s
}

// TestSyncAccount_AbsurdDecimalsRefuseOnlyTheToken: the token's stored position
// stays, the rest of the wallet is written, and a sold position still goes.
func TestSyncAccount_AbsurdDecimalsRefuseOnlyTheToken(t *testing.T) {
	for _, scale := range []int{absurdScale, 37, -1} {
		refused := syncedRow("h-ftw", "asset-FTW", "arbitrum", "1000")
		sold := syncedRow("h-wbtc", "asset-WBTC", "eth", "1145109")
		md := &mockMDClient{}
		ftwBoundOn(md, "arbitrum")

		resp, updated, _ := syncBalances(t, []*entity.Holding{refused, sold}, []entity.WalletBalance{
			{Symbol: "DAI", Amount: "200", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
			{Symbol: "FTW", Amount: "7", Decimals: scale, ContractAddress: "0xFTW", Chain: "arbitrum"},
		}, md)

		require.Len(t, resp.Errors, 1, "scale %d", scale)
		assert.Contains(t, resp.Errors[0], "arbitrum")
		assert.Contains(t, resp.Errors[0], "0xFTW")
		assert.Equal(t, int32(1), resp.HoldingsUpserted, "the readable token is written")
		assert.True(t, updated["h-wbtc"].IsZero(), "a sold position goes despite the refusal")
		assert.NotContains(t, updated, "h-ftw", "the refused token keeps its last amount")
	}
}

// TestSyncAccount_AbsurdNativeDecimalsFailTheChain: nothing names the native
// coin more closely than its chain, and a failed chain is what health reports.
func TestSyncAccount_AbsurdNativeDecimalsFailTheChain(t *testing.T) {
	native := syncedRow("h-arb", "asset-ARB", "arbitrum", "50")
	resp, updated, s := syncBalances(t, []*entity.Holding{native}, []entity.WalletBalance{
		{Symbol: "DAI", Amount: "200", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
		{Symbol: "ETH", Amount: "7", Decimals: absurdScale, Chain: "arbitrum"},
	}, &mockMDClient{})

	require.Len(t, resp.Errors, 1)
	assert.NotContains(t, updated, "h-arb")
	s.AssertCalled(t, "RecordChainFailures", mock.Anything, testAccountID,
		mock.MatchedBy(func(failed map[string]string) bool { return failed["arbitrum"] != "" }), []string{"eth"}, mock.Anything)
}

// TestRefuseUnscalable_AtEveryAddress: a wallet of several addresses reports a
// token once per address, and the readable part alone would understate it.
func TestRefuseUnscalable_AtEveryAddress(t *testing.T) {
	kept, errs := refuseUnscalable([]entity.WalletBalance{
		{Symbol: "FTW", Decimals: 18, ContractAddress: "0xFTW", Chain: "eth"},
		{Symbol: "FTW", Decimals: 36, ContractAddress: "0xFTW", Chain: "arbitrum"},
		{Symbol: "FTW", Decimals: absurdScale, ContractAddress: "0xFTW", Chain: "eth"},
		{Symbol: "FTW", Decimals: absurdScale, ContractAddress: "0xFTW", Chain: "eth"},
	})
	assert.Len(t, errs, 1, "said once")
	require.Len(t, kept, 1)
	assert.Equal(t, "arbitrum", kept[0].Chain)
}
