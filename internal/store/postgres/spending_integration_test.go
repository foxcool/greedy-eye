//go:build integration

package postgres

import (
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/burn"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	settingsservice "github.com/foxcool/greedy-eye/internal/service/settings"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// spendingFixture is the expense fixture with a display currency, prices and a
// settings service, over the six complete months before now.
type spendingFixture struct {
	*expenseFixture
	settings *settingsservice.Handler
	assets   *MarketDataStore
	usd      *entity.Asset
	months   []time.Time
}

func newSpendingFixture(t *testing.T) *spendingFixture {
	t.Helper()
	base := newExpenseFixture(t)
	f := &spendingFixture{
		expenseFixture: base,
		settings:       settingsservice.NewHandler(NewSettingsStore(testDB.Pool), slog.New(slog.DiscardHandler)),
		assets:         NewMarketDataStore(testDB.Pool),
	}
	f.handler = base.handler.WithSettingsClient(f.settings)
	usd, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: "SPDUSD", Name: "Spending USD", Type: entity.AssetTypeForex})
	require.NoError(t, err)
	f.usd = usd
	now := time.Now().UTC()
	current := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	for i := 6; i > 0; i-- {
		f.months = append(f.months, current.AddDate(0, -i, 0))
	}
	return f
}

// price records what one unit of the asset is worth on a date.
func (f *spendingFixture) price(t *testing.T, assetID, source, unit string, at time.Time) {
	t.Helper()
	_, err := f.assets.CreatePrice(f.ctx, &entity.StoredPrice{
		SourceID: source, AssetID: assetID, BaseAssetID: f.usd.ID, Interval: "latest",
		Decimals: 8, Last: decimal.RequireFromString(unit).Shift(8), Timestamp: at,
	})
	require.NoError(t, err)
}

// pricedMonths prices USDT at one dollar on the tenth of every month.
func (f *spendingFixture) pricedMonths(t *testing.T) {
	t.Helper()
	for _, m := range f.months {
		f.price(t, f.usdt.ID, "test", "1", m.AddDate(0, 0, 9))
	}
}

// spend writes an outflow of whole units of USDT; an empty kind leaves it
// unclassified.
func (f *spendingFixture) spend(t *testing.T, accountID, counterparty, units string, at time.Time, kind entity.ExpenseKind, categoryID string) *entity.LedgerEvent {
	t.Helper()
	e, err := f.store.CreateLedgerEvent(f.ctx, &entity.LedgerEvent{
		AccountID: accountID, Kind: entity.LedgerKindTransferOut, ExecutedAt: at,
		Source: entity.LedgerSyncSource("alchemy"), Counterparty: counterparty,
		ExpenseKind: kind, CategoryID: categoryID, Raw: []byte(`{"note":"raw-marker"}`),
		Legs: []entity.LedgerLeg{{
			AssetID: f.usdt.ID, Direction: entity.LedgerOut, Role: entity.LedgerRolePrincipal,
			Amount: decimal.RequireFromString(units).Shift(6), Decimals: 6, Chain: "bsc",
		}},
	})
	require.NoError(t, err)
	return e
}

// read moves the account's cursor on a chain to where its history is read.
func (f *spendingFixture) read(t *testing.T, a *entity.Account, chain string, coveredUntil time.Time, mutate ...func(*entity.LedgerCursor)) {
	t.Helper()
	c := &entity.LedgerCursor{
		AccountID: a.ID, Chain: chain, Source: entity.LedgerSyncSource("alchemy"), NextBlock: 100,
		Addresses: []string{a.Data["address"]}, CoveredUntil: coveredUntil, CheckedAt: time.Now(), AdvancedAt: time.Now(),
	}
	for _, m := range mutate {
		m(c)
	}
	require.NoError(t, f.store.SaveLedgerCursor(f.ctx, c))
}

// history is six months of 1000 a month spent on food from hot, read in full,
// after an event that opened the ledger.
func (f *spendingFixture) history(t *testing.T) {
	t.Helper()
	f.pricedMonths(t)
	f.spend(t, f.hot.ID, "0xshop", "5", f.months[0].AddDate(0, -1, 0), entity.ExpenseSpend, f.food)
	for _, m := range f.months {
		f.spend(t, f.hot.ID, "0xshop", "1000", m.AddDate(0, 0, 9), entity.ExpenseSpend, f.food)
	}
	f.read(t, f.hot, "bsc", time.Now())
}

