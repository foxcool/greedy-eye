//go:build integration

package postgres

import (
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
)

// runwayFixture is six covered months of 1000 a month from hot, in portfolio
// main; cold, in portfolio aside, which is excluded from totals and whose
// transfers nothing has read; and ledger, a manual account outside both.
type runwayFixture struct {
	*spendingFixture
	analytics   *analytics.Handler
	main, aside *entity.Portfolio
	ghost       *entity.Asset
}

func newRunwayFixture(t *testing.T) *runwayFixture {
	t.Helper()
	base := newSpendingFixture(t)
	base.history(t)
	log := slog.New(slog.DiscardHandler)
	f := &runwayFixture{
		spendingFixture: base,
		analytics: analytics.NewHandler(base.handler, log).
			WithMarketDataClient(marketdata.NewHandler(base.assets, log)).WithSettingsClient(base.settings),
	}
	into := func(name string, excluded bool, a *entity.Account) *entity.Portfolio {
		p, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: name, ExcludedFromTotals: excluded})
		require.NoError(t, err)
		_, err = testDB.Pool.Exec(f.ctx, "UPDATE accounts SET portfolio_id = $1 WHERE id = $2", p.ID, a.ID)
		require.NoError(t, err)
		return p
	}
	f.main, f.aside = into("main", false, f.hot), into("aside", true, f.cold)

	_, tether, counterfeit, quarantined := f.stablecoins(t)
	ether := createTestAsset(t, f.assets, "Runway ETH")
	f.ghost = createTestAsset(t, f.assets, "Runway ghost")
	now := time.Now()
	for _, a := range []*entity.Asset{tether, counterfeit, quarantined} {
		f.price(t, a.ID, "test", "1", now)
	}
	f.price(t, ether.ID, "test", "2000", now)

	f.hold(t, f.hot, tether, "12000", entity.LiquidityLiquid)
	f.hold(t, f.hot, counterfeit, "500", entity.LiquidityLiquid)
	f.hold(t, f.hot, quarantined, "900000", entity.LiquidityLiquid)
	f.hold(t, f.hot, f.ghost, "7", entity.LiquidityLiquid)
	f.hold(t, f.hot, ether, "1", entity.LiquidityStaked)
	f.hold(t, f.cold, tether, "6000", entity.LiquidityLiquid)
	f.hold(t, f.manual, tether, "100", entity.LiquidityUnknown)

	for _, m := range f.months[:4] {
		f.earn(t, f.hot, "300", m.AddDate(0, 0, 9))
	}
	f.earn(t, f.cold, "1200", f.months[0].AddDate(0, 0, 9))
	return f
}

// hold writes whole units of the asset as a sync would.
func (f *runwayFixture) hold(t *testing.T, a *entity.Account, asset *entity.Asset, units string, state entity.Liquidity) {
	t.Helper()
	_, err := f.store.CreateHolding(f.ctx, entitytest.Holding(entity.Holding{
		AssetID: asset.ID, AccountID: a.ID, Amount: decimal.RequireFromString(units).Shift(6), Decimals: 6, Liquidity: state,
	}, entitytest.HoldingState{Source: entity.SourceSync}))
	require.NoError(t, err)
}

// earn records interest of whole units of USDT.
func (f *runwayFixture) earn(t *testing.T, a *entity.Account, units string, at time.Time) {
	t.Helper()
	f.income(t, a, f.usdt, entity.LedgerIn, units, at)
}

// income records interest paid (in) or tax withheld from it (out) in whole units
// of the asset.
func (f *runwayFixture) income(t *testing.T, a *entity.Account, asset *entity.Asset, dir entity.LedgerDirection, units string, at time.Time) {
	t.Helper()
	_, err := f.store.CreateLedgerEvent(f.ctx, &entity.LedgerEvent{
		AccountID: a.ID, Kind: entity.LedgerKindIncome, IncomeKind: entity.IncomeInterest, ExecutedAt: at,
		Source: entity.LedgerSyncSource("test"),
		Legs: []entity.LedgerLeg{{
			AssetID: asset.ID, Direction: dir, Role: entity.LedgerRoleIncome,
			Amount: decimal.RequireFromString(units).Shift(6), Decimals: 6,
		}},
	})
	require.NoError(t, err)
}

