//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// inMonths is the day n months and some days from today, "YYYY-MM-DD".
func inMonths(n, days int) string {
	return time.Now().UTC().AddDate(0, n, days).Format(time.DateOnly)
}

func (f *spendingFixture) plan(t *testing.T, ctx context.Context, date, amount, currency, categoryID string) *apiv1.PlannedExpense {
	t.Helper()
	resp, err := f.handler.CreatePlannedExpense(ctx, connect.NewRequest(&apiv1.CreatePlannedExpenseRequest{
		Date: date, Amount: amount, CurrencyAssetId: currency, CategoryId: categoryID, Note: "a note",
	}))
	require.NoError(t, err)
	return resp.Msg
}

func (f *spendingFixture) plans(t *testing.T, ctx context.Context) []*apiv1.PlannedExpense {
	t.Helper()
	resp, err := f.handler.ListPlannedExpenses(ctx, connect.NewRequest(&apiv1.ListPlannedExpensesRequest{}))
	require.NoError(t, err)
	return resp.Msg.PlannedExpenses
}

func (f *spendingFixture) forecast(t *testing.T, ctx context.Context, months int32) *apiv1.GetExpenseForecastResponse {
	t.Helper()
	resp, err := f.handler.GetExpenseForecast(ctx, connect.NewRequest(&apiv1.GetExpenseForecastRequest{Months: months, QuoteAssetId: &f.usd.ID}))
	require.NoError(t, err)
	return resp.Msg
}

func forecastDates(rows []*apiv1.ForecastPlan) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.PlannedExpense.Date)
	}
	return out
}

