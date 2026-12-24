package mcpserver

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"google.golang.org/protobuf/types/known/emptypb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// fakePlanned answers the planned expense RPCs from memory and records writes.
type fakePlanned struct {
	apiv1connect.PortfolioServiceClient
	plans         []*apiv1.PlannedExpense
	forecast      *apiv1.GetExpenseForecastResponse
	categoriesErr error

	created     []*apiv1.CreatePlannedExpenseRequest
	updated     []*apiv1.UpdatePlannedExpenseRequest
	deleted     []string
	forecastReq *apiv1.GetExpenseForecastRequest
}

func (f *fakePlanned) writes() int { return len(f.created) + len(f.updated) + len(f.deleted) }

func (f *fakePlanned) ListExpenseCategories(context.Context, *connect.Request[apiv1.ListExpenseCategoriesRequest]) (*connect.Response[apiv1.ListExpenseCategoriesResponse], error) {
	if f.categoriesErr != nil {
		return nil, f.categoriesErr
	}
	return connect.NewResponse(&apiv1.ListExpenseCategoriesResponse{Categories: testCategories()}), nil
}

func (f *fakePlanned) ListPlannedExpenses(context.Context, *connect.Request[apiv1.ListPlannedExpensesRequest]) (*connect.Response[apiv1.ListPlannedExpensesResponse], error) {
	return connect.NewResponse(&apiv1.ListPlannedExpensesResponse{PlannedExpenses: f.plans}), nil
}

func (f *fakePlanned) GetPlannedExpense(_ context.Context, r *connect.Request[apiv1.GetPlannedExpenseRequest]) (*connect.Response[apiv1.PlannedExpense], error) {
	for _, p := range f.plans {
		if p.GetId() == r.Msg.GetId() {
			return connect.NewResponse(p), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, errors.New("planned expense not found"))
}

func (f *fakePlanned) CreatePlannedExpense(_ context.Context, r *connect.Request[apiv1.CreatePlannedExpenseRequest]) (*connect.Response[apiv1.PlannedExpense], error) {
	f.created = append(f.created, r.Msg)
	return connect.NewResponse(plan("new", r.Msg.GetDate(), r.Msg.GetAmount(), "usd-id")), nil
}

func (f *fakePlanned) UpdatePlannedExpense(_ context.Context, r *connect.Request[apiv1.UpdatePlannedExpenseRequest]) (*connect.Response[apiv1.PlannedExpense], error) {
	f.updated = append(f.updated, r.Msg)
	return connect.NewResponse(plan(r.Msg.GetPlannedExpense().GetId(), "2026-08-01", "10", "usd-id")), nil
}

func (f *fakePlanned) DeletePlannedExpense(_ context.Context, r *connect.Request[apiv1.DeletePlannedExpenseRequest]) (*connect.Response[emptypb.Empty], error) {
	f.deleted = append(f.deleted, r.Msg.GetId())
	return connect.NewResponse(&emptypb.Empty{}), nil
}

func (f *fakePlanned) GetExpenseForecast(_ context.Context, r *connect.Request[apiv1.GetExpenseForecastRequest]) (*connect.Response[apiv1.GetExpenseForecastResponse], error) {
	f.forecastReq = r.Msg
	return connect.NewResponse(f.forecast), nil
}

// fakeMoney knows one currency and one coin, by ticker or id.
type fakeMoney struct {
	apiv1connect.MarketDataServiceClient
}

var testMoney = []*apiv1.Asset{
	{Id: "usd-id", Symbol: new("USD"), Name: "US Dollar", Type: apiv1.AssetType_ASSET_TYPE_FOREX},
	{Id: "coin-id", Symbol: new("COIN"), Name: "Some Coin", Type: apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY},
}

func (fakeMoney) GetAsset(_ context.Context, r *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	for _, a := range testMoney {
		if r.Msg.GetId() == a.GetId() || r.Msg.GetId() == a.GetSymbol() {
			return connect.NewResponse(a), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, errors.New("asset not found"))
}

func (fakeMoney) ListAssets(context.Context, *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	return connect.NewResponse(&apiv1.ListAssetsResponse{Assets: testMoney}), nil
}

func plan(id, date, amount, currency string) *apiv1.PlannedExpense {
	return &apiv1.PlannedExpense{Id: id, Date: date, Amount: amount, CurrencyAssetId: currency, CategoryId: "rent", Note: "keep me"}
}

func callPlanned(t *testing.T, f *fakePlanned, name string, args map[string]any) (string, bool) {
	t.Helper()
	pinNow(t, time.Date(2026, 6, 15, 23, 0, 0, 0, time.UTC))
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{Portfolio: f, MarketData: fakeMoney{}}).ListTools()
	res, err := tools[name].Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

func pinNow(t *testing.T, at time.Time) {
	t.Helper()
	was := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = was })
}

