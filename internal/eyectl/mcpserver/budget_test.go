package mcpserver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

type fakeBudget struct {
	fakeSpending
	portfolio *apiv1.Portfolio
	set       []*apiv1.SetBudgetRequest
}

func (f *fakeBudget) GetPortfolio(_ context.Context, r *connect.Request[apiv1.GetPortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	if r.Msg.GetId() != "home" {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("portfolio not found"))
	}
	return connect.NewResponse(f.portfolio), nil
}

func (f *fakeBudget) SetBudget(_ context.Context, r *connect.Request[apiv1.SetBudgetRequest]) (*connect.Response[apiv1.Portfolio], error) {
	f.set = append(f.set, r.Msg)
	out := &apiv1.Portfolio{Id: "home", BudgetAmount: r.Msg.MonthlyAmount}
	if !r.Msg.Remove {
		out.BudgetCurrencyAssetId = "usd"
	}
	return connect.NewResponse(out), nil
}

type noCurrency struct{ fakeCurrency }

func (noCurrency) GetAsset(context.Context, *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	return nil, connect.NewError(connect.CodeNotFound, errors.New("no asset"))
}

func callBudget(t *testing.T, f *fakeBudget, md apiv1connect.MarketDataServiceClient, name string, args map[string]any) (string, bool) {
	t.Helper()
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{MarketData: md, Portfolio: f}).ListTools()
	res, err := tools[name].Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

func homeBudget() *fakeBudget {
	return &fakeBudget{
		portfolio: &apiv1.Portfolio{Id: "home", Name: "Home", BudgetAmount: "2500", BudgetCurrencyAssetId: "usd"},
		fakeSpending: fakeSpending{report: &apiv1.GetSpendingReportResponse{QuoteAssetId: "usd", ValueDecimals: 2,
			Value: "267050", OneOffValue: "7000", UnclassifiedValue: "4000",
			Gaps: []string{"hot: read only up to 2026-05-03"}, PossibleSwaps: &apiv1.PossibleSwaps{Events: 1, Value: "3000"}}},
	}
}

// TestGetBudget: what was spent is asked for the portfolio, the month and the
// budget's currency; what is left comes with what may make it wrong, and a
// portfolio without a budget does not read as one of zero.
func TestGetBudget(t *testing.T) {
	f := homeBudget()
	text, isErr := callBudget(t, f, fakeCurrency{}, "eye_get_budget", map[string]any{"portfolio_id": "home", "month": "2026-05"})
	if isErr {
		t.Fatal(text)
	}
	if r := f.reportReq; r.GetPortfolioId() != "home" || r.GetQuoteAssetId() != "usd" || !r.From.AsTime().Equal(month(5).AsTime()) || !r.To.AsTime().Equal(month(6).AsTime()) {
		t.Errorf("asked for %v", r)
	}
	out := decodeObject(t, text)
	for field, want := range map[string]any{"plan_value_human": "2500", "spent_value_human": "2600.5", "left_value_human": "-100.5",
		"one_off_value_human": "70", "unclassified_value_human": "40", "month": "2026-05", "currency": "USD", "has_budget": true} {
		if out[field] != want {
			t.Errorf("%s = %v, want %v", field, out[field], want)
		}
	}
	note := out["budget_note"].(string)
	wantAll(t, note, "2026-05, over. Budget 2500 USD, spent 2600.5, left -100.5 (negative is overspent)", "40 is unclassified",
		"one-off spends of 70 are not in it", "30 USD", "read only up to 2026-05-03")

	f.report.Value = "7000"
	now := time.Now().UTC().Format("2006-01")
	text, _ = callBudget(t, f, fakeCurrency{}, "eye_get_budget", map[string]any{"portfolio_id": "home", "month": now})
	wantAll(t, text, now+", not over yet. Budget 2500 USD, spent 0, left 2500")

	f.report.Unvalued = []*apiv1.UnvaluedSpending{{Symbol: "USDT", Events: 1}}
	text, _ = callBudget(t, f, fakeCurrency{}, "eye_get_budget", map[string]any{"portfolio_id": "home", "month": now})
	out = decodeObject(t, text)
	if out["spent_value_human"] != nil || out["left_value_human"] != nil || strings.Contains(out["budget_note"].(string), "spent 0") {
		t.Errorf("spending with no value is not a zero: %v", out)
	}
	wantAll(t, out["budget_note"].(string), "Budget 2500 USD", "NOT KNOWN")

	f.report.Value, f.report.OneOffValue = "7000", "7000"
	text, _ = callBudget(t, f, fakeCurrency{}, "eye_get_budget", map[string]any{"portfolio_id": "home", "month": now})
	out = decodeObject(t, text)
	note = out["budget_note"].(string)
	wantAll(t, note, "NOT KNOWN", "some outflows have no value in this currency, and no regular one has", "One-off spends of 70 are not in it")
	if strings.Contains(note, "none has a value") || strings.Contains(note, "Counted:") {
		t.Errorf("a one-off has a value here, and one portfolio is asked for: %s", note)
	}
	f.report.Value = "17000" // a regular spend beside a token nothing prices
	text, _ = callBudget(t, f, fakeCurrency{}, "eye_get_budget", map[string]any{"portfolio_id": "home", "month": now})
	if out = decodeObject(t, text); out["spent_value_human"] != "100" || out["left_value_human"] != "2400" {
		t.Errorf("what has a value is known: %v", out)
	}
	wantAll(t, out["budget_note"].(string), "spent 100, left 2400", "asset(s) nothing prices")

	f.portfolio, f.reportReq = &apiv1.Portfolio{Id: "home"}, nil
	text, _ = callBudget(t, f, fakeCurrency{}, "eye_get_budget", map[string]any{"portfolio_id": "home", "month": now})
	out = decodeObject(t, text)
	if out["has_budget"] != false || out["left_value_human"] != nil || f.reportReq != nil {
		t.Errorf("no budget = %v", out)
	}
	wantAll(t, out["budget_note"].(string), "not a budget of zero")
	for _, bad := range []map[string]any{{"portfolio_id": "home"}, {"portfolio_id": "home", "month": "May"}, {"portfolio_id": "other", "month": now}} {
		if text, isErr := callBudget(t, f, fakeCurrency{}, "eye_get_budget", bad); !isErr {
			t.Errorf("%v must be refused, got %s", bad, text)
		}
	}
}