func (f *spendingFixture) report(t *testing.T, u *entity.User, from, to time.Time, includeExcluded *bool) *apiv1.GetSpendingReportResponse {
	t.Helper()
	resp, err := f.handler.GetSpendingReport(middleware.ContextWithUser(f.ctx, u), connect.NewRequest(&apiv1.GetSpendingReportRequest{
		From: timestamppb.New(from), To: timestamppb.New(to), QuoteAssetId: &f.usd.ID, IncludeExcludedPortfolios: includeExcluded,
	}))
	require.NoError(t, err)
	return resp.Msg
}

func (f *spendingFixture) burn(t *testing.T, u *entity.User, includeExcluded *bool) *apiv1.GetBurnResponse {
	t.Helper()
	resp, err := f.handler.GetBurn(middleware.ContextWithUser(f.ctx, u), connect.NewRequest(&apiv1.GetBurnRequest{
		QuoteAssetId: &f.usd.ID, IncludeExcludedPortfolios: includeExcluded,
	}))
	require.NoError(t, err)
	return resp.Msg
}

func (f *spendingFixture) setBurn(t *testing.T, value string) {
	t.Helper()
	_, err := f.settings.SetSetting(f.owner(), connect.NewRequest(&apiv1.SetSettingRequest{Key: burn.SettingKey, Value: value}))
	require.NoError(t, err)
}

// otherUser is a second person on the instance, an administrator.
func (f *spendingFixture) otherUser(t *testing.T) *entity.User {
	t.Helper()
	other := createTestUser(t, NewUserStore(testDB.Pool))
	other.Roles = []string{"admin"}
	return other
}

// TestGetSpendingReport_MonthByCategory: a month's outflows from the store come
// out as one row per category and one unclassified row, valued at the price on
// their date, with a transfer between the owner's wallets in none of them, an
// unpriced outflow named, and nothing of the source payload in the answer.
func TestGetSpendingReport_MonthByCategory(t *testing.T) {
	f := newSpendingFixture(t)
	month := f.months[5]
	f.price(t, f.usdt.ID, "test", "0.99", month.AddDate(0, 0, 2))
	f.price(t, f.usdt.ID, "test", "1.01", month.AddDate(0, 0, 14))
	visa, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.user.ID, ParentID: f.othercc, Name: "Visa"})
	require.NoError(t, err)

	f.spend(t, f.hot.ID, "0xshop", "100", month.AddDate(0, 0, 2), entity.ExpenseSpend, f.food)
	f.spend(t, f.hot.ID, "0xshop", "200", month.AddDate(0, 0, 14), entity.ExpenseOneOff, visa.ID)
	f.spend(t, f.hot.ID, "0xotc", "500", month.AddDate(0, 0, 14), "", "")
	f.spend(t, f.hot.ID, "0xcold", "7000", month.AddDate(0, 0, 14), "", "") // the owner's own wallet
	f.spend(t, f.hot.ID, "0xshop", "7000", month.AddDate(0, 0, 14), entity.ExpenseDuplicate, "")
	f.spend(t, f.hot.ID, "0xotc", "40", month.AddDate(0, 0, 22), "", "") // eight days from any price
	f.incomeEvent(t, month.AddDate(0, 0, 14))
	f.spend(t, f.hot.ID, "0xshop", "9000", month.AddDate(0, 1, 0), entity.ExpenseSpend, f.food) // the next month

	got := f.report(t, f.user, month, month.AddDate(0, 1, 0), nil)
	require.Len(t, got.Rows, 3)
	byName := map[string]*apiv1.SpendingReportRow{}
	for _, r := range got.Rows {
		assert.True(t, month.Equal(r.Month.AsTime()))
		byName[r.CategoryName] = r
	}
	assert.Equal(t, "9900", byName["Food"].Value, "at the price of its own date")
	assert.Equal(t, "20200", byName["Visa"].Value)
	assert.Equal(t, "20200", byName["Visa"].OneOffValue)
	assert.Equal(t, f.othercc, byName["Visa"].ParentCategoryId)
	last := got.Rows[2]
	assert.True(t, last.Unclassified)
	assert.Empty(t, last.CategoryId)
	assert.Equal(t, "50500", last.Value)
	assert.Equal(t, int32(2), last.Events)
	assert.Equal(t, int32(1), last.UnvaluedEvents)

	assert.Equal(t, "80600", got.Value, "the unclassified row is in the sum")
	assert.Equal(t, "50500", got.UnclassifiedValue)
	assert.Equal(t, "20200", got.OneOffValue)
	assert.Equal(t, uint32(2), got.ValueDecimals)
	require.Len(t, got.Unvalued, 1)
	assert.Equal(t, f.usdt.ID, got.Unvalued[0].AssetId)
	assert.Equal(t, int32(1), got.Unvalued[0].Events)
	assert.True(t, got.Unvalued[0].PriceGap)

	encoded, err := protojson.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "raw-marker")
}

