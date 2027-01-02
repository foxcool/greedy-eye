//go:build integration

package postgres

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

func (f *turnedAccount) health(t *testing.T) *apiv1.AccountHealth {
	t.Helper()
	h := portfolio.NewHandler(f.ps, slog.New(slog.DiscardHandler)).WithMarketDataClient(f.md)
	resp, err := h.GetAccountHealth(middleware.ContextWithUser(context.Background(), f.user),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: &f.acct.ID}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Accounts, 1)
	return resp.Msg.Accounts[0]
}

// doubled is what account health says may be counted twice; nil when nothing.
func (f *turnedAccount) doubled(t *testing.T) *apiv1.DoubledPosition {
	t.Helper()
	ah := f.health(t)
	for _, r := range ah.Reasons {
		if r.Kind == apiv1.HealthReasonKind_HEALTH_REASON_KIND_DOUBLED_POSITIONS {
			state := apiv1.HealthState_HEALTH_STATE_DEGRADED
			if f.acct.Disabled() {
				state = apiv1.HealthState_HEALTH_STATE_DISABLED // the owner's choice still shows
			}
			assert.Equal(t, state, ah.State)
			require.Len(t, r.Doubled, 1)
			assert.Equal(t, r.Doubled[0].Message, r.Message)
			return r.Doubled[0]
		}
	}
	return nil
}

func byHand(d *apiv1.DoubledPosition) (hand, source []string) {
	for _, h := range d.GetHoldings() {
		if h.EnteredByHand {
			hand = append(hand, h.HoldingId)
		} else {
			source = append(source, h.HoldingId)
		}
	}
	return hand, source
}

func (f *turnedAccount) remove(t *testing.T, id string) {
	t.Helper()
	require.NoError(t, f.ps.DeleteHolding(context.Background(), id))
}

// TestDoubledPositionsAreNamedUntilDeleted: positions entered by hand that a
// sync left beside the source's balance are named by the sync and by health,
// with what to do, and the warning goes when they are deleted.
func TestDoubledPositionsAreNamedUntilDeleted(t *testing.T) {
	for typeName, typ := range syncedTypes {
		for name, tc := range map[string]struct {
			marks []entity.Liquidity
			left  []int // the rows entered by hand that the sync does not take over
		}{
			"liquid and locked":   {[]entity.Liquidity{entity.LiquidityLiquid, entity.LiquidityLocked}, []int{0, 1}},
			"unmarked and locked": {[]entity.Liquidity{entity.LiquidityUnknown, entity.LiquidityLocked}, []int{1}},
		} {
			t.Run(typeName+"/"+name, func(t *testing.T) {
				f := newTurnedAccount(t, typ, tc.marks...)
				assert.Nil(t, f.doubled(t), "no source has reported the asset yet")

				answer := f.syncUSDC(t, entity.LiquidityUnknown)

				var want []string
				for _, i := range tc.left {
					want = append(want, f.rows[i].ID)
				}
				require.Len(t, answer.DoubledPositions, 1)
				assert.Empty(t, answer.Errors, "the sync did its work")
				got := answer.DoubledPositions[0]
				hand, source := byHand(got)
				assert.ElementsMatch(t, want, hand)
				assert.Len(t, source, 1)
				assert.Equal(t, f.acct.ID, got.AccountId)
				assert.Equal(t, f.usdc.ID, got.AssetId)
				assert.Equal(t, f.usdc.Symbol, got.Symbol)
				assert.Contains(t, got.Message, f.usdc.Symbol)
				assert.Contains(t, got.Message, "elete")
				for _, id := range want {
					assert.Contains(t, got.Message, id)
				}
				assert.True(t, proto.Equal(got, f.doubled(t)), "health says the same")
				assert.Len(t, f.syncUSDC(t, entity.LiquidityUnknown).DoubledPositions, 1, "the next sync repeats it")

				for i, id := range want {
					hand, _ := byHand(f.doubled(t))
					assert.Len(t, hand, len(want)-i)
					f.remove(t, id)
				}
				assert.Nil(t, f.doubled(t))
				assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, f.health(t).State)
				assert.Empty(t, f.syncUSDC(t, entity.LiquidityUnknown).DoubledPositions)
			})
		}
	}
}

