//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
)

// turnedAccount is a manual account holding positions its owner marked, turned
// into a synced one of the given type.
type turnedAccount struct {
	*liquidityFixture
	acct *entity.Account
	rows []*entity.Holding
}

func newTurnedAccount(t *testing.T, typ entity.AccountType, marks ...entity.Liquidity) *turnedAccount {
	t.Helper()
	ctx := context.Background()
	f := &turnedAccount{liquidityFixture: newLiquidityFixture(t)}
	acct, err := f.ps.CreateAccount(ctx, &entity.Account{
		UserID: f.user.ID, Name: "by hand", Type: entity.AccountTypeManual, PortfolioID: f.account.PortfolioID,
	})
	require.NoError(t, err)
	for _, mark := range marks {
		h, err := f.ps.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID: f.usdc.ID, AccountID: acct.ID, PortfolioID: f.account.PortfolioID,
			Amount: decimal.NewFromInt(1_000_000), Decimals: 6, Liquidity: mark,
		}, entitytest.HoldingState{Source: entity.SourceLLMImport}))
		require.NoError(t, err)
		f.rows = append(f.rows, h)
	}

	acct.Type = typ
	fields := []string{"type"}
	if typ == entity.AccountTypeWallet {
		acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}
		acct.Capabilities = []entity.AccountCapability{entity.CapabilityPortfolioSync}
		fields = append(fields, "data", "capabilities")
	}
	f.acct, err = f.ps.UpdateAccount(ctx, acct, fields)
	require.NoError(t, err)
	return f
}

// syncUSDC syncs the account against a source that reports 1.5 USDC in each of
// the given states.
func (f *turnedAccount) syncUSDC(t *testing.T, states ...entity.Liquidity) *apiv1.SyncAccountResponse {
	t.Helper()
	if f.acct.Type == entity.AccountTypeWallet {
		f.account = f.acct
		s := &liquidSyncer{}
		for _, state := range states {
			s.balances = append(s.balances, entity.WalletBalance{
				Symbol: "USDC", Amount: "1500000", Decimals: 6, ContractAddress: liqUSDC, Chain: "eth", Liquidity: state})
		}
		return f.sync(t, s)
	}
	s := &exchangeSyncer{}
	for _, state := range states {
		s.balances = append(s.balances, entity.ExchangeBalance{Symbol: "USDC", Amount: "1500000", Decimals: 6, Liquidity: state})
	}
	return f.syncExchange(t, f.acct, s, &symbolMD{refMD: f.md, bySymbol: map[string]string{"USDC": f.usdc.ID}})
}

var syncedTypes = map[string]entity.AccountType{
	"exchange": entity.AccountTypeExchange,
	"wallet":   entity.AccountTypeWallet,
}

// TestSyncTakesOverAMarkedManualPosition: a position marked liquid or locked by
// hand is the balance the source reports once the account is synced. One row
// stays through every sync, with the amount and the state the source gives:
// the mark goes even when the source gives none. Only a locked position waits for
// a source that says locked: see TestSyncKeepsALockedPositionTheSourceDoesNotName.
func TestSyncTakesOverAMarkedManualPosition(t *testing.T) {
	for typeName, typ := range syncedTypes {
		for _, mark := range []entity.Liquidity{entity.LiquidityLiquid, entity.LiquidityLocked} {
			for _, answer := range []entity.Liquidity{entity.LiquidityUnknown, entity.LiquidityLiquid, entity.LiquidityLocked} {
				if mark == entity.LiquidityLocked && answer != entity.LiquidityLocked {
					continue
				}
				t.Run(typeName+"/marked "+string(mark)+"/source says "+string(answer), func(t *testing.T) {
					f := newTurnedAccount(t, typ, mark)
					for n := 1; n <= 3; n++ {
						f.syncUSDC(t, answer)

						hs := f.holdingsOf(t, f.acct.ID)
						require.Len(t, hs, 1, "after sync %d", n)
						assert.Equal(t, f.rows[0].ID, hs[0].ID, "the manual row is taken over, not replaced")
						assert.Equal(t, "1500000", hs[0].Amount.String())
						assert.Equal(t, answer, hs[0].Liquidity)
						assert.Equal(t, entity.SourceLLMImport, hs[0].Source())
					}
				})
			}
		}
	}
}

