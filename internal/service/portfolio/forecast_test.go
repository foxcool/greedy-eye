package portfolio

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

func planOn(date, currency, amount string) *entity.PlannedExpense {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		panic(err)
	}
	return &entity.PlannedExpense{ID: date, Date: day, CurrencyAssetID: currency, Amount: decimal.RequireFromString(amount)}
}

func planIDs(rows []forecastPlan) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.plan.ID)
	}
	return out
}

var forecastRates = pricedAssets(map[string]string{"usd": "1", "thb": "0.03"}).at

// TestBuildForecast_BurnTimesMonthsPlusPlanned: the total is burn x N plus the
// plans of the horizon at today's rate, so a plan three months ahead is in the
// six-month forecast and not in the two-month one.
func TestBuildForecast_BurnTimesMonthsPlusPlanned(t *testing.T) {
	now := time.Date(2026, 3, 10, 23, 30, 0, 0, time.UTC)
	plans := []*entity.PlannedExpense{
		planOn("2026-04-01", "thb", "10000"),
		planOn("2026-06-10", "usd", "1200.50"),
	}
	burn := decimal.RequireFromString("1000.25")

	six := buildForecast(plans, &burn, 6, now, forecastRates)
	assert.Equal(t, []string{"2026-04-01", "2026-06-10"}, planIDs(six.counted))
	assert.Equal(t, "6001.5", six.burn.String())
	assert.Equal(t, "1500.5", six.planned.String())
	assert.Equal(t, "7502", six.total.String())

	two := buildForecast(plans, &burn, 2, now, forecastRates)
	assert.Equal(t, []string{"2026-04-01"}, planIDs(two.counted))
	assert.Equal(t, "2300.5", two.total.String())
}

// TestBuildForecast_HorizonEdges: today is in, the same day N months later is
// not, and yesterday is overdue rather than counted.
func TestBuildForecast_HorizonEdges(t *testing.T) {
	burn := decimal.NewFromInt(1)
	got := buildForecast([]*entity.PlannedExpense{
		planOn("2026-03-09", "usd", "1"),
		planOn("2026-03-10", "usd", "10"),
		planOn("2026-05-09", "usd", "100"),
		planOn("2026-05-10", "usd", "1000"),
	}, &burn, 2, time.Date(2026, 3, 10, 23, 59, 59, 0, time.UTC), forecastRates)
	assert.Equal(t, []string{"2026-03-10", "2026-05-09"}, planIDs(got.counted))
	assert.Equal(t, []string{"2026-03-09"}, planIDs(got.overdue))
	assert.Equal(t, "110", got.planned.String())
}

func TestForecastHorizon(t *testing.T) {
	bangkok := time.FixedZone("+07", 7*60*60)
	for name, tc := range map[string]struct {
		now      time.Time
		months   int
		from, to string
	}{
		"across a year":        {time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC), 3, "2026-12-10", "2027-03-10"},
		"a day February lacks": {time.Date(2026, 1, 31, 5, 0, 0, 0, time.UTC), 1, "2026-01-31", "2026-03-01"},
		"the day is UTC's":     {time.Date(2026, 3, 11, 6, 0, 0, 0, bangkok), 1, "2026-03-10", "2026-04-10"},
	} {
		t.Run(name, func(t *testing.T) {
			from, to := forecastHorizon(tc.now, tc.months)
			assert.Equal(t, tc.from, from.Format(time.DateOnly))
			assert.Equal(t, tc.to, to.Format(time.DateOnly))
		})
	}
}