// TestSetBudget_PlanWritesNothing: the plan shows both budgets, and only
// dry_run=false writes.
func TestSetBudget_PlanWritesNothing(t *testing.T) {
	f := homeBudget()
	args := map[string]any{"portfolio_id": "home", "monthly_amount": "3000", "currency": "USD"}
	call := func(args map[string]any) map[string]any {
		t.Helper()
		text, isErr := callBudget(t, f, fakeCurrency{}, "eye_set_budget", args)
		if isErr {
			t.Fatal(text)
		}
		return decodeObject(t, text)
	}
	out := call(args)
	if len(f.set) != 0 || out["current"] != "2500 USD a month" || out["new"] != "3000 USD a month" || out["dry_run"] != true || out["confirm_with"] == nil {
		t.Errorf("plan = %v, written %v", out, f.set)
	}
	if out := call(map[string]any{"portfolio_id": "home", "monthly_amount": "2500.0", "currency": "USD"}); out["effect"] != "Nothing would change." {
		t.Errorf("the same = %v", out)
	}
	if out := call(map[string]any{"portfolio_id": "home", "remove": true}); out["new"] != "not set" {
		t.Errorf("removal = %v", out)
	}
	args["dry_run"] = false
	out = call(args)
	if len(f.set) != 1 || f.set[0].MonthlyAmount != "3000" || f.set[0].Currency != "USD" {
		t.Errorf("written = %v, answer %v", f.set, out)
	}
	call(map[string]any{"portfolio_id": "home", "remove": true, "dry_run": false})
	if len(f.set) != 2 || !f.set[1].Remove {
		t.Errorf("removed = %v", f.set)
	}
}

func TestSetBudget_Refusals(t *testing.T) {
	f := homeBudget()
	for _, bad := range []map[string]any{
		{}, {"monthly_amount": "2500"}, {"currency": "USD"},
		{"monthly_amount": "0.00", "currency": "USD"}, {"monthly_amount": "-1", "currency": "USD"},
		{"monthly_amount": "1e3", "currency": "USD"}, {"monthly_amount": float64(2500), "currency": "USD"},
		{"remove": true, "monthly_amount": "2500", "currency": "USD"},
		{"remove": "yes"}, {"remove": false},
	} {
		bad["dry_run"], bad["portfolio_id"] = false, "home"
		if text, isErr := callBudget(t, f, fakeCurrency{}, "eye_set_budget", bad); !isErr {
			t.Errorf("%v must be refused, got %s", bad, text)
		}
	}
	text, isErr := callBudget(t, f, noCurrency{}, "eye_set_budget", map[string]any{"portfolio_id": "home", "monthly_amount": "1", "currency": "XXX"})
	if !isErr || !strings.Contains(text, "not in the catalogue") {
		t.Errorf("an unknown currency must be refused in the plan, got %s", text)
	}
	if len(f.set) != 0 {
		t.Errorf("a refusal must not write, got %v", f.set)
	}
}
