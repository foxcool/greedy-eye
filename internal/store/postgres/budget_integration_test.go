//go:build integration

package postgres

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

func (f *sharedFixture) setBudget(u *entity.User, portfolioID, monthly, currency string) (*apiv1.Portfolio, error) {
	resp, err := f.handler.SetBudget(f.as(u), connect.NewRequest(&apiv1.SetBudgetRequest{PortfolioId: portfolioID, MonthlyAmount: monthly, Currency: currency}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// budgetOf is the budget on main as u reads it, alone and in the list.
func (f *sharedFixture) budgetOf(t *testing.T, u *entity.User) (amount, currencyID string) {
	t.Helper()
	one, err := f.handler.GetPortfolio(f.as(u), connect.NewRequest(&apiv1.GetPortfolioRequest{Id: f.main.ID}))
	require.NoError(t, err)
	list, err := f.handler.ListPortfolios(f.as(u), connect.NewRequest(&apiv1.ListPortfoliosRequest{SharedWithMe: u.ID != f.user.ID}))
	require.NoError(t, err)
	for _, p := range list.Msg.Portfolios {
		if p.Id == f.main.ID {
			assert.Equal(t, one.Msg.BudgetAmount, p.BudgetAmount)
			assert.Equal(t, one.Msg.BudgetCurrencyAssetId, p.BudgetCurrencyAssetId)
		}
	}
	return one.Msg.BudgetAmount, one.Msg.BudgetCurrencyAssetId
}

// The owner and an editor set the budget, a viewer reads it, and nobody else may
// do either. An administrator's role reads it and sets none.
func TestSetBudget_WhoMay(t *testing.T) {
	f := newSharedFixture(t)
	amount, currency := f.budgetOf(t, f.partner)
	assert.Empty(t, amount+currency)

	_, err := testDB.Pool.Exec(f.ctx, `UPDATE portfolios SET data = '{"note": "mine"}' WHERE id = $1`, f.main.ID)
	require.NoError(t, err)
	set, err := f.setBudget(f.user, f.main.ID, "2500.50", f.usd.Symbol)
	require.NoError(t, err)
	assert.NotEmpty(t, set.Data)
	assert.Equal(t, "2500.5", set.BudgetAmount)
	assert.Equal(t, f.usd.ID, set.BudgetCurrencyAssetId, "a symbol is stored as the asset")
	_, err = f.setBudget(f.partner, f.main.ID, "1", f.usd.ID)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a viewer")
	for _, u := range []*entity.User{f.user, f.partner} {
		amount, currency = f.budgetOf(t, u)
		assert.Equal(t, "2500.5 "+f.usd.ID, amount+" "+currency)
	}

	f.gives(t, entity.AccessEdit)
	set, err = f.setBudget(f.partner, f.main.ID, "3000", f.usdt.ID)
	require.NoError(t, err)
	assert.Empty(t, set.Data, "answered as a guest")
	amount, currency = f.budgetOf(t, f.user)
	assert.Equal(t, "3000 "+f.usdt.ID, amount+" "+currency)

	f.shares(t, false)
	admin := *f.partner
	admin.Roles = []string{"admin"}
	for name, u := range map[string]*entity.User{"after access ended": f.partner, "an administrator": &admin} {
		_, err = f.setBudget(u, f.main.ID, "1", f.usd.ID)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), name)
	}
	amount, _ = f.budgetOf(t, &admin)
	assert.Equal(t, "3000", amount)

	_, err = f.handler.SetBudget(f.owner(), connect.NewRequest(&apiv1.SetBudgetRequest{PortfolioId: f.main.ID, Remove: true}))
	require.NoError(t, err)
	amount, currency = f.budgetOf(t, f.user)
	assert.Empty(t, amount+currency)
}

func TestSetBudget_Refusals(t *testing.T) {
	f := newSharedFixture(t)
	for name, req := range map[string]*apiv1.SetBudgetRequest{
		"zero":                  {MonthlyAmount: "0", Currency: f.usd.ID},
		"negative":              {MonthlyAmount: "-1", Currency: f.usd.ID},
		"an exponent":           {MonthlyAmount: "1e3", Currency: f.usd.ID},
		"no currency":           {MonthlyAmount: "10"},
		"no amount":             {Currency: f.usd.ID},
		"nothing":               {},
		"removed with a figure": {Remove: true, MonthlyAmount: "10", Currency: f.usd.ID},
	} {
		req.PortfolioId = f.main.ID
		_, err := f.handler.SetBudget(f.owner(), connect.NewRequest(req))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
	}
	_, err := f.setBudget(f.user, f.main.ID, "10", "NOSUCH")
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	amount, _ := f.budgetOf(t, f.user)
	assert.Empty(t, amount)
}

// An ordinary edit neither changes nor wipes a budget, whether the client that
// makes it knows of budgets or not, and says what it is.
func TestUpdatePortfolio_LeavesTheBudget(t *testing.T) {
	f := newSharedFixture(t)
	_, err := f.setBudget(f.user, f.main.ID, "2500", f.usd.ID)
	require.NoError(t, err)
	all := []string{"name", "description", "data", "excluded_from_totals"}
	for name, sent := range map[string]*apiv1.Portfolio{
		"an old client":        {Id: f.main.ID, Name: "renamed", Data: map[string]*anypb.Any{}},
		"one that sends other": {Id: f.main.ID, Name: "again", BudgetAmount: "1", BudgetCurrencyAssetId: f.usdt.ID},
	} {
		got, err := f.handler.UpdatePortfolio(f.owner(), connect.NewRequest(&apiv1.UpdatePortfolioRequest{Portfolio: sent, UpdateMask: &fieldmaskpb.FieldMask{Paths: all}}))
		require.NoError(t, err, name)
		assert.Equal(t, sent.Name, got.Msg.Name, name)
		assert.Equal(t, "2500", got.Msg.BudgetAmount, name)
		amount, currency := f.budgetOf(t, f.user)
		assert.Equal(t, "2500 "+f.usd.ID, amount+" "+currency, name)
	}
	_, err = f.handler.UpdatePortfolio(f.owner(), connect.NewRequest(&apiv1.UpdatePortfolioRequest{
		Portfolio: &apiv1.Portfolio{Id: f.main.ID, BudgetAmount: "1"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"budget_amount"}}}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	made, err := f.handler.CreatePortfolio(f.owner(), connect.NewRequest(&apiv1.CreatePortfolioRequest{
		Portfolio: &apiv1.Portfolio{Name: "new", BudgetAmount: "1", BudgetCurrencyAssetId: f.usd.ID}}))
	require.NoError(t, err)
	assert.Empty(t, made.Msg.BudgetAmount)
}

// What was spent of a budget is the spending report of the portfolio over the
// month: the same for the owner and a guest, with one-offs and what nobody has
// classified apart, and with why it may be short.
func TestSpendingReport_OfTheMonthOfABudget(t *testing.T) {
	f := newSharedFixture(t)
	now := time.Now().UTC()
	f.price(t, f.usdt.ID, "test", "1", now)
	f.spend(t, f.hot.ID, "0xshop", "100", now, entity.ExpenseSpend, f.food)
	f.spend(t, f.hot.ID, "0xsomebody", "40", now, "", "")
	f.spend(t, f.hot.ID, "0xlandlord", "70", now, entity.ExpenseOneOff, f.food)
	f.spend(t, f.hot.ID, "0xcold", "300", now, "", "")  // to the owner's own
	f.spend(t, f.cold.ID, "0xshop", "500", now, "", "") // from another portfolio
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	report := func(u *entity.User) *apiv1.GetSpendingReportResponse {
		t.Helper()
		resp, err := f.handler.GetSpendingReport(f.as(u), connect.NewRequest(&apiv1.GetSpendingReportRequest{
			PortfolioId: &f.main.ID, QuoteAssetId: &f.usd.ID, From: timestamppb.New(month), To: timestamppb.New(month.AddDate(0, 1, 0))}))
		require.NoError(t, err)
		return resp.Msg
	}
	owner, guest := report(f.user), report(f.partner)
	assert.Equal(t, "21000", owner.Value)
	assert.Equal(t, "7000", owner.OneOffValue)
	assert.Equal(t, "4000", owner.UnclassifiedValue)
	assert.Empty(t, owner.Gaps)
	assert.Empty(t, owner.Unread)
	requireEqual(t, owner, guest, "report")

	_, err := testDB.Pool.Exec(f.ctx, "UPDATE ledger_cursors SET covered_until = $1 WHERE account_id = $2", now.AddDate(0, 0, -3), f.hot.ID)
	require.NoError(t, err)
	owner, guest = report(f.user), report(f.partner)
	assert.Equal(t, owner.Value, guest.Value)
	require.Len(t, owner.Gaps, 1)
	assert.Contains(t, owner.Gaps[0], "read only up to")
	require.Len(t, guest.Gaps, 1)
	assert.Contains(t, guest.Gaps[0], "may be missing")
	assert.NotContains(t, guest.Gaps[0], "read")

	broker, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.user.ID, Name: "broker", Type: entity.AccountTypeBroker, PortfolioID: f.main.ID})
	require.NoError(t, err)
	for _, r := range []*apiv1.GetSpendingReportResponse{report(f.user), report(f.partner)} {
		require.Len(t, r.Unread, 1, "an account nobody reads is named beside the sums")
		assert.Equal(t, broker.ID, r.Unread[0].AccountId)
	}
}