func createArgs(extra map[string]any) map[string]any {
	args := map[string]any{"date": "2026-07-01", "amount": "1500.50", "currency": "USD", "category_id": "rent"}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

// TestPlannedWrites_OnlyOnExplicitDryRunFalse: without dry_run, and with
// anything but false in it, nothing is written and the answer says so.
func TestPlannedWrites_OnlyOnExplicitDryRunFalse(t *testing.T) {
	for tool, args := range map[string]map[string]any{
		"eye_create_planned_expense": createArgs(nil),
		"eye_update_planned_expense": {"id": "p1", "date": "2026-08-01"},
		"eye_delete_planned_expense": {"id": "p1"},
	} {
		for _, dry := range []any{nil, true, "yes"} {
			f := &fakePlanned{plans: []*apiv1.PlannedExpense{plan("p1", "2026-06-01", "10", "usd-id")}}
			args["dry_run"] = dry
			text, isErr := callPlanned(t, f, tool, args)
			if isErr {
				t.Fatalf("%s: %s", tool, text)
			}
			if f.writes() != 0 {
				t.Errorf("%s with dry_run=%v wrote", tool, dry)
			}
			if out := decodeObject(t, text); out["dry_run"] != true || !strings.Contains(out["confirm_with"].(string), "Nothing is written") {
				t.Errorf("%s: the plan does not say it is one: %s", tool, text)
			}
		}
		f := &fakePlanned{plans: []*apiv1.PlannedExpense{plan("p1", "2026-06-01", "10", "usd-id")}}
		args["dry_run"] = false
		text, isErr := callPlanned(t, f, tool, args)
		if isErr || f.writes() != 1 {
			t.Errorf("%s with dry_run=false: %d writes, %s", tool, f.writes(), text)
		}
		if out := decodeObject(t, text); out["dry_run"] != false {
			t.Errorf("%s: a commit is not told from a plan: %s", tool, text)
		}
	}
}

func TestCreatePlanned_Mapping(t *testing.T) {
	f := &fakePlanned{}
	if text, isErr := callPlanned(t, f, "eye_create_planned_expense", createArgs(map[string]any{"note": " visa ", "dry_run": false})); isErr {
		t.Fatal(text)
	}
	r := f.created[0]
	if r.GetDate() != "2026-07-01" || r.GetAmount() != "1500.50" || r.GetCurrencyAssetId() != "USD" ||
		r.GetCategoryId() != "rent" || r.GetNote() != "visa" {
		t.Errorf("request = %v", r)
	}
}

// TestCreatePlanned_PlanIsRecognisable: the plan names what the ids mean and
// warns of what the user would not expect.
func TestCreatePlanned_PlanIsRecognisable(t *testing.T) {
	text, _ := callPlanned(t, &fakePlanned{}, "eye_create_planned_expense", createArgs(nil))
	out := decodeObject(t, text)
	row := out["new"].(map[string]any)
	if row["currency"] != "USD (US Dollar)" || row["category"] != "Housing / Rent" || row["amount"] != "1500.50" {
		t.Errorf("row = %v", row)
	}
	if out["warnings"] != nil {
		t.Errorf("unexpected warnings: %v", out["warnings"])
	}

	f := &fakePlanned{plans: []*apiv1.PlannedExpense{plan("p1", "2026-06-14", "10.00", "coin-id")}}
	text, _ = callPlanned(t, f, "eye_create_planned_expense", createArgs(map[string]any{
		"date": "2026-06-14", "amount": "10", "currency": "COIN",
	}))
	wantAll(t, text, "already exists (id p1)", "would be overdue", "only when it is a listed stablecoin")
	text, _ = callPlanned(t, f, "eye_create_planned_expense", createArgs(map[string]any{"date": "2026-06-15"}))
	if strings.Contains(text, "overdue") {
		t.Errorf("today is called overdue: %s", text)
	}
}

func TestPlannedArgs_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"no date":          {map[string]any{"date": nil}, "date is required"},
		"no amount":        {map[string]any{"amount": nil}, "amount is required"},
		"no currency":      {map[string]any{"currency": nil}, "currency is required"},
		"no category":      {map[string]any{"category_id": nil}, "category_id is required"},
		"empty currency":   {map[string]any{"currency": " "}, "currency is empty"},
		"not a day":        {map[string]any{"date": "2026-02-30"}, "not a YYYY-MM-DD day"},
		"zero":             {map[string]any{"amount": "0.00"}, "not a positive"},
		"negative":         {map[string]any{"amount": "-5"}, "not a positive"},
		"exponent":         {map[string]any{"amount": "1e3"}, "not a positive"},
		"number":           {map[string]any{"amount": float64(5)}, "amount must be a string"},
		"long note":        {map[string]any{"note": strings.Repeat("я", 513)}, "longer than 512"},
		"unknown currency": {map[string]any{"currency": "NOPE"}, "currency NOPE"},
		"unknown category": {map[string]any{"category_id": "nope"}, "category nope not found"},
	} {
		f := &fakePlanned{}
		text, isErr := callPlanned(t, f, "eye_create_planned_expense", createArgs(tc.args))
		if !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: %s, want an error with %q", name, text, tc.want)
		}
	}
	if text, isErr := callPlanned(t, &fakePlanned{}, "eye_create_planned_expense",
		createArgs(map[string]any{"note": strings.Repeat("я", 512)})); isErr {
		t.Errorf("a note of 512 characters is refused: %s", text)
	}
}