// TestDoubledPositions_WhatIsInDoubt: which rows of a synced account raise the
// warning, whoever left them.
func TestDoubledPositions_WhatIsInDoubt(t *testing.T) {
	type row struct {
		chain    string
		mark     entity.Liquidity
		raw      int64
		synced   bool
		excluded bool
	}
	hand := row{mark: entity.LiquidityLiquid, raw: 1_000_000}
	for name, tc := range map[string]struct {
		rows []row
		want bool
	}{
		"left by a version that did not take marked rows over": {[]row{hand, {chain: "eth", mark: entity.LiquidityLiquid, raw: 1_500_000, synced: true}}, true},
		"the source reports none of it any more":               {[]row{hand, {chain: "eth", mark: entity.LiquidityLiquid, synced: true}}, true},
		"the source splits the balance itself": {[]row{
			{mark: entity.LiquidityLiquid, raw: 1, synced: true}, {mark: entity.LiquidityLocked, raw: 2, synced: true}}, false},
		"both on one network":              {[]row{{chain: "eth", raw: 1}, {chain: "eth", raw: 2, synced: true}}, true},
		"two networks":                     {[]row{{chain: "eth", raw: 1, synced: true}, {chain: "base", raw: 2, synced: true}}, false},
		"by hand alone":                    {[]row{hand, {mark: entity.LiquidityLocked, raw: 2}}, false},
		"by hand on a network of its own":  {[]row{{chain: "base", raw: 1}, {chain: "eth", raw: 2, synced: true}}, false},
		"the row by hand is out of sums":   {[]row{{raw: 1, excluded: true}, {chain: "eth", raw: 2, synced: true}}, false},
		"the source's row is out of sums":  {[]row{hand, {chain: "eth", raw: 2, synced: true, excluded: true}}, false},
		"the row by hand is empty already": {[]row{{}, {chain: "eth", raw: 2, synced: true}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTurnedAccount(t, entity.AccountTypeWallet)
			for _, r := range tc.rows {
				if r.synced && !r.excluded {
					f.syncedHoldingOn(t, f.acct.ID, r.chain, f.usdc, r.mark, r.raw)
					continue
				}
				h := entity.Holding{AssetID: f.usdc.ID, AccountID: f.acct.ID, PortfolioID: f.acct.PortfolioID,
					Amount: decimal.NewFromInt(r.raw), Decimals: 6, Chain: r.chain, Liquidity: r.mark}
				state := entitytest.HoldingState{Source: entity.SourceManual}
				if r.synced {
					state.Source = entity.SourceSync
				}
				if r.excluded {
					state.Excluded, state.ExcludedSource = true, entity.ExcludedByUser
				}
				_, err := f.ps.CreateHolding(context.Background(), entitytest.Holding(h, state))
				require.NoError(t, err)
			}

			got := f.doubled(t)

			assert.Equal(t, tc.want, got != nil, "%v", got)
			if tc.want {
				assert.Len(t, got.GetHoldings(), len(tc.rows))
			}
		})
	}
}

// usdcTotal is the owner's total in USDC itself, so it needs no price.
func (f *turnedAccount) usdcTotal(t *testing.T) string {
	t.Helper()
	h := portfolio.NewHandler(f.ps, slog.New(slog.DiscardHandler)).WithMarketDataClient(f.md)
	resp, err := h.CalculatePortfolioValue(middleware.ContextWithUser(context.Background(), f.user),
		connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{QuoteAssetId: f.usdc.ID}))
	require.NoError(t, err)
	return resp.Msg.TotalValueAmount
}

// update changes the account itself: its type, or whether it is disabled.
func (f *turnedAccount) update(t *testing.T, fields ...string) {
	t.Helper()
	acct, err := f.ps.UpdateAccount(context.Background(), f.acct, fields)
	require.NoError(t, err)
	f.acct = acct
}