// The runway within the budgets counts a budget for its portfolio and what is
// spent for the others. What is not known in full is said in a note; there is no
// number only when nothing says how much a month is spent.
func TestRunway_WithinBudgets(t *testing.T) {
	f := newSharedFixture(t)
	within := func(u *entity.User) *apiv1.RunwayWithinBudgets {
		t.Helper()
		return f.figures(t, u).WithinBudgets
	}
	assert.Nil(t, within(f.user), "no budgets: it would repeat the first")

	_, err := f.setBudget(f.user, f.main.ID, "500", f.usd.ID)
	require.NoError(t, err)
	runway := f.figures(t, f.user)
	assert.Equal(t, "50000", runway.WithinBudgets.GetMonthlyValue(), "not the 1000 that is spent there")
	assert.Equal(t, "0", runway.WithinBudgets.GetUnbudgetedValue())
	assert.Equal(t, "31.2", runway.WithinBudgets.Months.GetMonths(), "12500 / (500 - 100)")
	assert.Equal(t, "13.8", runway.Months.GetMonths(), "the length by what is spent stays")
	assert.Empty(t, runway.WithinBudgets.Notes)

	// Another portfolio without a budget: not read, then read, then spent from.
	f.marks(t, f.user, f.aside.ID, nil, new(true))
	got := within(f.user)
	assert.Equal(t, "50000", got.GetMonthlyValue(), "nothing was seen spent there")
	require.Len(t, got.Notes, 1)
	assert.Contains(t, got.Notes[0], "may cost more")
	f.read(t, f.cold, "bsc", time.Now())
	got = within(f.user)
	assert.Equal(t, "50000", got.GetMonthlyValue())
	assert.Empty(t, got.Notes, "read, and nothing was spent")
	f.spend(t, f.cold.ID, "0xshop", "1", f.months[0].AddDate(0, 0, -9), "", "")
	f.spend(t, f.cold.ID, "0xshop", "1200", f.months[2].AddDate(0, 0, 9), "", "")
	got = within(f.user)
	assert.Equal(t, "20000", got.GetUnbudgetedValue(), "1200 over six months")
	assert.Equal(t, "70000", got.GetMonthlyValue())
	f.read(t, f.cold, "bsc", f.months[1])
	got = within(f.user)
	assert.Nil(t, got.MonthlyValue)
	assert.Equal(t, apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN, got.Months.Status)
	assert.Contains(t, got.Notes[0], "is not known: only 1 of the last 6")

	// A budget there takes the place of what is not known, once it has a rate.
	_, err = f.setBudget(f.user, f.aside.ID, "100", f.usd.ID)
	require.NoError(t, err)
	assert.Equal(t, "60000", within(f.user).GetMonthlyValue())
	f.read(t, f.cold, "bsc", time.Now())
	unrated, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: "BGTTHB", Name: "Budget THB", Type: entity.AssetTypeForex})
	require.NoError(t, err)
	_, err = f.setBudget(f.user, f.aside.ID, "100", unrated.ID)
	require.NoError(t, err)
	got = within(f.user)
	assert.Equal(t, "70000", got.GetMonthlyValue(), "by what is spent there")
	require.Len(t, got.Notes, 1)
	assert.Contains(t, got.Notes[0], "the budget of aside has no current rate")
	f.price(t, unrated.ID, "test", "0.5", time.Now())
	assert.Equal(t, "55000", within(f.user).GetMonthlyValue())
}