// TestPlannedExpense_CRUD: a plan comes back as it was written, an update writes
// the masked fields and no other, and a deleted plan is gone.
func TestPlannedExpense_CRUD(t *testing.T) {
	f := newSpendingFixture(t)
	visa, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.user.ID, ParentID: f.othercc, Name: "Visa"})
	require.NoError(t, err)
	later := f.plan(t, f.owner(), "2031-05-06", "1500.50", f.usd.Symbol, visa.ID)
	sooner := f.plan(t, f.owner(), "2030-01-31", "7", f.usd.ID, f.food)

	assert.Equal(t, "2031-05-06", later.Date)
	assert.Equal(t, "1500.5", later.Amount)
	assert.Equal(t, f.usd.ID, later.CurrencyAssetId, "a symbol is resolved to the asset")
	assert.Equal(t, visa.ID, later.CategoryId)
	assert.Equal(t, "a note", later.Note)

	listed := f.plans(t, f.owner())
	require.Len(t, listed, 2)
	assert.Equal(t, sooner.Id, listed[0].Id, "by date, not by creation")

	updated, err := f.handler.UpdatePlannedExpense(f.owner(), connect.NewRequest(&apiv1.UpdatePlannedExpenseRequest{
		PlannedExpense: &apiv1.PlannedExpense{Id: later.Id, Date: "2031-06-01", Amount: "9", Note: "not named by the mask"},
		UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"date"}},
	}))
	require.NoError(t, err)
	got, err := f.handler.GetPlannedExpense(f.owner(), connect.NewRequest(&apiv1.GetPlannedExpenseRequest{Id: later.Id}))
	require.NoError(t, err)
	assert.Equal(t, "2031-06-01", got.Msg.Date)
	assert.Equal(t, updated.Msg.Date, got.Msg.Date)
	assert.Equal(t, "1500.5", got.Msg.Amount)
	assert.Equal(t, "a note", got.Msg.Note)

	all, err := f.handler.UpdatePlannedExpense(f.owner(), connect.NewRequest(&apiv1.UpdatePlannedExpenseRequest{
		PlannedExpense: &apiv1.PlannedExpense{Id: later.Id, Amount: "9", CurrencyAssetId: f.usd.Symbol, CategoryId: f.food, Note: "changed"},
		UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"amount", "currency_asset_id", "category_id", "note"}},
	}))
	require.NoError(t, err)
	assert.Equal(t, []string{"2031-06-01", "9", f.usd.ID, f.food, "changed"},
		[]string{all.Msg.Date, all.Msg.Amount, all.Msg.CurrencyAssetId, all.Msg.CategoryId, all.Msg.Note})

	_, err = f.handler.DeletePlannedExpense(f.owner(), connect.NewRequest(&apiv1.DeletePlannedExpenseRequest{Id: later.Id}))
	require.NoError(t, err)
	_, err = f.handler.GetPlannedExpense(f.owner(), connect.NewRequest(&apiv1.GetPlannedExpenseRequest{Id: later.Id}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Len(t, f.plans(t, f.owner()), 1)
}

// TestPlannedExpense_OwnerOnly: another user, an administrator at that, can
// neither read, list, change nor delete a plan, hears the same as for one that
// does not exist, and gets nothing of it in a forecast.
func TestPlannedExpense_OwnerOnly(t *testing.T) {
	f := newSpendingFixture(t)
	f.price(t, f.usdt.ID, "test", "1", time.Now())
	plan := f.plan(t, f.owner(), inMonths(1, 0), "500", f.usd.ID, f.food)
	overdue := f.plan(t, f.owner(), inMonths(-1, 0), "500", f.usd.ID, f.food)
	private, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.user.ID, Name: "Private"})
	require.NoError(t, err)
	other := middleware.ContextWithUser(f.ctx, f.otherUser(t))

	calls := map[string]func(ctx context.Context, id string) error{
		"get": func(ctx context.Context, id string) error {
			_, err := f.handler.GetPlannedExpense(ctx, connect.NewRequest(&apiv1.GetPlannedExpenseRequest{Id: id}))
			return err
		},
		"update": func(ctx context.Context, id string) error {
			_, err := f.handler.UpdatePlannedExpense(ctx, connect.NewRequest(&apiv1.UpdatePlannedExpenseRequest{
				PlannedExpense: &apiv1.PlannedExpense{Id: id, Amount: "1"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"amount"}},
			}))
			return err
		},
		"delete": func(ctx context.Context, id string) error {
			_, err := f.handler.DeletePlannedExpense(ctx, connect.NewRequest(&apiv1.DeletePlannedExpenseRequest{Id: id}))
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			missing := uuid.NewString()
			foreign, absent := call(other, plan.Id), call(other, missing)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(foreign))
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(absent))
			assert.Equal(t, "not_found: not found: planned expense "+plan.Id, foreign.Error())
			assert.Equal(t, "not_found: not found: planned expense "+missing, absent.Error())
			assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(call(f.ctx, plan.Id)))
		})
	}

	t.Run("create under the owner's category", func(t *testing.T) {
		_, err := f.handler.CreatePlannedExpense(other, connect.NewRequest(&apiv1.CreatePlannedExpenseRequest{
			Date: inMonths(1, 0), Amount: "1", CurrencyAssetId: f.usd.ID, CategoryId: private.ID,
		}))
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	})

	assert.Empty(t, f.plans(t, other))
	theirs := f.forecast(t, other, 6)
	assert.Equal(t, "0", theirs.PlannedValue)
	assert.Empty(t, theirs.Planned)
	assert.Empty(t, theirs.Unvalued)
	assert.Empty(t, theirs.Overdue)

	mine := f.plans(t, f.owner())
	require.Len(t, mine, 2, "nothing was deleted")
	assert.Equal(t, []string{overdue.Id, plan.Id}, []string{mine[0].Id, mine[1].Id})
	assert.Equal(t, "500", mine[1].Amount, "nothing was changed")
}