// TestBuildForecast_UnknownBurn: with no monthly figure there is no total, and
// the planned part is still there.
func TestBuildForecast_UnknownBurn(t *testing.T) {
	got := buildForecast([]*entity.PlannedExpense{planOn("2026-04-01", "usd", "50")}, nil, 6, utcDay(2026, 3, 10), forecastRates)
	assert.Nil(t, got.total)
	assert.Nil(t, got.burn)
	assert.Equal(t, "50", got.planned.String())

	out := forecastToProto(got, 6, &apiv1.GetBurnResponse{ManualUnknownReason: "no rate", ObservedUnknownReason: "no history"}, nil)
	assert.Equal(t, apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_BURN_UNKNOWN, out.Status)
	assert.Equal(t, "no rate", out.StatusReason, "the figure set by hand is why the observed one does not apply")
	assert.Nil(t, out.TotalValue)
	assert.Nil(t, out.BurnValue)
	assert.Equal(t, "5000", out.PlannedValue)
}

// TestBuildForecast_UnvaluedIsNamed: a plan with no rate is named and marks the
// total as short; an overdue one with no rate does not.
func TestBuildForecast_UnvaluedIsNamed(t *testing.T) {
	burn := decimal.NewFromInt(100)
	status := func(plans ...*entity.PlannedExpense) *apiv1.GetExpenseForecastResponse {
		return forecastToProto(buildForecast(plans, &burn, 1, utcDay(2026, 3, 10), forecastRates), 1, &apiv1.GetBurnResponse{},
			map[string]*apiv1.Asset{"xof": {Symbol: new("XOF")}})
	}
	short := status(planOn("2026-03-20", "usd", "5"), planOn("2026-03-21", "xof", "70000"))
	assert.Equal(t, apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_PLANS_UNVALUED, short.Status)
	assert.Equal(t, "10500", short.GetTotalValue())
	require.Len(t, short.Planned, 1)
	require.Len(t, short.Unvalued, 1)
	assert.Equal(t, "XOF", short.Unvalued[0].CurrencySymbol)
	assert.Equal(t, "70000", short.Unvalued[0].PlannedExpense.Amount)
	assert.Nil(t, short.Unvalued[0].Value)

	whole := status(planOn("2026-03-01", "xof", "70000"))
	assert.Equal(t, apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_COMPLETE, whole.Status)
	require.Len(t, whole.Overdue, 1)
	assert.Nil(t, whole.Overdue[0].Value)
}