// A budget in dollars is worth, in another display currency, that much at the
// dollar's rate, though only the inverse of it is stored.
func TestRunway_BudgetInDollarsShownInAnotherCurrency(t *testing.T) {
	f := newSharedFixture(t)
	set, err := f.setBudget(f.user, f.main.ID, "10", "USD")
	require.NoError(t, err)
	require.NotEqual(t, f.usd.ID, set.BudgetCurrencyAssetId, "the display currency of the fixture is another one")
	_, err = f.assets.CreatePrice(f.ctx, &entity.StoredPrice{
		SourceID: "cbr", AssetID: f.usd.ID, BaseAssetID: set.BudgetCurrencyAssetId, Interval: "latest",
		Decimals: 4, Last: decimal.NewFromInt(125), Timestamp: time.Now(),
	})
	require.NoError(t, err)
	got := f.figures(t, f.user).WithinBudgets
	assert.Equal(t, "80000", got.GetMonthlyValue(), "10 over 0.0125")
	assert.Empty(t, got.Notes)
}

// The second figure is there whenever the first is. The ledger began with the whole
// set, so what is left without the budgets is not unknown for being young, or for
// having no wallet.
func TestRunway_WithinBudgetsWheneverTheFirst(t *testing.T) {
	check := func(t *testing.T, f *sharedFixture, include *bool, first, second string) {
		t.Helper()
		got := f.runway(t, f.user, include)
		assert.Equal(t, first, got.Burn.GetMonthlyValue())
		assert.Equal(t, second, got.WithinBudgets.GetMonthlyValue())
		assert.Empty(t, got.WithinBudgets.Notes)
	}
	start := func(t *testing.T) *sharedFixture {
		f := newSharedFixture(t)
		_, err := f.setBudget(f.user, f.main.ID, "500", f.usd.ID)
		require.NoError(t, err)
		return f
	}
	t.Run("a manual account with its spending recorded", func(t *testing.T) {
		f := start(t)
		for _, m := range f.months {
			f.spend(t, f.manual.ID, "0xshop", "60", m.AddDate(0, 0, 9), "", "")
		}
		check(t, f, nil, "106000", "56000")
	})
	t.Run("a wallet first spent from two months ago", func(t *testing.T) {
		f := start(t)
		f.marks(t, f.user, f.aside.ID, nil, new(true))
		f.read(t, f.cold, "bsc", time.Now())
		for _, m := range f.months[4:] {
			f.spend(t, f.cold.ID, "0xshop", "60", m.AddDate(0, 0, 9), "", "")
		}
		check(t, f, nil, "102000", "52000")
	})
	t.Run("portfolios excluded from totals", func(t *testing.T) {
		f := start(t)
		f.read(t, f.cold, "bsc", time.Now())
		for _, m := range f.months {
			f.spend(t, f.cold.ID, "0xshop", "60", m.AddDate(0, 0, 9), "", "")
		}
		check(t, f, nil, "100000", "50000")
		check(t, f, new(true), "106000", "56000")
	})
}