// TestDoubledPositions_AccountNoLongerSynced: turning the account back to
// manual, or disabling it, leaves the doubled rows in the total, so the warning
// stays too.
func TestDoubledPositions_AccountNoLongerSynced(t *testing.T) {
	for name, stop := range map[string]func(*testing.T, *turnedAccount){
		"manual again": func(t *testing.T, f *turnedAccount) {
			f.acct.Type, f.acct.Capabilities = entity.AccountTypeManual, nil
			f.update(t, "type", "capabilities")
		},
		"disabled": func(t *testing.T, f *turnedAccount) {
			at := time.Now()
			f.acct.DisabledAt = &at
			f.update(t, "disabled")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLiquid, entity.LiquidityLocked)
			f.syncUSDC(t, entity.LiquidityUnknown)
			require.Equal(t, "350", f.usdcTotal(t))

			stop(t, f)

			assert.Equal(t, "350", f.usdcTotal(t), "1.5 the source reported and two rows of 1 by hand")
			hand, source := byHand(f.doubled(t))
			assert.Len(t, hand, 2)
			assert.Len(t, source, 1)
			for _, r := range f.health(t).Reasons {
				assert.NotEqual(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNCONFIRMED_POSITIONS, r.Kind, "nothing confirms them now")
			}
			for _, row := range f.rows {
				f.remove(t, row.ID)
			}
			assert.Nil(t, f.doubled(t))
			assert.Equal(t, "150", f.usdcTotal(t))
		})
	}
}

// TestDoubledPositions_ManualAccount: on a manual account the owner's word is the
// only one, so neither rows entered by hand nor one beside a row a past sync
// emptied are in doubt.
func TestDoubledPositions_ManualAccount(t *testing.T) {
	f := newTurnedAccount(t, entity.AccountTypeManual, entity.LiquidityLiquid, entity.LiquidityLocked)
	assert.Nil(t, f.doubled(t))

	f.syncedHoldingOn(t, f.acct.ID, "eth", f.usdc, entity.LiquidityUnknown, 0)
	assert.Nil(t, f.doubled(t))
}

// TestDoubledPositions_EmptiedSourceRow: the source has none of the coin left,
// and the words say that rather than speak of a balance it reports.
func TestDoubledPositions_EmptiedSourceRow(t *testing.T) {
	f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLocked)
	f.syncedHoldingOn(t, f.acct.ID, "eth", f.usdc, entity.LiquidityUnknown, 0)

	got := f.doubled(t)

	require.NotNil(t, got)
	assert.Contains(t, got.Message, "no longer reports")
	assert.NotContains(t, got.Message, "more than once")
	assert.Contains(t, got.Message, f.rows[0].ID)
}

// TestDoubledPositions_ByPortfolio: two rows double a sum only when one sum has
// both: a portfolio's own, or the owner's when both portfolios count in it.
func TestDoubledPositions_ByPortfolio(t *testing.T) {
	for name, tc := range map[string]struct {
		handAside, accountAside, want bool
	}{
		"the row by hand counts nowhere": {true, false, false},
		"the whole account does":         {true, true, true},
		"both count":                     {false, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLiquid, entity.LiquidityLocked)
			aside, err := f.ps.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.user.ID, Name: "aside", ExcludedFromTotals: true})
			require.NoError(t, err)
			if tc.accountAside {
				f.acct.PortfolioID = aside.ID
				f.update(t, "portfolio_id")
			} else if tc.handAside {
				for _, row := range f.rows {
					row.PortfolioID = aside.ID
					_, err := f.ps.UpdateHolding(ctx, row, []string{"portfolio_id"})
					require.NoError(t, err)
				}
			}

			answer := f.syncUSDC(t, entity.LiquidityUnknown)

			assert.Equal(t, tc.want, len(answer.DoubledPositions) == 1, "%v", answer.DoubledPositions)
			assert.Equal(t, tc.want, f.doubled(t) != nil)
		})
	}
}