// TestSyncKeepsALockedPositionTheSourceDoesNotName: a source that says liquid, or
// nothing, of a balance has not spoken of the locked money: an exchange read on
// spot does not see a term product. The row stays as entered beside the source's,
// through every sync, and the owner is told that both count.
func TestSyncKeepsALockedPositionTheSourceDoesNotName(t *testing.T) {
	for typeName, typ := range syncedTypes {
		for _, answer := range []entity.Liquidity{entity.LiquidityUnknown, entity.LiquidityLiquid} {
			t.Run(typeName+"/source says "+string(answer), func(t *testing.T) {
				f := newTurnedAccount(t, typ, entity.LiquidityLocked)
				for n := 1; n <= 3; n++ {
					got := f.syncUSDC(t, answer)

					hs := f.holdingsOf(t, f.acct.ID)
					require.Len(t, hs, 2, "after sync %d", n)
					f.requireAsEntered(t)
					assert.Equal(t, "2500000", holdingsTotal(hs).String())
					require.Len(t, got.DoubledPositions, 1, "after sync %d", n)
					hand, source := byHand(got.DoubledPositions[0])
					assert.Equal(t, []string{f.rows[0].ID}, hand)
					assert.Len(t, source, 1)
					assert.NotNil(t, f.doubled(t), "health says it too")
				}
			})
		}
	}
}

// TestSyncKeepsAStakedPositionTheSourceDoesNotName: the same holds for the other
// states that are not liquid, which a position created by hand may carry.
func TestSyncKeepsAStakedPositionTheSourceDoesNotName(t *testing.T) {
	f := newTurnedAccount(t, entity.AccountTypeExchange, entity.LiquidityStaked)

	got := f.syncUSDC(t, entity.LiquidityLiquid)

	assert.Equal(t, "2500000", holdingsTotal(f.holdingsOf(t, f.acct.ID)).String())
	assert.Len(t, got.DoubledPositions, 1)
}

// requireAsEntered: the first row entered by hand is as its owner left it.
func (f *turnedAccount) requireAsEntered(t *testing.T) {
	t.Helper()
	h, err := f.ps.GetHolding(context.Background(), f.rows[0].ID)
	require.NoError(t, err)
	assert.Equal(t, "1000000", h.Amount.String())
	assert.Equal(t, entity.LiquidityLocked, h.Liquidity)
	assert.Nil(t, h.SyncedAt)
}

// TestSyncPutsEachStateOnItsOwnRow: a source that splits the balance gets a row
// per state, and the locked row entered by hand becomes its locked one, whichever
// state it names first. Taken over by the liquid one, it would carry what its
// owner set on it, such as an exclusion, to other money.
func TestSyncPutsEachStateOnItsOwnRow(t *testing.T) {
	for typeName, typ := range syncedTypes {
		for order, states := range map[string][]entity.Liquidity{
			"liquid first": {entity.LiquidityLiquid, entity.LiquidityLocked},
			"locked first": {entity.LiquidityLocked, entity.LiquidityLiquid},
		} {
			t.Run(typeName+"/"+order, func(t *testing.T) {
				f := newTurnedAccount(t, typ, entity.LiquidityLocked)
				for range 3 {
					assert.Empty(t, f.syncUSDC(t, states...).DoubledPositions)

					hs := f.holdingsOf(t, f.acct.ID)
					require.Len(t, hs, 2)
					for _, h := range hs {
						want := entity.LiquidityLiquid
						if h.ID == f.rows[0].ID {
							want = entity.LiquidityLocked
						}
						assert.Equal(t, want, h.Liquidity)
					}
					assert.Equal(t, "3000000", holdingsTotal(hs).String())
				}
			})
		}
	}
}