// Two people who count the same portfolios read the same second length, with the
// same notes. What the owner alone is told of, an account of theirs elsewhere that
// cannot be read, takes nothing from it; nor does one a budget stands for.
func TestRunway_WithinBudgetsIsOneForAll(t *testing.T) {
	f := newSharedFixture(t)
	f.marks(t, f.partner, f.main.ID, nil, new(true))
	_, err := f.setBudget(f.user, f.main.ID, "500", f.usd.ID)
	require.NoError(t, err)
	same := func(name string) {
		t.Helper()
		owner, guest := f.figures(t, f.user).WithinBudgets, f.figures(t, f.partner).WithinBudgets
		assert.Equal(t, "50000", owner.GetMonthlyValue(), name)
		assert.Empty(t, owner.Notes, name)
		assert.Equal(t, owner.GetMonthlyValue(), guest.GetMonthlyValue(), name)
		assert.Equal(t, owner.Notes, guest.Notes, name)
	}
	same("everything is read")
	breaks := func(a *entity.Account) {
		t.Helper()
		_, err := testDB.Pool.Exec(f.ctx, `UPDATE accounts SET data = '{"address": 1}' WHERE id = $1`, a.ID)
		require.NoError(t, err)
	}
	breaks(f.cold)
	same("an account in a portfolio that is not counted")
	assert.Len(t, f.runway(t, f.user, nil).Burn.Unread, 1, "and its owner is told of it")
	f.read(t, f.hot, "bsc", f.months[2])
	same("a wallet read to a while ago in the portfolio with the budget")
	breaks(f.hot)
	same("an account in the portfolio with the budget")
	f.marks(t, f.user, f.aside.ID, nil, new(true))
	require.Len(t, f.figures(t, f.user).WithinBudgets.Notes, 1, "one that is counted, and no budget stands for it")
}