func (f *runwayFixture) runway(t *testing.T, u *entity.User, includeExcluded *bool) *apiv1.GetRunwayResponse {
	t.Helper()
	resp, err := f.analytics.GetRunway(middleware.ContextWithUser(f.ctx, u), connect.NewRequest(&apiv1.GetRunwayRequest{
		QuoteAssetId: &f.usd.ID, IncludeExcludedPortfolios: includeExcluded,
	}))
	require.NoError(t, err)
	return resp.Msg
}

// TestGetRunway_LeavesExcludedPortfoliosOut: a portfolio excluded from totals is
// in none of the terms, an unpriced holding is named and in no sum, and the
// total is the one the portfolio itself reports plus what lies outside any.
func TestGetRunway_LeavesExcludedPortfoliosOut(t *testing.T) {
	f := newRunwayFixture(t)
	got := f.runway(t, f.user, nil)

	assert.Equal(t, "1250000", got.LiquidValue)
	assert.Equal(t, "1200000", got.LiquidStableValue, "the counterfeit is liquid and not stable")
	assert.Equal(t, "0.9600", got.GetLiquidStableShare())
	assert.Equal(t, "200000", got.LockedValue)
	assert.Equal(t, "10000", got.UnflaggedValue, "held outside any portfolio, by hand")
	assert.Equal(t, "120000", got.IncomeNetValue)
	assert.Equal(t, "10000", got.MonthlyIncomeValue)
	assert.Equal(t, apiv1.BurnSource_BURN_SOURCE_OBSERVED, got.Burn.GetSource())
	assert.Equal(t, "100000", got.Burn.GetMonthlyValue())
	assert.Equal(t, "13.8", got.Months.GetMonths(), "12500 / (1000 - 100)")
	assert.Equal(t, "12.5", got.MonthsWithoutIncome.GetMonths())
	assert.Equal(t, "12.0", got.StableMonths.GetMonths())
	assert.False(t, got.IncludesExcludedPortfolios)

	assert.Equal(t, uint32(1), got.ExcludedCount)
	assert.Equal(t, "90000000", got.ExcludedValue)
	require.Len(t, got.Coverage.GetUnpriced(), 1)
	assert.Equal(t, f.ghost.ID, got.Coverage.Unpriced[0].AssetId)
	assert.NotNil(t, got.Coverage.PricesAsOf)
	assert.NotNil(t, got.Coverage.AmountsAsOf)
	assert.Empty(t, got.Burn.GetUnread())
	assert.Len(t, got.Notes, 1)

	value, err := f.handler.CalculatePortfolioValue(f.owner(), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: f.main.ID, QuoteAssetId: f.usd.ID,
	}))
	require.NoError(t, err)
	assert.Equal(t, "1450000", value.Msg.TotalValueAmount)
	assert.Equal(t, "1460000", got.TotalValue)
}

// TestGetRunway_IncludesExcludedPortfolios: asked for, the portfolio is in every
// term, and the footer says its spending is in none of them.
func TestGetRunway_IncludesExcludedPortfolios(t *testing.T) {
	f := newRunwayFixture(t)
	got := f.runway(t, f.user, boolp(true))
	assert.True(t, got.IncludesExcludedPortfolios)
	assert.True(t, got.Burn.GetIncludesExcludedPortfolios())
	assert.Equal(t, "1850000", got.LiquidValue)
	assert.Equal(t, "240000", got.IncomeNetValue)
	assert.Equal(t, "23.1", got.Months.GetMonths(), "18500 / (1000 - 200)")
	require.Len(t, got.Burn.GetUnread(), 1)
	assert.Equal(t, "cold", got.Burn.Unread[0].AccountName)
	assert.True(t, got.Burn.Unread[0].InExcludedPortfolio)
	require.Len(t, got.Notes, 2)
	assert.Contains(t, got.Notes[1], "cold")

	t.Run("a history that is read is not missing", func(t *testing.T) {
		f.read(t, f.cold, "bsc", time.Now())
		got := f.runway(t, f.user, boolp(true))
		assert.Empty(t, got.Burn.GetUnread())
		assert.Len(t, got.Notes, 1)
	})
}

