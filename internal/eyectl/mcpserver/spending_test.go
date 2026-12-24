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

// fakeSpending serves the report and the burn from memory; categories come from
// the embedded fakeExpenses.
type fakeSpending struct {
	fakeExpenses
	report    *apiv1.GetSpendingReportResponse
	burn      *apiv1.GetBurnResponse
	burnErr   error
	reportReq *apiv1.GetSpendingReportRequest
	burnReqs  []*apiv1.GetBurnRequest
}

func (f *fakeSpending) GetSpendingReport(_ context.Context, r *connect.Request[apiv1.GetSpendingReportRequest]) (*connect.Response[apiv1.GetSpendingReportResponse], error) {
	f.reportReq = r.Msg
	return connect.NewResponse(f.report), nil
}

func (f *fakeSpending) GetBurn(_ context.Context, r *connect.Request[apiv1.GetBurnRequest]) (*connect.Response[apiv1.GetBurnResponse], error) {
	f.burnReqs = append(f.burnReqs, r.Msg)
	if f.burnErr != nil {
		return nil, f.burnErr
	}
	return connect.NewResponse(f.burn), nil
}

type fakeCurrency struct {
	apiv1connect.MarketDataServiceClient
}

func (fakeCurrency) GetAsset(context.Context, *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	return connect.NewResponse(&apiv1.Asset{Id: "usd", Symbol: new("USD")}), nil
}

type fakeSettings struct {
	apiv1connect.SettingsServiceClient
	stored string // empty: never written
	set    []*apiv1.SetSettingRequest
}

func (f *fakeSettings) GetSetting(_ context.Context, r *connect.Request[apiv1.GetSettingRequest]) (*connect.Response[apiv1.GetSettingResponse], error) {
	if f.stored == "" {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no setting"))
	}
	return connect.NewResponse(&apiv1.GetSettingResponse{Setting: &apiv1.Setting{Key: r.Msg.GetKey(), Value: f.stored}}), nil
}

func (f *fakeSettings) SetSetting(_ context.Context, r *connect.Request[apiv1.SetSettingRequest]) (*connect.Response[apiv1.SetSettingResponse], error) {
	f.set = append(f.set, r.Msg)
	return connect.NewResponse(&apiv1.SetSettingResponse{}), nil
}

func callSpending(t *testing.T, pf *fakeSpending, st *fakeSettings, name string, args map[string]any) (string, bool) {
	t.Helper()
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{Portfolio: pf, MarketData: fakeCurrency{}, Settings: st}).ListTools()
	res, err := tools[name].Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

func wantAll(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q: %s", want, text)
		}
	}
}

func month(m time.Month) *timestamppb.Timestamp {
	return timestamppb.New(time.Date(2026, m, 1, 0, 0, 0, 0, time.UTC))
}

