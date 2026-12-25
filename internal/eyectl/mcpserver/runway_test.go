package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

type fakeRunway struct {
	apiv1connect.AnalyticsServiceClient
	resp *apiv1.GetRunwayResponse
	err  error
	req  *apiv1.GetRunwayRequest
}

func (f *fakeRunway) GetRunway(_ context.Context, r *connect.Request[apiv1.GetRunwayRequest]) (*connect.Response[apiv1.GetRunwayResponse], error) {
	f.req = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(f.resp), nil
}

func callRunway(t *testing.T, f *fakeRunway, args map[string]any) (string, bool) {
	t.Helper()
	tools := New(config.Config{}, &backend.Clients{Analytics: f, MarketData: fakeCurrency{}}).ListTools()
	res, err := tools["eye_get_runway"].Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

func knownMonths(m string) *apiv1.RunwayMonths {
	return &apiv1.RunwayMonths{Status: apiv1.RunwayStatus_RUNWAY_STATUS_KNOWN, Months: &m}
}

// testRunway is an invented answer: 1200 liquid, 100 a month burnt, 20 earned.
func testRunway() *apiv1.GetRunwayResponse {
	day := func(y int, m time.Month, d int) *timestamppb.Timestamp {
		return timestamppb.New(time.Date(y, m, d, 0, 0, 0, 0, time.UTC))
	}
	return &apiv1.GetRunwayResponse{
		QuoteAssetId: "usd", ValueDecimals: 2,
		Months: knownMonths("15.0"), MonthsWithoutIncome: knownMonths("12.0"), StableMonths: knownMonths("3.0"),
		TotalValue: "200000", LiquidValue: "120000", LockedValue: "50000", UnflaggedValue: "30000",
		LiquidStableValue: "30000", LiquidStableShare: new("0.2500"),
		MonthlyIncomeValue: "2000", IncomeNetValue: "24000", IncomeFrom: day(2025, 6, 1), IncomeTo: day(2026, 6, 1),
		UnvaluedIncomeEvents: 2,
		Burn: &apiv1.GetBurnResponse{
			QuoteAssetId: "usd", ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_OBSERVED, CoveredMonths: 4,
			Months: testBurnMonths(), MonthlyValue: new("10000"), ObservedMonthlyValue: new("10000"),
			ObservedUnclassifiedValue: new("1000"), ObservedUnclassifiedShare: new("0.1000"),
		},
		ExcludedCount: 3, ExcludedValue: "700",
		Coverage: &apiv1.ValuationCoverage{PricedCount: 8, PricesAsOf: day(2026, 6, 14), AmountsAsOf: day(2026, 6, 10)},
		Notes:    []string{"25.0% of the liquid money is stable"},
	}
}

// TestGetRunway_Modes: the mode goes to the backend and comes back in the answer
// both ways, false included, which proto JSON would leave out.
func TestGetRunway_Modes(t *testing.T) {
	for _, tc := range []struct {
		args     map[string]any
		included bool
		currency string
		note     string
	}{
		{nil, false, "", "Counted: the portfolios the user marked for their runway"},
		{map[string]any{"include_excluded_portfolios": true, "quote_asset_id": "EUR"}, true, "EUR", "Counted: EVERY portfolio"},
	} {
		f := &fakeRunway{resp: testRunway()}
		f.resp.IncludesExcludedPortfolios = tc.included
		f.resp.Burn.IncludesExcludedPortfolios = tc.included
		text, isErr := callRunway(t, f, tc.args)
		if isErr {
			t.Fatal(text)
		}
		if f.req.GetIncludeExcludedPortfolios() != tc.included || f.req.GetQuoteAssetId() != tc.currency {
			t.Errorf("request = %v", f.req)
		}
		out := decodeObject(t, text)
		if out["includes_excluded_portfolios"] != tc.included ||
			out["burn"].(map[string]any)["includes_excluded_portfolios"] != tc.included {
			t.Errorf("mode %v is not in the answer: %s", tc.included, text)
		}
		wantAll(t, out["runway_note"].(string), tc.note)
	}
}

// TestGetRunway_Known: the lengths come with everything they are made of, raw
// and in currency units.
func TestGetRunway_Known(t *testing.T) {
	text, isErr := callRunway(t, &fakeRunway{resp: testRunway()}, nil)
	if isErr {
		t.Fatal(text)
	}
	out := decodeObject(t, text)
	for field, want := range map[string]string{"months": "15.0", "months_without_income": "12.0", "stable_months": "3.0"} {
		if m := out[field].(map[string]any); m["status"] != "RUNWAY_STATUS_KNOWN" || m["months"] != want || m["why"] != nil {
			t.Errorf("%s = %v", field, m)
		}
	}
	for field, want := range map[string]any{
		"currency": "USD", "liquid_value": "120000", "total_value_human": "2000", "liquid_value_human": "1200",
		"locked_value_human": "500", "unflagged_value_human": "300", "liquid_stable_value_human": "300",
		"liquid_stable_share": "0.2500", "monthly_income_value_human": "20", "income_net_value_human": "240",
		"excluded_value_human": "7", "unvalued_income_events": float64(2),
	} {
		if out[field] != want {
			t.Errorf("%s = %v, want %v", field, out[field], want)
		}
	}
	if notes := out["notes"].([]any); len(notes) != 1 || notes[0] != "25.0% of the liquid money is stable" {
		t.Errorf("notes = %v", notes)
	}
	cov := out["coverage"].(map[string]any)
	if cov["prices_as_of"] != "2026-06-14T00:00:00Z" || cov["amounts_as_of"] != "2026-06-10T00:00:00Z" {
		t.Errorf("coverage = %v", cov)
	}
	burn := out["burn"].(map[string]any)
	if burn["source"] != "BURN_SOURCE_OBSERVED" || burn["covered_months"] != float64(4) || burn["monthly_value"] != "10000" ||
		burn["monthly_value_human"] != "100" || burn["months"] != nil {
		t.Errorf("burn = %v", burn)
	}
	wantAll(t, burn["burn_note"].(string), "Burn: 100 USD a month", "10.00% of it is unclassified", "No account is known to be unread")
	wantAll(t, out["coverage_note"].(string), "all 8 holdings were priced", "2026-06-14", "2026-06-10")
	wantAll(t, out["runway_note"].(string), "Runway: 15.0 months. If the income stops: 12.0 months. On the stable part alone: 3.0 months.",
		"Only the liquid 1200 USD is divided, of which 300 is stable", "500 locked and 300 unflagged",
		"Burn: 100 USD a month, the observed average (4 of the last 2", "Income: 20 USD a month, net, averaged from 2025-06-01 up to 2026-06-01",
		"2 income event(s)")
}

// TestGetRunway_NoNumberWithoutKnown: every status but KNOWN gives a reason and
// no number, even if the backend sends one; the other lengths keep theirs.
func TestGetRunway_NoNumberWithoutKnown(t *testing.T) {
	whys := map[apiv1.RunwayStatus]string{
		apiv1.RunwayStatus_RUNWAY_STATUS_UNSPECIFIED:    "no reason this server knows",
		apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN:   "the burn is unknown",
		apiv1.RunwayStatus_RUNWAY_STATUS_INCOME_COVERS:  "does not run down",
		apiv1.RunwayStatus_RUNWAY_STATUS_ZERO_BURN:      "the burn is zero",
		apiv1.RunwayStatus_RUNWAY_STATUS_UNPRICED:       "unknown, not zero",
		apiv1.RunwayStatus_RUNWAY_STATUS_BEYOND_HORIZON: "over 1200 months",
	}
	fields := map[string]func(*apiv1.GetRunwayResponse, *apiv1.RunwayMonths){
		"months":                func(r *apiv1.GetRunwayResponse, m *apiv1.RunwayMonths) { r.Months = m },
		"months_without_income": func(r *apiv1.GetRunwayResponse, m *apiv1.RunwayMonths) { r.MonthsWithoutIncome = m },
		"stable_months":         func(r *apiv1.GetRunwayResponse, m *apiv1.RunwayMonths) { r.StableMonths = m },
	}
	for number, name := range apiv1.RunwayStatus_name {
		status := apiv1.RunwayStatus(number)
		if status == apiv1.RunwayStatus_RUNWAY_STATUS_KNOWN {
			continue
		}
		why, ok := whys[status]
		if !ok {
			t.Errorf("%s has no expected reason: a new status needs its own words", name)
			continue
		}
		for field, set := range fields {
			t.Run(name+"/"+field, func(t *testing.T) {
				resp := testRunway()
				set(resp, &apiv1.RunwayMonths{Status: status, Months: new("0.0")})
				text, isErr := callRunway(t, &fakeRunway{resp: resp}, nil)
				if isErr {
					t.Fatal(text)
				}
				out := decodeObject(t, text)
				got := out[field].(map[string]any)
				if _, has := got["months"]; has || got["status"] != name {
					t.Errorf("%s = %v", field, got)
				}
				wantAll(t, got["why"].(string), why)
				note := out["runway_note"].(string)
				wantAll(t, note, "no number ("+strings.TrimPrefix(name, "RUNWAY_STATUS_"), why)
				if strings.Contains(note, " 0.0 months") {
					t.Errorf("the note states a number: %s", note)
				}
				for other := range fields {
					if other != field && out[other].(map[string]any)["months"] == nil {
						t.Errorf("%s lost its number because %s has none", other, field)
					}
				}
			})
		}
	}

	resp := testRunway()
	resp.Months = &apiv1.RunwayMonths{Status: apiv1.RunwayStatus_RUNWAY_STATUS_KNOWN}
	text, _ := callRunway(t, &fakeRunway{resp: resp}, nil)
	if m := decodeObject(t, text)["months"].(map[string]any); m["months"] != nil || m["why"] == nil {
		t.Errorf("KNOWN without a number must say so, got %v", m)
	}
}

// TestGetRunway_BurnUnknownSaysWhy: the reason behind the burn reaches each
// length.
func TestGetRunway_BurnUnknownSaysWhy(t *testing.T) {
	resp := testRunway()
	unknown := &apiv1.RunwayMonths{Status: apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN}
	resp.Months, resp.MonthsWithoutIncome, resp.StableMonths = unknown, unknown, unknown
	resp.Burn = &apiv1.GetBurnResponse{ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_UNKNOWN,
		ObservedUnknownReason: "too few months are covered", Months: testBurnMonths()}
	text, _ := callRunway(t, &fakeRunway{resp: resp}, nil)
	out := decodeObject(t, text)
	for _, field := range []string{"months", "months_without_income", "stable_months"} {
		if m := out[field].(map[string]any); m["why"] != "the burn is unknown: too few months are covered" {
			t.Errorf("%s = %v", field, m)
		}
	}
	burn := out["burn"].(map[string]any)
	if burn["covered_months"] != float64(0) || burn["monthly_value_human"] != nil {
		t.Errorf("burn = %v", burn)
	}
	wantAll(t, out["runway_note"].(string), "Burn: UNKNOWN (0 of the last 2")
}

// TestGetRunway_PossibleSwapsShortenIt: spending that may be the user's own
// money makes the burn too high, so the note doubts the length that way too.
func TestGetRunway_PossibleSwapsShortenIt(t *testing.T) {
	const want = "But 20 USD a month of that burn may be the user's own money come back on another chain, so the lengths may also be too short."
	resp := testRunway()
	resp.Burn.PossibleSwaps, resp.Burn.ObservedPossibleSwapValue = &apiv1.PossibleSwaps{Events: 2, Value: "12000"}, new("2000")
	wantAll(t, runwayNote(resp, "USD"), want)

	resp.Burn.PossibleSwaps.Events = 0
	if note := runwayNote(resp, "USD"); strings.Contains(note, "too short") {
		t.Errorf("no swaps were found, and the note doubts the burn: %s", note)
	}
	resp.Burn.PossibleSwaps.Events, resp.Burn.Source = 2, apiv1.BurnSource_BURN_SOURCE_UNKNOWN
	if note := runwayNote(resp, "USD"); strings.Contains(note, "too short") {
		t.Errorf("swaps say nothing against a figure set by hand: %s", note)
	}
}

// TestGetRunway_LongListsAreCut: unread accounts and unpriced holdings are
// counted in full and named up to ten per reason.
func TestGetRunway_LongListsAreCut(t *testing.T) {
	resp := testRunway()
	resp.Coverage.UnpricedCount, resp.Coverage.UnpricedTruncated = 90, true
	for i := range 40 {
		resp.Burn.Unread = append(resp.Burn.Unread, &apiv1.UnreadSpending{AccountName: fmt.Sprintf("acc%d", i), Chain: "base", Reason: "no history"})
		resp.Burn.Unvalued = append(resp.Burn.Unvalued, &apiv1.UnvaluedSpending{Symbol: fmt.Sprintf("SPAM%d", i), Events: 1})
		resp.Coverage.Unpriced = append(resp.Coverage.Unpriced, &apiv1.UnpricedHolding{
			Symbol: fmt.Sprintf("DEAD%d", i), Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED})
	}
	resp.Burn.Unread = append(resp.Burn.Unread, &apiv1.UnreadSpending{AccountName: "Exchange", Reason: "not read"})
	resp.Coverage.Unpriced = append(resp.Coverage.Unpriced, &apiv1.UnpricedHolding{
		Symbol: "THIN", Reason: apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET})
	text, isErr := callRunway(t, &fakeRunway{resp: resp}, nil)
	if isErr {
		t.Fatal(text)
	}
	out := decodeObject(t, text)
	burn, cov := out["burn"].(map[string]any), out["coverage"].(map[string]any)
	check := func(raw any, reason, first, lastReason, lastName string) {
		t.Helper()
		groups := raw.([]any)
		if len(groups) != 2 {
			t.Fatalf("groups = %v", groups)
		}
		long, short := groups[0].(map[string]any), groups[1].(map[string]any)
		if names := long["names"].([]any); long["reason"] != reason || long["count"] != float64(40) || len(names) != 10 || names[0] != first {
			t.Errorf("long group = %v", long)
		}
		if short["reason"] != lastReason || short["count"] != float64(1) || short["names"].([]any)[0] != lastName {
			t.Errorf("short group = %v", short)
		}
	}
	check(burn["unread"], "no history", `"acc0" on base`, "not read", `"Exchange"`)
	check(cov["unpriced"], "UNPRICED_REASON_NEVER_PRICED", "DEAD0", "UNPRICED_REASON_THIN_MARKET", "THIN")
	if cov["unpriced_count"] != float64(90) || cov["unpriced_truncated"] != true {
		t.Errorf("coverage = %v", cov)
	}
	if u := burn["unvalued"].(map[string]any); u["never_priced_count"] != float64(40) {
		t.Errorf("unvalued = %v", u)
	}
	wantAll(t, burn["burn_note"].(string), `"acc9" on base and 30 more (no history); "Exchange" (not read)`)
	wantAll(t, out["coverage_note"].(string), "8 of 98 holdings priced", "eye_list_unpriced_holdings")
	wantAll(t, out["runway_note"].(string), "misses what is spent from the 41 place(s)")
	for _, hidden := range []string{"acc10", "DEAD10", "SPAM39"} {
		if strings.Contains(text, hidden) {
			t.Errorf("%s must be counted, not named", hidden)
		}
	}
}

func TestGetRunway_BackendError(t *testing.T) {
	f := &fakeRunway{err: connect.NewError(connect.CodeNotFound, errors.New("no such currency"))}
	if text, isErr := callRunway(t, f, map[string]any{"quote_asset_id": "XXX"}); !isErr || !strings.Contains(text, "no such currency") {
		t.Errorf("got %v %s", isErr, text)
	}
}

func TestRunwayDescriptionWarns(t *testing.T) {
	tool := New(config.Config{}, &backend.Clients{}).ListTools()["eye_get_runway"].Tool
	wantAll(t, tool.Description, "ONLY LIQUID money is divided", "NEVER quote a length alone", "the burn and its covered months",
		"price coverage", "only KNOWN comes with a number")
	for name := range apiv1.RunwayStatus_value {
		if short := strings.TrimPrefix(name, "RUNWAY_STATUS_"); short != "UNSPECIFIED" {
			wantAll(t, tool.Description, short)
		}
	}
}

// TestGetRunway_SkippedMovements: spending the ledger lacks makes a length too
// long, but only when the burn is the observed one.
func TestGetRunway_SkippedMovements(t *testing.T) {
	resp := testRunway()
	resp.Burn.SkippedMovements = 2
	const want = "misses 2 outgoing movements that the ledger could not record, so the lengths may be too long"
	if note := runwayNote(resp, "USD"); !strings.Contains(note, want) {
		t.Errorf("note = %s", note)
	}
	resp.Burn.Source = apiv1.BurnSource_BURN_SOURCE_UNKNOWN
	if note := runwayNote(resp, "USD"); strings.Contains(note, "misses 2") {
		t.Errorf("a figure set by hand misses nothing: %s", note)
	}
}

// TestGetRunway_WithinBudgets: the second length comes in units beside the first and
// is spoken with its notes; without budgets there is none.
func TestGetRunway_WithinBudgets(t *testing.T) {
	resp := testRunway()
	answer := func() (map[string]any, string) {
		text, _ := callRunway(t, &fakeRunway{resp: resp}, nil)
		out := decodeObject(t, text)
		return out, out["runway_note"].(string)
	}
	if out, note := answer(); out["within_budgets"] != nil || strings.Contains(note, "budget") {
		t.Errorf("no budgets to speak of: %s", note)
	}

	resp.WithinBudgets = &apiv1.RunwayWithinBudgets{Months: knownMonths("40.0"), MonthlyValue: new("5000"), UnbudgetedValue: new("1000"), Notes: []string{"one account is not read"}}
	out, note := answer()
	within := out["within_budgets"].(map[string]any)
	if within["monthly_value_human"] != "50" || within["unbudgeted_value_human"] != "10" || within["months"].(map[string]any)["months"] != "40.0" {
		t.Errorf("within = %v", within)
	}
	wantAll(t, note, "Runway: 15.0 months", "If the budgets are kept: 40.0 months, at 50 USD a month, of which 10 is observed without a budget. Note: one account is not read.")

	resp.WithinBudgets = &apiv1.RunwayWithinBudgets{Months: &apiv1.RunwayMonths{Status: apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN}, Notes: []string{"too few months"}}
	out, note = answer()
	if m := out["within_budgets"].(map[string]any)["months"].(map[string]any); m["why"] != "the burn is unknown: too few months" || m["months"] != nil {
		t.Errorf("months = %v", m)
	}
	wantAll(t, note, "If the budgets are kept: no number (BURN_UNKNOWN: the burn is unknown: too few months).")
}