// onBothNetworks makes the wallet read eth and base, with USDC known on both.
func (f *turnedAccount) onBothNetworks(t *testing.T) {
	t.Helper()
	_, err := NewMarketDataStore(testDB.Pool).CreateAssetExternalRef(context.Background(), &entity.AssetExternalRef{
		AssetID: f.usdc.ID, Source: entity.OnchainSource("base"), Ref: liqUSDC})
	require.NoError(t, err)
	f.acct.Data["chain"] = "eth,base"
	f.update(t, "data")
	f.account = f.acct
}

func usdcOn(chain string, state entity.Liquidity) entity.WalletBalance {
	return entity.WalletBalance{Symbol: "USDC", Amount: "1500000", Decimals: 6, ContractAddress: liqUSDC, Chain: chain, Liquidity: state}
}

// TestSyncLockedPositionAcrossNetworks: a locked row with no network goes to the
// network that reports locked money, not to the first one that reports any. One
// entered on a network is not touched by the answer of another, nor in doubt.
func TestSyncLockedPositionAcrossNetworks(t *testing.T) {
	t.Run("no network entered", func(t *testing.T) {
		f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLocked)
		f.onBothNetworks(t)
		for range 3 {
			got := f.sync(t, &liquidSyncer{balances: []entity.WalletBalance{
				usdcOn("eth", entity.LiquidityLiquid), usdcOn("base", entity.LiquidityLocked)}})
			assert.Empty(t, got.DoubledPositions)
			require.Len(t, f.holdingsOf(t, f.acct.ID), 2)
			h, err := f.ps.GetHolding(context.Background(), f.rows[0].ID)
			require.NoError(t, err)
			assert.Equal(t, "base", h.Chain)
			assert.Equal(t, entity.LiquidityLocked, h.Liquidity)
		}
	})
	t.Run("entered on eth, answer from base", func(t *testing.T) {
		f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLocked)
		f.onBothNetworks(t)
		f.rows[0].Chain = "eth"
		_, err := f.ps.UpdateHolding(context.Background(), f.rows[0], []string{"chain"})
		require.NoError(t, err)
		for range 3 {
			got := f.sync(t, &liquidSyncer{balances: []entity.WalletBalance{usdcOn("base", entity.LiquidityLocked)}})
			assert.Empty(t, got.DoubledPositions)
			require.Len(t, f.holdingsOf(t, f.acct.ID), 2)
			f.requireAsEntered(t)
		}
	})
}

// TestSyncEmptyAnswerKeepsTheLockedPosition: a source with none of the coin, or
// with nothing at all, says nothing of the locked row.
func TestSyncEmptyAnswerKeepsTheLockedPosition(t *testing.T) {
	zero := entity.ExchangeBalance{Symbol: "USDC", Amount: "0", Decimals: 6, Liquidity: entity.LiquidityLocked}
	other := entity.ExchangeBalance{Symbol: "MKR", Amount: "1", Decimals: 6, Liquidity: entity.LiquidityLiquid}
	for name, balances := range map[string][]entity.ExchangeBalance{
		"nothing": nil, "zero": {zero}, "zero beside another coin": {zero, other},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTurnedAccount(t, entity.AccountTypeExchange, entity.LiquidityLocked)
			for range 3 {
				got := f.syncExchange(t, f.acct, &exchangeSyncer{balances: balances},
					&symbolMD{refMD: f.md, bySymbol: map[string]string{"USDC": f.usdc.ID, "MKR": f.mkr.ID}})
				assert.Empty(t, got.DoubledPositions, "one row counts, nothing is doubled")
				f.requireAsEntered(t)
			}
		})
	}
}