func TestGetSpendingReport_PeriodIsRequired(t *testing.T) {
	f := newSpendingFixture(t)
	from, to := timestamppb.New(f.months[0]), timestamppb.New(f.months[1])
	for name, req := range map[string]*apiv1.GetSpendingReportRequest{
		"no from":   {To: to},
		"no to":     {From: from},
		"backwards": {From: to, To: from},
		"empty":     {From: from, To: from},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.handler.GetSpendingReport(f.owner(), connect.NewRequest(req))
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		})
	}
}

// TestGetBurn_ObservedAndOverrideTogether: the observed average and the figure
// set by hand come back side by side with the one that applies named, and
// removing the override gives the observed one back.
func TestGetBurn_ObservedAndOverrideTogether(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t)
	f.spend(t, f.hot.ID, "0xotc", "3000", f.months[3].AddDate(0, 0, 10), "", "")
	f.spend(t, f.hot.ID, "0xlandlord", "9000", f.months[4].AddDate(0, 0, 10), entity.ExpenseOneOff, f.othercc)

	observed := f.burn(t, f.user, nil)
	assert.Equal(t, apiv1.BurnSource_BURN_SOURCE_OBSERVED, observed.Source)
	assert.Equal(t, "150000", observed.GetMonthlyValue(), "(6 x 1000 + 3000) / 6, the one-off apart")
	assert.Equal(t, "150000", observed.GetObservedMonthlyValue())
	assert.Equal(t, "50000", observed.GetObservedUnclassifiedValue())
	assert.Equal(t, "0.3333", observed.GetObservedUnclassifiedShare())
	assert.Equal(t, int32(6), observed.CoveredMonths)
	assert.Nil(t, observed.ManualMonthlyValue)
	require.Len(t, observed.Months, 6)
	assert.Equal(t, "900000", observed.Months[4].OneOffValue)

	f.price(t, f.usdt.ID, "test", "0.5", time.Now().Add(-time.Hour))
	f.setBurn(t, `{"monthly_amount":"5000","currency":"`+f.usdt.ID+`"}`)
	both := f.burn(t, f.user, nil)
	assert.Equal(t, apiv1.BurnSource_BURN_SOURCE_MANUAL, both.Source)
	assert.Equal(t, "250000", both.GetMonthlyValue(), "valued at today's rate")
	assert.Equal(t, "250000", both.GetManualMonthlyValue())
	assert.Equal(t, "5000", both.ManualAmount)
	assert.Equal(t, "150000", both.GetObservedMonthlyValue(), "the observed one stays visible")

	f.setBurn(t, `{}`)
	assert.Equal(t, apiv1.BurnSource_BURN_SOURCE_OBSERVED, f.burn(t, f.user, nil).Source)
}