// TestGetRunway_UnpricedWithholding: what has no price can be a withheld tax, and
// here more was withheld than paid, so the stated income is above the real one.
// The note counts the events and does not call the income understated.
func TestGetRunway_UnpricedWithholding(t *testing.T) {
	f := newRunwayFixture(t)
	before := f.runway(t, f.user, nil)
	f.income(t, f.hot, f.ghost, entity.LedgerIn, "50", f.months[1].AddDate(0, 0, 9))
	f.income(t, f.hot, f.ghost, entity.LedgerOut, "80", f.months[2].AddDate(0, 0, 9))

	got := f.runway(t, f.user, nil)
	assert.Equal(t, before.IncomeNetValue, got.IncomeNetValue, "neither event is in the income")
	assert.Equal(t, int32(2), got.UnvaluedIncomeEvents)
	require.Len(t, got.Notes, 2)
	assert.Contains(t, got.Notes[1], "2 income event(s) have no price")
	assert.Contains(t, got.Notes[1], "may be too low or too high")
	assert.NotContains(t, got.Notes[1], "understated")
}

// TestGetRunway_WhichBurn: the figure set by hand applies and both are given;
// with neither there is no number and the terms are still there.
func TestGetRunway_WhichBurn(t *testing.T) {
	f := newRunwayFixture(t)
	f.setBurn(t, `{"monthly_amount":"2500","currency":"`+f.usd.ID+`"}`)
	got := f.runway(t, f.user, nil)
	assert.Equal(t, apiv1.BurnSource_BURN_SOURCE_MANUAL, got.Burn.GetSource())
	assert.Equal(t, "250000", got.Burn.GetManualMonthlyValue())
	assert.Equal(t, "100000", got.Burn.GetObservedMonthlyValue())
	assert.Equal(t, "5.0", got.MonthsWithoutIncome.GetMonths(), "12500 / 2500")

	f.setBurn(t, `{}`)
	f.read(t, f.hot, "bsc", f.months[2]) // two covered months are too few
	got = f.runway(t, f.user, nil)
	for _, m := range []*apiv1.RunwayMonths{got.Months, got.MonthsWithoutIncome, got.StableMonths} {
		assert.Equal(t, apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN, m.GetStatus())
		assert.Nil(t, m.Months)
	}
	assert.NotEmpty(t, got.Burn.GetObservedUnknownReason())
	assert.Equal(t, "1250000", got.LiquidValue)
	assert.Equal(t, "200000", got.LockedValue)
	assert.Equal(t, "10000", got.MonthlyIncomeValue)
}

// TestGetRunway_OwnerOnly: another user, an administrator at that, gets an
// answer about their own nothing.
func TestGetRunway_OwnerOnly(t *testing.T) {
	f := newRunwayFixture(t)
	got := f.runway(t, f.otherUser(t), boolp(true))
	for name, value := range map[string]string{
		"total": got.TotalValue, "liquid": got.LiquidValue, "income": got.IncomeNetValue, "excluded": got.ExcludedValue,
	} {
		assert.Equal(t, "0", value, name)
	}
	assert.Empty(t, got.Burn.GetUnread())
	assert.Empty(t, got.Notes)
	assert.Equal(t, apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN, got.Months.GetStatus())
}

// TestGetBurn_ManualAccountOfAnIncludedPortfolio: its money is counted because
// the caller asked, so an empty ledger on it is named; one spend recorded by hand
// is a history, and in a portfolio inside totals it is never named.
func TestGetBurn_ManualAccountOfAnIncludedPortfolio(t *testing.T) {
	f := newRunwayFixture(t)
	f.read(t, f.cold, "bsc", time.Now())
	assert.Empty(t, f.burn(t, f.user, boolp(true)).Unread, "outside any portfolio")

	_, err := testDB.Pool.Exec(f.ctx, "UPDATE accounts SET portfolio_id = $1 WHERE id = $2", f.aside.ID, f.manual.ID)
	require.NoError(t, err)
	assert.Empty(t, f.burn(t, f.user, nil).Unread, "not asked for")
	unread := f.burn(t, f.user, boolp(true)).Unread
	require.Len(t, unread, 1)
	assert.Equal(t, f.manual.ID, unread[0].AccountId)
	assert.True(t, unread[0].InExcludedPortfolio)

	f.spend(t, f.manual.ID, "", "5", f.months[0], entity.ExpenseSpend, f.food)
	assert.Empty(t, f.burn(t, f.user, boolp(true)).Unread)
}