// TestSpendingReport: figures come in currency units, the unclassified part is
// its own row and is spoken, and missing prices are named by what they mean.
func TestSpendingReport(t *testing.T) {
	pf := &fakeSpending{report: &apiv1.GetSpendingReportResponse{
		QuoteAssetId: "usd", ValueDecimals: 2, Value: "20000", UnclassifiedValue: "5000", OneOffValue: "1000",
		IncludesExcludedPortfolios: true,
		Rows: []*apiv1.SpendingReportRow{
			{Month: month(5), CategoryId: "rent", CategoryName: "Rent", ParentCategoryId: "home", Value: "15000", OneOffValue: "1000", Events: 2},
			{Month: month(5), Unclassified: true, Value: "5000", OneOffValue: "0", Events: 4, UnvaluedEvents: 3},
		},
		Unvalued: []*apiv1.UnvaluedSpending{
			{AssetId: "eth", Symbol: "ETH", Events: 1, PriceGap: true}, {Symbol: "SPAM", Events: 2},
		},
		Warnings: []string{"1 account cannot be read"},
	}}
	text, isErr := callSpending(t, pf, nil, "eye_spending_report", map[string]any{
		"from": "2026-05-01T00:00:00Z", "to": "2026-06-01T00:00:00Z", "quote_asset_id": "USD", "include_excluded_portfolios": true,
	})
	if isErr {
		t.Fatal(text)
	}
	r := pf.reportReq
	if r.GetQuoteAssetId() != "USD" || !r.GetIncludeExcludedPortfolios() || !r.GetFrom().AsTime().Equal(month(5).AsTime()) || !r.GetTo().AsTime().Equal(month(6).AsTime()) {
		t.Errorf("request = %v", r)
	}
	out := decodeObject(t, text)
	if out["value_human"] != "200" || out["unclassified_value_human"] != "50" || out["one_off_value_human"] != "10" || out["currency"] != "USD" {
		t.Errorf("totals = %v", out)
	}
	rows := out["rows_human"].([]any)
	first, second := rows[0].(map[string]any), rows[1].(map[string]any)
	if first["month"] != "2026-05" || first["category"] != "Housing / Rent" || first["value"] != "150" || first["one_off_value"] != "10" {
		t.Errorf("row = %v", first)
	}
	if second["category"] != "unclassified" || second["value"] != "50" || second["unvalued_events"] != float64(3) {
		t.Errorf("unclassified row = %v", second)
	}
	note := out["spending_note"].(string)
	wantAll(t, note, "ARE counted", "Total 200 USD", "50 (25.00%) is unclassified", "3 outflow(s)", "ETH (1)",
		"1 asset(s) nothing prices", "1 account cannot be read")
	unvalued := out["unvalued"].(map[string]any)
	if gap := unvalued["price_gap"].([]any)[0].(map[string]any); gap["asset_id"] != "eth" || gap["outflows"] != float64(1) {
		t.Errorf("price gap = %v", gap)
	}
	if unvalued["never_priced"] != "SPAM (2)" {
		t.Errorf("never priced = %v", unvalued["never_priced"])
	}
	if strings.Contains(note, "SPAM") {
		t.Errorf("a token nothing prices must be counted, not named: %s", note)
	}
}

func TestSpendingReport_EmptyIsNotZeroSpending(t *testing.T) {
	note := spendingNote(&apiv1.GetSpendingReportResponse{}, "USD", 0)
	wantAll(t, note, "not proof that nothing was spent", "are not counted")
}