// TestDoubledPositions_CurrentVerdict: what the catalogue says of the asset now
// decides whether its rows are in the sums, not the flag an earlier sync stored.
func TestDoubledPositions_CurrentVerdict(t *testing.T) {
	ctx := context.Background()
	verdict := func(t *testing.T, f *turnedAccount, v string) {
		t.Helper()
		wrote, err := NewMarketDataStore(testDB.Pool).SetAssetVerdict(ctx, f.usdc.ID, v, nil, nil, "user:admin-1")
		require.NoError(t, err)
		require.True(t, wrote)
	}
	t.Run("quarantined now, no flag stored", func(t *testing.T) {
		f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLiquid, entity.LiquidityLocked)
		verdict(t, f, "scam")
		assert.Empty(t, f.syncUSDC(t, entity.LiquidityUnknown).DoubledPositions)
		assert.Nil(t, f.doubled(t))
	})
	t.Run("flag stored, cleared now", func(t *testing.T) {
		f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLiquid, entity.LiquidityLocked)
		for _, row := range f.rows {
			row.SetExcluded(true, entity.ExcludedByQuarantine)
			_, err := f.ps.UpdateHolding(ctx, row, []string{"excluded", "excluded_source"})
			require.NoError(t, err)
		}
		verdict(t, f, "legit")
		assert.Len(t, f.syncUSDC(t, entity.LiquidityUnknown).DoubledPositions, 1)
		assert.NotNil(t, f.doubled(t))
	})
}

// countingMD counts the reads of one asset at a time.
type countingMD struct {
	*refMD
	gets int
}

func (m *countingMD) GetAsset(ctx context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	m.gets++
	return m.refMD.GetAsset(ctx, req)
}

// TestDoubledPositions_OneCatalogueRead: the names come with the verdicts, not
// by a request per asset.
func TestDoubledPositions_OneCatalogueRead(t *testing.T) {
	f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLiquid)
	for _, asset := range []*entity.Asset{f.usdc, f.mkr} {
		f.syncedHoldingOn(t, f.acct.ID, "eth", asset, entity.LiquidityLiquid, 2)
	}
	_, err := f.ps.CreateHolding(context.Background(), entitytest.Holding(entity.Holding{
		AssetID: f.mkr.ID, AccountID: f.acct.ID, Amount: decimal.NewFromInt(1), Decimals: 6,
	}, entitytest.HoldingState{Source: entity.SourceManual}))
	require.NoError(t, err)
	md := &countingMD{refMD: f.md}

	resp, err := portfolio.NewHandler(f.ps, slog.New(slog.DiscardHandler)).WithMarketDataClient(md).
		GetAccountHealth(middleware.ContextWithUser(context.Background(), f.user),
			connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: &f.acct.ID}))

	require.NoError(t, err)
	var symbols []string
	for _, r := range resp.Msg.Accounts[0].Reasons {
		for _, d := range r.Doubled {
			symbols = append(symbols, d.Symbol)
		}
	}
	assert.ElementsMatch(t, []string{f.usdc.Symbol, f.mkr.Symbol}, symbols)
	assert.Zero(t, md.gets)
}

// TestDoubledPositions_RemarkedSyncedRow pins a known limit: a sync wrote the
// row, an import marked it anew while the account was manual, and a partial sync
// put the source's state beside it. Both count, and the rows alone do not show
// it. Health still says the old one is unconfirmed.
func TestDoubledPositions_RemarkedSyncedRow(t *testing.T) {
	f := newTurnedAccount(t, entity.AccountTypeWallet, entity.LiquidityLiquid)
	f.syncUSDC(t, entity.LiquidityLiquid)
	row := f.holdingsOf(t, f.acct.ID)[0]
	row.Liquidity = entity.LiquidityLocked
	_, err := f.ps.UpdateHolding(context.Background(), row, []string{"liquidity"})
	require.NoError(t, err)

	f.account = f.acct
	f.sync(t, &liquidSyncer{err: errors.New("unscoped provider hiccup"), balances: []entity.WalletBalance{{
		Symbol: "USDC", Amount: "1500000", Decimals: 6, ContractAddress: liqUSDC, Chain: "eth", Liquidity: entity.LiquidityLiquid}}})

	require.Equal(t, "300", f.usdcTotal(t))
	assert.Nil(t, f.doubled(t))
	var kinds []apiv1.HealthReasonKind
	for _, r := range f.health(t).Reasons {
		kinds = append(kinds, r.Kind)
	}
	assert.Contains(t, kinds, apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNCONFIRMED_POSITIONS)
}