// TestUpdatePlanned_WritesOnlyWhatWasGiven: the mask is the arguments given, an
// empty note included, and the plan keeps the other fields.
func TestUpdatePlanned_WritesOnlyWhatWasGiven(t *testing.T) {
	plans := []*apiv1.PlannedExpense{plan("p1", "2026-06-01", "10", "usd-id")}
	f := &fakePlanned{plans: plans}
	if text, isErr := callPlanned(t, f, "eye_update_planned_expense", map[string]any{
		"id": "p1", "date": "2026-08-01", "note": "", "dry_run": false,
	}); isErr {
		t.Fatal(text)
	}
	if r := f.updated[0]; r.GetPlannedExpense().GetId() != "p1" || r.GetPlannedExpense().GetDate() != "2026-08-01" ||
		!slices.Equal(r.GetUpdateMask().GetPaths(), []string{"date", "note"}) {
		t.Errorf("request = %v", r)
	}

	text, _ := callPlanned(t, &fakePlanned{plans: plans}, "eye_update_planned_expense", map[string]any{"id": "p1", "currency": "COIN"})
	out := decodeObject(t, text)
	was, next := out["current"].(map[string]any), out["new"].(map[string]any)
	if was["currency"] != "USD (US Dollar)" || next["currency"] != "COIN (Some Coin)" ||
		next["amount"] != "10" || next["note"] != "keep me" || next["date"] != "2026-06-01" {
		t.Errorf("plan = %s", text)
	}
	// The date was not given, and the plan stays overdue all the same.
	wantAll(t, text, "2026-06-01 is before today")
	text, _ = callPlanned(t, &fakePlanned{plans: plans}, "eye_update_planned_expense", map[string]any{"id": "p1", "date": "2026-08-01"})
	if strings.Contains(text, "before today") {
		t.Errorf("a plan moved ahead is called overdue: %s", text)
	}

	for want, args := range map[string]map[string]any{
		"nothing to change": {"id": "p1"},
		"not found":         {"id": "p2", "date": "2026-08-01"},
		`"id"`:              {"date": "2026-08-01"},
	} {
		if text, isErr := callPlanned(t, &fakePlanned{plans: plans}, "eye_update_planned_expense", args); !isErr || !strings.Contains(text, want) {
			t.Errorf("%v: %s, want an error with %q", args, text, want)
		}
	}
}

// TestDeletePlanned_NamesWhatIsDeleted: the answer shows the plan both ways, and
// one that cannot be read is not deleted.
func TestDeletePlanned_NamesWhatIsDeleted(t *testing.T) {
	f := &fakePlanned{plans: []*apiv1.PlannedExpense{plan("p1", "2026-06-01", "10", "usd-id")}}
	for key, dry := range map[string]bool{"current": true, "deleted": false} {
		text, _ := callPlanned(t, f, "eye_delete_planned_expense", map[string]any{"id": "p1", "dry_run": dry})
		if row, ok := decodeObject(t, text)[key].(map[string]any); !ok || row["amount"] != "10" || row["date"] != "2026-06-01" {
			t.Errorf("dry_run=%v: %s", dry, text)
		}
	}
	if !slices.Equal(f.deleted, []string{"p1"}) {
		t.Errorf("deleted = %v", f.deleted)
	}
	if text, isErr := callPlanned(t, f, "eye_delete_planned_expense", map[string]any{"id": "p2", "dry_run": false}); !isErr || len(f.deleted) != 1 {
		t.Errorf("a missing plan: %s, deleted %v", text, f.deleted)
	}
}