// plannedHandler serves one currency "usd", one share "acme", the system
// category food and another user's category theirs.
func plannedHandler() (*Handler, *mockStore) {
	s, md := &mockStore{}, &mockMDClient{}
	asset := func(id string, kind apiv1.AssetType) {
		md.On("GetAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetAssetRequest]) bool { return r.Msg.Id == id })).
			Return(connect.NewResponse(&apiv1.Asset{Id: id, Type: kind}), nil)
	}
	asset("usd", apiv1.AssetType_ASSET_TYPE_FOREX)
	asset("acme", apiv1.AssetType_ASSET_TYPE_STOCK)
	md.On("GetAsset", mock.Anything, mock.Anything).Return(nil, connect.NewError(connect.CodeNotFound, store.ErrNotFound))
	s.On("GetExpenseCategory", mock.Anything, "food").Return(&entity.ExpenseCategory{ID: "food", Name: "Food"}, nil)
	s.On("GetExpenseCategory", mock.Anything, "theirs").Return(&entity.ExpenseCategory{ID: "theirs", UserID: "someone", Name: "X"}, nil)
	s.On("GetExpenseCategory", mock.Anything, "missing").Return(nil, store.ErrNotFound)
	return newHandler(s).WithMarketDataClient(md), s
}

func TestCreatePlannedExpense_Validation(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*apiv1.CreatePlannedExpenseRequest)
		want   connect.Code
	}{
		"no date":              {func(r *apiv1.CreatePlannedExpenseRequest) { r.Date = "" }, connect.CodeInvalidArgument},
		"a day that is not":    {func(r *apiv1.CreatePlannedExpenseRequest) { r.Date = "2026-02-30" }, connect.CodeInvalidArgument},
		"a time of day":        {func(r *apiv1.CreatePlannedExpenseRequest) { r.Date = "2026-02-03T10:00:00Z" }, connect.CodeInvalidArgument},
		"zero amount":          {func(r *apiv1.CreatePlannedExpenseRequest) { r.Amount = "0" }, connect.CodeInvalidArgument},
		"negative amount":      {func(r *apiv1.CreatePlannedExpenseRequest) { r.Amount = "-5" }, connect.CodeInvalidArgument},
		"an exponent amount":   {func(r *apiv1.CreatePlannedExpenseRequest) { r.Amount = "1e5" }, connect.CodeInvalidArgument},
		"no currency":          {func(r *apiv1.CreatePlannedExpenseRequest) { r.CurrencyAssetId = " " }, connect.CodeInvalidArgument},
		"a share":              {func(r *apiv1.CreatePlannedExpenseRequest) { r.CurrencyAssetId = "acme" }, connect.CodeInvalidArgument},
		"an unknown currency":  {func(r *apiv1.CreatePlannedExpenseRequest) { r.CurrencyAssetId = "nosuch" }, connect.CodeNotFound},
		"no category":          {func(r *apiv1.CreatePlannedExpenseRequest) { r.CategoryId = "" }, connect.CodeInvalidArgument},
		"a missing category":   {func(r *apiv1.CreatePlannedExpenseRequest) { r.CategoryId = "missing" }, connect.CodeNotFound},
		"another's category":   {func(r *apiv1.CreatePlannedExpenseRequest) { r.CategoryId = "theirs" }, connect.CodeNotFound},
		"a note over the edge": {func(r *apiv1.CreatePlannedExpenseRequest) { r.Note = strings.Repeat("я", maxOutflowTextLen+1) }, connect.CodeInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			h, s := plannedHandler()
			s.On("CreatePlannedExpense", mock.Anything, mock.Anything).Return(&entity.PlannedExpense{}, nil)
			req := &apiv1.CreatePlannedExpenseRequest{
				Date: "2026-02-03", Amount: "10", CurrencyAssetId: "usd", CategoryId: "food",
				Note: strings.Repeat("я", maxOutflowTextLen),
			}
			_, err := h.CreatePlannedExpense(ctxWithUser(testUserID), connect.NewRequest(req))
			require.NoError(t, err, "the request is good before the change")
			tc.mutate(req)
			_, err = h.CreatePlannedExpense(ctxWithUser(testUserID), connect.NewRequest(req))
			assert.Equal(t, tc.want, connect.CodeOf(err))
			s.AssertNumberOfCalls(t, "CreatePlannedExpense", 1)
		})
	}
}

// TestUpdatePlannedExpense_Mask: a mask is required, names known fields, and the
// fields it names are held to the rules of a create.
func TestUpdatePlannedExpense_Mask(t *testing.T) {
	for name, mask := range map[string]*fieldmaskpb.FieldMask{
		"absent":         nil,
		"unknown field":  {Paths: []string{"user_id"}},
		"a bad amount":   {Paths: []string{"note", "amount"}},
		"a bad category": {Paths: []string{"category_id"}},
	} {
		t.Run(name, func(t *testing.T) {
			h, s := plannedHandler()
			s.On("UpdatePlannedExpense", mock.Anything, mock.Anything, mock.Anything).Return(&entity.PlannedExpense{}, nil)
			_, err := h.UpdatePlannedExpense(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdatePlannedExpenseRequest{
				PlannedExpense: &apiv1.PlannedExpense{Id: "p", Amount: "-1"}, UpdateMask: mask,
			}))
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
			s.AssertNotCalled(t, "UpdatePlannedExpense", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestGetExpenseForecast_MonthsBounded(t *testing.T) {
	h, _ := plannedHandler()
	for _, months := range []int32{-1, 0, maxForecastMonths + 1} {
		_, err := h.GetExpenseForecast(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetExpenseForecastRequest{Months: months}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%d months", months)
	}
}