// TestSyncLeavesSeveralMarkedPositionsAlone pins a known double count. With two
// marked rows of one asset and one answer, nothing says which row the answer is,
// and dropping the other would lose what its owner entered. So neither is
// adopted or emptied, and the answer is counted beside them until the owner
// decides. Only the exact (chain, state) match is refreshed, as for any row.
func TestSyncLeavesSeveralMarkedPositionsAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		typ      entity.AccountType
		answer   entity.Liquidity
		wantRows int
	}{
		"exchange, source gives no state": {entity.AccountTypeExchange, entity.LiquidityUnknown, 3},
		"exchange, source says liquid":    {entity.AccountTypeExchange, entity.LiquidityLiquid, 2},
		"wallet, source gives no state":   {entity.AccountTypeWallet, entity.LiquidityUnknown, 3},
		"wallet, source says liquid":      {entity.AccountTypeWallet, entity.LiquidityLiquid, 3},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTurnedAccount(t, tc.typ, entity.LiquidityLiquid, entity.LiquidityLocked)
			for n := 1; n <= 2; n++ {
				f.syncUSDC(t, tc.answer)

				hs := f.holdingsOf(t, f.acct.ID)
				require.Len(t, hs, tc.wantRows, "after sync %d", n)
				byID := map[string]*entity.Holding{}
				for _, h := range hs {
					byID[h.ID] = h
				}
				for _, row := range f.rows {
					require.Contains(t, byID, row.ID)
					assert.Equal(t, row.Liquidity, byID[row.ID].Liquidity, "the owner's mark stays")
					assert.False(t, byID[row.ID].Amount.IsZero(), "nothing the owner entered is emptied")
				}
				assert.Equal(t, "1000000", byID[f.rows[1].ID].Amount.String(), "the locked row is as entered")
			}
		})
	}
}

// TestSyncLeavesAMarkedRowBesideASyncedOne: once a sync has written the asset, a
// marked row beside it is its owner's own claim, or a double an older version
// left. A position on another chain does not take it over.
func TestSyncLeavesAMarkedRowBesideASyncedOne(t *testing.T) {
	f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLocked)
	f.syncedHoldingOn(t, f.acct.ID, "base", f.usdc, entity.LiquidityLiquid, 1_000_000)

	f.syncUSDC(t, entity.LiquidityLiquid)

	for _, h := range f.holdingsOf(t, f.acct.ID) {
		if h.ID == f.rows[0].ID {
			assert.Equal(t, "1000000", h.Amount.String())
			assert.Equal(t, entity.LiquidityLocked, h.Liquidity)
			assert.Nil(t, h.SyncedAt)
			return
		}
	}
	t.Fatal("the marked row is gone")
}

// TestSyncKeepsASyncedStateItCouldNotRead: an exchange row a sync wrote is not
// taken over by another state of the asset. Here the liquid balance cannot be
// read and the locked one can: they are different money, so the liquid row stays
// as the last sync left it and the locked balance gets its own.
func TestSyncKeepsASyncedStateItCouldNotRead(t *testing.T) {
	f := newLiquidityFixture(t)
	acct := f.exchangeAccount(t)
	liquid := f.syncedHoldingOn(t, acct.ID, "", f.usdc, entity.LiquidityLiquid, 1_000_000)

	f.syncExchange(t, acct, &exchangeSyncer{balances: []entity.ExchangeBalance{
		{Symbol: "USDC", Amount: "not a number", Decimals: 6, Liquidity: entity.LiquidityLiquid},
		{Symbol: "USDC", Amount: "7000000", Decimals: 6, Liquidity: entity.LiquidityLocked},
	}}, &symbolMD{refMD: f.md, bySymbol: map[string]string{"USDC": f.usdc.ID}})

	hs := f.holdingsOf(t, acct.ID)
	require.Len(t, hs, 2)
	assert.Equal(t, "8000000", holdingsTotal(hs).String())
	for _, h := range hs {
		if h.ID == liquid.ID {
			assert.Equal(t, entity.LiquidityLiquid, h.Liquidity)
			assert.Equal(t, "1000000", h.Amount.String())
		}
	}
}