// TestPlannedCommit_SaysWrittenWhenNamesFail: the write is done, and a failure
// to read names back must not turn it into an error.
func TestPlannedCommit_SaysWrittenWhenNamesFail(t *testing.T) {
	f := &fakePlanned{categoriesErr: errors.New("down")}
	text, isErr := callPlanned(t, f, "eye_create_planned_expense", createArgs(map[string]any{"dry_run": false}))
	if isErr {
		t.Fatal(text)
	}
	wantAll(t, text, `"created"`, "names could not be read")
}

func TestListPlanned_MarksOverdue(t *testing.T) {
	f := &fakePlanned{plans: []*apiv1.PlannedExpense{plan("p1", "2026-06-14", "10", "usd-id"), plan("p2", "2026-06-15", "20", "usd-id")}}
	text, _ := callPlanned(t, f, "eye_list_planned_expenses", nil)
	out := decodeObject(t, text)
	rows := out["planned_expenses"].([]any)
	if rows[0].(map[string]any)["overdue"] != true || rows[1].(map[string]any)["overdue"] != false {
		t.Errorf("rows = %v", rows)
	}
	wantAll(t, out["list_note"].(string), "2 expenses planned, 1 of them overdue", "Ask the user")

	text, _ = callPlanned(t, &fakePlanned{}, "eye_list_planned_expenses", nil)
	wantAll(t, text, "No expense is planned", `"planned_expenses": []`)
}

// testForecast is an invented answer: 100 a month for 3 months and one plan of 250.
func testForecast() *apiv1.GetExpenseForecastResponse {
	return &apiv1.GetExpenseForecastResponse{
		QuoteAssetId: "usd-id", ValueDecimals: 2, Months: 3, HorizonFrom: "2026-06-15", HorizonTo: "2026-09-15",
		Status:     apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_COMPLETE,
		TotalValue: new("55000"), BurnValue: new("30000"), PlannedValue: "25000",
		Planned: []*apiv1.ForecastPlan{{PlannedExpense: plan("p1", "2026-07-01", "250", "usd-id"), CurrencySymbol: "USD", Value: new("25000")}},
		Burn: &apiv1.GetBurnResponse{
			QuoteAssetId: "usd-id", ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_OBSERVED, CoveredMonths: 4,
			Months: testBurnMonths(), MonthlyValue: new("10000"), ObservedMonthlyValue: new("10000"),
		},
	}
}

func callForecast(t *testing.T, resp *apiv1.GetExpenseForecastResponse) (map[string]any, string) {
	t.Helper()
	text, isErr := callPlanned(t, &fakePlanned{forecast: resp}, "eye_get_expense_forecast", map[string]any{"months": float64(3)})
	if isErr {
		t.Fatal(text)
	}
	out := decodeObject(t, text)
	return out, out["forecast_note"].(string)
}

func TestForecast_Complete(t *testing.T) {
	out, note := callForecast(t, testForecast())
	for field, want := range map[string]any{
		"status": "EXPENSE_FORECAST_STATUS_COMPLETE", "currency": "USD", "total_value_human": "550",
		"burn_value_human": "300", "planned_value_human": "250", "overdue_count": float64(0), "unvalued_count": float64(0),
	} {
		if out[field] != want {
			t.Errorf("%s = %v, want %v", field, out[field], want)
		}
	}
	row := out["planned"].([]any)[0].(map[string]any)
	if row["value_human"] != "250" || row["category"] != "Housing / Rent" || row["currency"] != "USD" {
		t.Errorf("row = %v", row)
	}
	wantAll(t, note, "3 months, from 2026-06-15 up to but not including 2026-09-15", "550 USD = burn 300 USD + 250 USD planned (1 expense)", "No plan is overdue")
	wantAll(t, out["burn"].(map[string]any)["burn_note"].(string), "observed average")
}

// TestForecast_CompleteWithOverdue: COMPLETE does not mean that nothing is
// overdue, so the overdue plan is beside the total in the note and the counts.
func TestForecast_CompleteWithOverdue(t *testing.T) {
	resp := testForecast()
	resp.Overdue = []*apiv1.ForecastPlan{{PlannedExpense: plan("p0", "2026-05-01", "700", "usd-id"), CurrencySymbol: "USD", Value: new("70000")}}
	out, note := callForecast(t, resp)
	if out["overdue_count"] != float64(1) || out["overdue"].([]any)[0].(map[string]any)["id"] != "p0" {
		t.Errorf("overdue = %v", out["overdue"])
	}
	wantAll(t, note, "550 USD", "OVERDUE and in no figure here: 1 plan: 2026-05-01 700 USD", "Ask the user")
	if strings.Contains(note, "No plan is overdue") {
		t.Errorf("note = %s", note)
	}
}

