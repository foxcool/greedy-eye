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
)

// syncedRowLiq is syncedRow with the liquidity stamp under test.
func syncedRowLiq(id, assetID, chain string, liquidity entity.Liquidity, amount string) *entity.Holding {
	h := syncedRow(id, assetID, chain, amount)
	h.Liquidity = liquidity
	return h
}

// adoptHarness syncs a wallet on eth whose snapshot carries one DAI balance
// stamped as the test names, against rows the account already holds. It returns
// the rows updated in the snapshot and every row created, so a test can tell
// adoption (an update of the old id) from duplication (a new row).
func adoptHarness(t *testing.T, rows []*entity.Holding, snapshotLiquidity entity.Liquidity) (updated map[string]decimal.Decimal, created []*entity.Holding) {
	t.Helper()
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth,arbitrum"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return(rows, "", nil)
	s.On("RecordChainFailures", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	s.On("CreateHolding", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { created = append(created, args.Get(1).(*entity.Holding)) }).
		Return(&entity.Holding{ID: "h-new"}, nil)
	updated = map[string]decimal.Decimal{}
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			hld := args.Get(1).(*entity.Holding)
			updated[hld.ID] = hld.Amount
		}).
		Return(&entity.Holding{}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth", "arbitrum"}).Return([]entity.WalletBalance{
		{Symbol: "DAI", Amount: "200", Decimals: 18, ContractAddress: "0xdai", Chain: "eth", Liquidity: snapshotLiquidity},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)
	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.NoError(t, err)
	return updated, created
}

// TestSyncAccount_LiquidPositionAdoptsUnstampedRow: a row written before the
// reader stamped liquidity is the same balance a liquid position reports. It is
// adopted in place, keeping its id, rather than left beside the new row, where
// the position would be counted twice until a complete snapshot zeroed it.
func TestSyncAccount_LiquidPositionAdoptsUnstampedRow(t *testing.T) {
	old := syncedRowLiq("h-old", "asset-DAI", "eth", entity.LiquidityUnknown, "150")

	updated, created := adoptHarness(t, []*entity.Holding{old}, entity.LiquidityLiquid)

	assert.Empty(t, created, "the unstamped row is adopted, not duplicated")
	require.Contains(t, updated, "h-old")
	assert.True(t, updated["h-old"].Equal(decimal.NewFromInt(200)), "the synced amount lands on the adopted row")
}

// TestSyncAccount_UnstampedPositionAdoptsLiquidRow: the reader behind an account
// can change between syncs (a lapsed key falls through to another provider), so
// a snapshot may report a whole balance unstamped while the account holds the
// liquid row that same balance was last written as. The liquid row is adopted,
// not doubled by a second one.
func TestSyncAccount_UnstampedPositionAdoptsLiquidRow(t *testing.T) {
	old := syncedRowLiq("h-old", "asset-DAI", "eth", entity.LiquidityLiquid, "150")

	updated, created := adoptHarness(t, []*entity.Holding{old}, entity.LiquidityUnknown)

	assert.Empty(t, created, "the liquid row is adopted, not duplicated beside a new unstamped one")
	require.Contains(t, updated, "h-old")
	assert.True(t, updated["h-old"].Equal(decimal.NewFromInt(200)), "the synced amount lands on the adopted row")
}

// TestSyncAccount_PartitionedRowIsNotAdoptedByAWholeBalance: staked value is a
// different pool from the spendable balance, so a liquid or unstamped position
// must never adopt a staked row — only the unstamped/liquid pair describes one
// balance.
func TestSyncAccount_PartitionedRowIsNotAdoptedByAWholeBalance(t *testing.T) {
	staked := syncedRowLiq("h-staked", "asset-DAI", "eth", entity.LiquidityStaked, "150")

	updated, created := adoptHarness(t, []*entity.Holding{staked}, entity.LiquidityLiquid)

	require.Len(t, created, 1, "the liquid position is written as its own row, not on the staked one")
	assert.Equal(t, entity.LiquidityLiquid, created[0].Liquidity)
	assert.Equal(t, "eth", created[0].Chain)
	require.Contains(t, updated, "h-staked")
	assert.True(t, updated["h-staked"].IsZero(),
		"a staked pool the snapshot does not name is zeroed by inference, never given the spendable amount: got %s", updated["h-staked"])
}

// TestCounterpartKey pins the pair the adoption and reconfirmation share.
func TestCounterpartKey(t *testing.T) {
	liquid := positionKey{assetID: "a", chain: "eth", liquidity: entity.LiquidityLiquid}
	unstamped := positionKey{assetID: "a", chain: "eth"}

	got, ok := counterpartKey(liquid)
	require.True(t, ok)
	assert.Equal(t, unstamped, got)

	got, ok = counterpartKey(unstamped)
	require.True(t, ok)
	assert.Equal(t, liquid, got)

	for _, l := range []entity.Liquidity{entity.LiquidityStaked, entity.LiquidityLocked, entity.LiquidityUnbonding, entity.LiquidityVesting} {
		_, ok := counterpartKey(positionKey{assetID: "a", chain: "eth", liquidity: l})
		assert.False(t, ok, "%q is a pool of its own, it has no counterpart", l)
	}
}

// TestSnapshotHolds_SeesTheCounterpartRow: the snapshot is said to hold a row
// when it names the row's own key or the other stamp of the same balance, so a
// liquid row is not reconfirmed away while the snapshot reports it unstamped.
func TestSnapshotHolds_SeesTheCounterpartRow(t *testing.T) {
	seen := map[positionKey]*accumulated{
		{assetID: "a", chain: "eth"}: {},
	}
	liquid := &entity.Holding{AssetID: "a", Chain: "eth", Liquidity: entity.LiquidityLiquid}
	assert.True(t, snapshotHolds(seen, liquid), "an unstamped snapshot position holds the liquid row")

	staked := &entity.Holding{AssetID: "a", Chain: "eth", Liquidity: entity.LiquidityStaked}
	assert.False(t, snapshotHolds(seen, staked), "a staked row is not held by the unstamped position")
}