// Whether anything regular was spent is told by the rule the average goes by: a
// one-off spend is none, with a price near its date or without.
func TestGetBurn_RegularSpendingSeen(t *testing.T) {
	f := newSharedFixture(t)
	f.read(t, f.cold, "bsc", f.months[1])
	seen := func() bool {
		t.Helper()
		resp, err := f.handler.GetBurn(f.owner(), connect.NewRequest(&apiv1.GetBurnRequest{QuoteAssetId: &f.usd.ID, PortfolioId: &f.aside.ID}))
		require.NoError(t, err)
		assert.Nil(t, resp.Msg.MonthlyValue)
		return resp.Msg.RegularSpendingSeen
	}
	assert.False(t, seen())
	unpriced := f.months[1].AddDate(0, 0, 20) // the coin has prices on the tenth
	f.spend(t, f.cold.ID, "0xlandlord", "900", unpriced, entity.ExpenseOneOff, f.food)
	f.spend(t, f.cold.ID, "0xlandlord", "900", f.months[2].AddDate(0, 0, 9), entity.ExpenseOneOff, f.food)
	assert.False(t, seen(), "one-off spends")
	f.spend(t, f.cold.ID, "0xshop", "5", unpriced, "", "")
	assert.True(t, seen(), "a regular one, though it has no price")
}

// What a caller leaves out of the burn is out of it, and the rest is as it was.
func TestGetBurn_Except(t *testing.T) {
	f := newSharedFixture(t)
	f.spend(t, f.manual.ID, "0xshop", "60", f.months[1].AddDate(0, 0, 9), "", "")
	burn := func(req *apiv1.GetBurnRequest) (*apiv1.GetBurnResponse, error) {
		req.QuoteAssetId = &f.usd.ID
		resp, err := f.handler.GetBurn(f.owner(), connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	got, err := burn(&apiv1.GetBurnRequest{ExceptPortfolioIds: []string{f.main.ID, f.aside.ID, "nonsense"}})
	require.NoError(t, err)
	assert.Equal(t, "6000", got.Months[1].Value, "the account in no portfolio")
	assert.True(t, got.ReadInFull)
	all, err := burn(&apiv1.GetBurnRequest{})
	require.NoError(t, err)
	assert.Equal(t, "106000", all.Months[1].Value)
	_, err = burn(&apiv1.GetBurnRequest{PortfolioId: &f.main.ID, ExceptPortfolioIds: []string{f.aside.ID}})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}