// TestGetBurn_OverrideThatCannotApply: a figure set by hand that has no value
// today, or cannot be read, is never replaced by the observed one in silence.
func TestGetBurn_OverrideThatCannotApply(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t)

	unrated, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: "SPDTHB", Name: "Spending THB", Type: entity.AssetTypeForex})
	require.NoError(t, err)
	for name, tc := range map[string]struct{ currency, reason string }{
		"no rate":          {unrated.ID, "no current rate"},
		"unknown currency": {"NOSUCH", "not in the catalogue"},
	} {
		t.Run(name, func(t *testing.T) {
			f.setBurn(t, `{"monthly_amount":"90000","currency":"`+tc.currency+`"}`)
			got := f.burn(t, f.user, nil)
			assert.Equal(t, apiv1.BurnSource_BURN_SOURCE_UNKNOWN, got.Source)
			assert.Nil(t, got.MonthlyValue)
			assert.Contains(t, got.ManualUnknownReason, tc.reason)
			assert.Equal(t, "90000", got.ManualAmount)
			assert.Equal(t, "100000", got.GetObservedMonthlyValue())
		})
	}

	t.Run("a stored value that cannot be read", func(t *testing.T) {
		_, err := NewSettingsStore(testDB.Pool).SetUserSetting(f.ctx, &entity.UserSetting{
			UserID: f.user.ID, Key: burn.SettingKey, Value: `{"monthly_amount":"a lot"}`,
		})
		require.NoError(t, err)
		_, err = f.handler.GetBurn(f.owner(), connect.NewRequest(&apiv1.GetBurnRequest{QuoteAssetId: &f.usd.ID}))
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	})
}

// TestGetBurn_Coverage: which months count is read off the cursors, and a
// reader that stopped takes months away until there is no burn left.
func TestGetBurn_Coverage(t *testing.T) {
	covered := func(got *apiv1.GetBurnResponse) []bool {
		var out []bool
		for _, m := range got.Months {
			out = append(out, m.Covered)
		}
		return out
	}

	t.Run("a month the reader did not finish is left out, not counted as zero", func(t *testing.T) {
		f := newSpendingFixture(t)
		f.history(t)
		f.read(t, f.hot, "eth", f.months[4]) // read through the fourth month
		got := f.burn(t, f.user, nil)
		assert.Equal(t, []bool{true, true, true, true, false, false}, covered(got))
		assert.Equal(t, "100000", got.GetObservedMonthlyValue())
		require.Len(t, got.Months[4].Gaps, 1)
		assert.Contains(t, got.Months[4].Gaps[0], "hot on eth: read only up to")
	})

	t.Run("two covered months give no burn and a reason", func(t *testing.T) {
		f := newSpendingFixture(t)
		f.history(t)
		f.read(t, f.hot, "bsc", f.months[2])
		got := f.burn(t, f.user, nil)
		assert.Equal(t, int32(2), got.CoveredMonths)
		assert.Equal(t, apiv1.BurnSource_BURN_SOURCE_UNKNOWN, got.Source)
		assert.Nil(t, got.MonthlyValue)
		assert.Nil(t, got.ObservedMonthlyValue)
		assert.Contains(t, got.ObservedUnknownReason, "only 2 of the last 6")
	})

	t.Run("when the read ran proves nothing", func(t *testing.T) {
		f := newSpendingFixture(t)
		f.history(t)
		f.read(t, f.hot, "bsc", time.Time{}) // advanced_at is now, covered_until unknown
		assert.Zero(t, f.burn(t, f.user, nil).CoveredMonths)
	})

	t.Run("an address added since has had nothing read", func(t *testing.T) {
		f := newSpendingFixture(t)
		f.history(t)
		f.read(t, f.hot, "bsc", time.Now(), func(c *entity.LedgerCursor) { c.Addresses = []string{"0xformer"} })
		assert.Zero(t, f.burn(t, f.user, nil).CoveredMonths)
	})

	t.Run("months before the ledger's first event do not count", func(t *testing.T) {
		f := newSpendingFixture(t)
		f.pricedMonths(t)
		f.spend(t, f.hot.ID, "0xshop", "1000", f.months[2].AddDate(0, 0, 9), entity.ExpenseSpend, f.food)
		f.read(t, f.hot, "bsc", time.Now())
		assert.Equal(t, []bool{false, false, false, true, true, true}, covered(f.burn(t, f.user, nil)))
	})

	t.Run("a chain the source reads in part is covered with a warning", func(t *testing.T) {
		f := newSpendingFixture(t)
		f.history(t)
		f.read(t, f.hot, "optimism", time.Now(), func(c *entity.LedgerCursor) { c.Incomplete = "internal transfers are not indexed" })
		got := f.burn(t, f.user, nil)
		assert.Equal(t, int32(6), got.CoveredMonths)
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "hot on optimism: internal transfers are not indexed")
	})

	t.Run("what nothing reads is named and holds no month back", func(t *testing.T) {
		f := newSpendingFixture(t)
		f.history(t)
		_, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.user.ID, Name: "exchange", Type: entity.AccountTypeExchange})
		require.NoError(t, err)
		f.read(t, f.cold, "bsc", f.months[0])
		_, err = testDB.Pool.Exec(f.ctx, "UPDATE accounts SET disabled_at = NOW() WHERE id = $1", f.cold.ID)
		require.NoError(t, err)
		got := f.burn(t, f.user, nil)
		assert.Equal(t, int32(6), got.CoveredMonths)
		reasons := map[string]string{}
		for _, u := range got.Unread {
			reasons[u.AccountName] = u.Reason
		}
		assert.Len(t, reasons, 2, "the manual account is recorded by hand and is not unread: %v", reasons)
		assert.Contains(t, reasons["cold"], "disabled")
		assert.Contains(t, reasons["exchange"], "not read")
	})
}