// TestGetExpenseForecast_Total: the figure GetBurn applies times N plus the
// plans of the horizon, each at today's rate, with what is in neither named.
func TestGetExpenseForecast_Total(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t) // 1000 a month
	thb, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: "FCTHB", Name: "Forecast THB", Type: entity.AssetTypeForex})
	require.NoError(t, err)
	unrated, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: "FCXOF", Name: "Forecast XOF", Type: entity.AssetTypeForex})
	require.NoError(t, err)
	f.price(t, thb.ID, "cbr", "0.03", time.Now().AddDate(0, 0, -1))
	f.price(t, unrated.ID, "cbr", "0.002", time.Now().AddDate(0, 0, -40)) // too old to be today's

	soon, far, past := inMonths(1, 0), inMonths(3, 0), inMonths(0, -3)
	f.plan(t, f.owner(), soon, "10000", thb.ID, f.food)
	f.plan(t, f.owner(), far, "1200", f.usd.ID, f.othercc)
	f.plan(t, f.owner(), past, "80", f.usd.ID, f.food)

	six := f.forecast(t, f.owner(), 6)
	assert.Equal(t, apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_COMPLETE, six.Status)
	assert.Empty(t, six.StatusReason)
	assert.Equal(t, "600000", six.GetBurnValue())
	assert.Equal(t, "150000", six.PlannedValue)
	assert.Equal(t, "750000", six.GetTotalValue())
	assert.Equal(t, []string{soon, far}, forecastDates(six.Planned))
	assert.Equal(t, "30000", six.Planned[0].GetValue())
	assert.Equal(t, "FCTHB", six.Planned[0].CurrencySymbol)
	assert.Equal(t, []string{past}, forecastDates(six.Overdue))
	assert.Equal(t, "8000", six.Overdue[0].GetValue())
	assert.Equal(t, "100000", six.Burn.GetMonthlyValue(), "the burn is GetBurn's")

	two := f.forecast(t, f.owner(), 2)
	assert.Equal(t, []string{soon}, forecastDates(two.Planned))
	assert.Equal(t, "230000", two.GetTotalValue())

	f.plan(t, f.owner(), soon, "70000", unrated.ID, f.food)
	short := f.forecast(t, f.owner(), 2)
	assert.Equal(t, apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_PLANS_UNVALUED, short.Status)
	require.Len(t, short.Unvalued, 1)
	assert.Equal(t, "FCXOF", short.Unvalued[0].CurrencySymbol)
	assert.Equal(t, "230000", short.GetTotalValue())

	f.setBurn(t, `{"monthly_amount":"2000","currency":"`+f.usd.ID+`"}`)
	assert.Equal(t, "430000", f.forecast(t, f.owner(), 2).GetTotalValue(), "a figure set by hand applies here too")

	f.setBurn(t, `{"monthly_amount":"2000","currency":"NOSUCH"}`)
	unknown := f.forecast(t, f.owner(), 2)
	assert.Equal(t, apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_BURN_UNKNOWN, unknown.Status)
	assert.Contains(t, unknown.StatusReason, "not in the catalogue")
	assert.Nil(t, unknown.TotalValue)
	assert.Nil(t, unknown.BurnValue)
	assert.Equal(t, "30000", unknown.PlannedValue)
	assert.Len(t, unknown.Unvalued, 1)
}

// TestGetExpenseForecast_StablecoinThroughItsPeg: a stablecoin quoted only in
// its peg currency is valued through it, and with no price of its own it is
// unvalued: today's rate is never assumed to be par.
func TestGetExpenseForecast_StablecoinThroughItsPeg(t *testing.T) {
	f := newSpendingFixture(t)
	usd, tether, _, _ := f.stablecoins(t)
	f.price(t, usd.ID, "cbr", "0.5", time.Now().Add(-time.Hour))
	f.plan(t, f.owner(), inMonths(1, 0), "100", tether.ID, f.food)
	assert.Len(t, f.forecast(t, f.owner(), 2).Unvalued, 1)

	mergePrice(t, f.assets, tether.ID, usd.ID, "test", time.Now().Add(-time.Hour)) // one dollar
	got := f.forecast(t, f.owner(), 2)
	assert.Empty(t, got.Unvalued)
	assert.Equal(t, "5000", got.PlannedValue)
}

// TestDeleteUser_TakesPlannedExpenses: a plan under a category of the user's own
// does not hold the user back.
func TestDeleteUser_TakesPlannedExpenses(t *testing.T) {
	f := newSpendingFixture(t)
	users := NewUserStore(testDB.Pool)
	leaving := createTestUser(t, users)
	own, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: leaving.ID, Name: "Own"})
	require.NoError(t, err)
	f.plan(t, middleware.ContextWithUser(f.ctx, leaving), inMonths(1, 0), "1", f.usd.ID, own.ID)
	require.NoError(t, users.DeleteUser(f.ctx, leaving.ID))
	assert.Zero(t, f.countRows(t, "planned_expenses"))
}