func TestForecast_Unvalued(t *testing.T) {
	resp := testForecast()
	resp.Status = apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_PLANS_UNVALUED
	for range 12 {
		resp.Unvalued = append(resp.Unvalued, &apiv1.ForecastPlan{PlannedExpense: plan("p2", "2026-08-01", "9", "coin-id"), CurrencySymbol: "COIN"})
	}
	out, note := callForecast(t, resp)
	if out["unvalued_count"] != float64(12) {
		t.Errorf("unvalued_count = %v", out["unvalued_count"])
	}
	if _, valued := out["unvalued"].([]any)[0].(map[string]any)["value_human"]; valued {
		t.Error("a plan with no rate has a value")
	}
	wantAll(t, note, "NOT IN the total, for want of a rate today: 12 plans: 2026-08-01 9 COIN", "and 2 more", "More is needed")
}

// TestForecast_BurnUnknown: there is no total and no zero in its place, and the
// other gaps, which the status then hides, are still named.
func TestForecast_BurnUnknown(t *testing.T) {
	resp := testForecast()
	resp.Status = apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_BURN_UNKNOWN
	resp.StatusReason = "2 covered months, 3 are needed"
	resp.TotalValue, resp.BurnValue = nil, nil
	resp.Burn = &apiv1.GetBurnResponse{ValueDecimals: 2, ObservedUnknownReason: "2 covered months, 3 are needed"}
	resp.Unvalued = []*apiv1.ForecastPlan{{PlannedExpense: plan("p2", "2026-08-01", "9", "coin-id"), CurrencySymbol: "COIN"}}
	resp.Overdue = []*apiv1.ForecastPlan{{PlannedExpense: plan("p0", "2026-05-01", "700", "usd-id"), CurrencySymbol: "USD"}}
	out, note := callForecast(t, resp)
	for _, field := range []string{"total_value", "total_value_human", "burn_value", "burn_value_human"} {
		if v, ok := out[field]; ok {
			t.Errorf("%s = %v with an unknown burn", field, v)
		}
	}
	if out["planned_value_human"] != "250" {
		t.Errorf("planned = %v", out["planned_value_human"])
	}
	wantAll(t, note, "NO TOTAL", "UNKNOWN (2 covered months, 3 are needed)", "not the money needed", "NOT IN the planned part", "OVERDUE")
}

// TestForecast_DoubtfulBurn: a COMPLETE total resting on a burn that misses
// spending says so.
func TestForecast_DoubtfulBurn(t *testing.T) {
	resp := testForecast()
	resp.BurnValue = new("0")
	resp.Burn.Unread = []*apiv1.UnreadSpending{{AccountName: "Exchange", Reason: "not read"}}
	resp.Burn.SkippedMovements = 2
	_, note := callForecast(t, resp)
	wantAll(t, note, "burn is zero", "misses what is spent from the 1 place", "misses 2 outgoing movements", "too low")
}

func TestForecast_Request(t *testing.T) {
	f := &fakePlanned{forecast: testForecast()}
	if text, isErr := callPlanned(t, f, "eye_get_expense_forecast", map[string]any{
		"months": float64(120), "quote_asset_id": "EUR", "include_excluded_portfolios": true,
	}); isErr {
		t.Fatal(text)
	}
	if r := f.forecastReq; r.GetMonths() != 120 || r.GetQuoteAssetId() != "EUR" || !r.GetIncludeExcludedPortfolios() {
		t.Errorf("request = %v", r)
	}
	for _, months := range []any{nil, float64(0), float64(121), 1.5, float64(1 << 40)} {
		f := &fakePlanned{forecast: testForecast()}
		if text, isErr := callPlanned(t, f, "eye_get_expense_forecast", map[string]any{"months": months}); !isErr || f.forecastReq != nil {
			t.Errorf("months=%v is not refused: %s", months, text)
		}
	}
}

func TestForecastDescriptionWarns(t *testing.T) {
	tools := New(config.Config{}, &backend.Clients{}).ListTools()
	wantAll(t, tools["eye_get_expense_forecast"].Tool.Description, "COMPLETE", "there can still be OVERDUE plans", "whatever the status", "BURN_UNKNOWN")
}