// TestSpending_ExcludedPortfolio: an account of a portfolio excluded from totals
// is counted only when asked for, in the report and the burn alike, and the
// answer says which it was. A transfer into it is an own transfer either way.
func TestSpending_ExcludedPortfolio(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t)
	aside, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: "aside", ExcludedFromTotals: true})
	require.NoError(t, err)
	_, err = testDB.Pool.Exec(f.ctx, "UPDATE accounts SET portfolio_id = $1 WHERE id = $2", aside.ID, f.cold.ID)
	require.NoError(t, err)
	f.read(t, f.cold, "bsc", time.Now())
	at := f.months[5].AddDate(0, 0, 9)
	f.spend(t, f.cold.ID, "0xshop", "600", at, entity.ExpenseSpend, f.food)
	f.spend(t, f.hot.ID, "0xcold", "50000", at, "", "")
	f.spend(t, f.cold.ID, "0xhot", "50000", at, "", "")

	for name, tc := range map[string]struct {
		include      *bool
		want         bool
		report, burn string
	}{
		"left out by default": {nil, false, "100000", "100000"},
		"left out":            {boolp(false), false, "100000", "100000"},
		"counted when asked":  {boolp(true), true, "160000", "110000"},
	} {
		t.Run(name, func(t *testing.T) {
			report := f.report(t, f.user, f.months[5], f.months[5].AddDate(0, 1, 0), tc.include)
			assert.Equal(t, tc.report, report.Value)
			assert.Equal(t, tc.want, report.IncludesExcludedPortfolios)
			got := f.burn(t, f.user, tc.include)
			assert.Equal(t, tc.burn, got.GetMonthlyValue())
			assert.Equal(t, tc.want, got.IncludesExcludedPortfolios)
		})
	}

	t.Run("its history holds a month back only when it is counted", func(t *testing.T) {
		f.read(t, f.cold, "bsc", f.months[5])
		assert.Equal(t, int32(6), f.burn(t, f.user, nil).CoveredMonths)
		assert.Equal(t, int32(5), f.burn(t, f.user, boolp(true)).CoveredMonths)
	})
}

// TestSpending_OwnerOnly: another user, an administrator at that, sees none of
// the owner's spending, override or accounts, and nobody without a user does.
func TestSpending_OwnerOnly(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t)
	f.setBurn(t, `{"monthly_amount":"5000","currency":"`+f.usd.ID+`"}`)
	other := f.otherUser(t)

	report := f.report(t, other, f.months[0], time.Now(), boolp(true))
	assert.Empty(t, report.Rows)
	assert.Equal(t, "0", report.Value)
	assert.Empty(t, report.Unvalued)

	got := f.burn(t, other, boolp(true))
	assert.Equal(t, apiv1.BurnSource_BURN_SOURCE_UNKNOWN, got.Source)
	assert.Empty(t, got.ManualAmount)
	assert.Empty(t, got.Unread)
	assert.Zero(t, got.CoveredMonths)

	_, err := f.handler.GetSpendingReport(f.ctx, connect.NewRequest(&apiv1.GetSpendingReportRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = f.handler.GetBurn(f.ctx, connect.NewRequest(&apiv1.GetBurnRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}