func TestSpendingReportRequest_RefusesBadPeriod(t *testing.T) {
	for _, bad := range []map[string]any{
		{"to": "2026-06-01T00:00:00Z"}, {"from": "May", "to": "2026-06-01T00:00:00Z"}, {"from": "2026-05-01T00:00:00Z"},
	} {
		if _, err := spendingReportRequest(callWith(bad)); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}

func testBurnMonths() []*apiv1.BurnMonth {
	return []*apiv1.BurnMonth{
		{Month: month(4), Gaps: []string{"it began before the first recorded event"}, Value: "0", UnclassifiedValue: "0", OneOffValue: "0"},
		{Month: month(5), Covered: true, Value: "10000", UnclassifiedValue: "4000", OneOffValue: "0"},
	}
}

// TestGetBurn_Unknown: an unknown burn is spoken as an answer, with the covered
// months, the reasons and the accounts it does not see, and carries no figure.
func TestGetBurn_Unknown(t *testing.T) {
	pf := &fakeSpending{burn: &apiv1.GetBurnResponse{
		QuoteAssetId: "usd", ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_UNKNOWN,
		CoveredMonths: 1, ObservedUnknownReason: "only 1 of the last 2 complete months are covered",
		Months: testBurnMonths(),
		Unread: []*apiv1.UnreadSpending{{AccountName: "Exchange", Reason: "not read"}, {AccountName: "Wallet", Chain: "base", Reason: "no history"}},
	}}
	text, isErr := callSpending(t, pf, nil, "eye_get_burn", nil)
	if isErr {
		t.Fatal(text)
	}
	out := decodeObject(t, text)
	if _, ok := out["monthly_value_human"]; ok {
		t.Error("an unknown burn must carry no figure")
	}
	wantAll(t, out["burn_note"].(string), "UNKNOWN", "not zero", "Covered months: 1 of 2", "2026-04 (it began before",
		`"Exchange" (not read)`, `"Wallet" on base (no history)`)
	if m := out["months_human"].([]any)[1].(map[string]any); m["covered"] != true || m["value"] != "100" || m["unclassified_value"] != "40" {
		t.Errorf("month = %v", m)
	}
}

// TestGetBurn_NamesTheFigureThatApplies: a figure always comes with its covered
// months and unclassified share, and a manual one that has no value does not
// let the observed one stand in for it.
func TestGetBurn_NamesTheFigureThatApplies(t *testing.T) {
	observed := func() *apiv1.GetBurnResponse {
		return &apiv1.GetBurnResponse{
			ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_OBSERVED, CoveredMonths: 4, Months: testBurnMonths(),
			MonthlyValue: new("10000"), ObservedMonthlyValue: new("10000"), ObservedUnclassifiedValue: new("3750"),
			ObservedUnclassifiedShare: new("0.3750"),
		}
	}
	wantAll(t, burnNote(observed(), "USD", ""), "Burn: 100 USD a month, the observed average", "over 4 of the last 2", "37.50% of it is unclassified")

	manual := observed()
	manual.Source, manual.MonthlyValue = apiv1.BurnSource_BURN_SOURCE_MANUAL, new("7000")
	manual.ManualAmount, manual.ManualCurrency, manual.ManualMonthlyValue = "2500", "THB", new("7000")
	wantAll(t, burnNote(manual, "USD", ""), "Burn: 70 USD a month, the figure set by hand (2500 THB)", "Observed: 100 USD", "37.50%")

	broken := observed()
	broken.Source, broken.MonthlyValue = apiv1.BurnSource_BURN_SOURCE_UNKNOWN, nil
	broken.ManualAmount, broken.ManualCurrency, broken.ManualUnknownReason = "2500", "THB", "THB has no current rate"
	wantAll(t, burnNote(broken, "USD", ""), "Burn: UNKNOWN", "THB has no current rate", "does not stand in", "Observed: 100 USD")
}

// TestSetManualBurn_PlanWritesNothing: the plan shows both values, and only
// dry_run=false writes, to burn.v1 and nothing else.
func TestSetManualBurn_PlanWritesNothing(t *testing.T) {
	pf := &fakeSpending{burn: &apiv1.GetBurnResponse{Source: apiv1.BurnSource_BURN_SOURCE_UNKNOWN}}
	st := &fakeSettings{stored: `{"currency": "USD", "monthly_amount": "2000"}`}
	args := map[string]any{"monthly_amount": "2500.50", "currency": "THB"}
	text, isErr := callSpending(t, pf, st, "eye_set_manual_burn", args)
	if isErr || len(st.set) != 0 {
		t.Fatalf("a plan must not write: %v %s", st.set, text)
	}
	out := decodeObject(t, text)
	if out["current"] != "2000 USD a month" || out["new"] != "2500.50 THB a month" || out["dry_run"] != true {
		t.Errorf("plan = %v", out)
	}
	if len(pf.burnReqs) != 1 || pf.burnReqs[0].GetQuoteAssetId() != "THB" {
		t.Errorf("the plan must check the currency, got %v", pf.burnReqs)
	}

	args["dry_run"] = false
	if text, isErr = callSpending(t, pf, st, "eye_set_manual_burn", args); isErr {
		t.Fatal(text)
	}
	if len(st.set) != 1 || st.set[0].GetKey() != "burn.v1" || st.set[0].GetValue() != `{"monthly_amount":"2500.50","currency":"THB"}` {
		t.Errorf("written = %v", st.set)
	}
	if decodeObject(t, text)["burn_note"] == nil {
		t.Error("a commit must say which burn applies now")
	}

	if text, isErr = callSpending(t, pf, st, "eye_set_manual_burn", map[string]any{"clear": true, "dry_run": false}); isErr {
		t.Fatal(text)
	}
	if st.set[1].GetValue() != `{}` || decodeObject(t, text)["new"] != "not set" {
		t.Errorf("clear wrote %v", st.set[1])
	}
}

func TestSetManualBurn_Refusals(t *testing.T) {
	st := &fakeSettings{}
	for _, bad := range []map[string]any{
		{}, {"monthly_amount": "2500"}, {"currency": "USD"},
		{"monthly_amount": "0.00", "currency": "USD"}, {"monthly_amount": "-1", "currency": "USD"},
		{"monthly_amount": "1e3", "currency": "USD"}, {"monthly_amount": float64(2500), "currency": "USD"},
		{"clear": true, "monthly_amount": "2500", "currency": "USD"},
		// A value of the wrong type must not read as absent and clear the figure.
		{"clear": true, "currency": float64(123)}, {"clear": true, "monthly_amount": float64(1)}, {"clear": "yes"},
	} {
		bad["dry_run"] = false
		if text, isErr := callSpending(t, &fakeSpending{}, st, "eye_set_manual_burn", bad); !isErr {
			t.Errorf("%v must be refused, got %s", bad, text)
		}
	}
	unknown := &fakeSpending{burnErr: connect.NewError(connect.CodeNotFound, errors.New("no asset"))}
	text, isErr := callSpending(t, unknown, st, "eye_set_manual_burn", map[string]any{"monthly_amount": "1", "currency": "XXX", "dry_run": false})
	if !isErr || !strings.Contains(text, "not in the catalogue") {
		t.Errorf("an unknown currency must be refused, got %s", text)
	}
	if len(st.set) != 0 {
		t.Errorf("a refusal must not write, got %v", st.set)
	}

	// A stored setting nobody can read is what a write repairs.
	broken := &fakeSpending{burnErr: connect.NewError(connect.CodeFailedPrecondition, errors.New("unreadable"))}
	st.stored = `"2500"`
	text, isErr = callSpending(t, broken, st, "eye_set_manual_burn", map[string]any{"monthly_amount": "1", "currency": "USD"})
	if isErr || !strings.Contains(text, "unreadable:") {
		t.Errorf("an unreadable setting must be shown and replaceable, got %s", text)
	}
}

// TestSpendingReport_Par: what rests on par is shown in currency units and
// spoken, and nothing is said of it when nothing does.
func TestSpendingReport_Par(t *testing.T) {
	for _, events := range []int32{2, 0} {
		value := "0"
		if events > 0 {
			value = "1250"
		}
		pf := &fakeSpending{report: &apiv1.GetSpendingReportResponse{
			QuoteAssetId: "usd", ValueDecimals: 2, Value: "5000", UnclassifiedValue: "0", OneOffValue: "0",
			ParEvents: events, ParValue: value,
			Rows: []*apiv1.SpendingReportRow{
				{Month: month(5), Value: "5000", OneOffValue: "0", Events: 3, ParEvents: events, ParValue: value},
			},
		}}
		text, isErr := callSpending(t, pf, nil, "eye_spending_report", map[string]any{
			"from": "2026-05-01T00:00:00Z", "to": "2026-06-01T00:00:00Z",
		})
		if isErr {
			t.Fatal(text)
		}
		out := decodeObject(t, text)
		row := out["rows_human"].([]any)[0].(map[string]any)
		note := out["spending_note"].(string)
		if events == 0 {
			for _, m := range []map[string]any{out, row} {
				if m["par_events"] != nil || m["par_value_human"] != nil {
					t.Errorf("no par fields expected: %v", m)
				}
			}
			if strings.Contains(note, "par") {
				t.Errorf("note speaks of par: %s", note)
			}
			continue
		}
		for _, m := range []map[string]any{out, row} {
			if m["par_events"] != float64(2) || m["par_value_human"] != "12.5" {
				t.Errorf("par fields = %v", m)
			}
		}
		wantAll(t, note, "12.5 USD of the total rests on 2 outflow(s) of stablecoins valued at par", "lost its peg")
	}
}

// TestGetBurn_Par: the months and the observed average say what rests on par,
// and stay silent when nothing does.
func TestGetBurn_Par(t *testing.T) {
	for _, events := range []int32{3, 0} {
		value := "0"
		if events > 0 {
			value = "2500"
		}
		months := testBurnMonths()
		months[1].ParEvents, months[1].ParValue = events, value
		pf := &fakeSpending{burn: &apiv1.GetBurnResponse{
			QuoteAssetId: "usd", ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_OBSERVED, CoveredMonths: 4, Months: months,
			MonthlyValue: new("10000"), ObservedMonthlyValue: new("10000"), ObservedUnclassifiedShare: new("0"),
			ObservedParEvents: events, ObservedParValue: new(value),
		}}
		text, isErr := callSpending(t, pf, nil, "eye_get_burn", nil)
		if isErr {
			t.Fatal(text)
		}
		out := decodeObject(t, text)
		covered := out["months_human"].([]any)[1].(map[string]any)
		note := out["burn_note"].(string)
		if events == 0 {
			if covered["par_events"] != nil || covered["par_value_human"] != nil ||
				out["observed_par_events"] != nil || out["observed_par_value_human"] != nil || strings.Contains(note, "at par") {
				t.Errorf("nothing rests on par: %v", out)
			}
			continue
		}
		if covered["par_events"] != float64(3) || covered["par_value_human"] != "25" ||
			out["observed_par_events"] != float64(3) || out["observed_par_value_human"] != "25" {
			t.Errorf("par fields = %v", out)
		}
		wantAll(t, note, "25 USD a month of the observed average rests on stablecoins valued at par", "3 outflow(s)", "lost its peg")
	}
}

// TestPossibleSwaps: money that may be the user's own is in currency units and
// spoken in both answers; none found is silent, and no search is not "none".
func TestPossibleSwaps(t *testing.T) {
	for name, tc := range map[string]struct {
		swaps  *apiv1.PossibleSwaps
		want   string
		silent string
	}{
		"found":      {&apiv1.PossibleSwaps{Events: 2, Value: "3000", UnvaluedEvents: 1}, "30 USD of the spending of", "did not look"},
		"none found": {&apiv1.PossibleSwaps{Value: "0"}, "", "MAY BE"},
		"no search":  {nil, "did not look for cross-chain swaps", "MAY BE"},
	} {
		months := testBurnMonths()
		months[1].PossibleSwaps, months[1].SkippedMovements = tc.swaps, 3
		pf := &fakeSpending{
			report: &apiv1.GetSpendingReportResponse{ValueDecimals: 2, Value: "5000", UnclassifiedValue: "0", PossibleSwaps: tc.swaps},
			burn: &apiv1.GetBurnResponse{
				ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_OBSERVED, CoveredMonths: 4, Months: months,
				MonthlyValue: new("10000"), ObservedMonthlyValue: new("10000"), ObservedUnclassifiedShare: new("0"), PossibleSwaps: tc.swaps,
			},
		}
		if tc.swaps.GetEvents() > 0 {
			pf.burn.ObservedPossibleSwapValue = new("750")
		}
		for tool, noteField := range map[string]string{"eye_spending_report": "spending_note", "eye_get_burn": "burn_note"} {
			text, isErr := callSpending(t, pf, nil, tool, map[string]any{"from": "2026-05-01T00:00:00Z", "to": "2026-06-01T00:00:00Z"})
			if isErr {
				t.Fatal(text)
			}
			out := decodeObject(t, text)
			note := out[noteField].(string)
			if !strings.Contains(note, tc.want) || strings.Contains(note, tc.silent) {
				t.Errorf("%s, %s: note = %s", name, tool, note)
			}
			got, shown := out["possible_swaps"].(map[string]any)
			if shown != (tc.swaps != nil) {
				t.Errorf("%s, %s: possible_swaps = %v", name, tool, out["possible_swaps"])
			}
			if name != "found" {
				continue
			}
			wantAll(t, note, "MAY BE THE USER'S OWN MONEY (2 outflows)", "still counted", "1 of these have a movement with no price")
			if got["value_human"] != "30" || got["value"] != nil || got["unvalued_events"] != float64(1) {
				t.Errorf("%s: possible_swaps = %v", tool, got)
			}
			if tool != "eye_get_burn" {
				continue
			}
			wantAll(t, note, "of the last 2 complete months", "7.5 USD a month of the observed average")
			month := out["months_human"].([]any)[1].(map[string]any)
			if month["skipped_movements"] != float64(3) || month["possible_swaps"].(map[string]any)["value_human"] != "30" ||
				out["observed_possible_swap_value_human"] != "7.5" {
				t.Errorf("burn = %v", out)
			}
		}
	}
}

// TestAddUnvalued_CutsOnlyUnpriceable: every price gap is listed; of the assets
// nothing prices only the ten with the most outflows are named.
func TestAddUnvalued_CutsOnlyUnpriceable(t *testing.T) {
	var unvalued []*apiv1.UnvaluedSpending
	for i := range 12 {
		unvalued = append(unvalued,
			&apiv1.UnvaluedSpending{Symbol: fmt.Sprintf("GAP%d", i), Events: 1, PriceGap: true},
			&apiv1.UnvaluedSpending{Symbol: fmt.Sprintf("SPAM%d", i), Events: 1})
	}
	unvalued = append(unvalued, &apiv1.UnvaluedSpending{Symbol: "OFTEN", Events: 5})
	extras := map[string]any{}
	addUnvalued(extras, unvalued)
	got := extras["unvalued"].(map[string]any)
	if n := len(got["price_gap"].([]map[string]any)); n != 12 {
		t.Errorf("price gaps listed = %d, want 12", n)
	}
	names := strings.Split(got["never_priced"].(string), ", ")
	if got["never_priced_count"] != 13 || len(names) != 10 || names[0] != "OFTEN (5)" || names[1] != "SPAM0 (1)" {
		t.Errorf("never priced = %v of %v", names, got["never_priced_count"])
	}
	wantAll(t, unvaluedPhrase(unvalued), "GAP11 (1)", "13 asset(s)", "17 unvalued", "names the 10 with the most")
}

// TestSpendingDescriptionsWarn: the rules for reporting a burn live in the
// descriptions, and so does the known flaw behind every figure.
func TestSpendingDescriptionsWarn(t *testing.T) {
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{}).ListTools()
	for name, wants := range map[string][]string{
		"eye_get_burn":                   {"NEVER quote a burn alone", "covered months", "UNKNOWN is an answer", "`unread`", parRule, crossChainSwapWarning},
		"eye_spending_report":            {"ARE in the sum", parRule, crossChainSwapWarning},
		"eye_list_unclassified_outflows": {crossChainSwapWarning},
		"eye_classify_outflows":          {"replaced but not withdrawn"},
	} {
		wantAll(t, tools[name].Tool.Description, wants...)
	}
	for name := range tools {
		if strings.Contains(name, "setting") || strings.Contains(name, "backfill") {
			t.Errorf("%s must not be exposed", name)
		}
	}
}

// A stored value the backend refuses must be shown as it is, not as "not set".
func TestParseManualBurn_AsStrictAsTheBackend(t *testing.T) {
	for _, raw := range []string{
		``, `null`, `"2500"`, `{"montly_amount":"2500","currency":"USD"}`, `{"monthly_amount":2500,"currency":"USD"}`,
		`{"monthly_amount":"2500"}`, `{"currency":"USD"}`, `{"monthly_amount":"0","currency":"USD"}`, `{"monthly_amount":"1e3","currency":"USD"}`,
	} {
		if v, err := parseManualBurn(raw); err == nil {
			t.Errorf("%s must be refused, got %v", raw, v)
		}
	}
	if v, err := parseManualBurn(`{}`); err != nil || v.isSet() {
		t.Errorf("an empty object means none is set, got %v, %v", v, err)
	}
	if v, err := parseManualBurn(`{"monthly_amount":"2500.50","currency":" USD "}`); err != nil || v.describe() != "2500.50 USD a month" {
		t.Errorf("got %v, %v", v, err)
	}
}
