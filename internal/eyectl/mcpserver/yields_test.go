package mcpserver

import (
	"context"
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

type fakeYields struct {
	apiv1connect.MarketDataServiceClient
	rates     *apiv1.GetYieldRatesResponse
	alerts    *apiv1.GetYieldAlertsResponse
	ratesReq  *apiv1.GetYieldRatesRequest
	alertsReq *apiv1.GetYieldAlertsRequest
}

func (f *fakeYields) GetYieldRates(_ context.Context, r *connect.Request[apiv1.GetYieldRatesRequest]) (*connect.Response[apiv1.GetYieldRatesResponse], error) {
	f.ratesReq = r.Msg
	return connect.NewResponse(f.rates), nil
}

func (f *fakeYields) GetYieldAlerts(_ context.Context, r *connect.Request[apiv1.GetYieldAlertsRequest]) (*connect.Response[apiv1.GetYieldAlertsResponse], error) {
	f.alertsReq = r.Msg
	return connect.NewResponse(f.alerts), nil
}

var yieldDay = time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)

func callYields(t *testing.T, f *fakeYields, name string, args map[string]any) (string, bool) {
	t.Helper()
	was := now
	now = func() time.Time { return yieldDay.Add(3 * 24 * time.Hour) }
	t.Cleanup(func() { now = was })
	res, err := New(config.Config{}, &backend.Clients{MarketData: f}).ListTools()[name].Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

func testPool(name string, change func(*apiv1.YieldRate, *apiv1.DefiPool)) *apiv1.YieldRate {
	pool := &apiv1.DefiPool{Chain: "Ethereum", Protocol: "lender", SizeUsd: "90000000", BaseRate: new("4.1")}
	r := &apiv1.YieldRate{
		Id: "id-" + name, Kind: apiv1.YieldKind_YIELD_KIND_STABLECOIN, Source: "defillama", Name: name,
		Currency: new("USD"), Rate: new("4.1"), ReadAt: timestamppb.New(yieldDay), Details: &apiv1.YieldRate_Pool{Pool: pool},
		Premium: &apiv1.Premium{Basis: apiv1.RiskFreeBasis_RISK_FREE_BASIS_US_TREASURY_3M, RiskFreeRate: "3.7", Points: "0.4"},
	}
	if change != nil {
		change(r, pool)
	}
	return r
}

func testBond(name string, change func(*apiv1.YieldRate, *apiv1.Bond)) *apiv1.YieldRate {
	bond := &apiv1.Bond{Isin: new("RU000" + name), MaturityDate: new("2028-01-20")}
	r := &apiv1.YieldRate{
		Id: name, Kind: apiv1.YieldKind_YIELD_KIND_CORPORATE_BOND, Source: "tinvest", Name: name, Currency: new("RUB"),
		Rate: new("17.2"), ReadAt: timestamppb.New(yieldDay), ObservationDate: new("2026-06-12"), Details: &apiv1.YieldRate_Bond{Bond: bond},
	}
	if change != nil {
		change(r, bond)
	}
	return r
}

func testRates(rates ...*apiv1.YieldRate) *apiv1.GetYieldRatesResponse {
	return &apiv1.GetYieldRatesResponse{
		Rates: rates, MinSizeUsd: "50000000",
		Sources: []*apiv1.YieldSource{{Source: "defillama", Available: true, ReadAt: timestamppb.New(yieldDay)}},
		Groups:  []*apiv1.YieldGroup{{Kind: apiv1.YieldKind_YIELD_KIND_STABLECOIN, Count: 94, MedianRate: new("3.9")}},
	}
}

func callRates(t *testing.T, resp *apiv1.GetYieldRatesResponse, args map[string]any) (out map[string]any, note string) {
	t.Helper()
	text, isErr := callYields(t, &fakeYields{rates: resp}, "eye_get_yield_rates", args)
	if isErr {
		t.Fatal(text)
	}
	out = decodeObject(t, text)
	return out, out["yield_note"].(string)
}

func firstRow(out map[string]any) map[string]any {
	return out["kinds"].([]any)[0].(map[string]any)["rates"].([]any)[0].(map[string]any)
}

func TestYieldRates_Row(t *testing.T) {
	out, note := callRates(t, testRates(testPool("USDC", nil)), nil)
	kind := out["kinds"].([]any)[0].(map[string]any)
	if kind["kind"] != "stablecoin" || kind["total"] != float64(1) || kind["median_rate"] != "3.9" || kind["median_over"] != "94 pools" {
		t.Errorf("kind = %v", kind)
	}
	row := firstRow(out)
	for field, want := range map[string]any{
		"rate": "4.1", "base_rate": "4.1", "currency": "USD", "premium_points": "0.4", "risk_free_rate": "3.7",
		"premium_over": "us_treasury_3m", "size_usd": "90000000", "as_of": "2026-06-15T09:00:00Z", "chain": "Ethereum",
	} {
		if row[field] != want {
			t.Errorf("%s = %v, want %v", field, row[field], want)
		}
	}
	for _, absent := range []string{"reward_rate", "marks", "no_premium"} {
		if v, ok := row[absent]; ok {
			t.Errorf("%s = %v, want it absent", absent, v)
		}
	}
	wantAll(t, note, "sign of risk", "not", "advice", "different currencies do not compare")
	for _, silent := range []string{"STALE", "NO DATA", "UNUSUALLY", "REWARD", "NO PREMIUM"} {
		if strings.Contains(note, silent) {
			t.Errorf("a healthy answer says %s: %s", silent, note)
		}
	}
}

// TestYieldRates_NoteNamesEveryReasonForCare: each fact is in the note and in the
// marks of its row.
func TestYieldRates_NoteNamesEveryReasonForCare(t *testing.T) {
	for name, tc := range map[string]struct {
		rate *apiv1.YieldRate
		mark string
		want string
	}{
		"unusually high": {testPool("HOT", func(_ *apiv1.YieldRate, p *apiv1.DefiPool) { p.UnusuallyHigh = true }),
			"unusually_high", "1 rate UNUSUALLY HIGH for their kind, a sign of risk: HOT at lender on Ethereum"},
		"rewards": {testPool("RWD", func(_ *apiv1.YieldRate, p *apiv1.DefiPool) { p.MostlyRewards = true }),
			"mostly_rewards", "paid MOSTLY IN REWARD TOKENS, which can stop or lose their price: RWD at lender"},
		"gone": {testPool("GONE", func(r *apiv1.YieldRate, _ *apiv1.DefiPool) { r.NotFound = true }),
			"not_found", "NO LONGER LISTED"},
		"high premium": {testBond("BIG", func(_ *apiv1.YieldRate, b *apiv1.Bond) { b.HighPremium = new(true) }),
			"high_premium", "premium above this instance's limit, a sign of risk: BIG"},
		"unconfirmed": {testBond("UNC", func(_ *apiv1.YieldRate, b *apiv1.Bond) { b.TermsUnconfirmed = true }),
			"terms_unconfirmed", "terms the exchange has not confirmed"},
		"amortizing": {testBond("AMO", func(_ *apiv1.YieldRate, b *apiv1.Bond) { b.Amortizing = true }),
			"amortizing", "repaying the nominal in parts: AMO"},
	} {
		// Behind the cut as well: the note must not lose what the rows lost.
		for _, hidden := range []bool{false, true} {
			rates := []*apiv1.YieldRate{tc.rate}
			if hidden {
				first := testPool("PLAIN", nil)
				first.Kind = tc.rate.GetKind()
				rates = []*apiv1.YieldRate{first, tc.rate}
			}
			out, note := callRates(t, testRates(rates...), map[string]any{"limit": float64(1)})
			if !strings.Contains(note, tc.want) {
				t.Errorf("%s (hidden=%v): %q not in %s", name, hidden, tc.want, note)
			}
			if marks, _ := firstRow(out)["marks"].([]any); !hidden && (len(marks) != 1 || marks[0] != tc.mark) {
				t.Errorf("%s: marks = %v", name, marks)
			}
		}
	}
}

func TestYieldRates_StaleAndUnavailableSources(t *testing.T) {
	resp := testRates(testPool("USDC", nil))
	resp.Sources[0].RefreshFailed = true
	resp.Sources = append(resp.Sources, &apiv1.YieldSource{Source: "tinvest", UnavailableReason: new("no account")})
	resp.Sources = append(resp.Sources, &apiv1.YieldSource{Source: "moex", TurnedOff: true, UnavailableReason: new("turned off in this instance's settings")})
	out, note := callRates(t, resp, nil)
	wantAll(t, note, "TURNED OFF in this instance's settings: moex")
	if strings.Contains(note, "NO DATA from moex") {
		t.Errorf("a source turned off reads as a failure: %s", note)
	}
	wantAll(t, note, "STALE: defillama", "from 2026-06-15T09:00:00Z (3 days ago)", "NO DATA from tinvest (no account)",
		"No rate matches for: liquid_staking, us_treasury, money_market, ofz, corporate_bond")
	sources := out["sources"].([]any)
	if first := sources[0].(map[string]any); first["refresh_failed"] != true || first["available"] != true {
		t.Errorf("sources = %v", sources)
	}
	if second := sources[1].(map[string]any); second["available"] != false || second["unavailable_reason"] != "no account" {
		t.Errorf("sources = %v", sources)
	}
}

func TestYieldRates_StakingUnread(t *testing.T) {
	resp := testRates(testPool("USDC", nil))
	resp.Sources[0].UnreadKinds = []apiv1.YieldKind{apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING}
	out, note := callRates(t, resp, nil)
	wantAll(t, note, "NOT READ IN FULL: liquid_staking of defillama")
	if strings.Contains(note, "STALE") {
		t.Errorf("the other rates are current: %s", note)
	}
	if unread := out["sources"].([]any)[0].(map[string]any)["unread_kinds"].([]any); len(unread) != 1 || unread[0] != "liquid_staking" {
		t.Errorf("unread_kinds = %v", unread)
	}

	resp.Sources[0].RefreshFailed = true
	_, note = callRates(t, resp, nil)
	wantAll(t, note, "NOT READ IN FULL: liquid_staking of defillama", "STALE: defillama")
}

// TestYieldRates_PartStillBeingRead: a publisher that is slow is not called stale, and
// the words about recorded pools are not said of it.
func TestYieldRates_PartStillBeingRead(t *testing.T) {
	resp := testRates(testPool("USDC", nil))
	resp.Sources = append(resp.Sources, &apiv1.YieldSource{Source: "fred", Available: true, UnreadKinds: []apiv1.YieldKind{apiv1.YieldKind_YIELD_KIND_US_TREASURY}})
	_, note := callRates(t, resp, nil)
	wantAll(t, note, "NOT READ IN FULL: us_treasury of fred. The rest is still being read")
	if strings.Contains(note, "STALE") || strings.Contains(note, "had recorded") {
		t.Errorf("note = %s", note)
	}

	// With nothing of it read, one sentence says so.
	resp.Sources[1].Available, resp.Sources[1].UnavailableReason = false, new("not read yet")
	_, note = callRates(t, resp, nil)
	wantAll(t, note, "NO DATA from fred (not read yet)")
	if strings.Contains(note, "NOT READ IN FULL") {
		t.Errorf("note = %s", note)
	}
}

// TestYieldRates_NoPremiumSaysWhy: a missing premium always has a reason, and no
// number stands in for it.
func TestYieldRates_NoPremiumSaysWhy(t *testing.T) {
	for want, rate := range map[string]*apiv1.YieldRate{
		"the exchange has not confirmed the bond's terms": testBond("A", func(_ *apiv1.YieldRate, b *apiv1.Bond) { b.TermsUnconfirmed = true }),
		"the nominal is repaid in parts":                  testBond("B", func(_ *apiv1.YieldRate, b *apiv1.Bond) { b.Amortizing = true }),
		"the term is not known":                           testBond("C", nil),
		"the risk-free rate in RUB was not read":          testBond("D", func(_ *apiv1.YieldRate, b *apiv1.Bond) { b.TermDays = new(uint32(90)) }),
		"the source states no rate":                       testPool("E", func(r *apiv1.YieldRate, _ *apiv1.DefiPool) { r.Rate, r.Premium = nil, nil }),
		"there is no risk-free rate in EUR":               testPool("F", func(r *apiv1.YieldRate, _ *apiv1.DefiPool) { r.Currency, r.Premium = new("EUR"), nil }),
		"the source does not settle the currency":         testPool("G", func(r *apiv1.YieldRate, _ *apiv1.DefiPool) { r.Currency, r.Premium = nil, nil }),
		"it is earned in a coin": testPool("H", func(r *apiv1.YieldRate, _ *apiv1.DefiPool) {
			r.Kind, r.Currency, r.Premium = apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING, nil, nil
		}),
	} {
		out, note := callRates(t, testRates(rate), nil)
		row := firstRow(out)
		if why, _ := row["no_premium"].(string); !strings.Contains(why, want) || row["premium_points"] != nil {
			t.Errorf("%s: row = %v", want, row)
		}
		wantAll(t, note, "NO PREMIUM, which is not a premium of zero: 1 because", want)
	}
}

// TestYieldRates_BondDates: the offer is shown with the yield it cuts short, and
// the date of the value is the publisher's.
func TestYieldRates_BondDates(t *testing.T) {
	out, _ := callRates(t, testRates(testBond("OFR", func(_ *apiv1.YieldRate, b *apiv1.Bond) {
		b.OfferDate, b.YieldToDate, b.TermDays = new("2027-02-01"), new("2027-02-01"), new(uint32(231))
	})), nil)
	row := firstRow(out)
	if row["offer_date"] != "2027-02-01" || row["yield_to_date"] != "2027-02-01" || row["maturity_date"] != "2028-01-20" ||
		row["term_days"] != float64(231) || row["as_of"] != "2026-06-12" {
		t.Errorf("row = %v", row)
	}
}

// TestYieldRates_DefaultFitsAnAgent: a full market answers a call without
// arguments in a readable size, keeps the backend's order and counts the cut.
func TestYieldRates_DefaultFitsAnAgent(t *testing.T) {
	resp := testRates()
	add := func(kind apiv1.YieldKind, n int, make func(name string) *apiv1.YieldRate) {
		for i := range n {
			r := make(fmt.Sprintf("SOME-LONG-INSTRUMENT-NAME-%03d", i))
			r.Kind, r.Id = kind, fmt.Sprintf("747c1d2a-c668-4682-b9f9-296708a3%04d", i)
			resp.Rates = append(resp.Rates, r)
		}
	}
	pool := func(name string) *apiv1.YieldRate {
		return testPool(name, func(_ *apiv1.YieldRate, p *apiv1.DefiPool) {
			p.Note, p.RewardRate, p.MostlyRewards, p.UnusuallyHigh = new("a note of the source about it"), new("3.21"), true, true
		})
	}
	bond := func(name string) *apiv1.YieldRate {
		return testBond(name, func(_ *apiv1.YieldRate, b *apiv1.Bond) { b.TermsUnconfirmed, b.CallDate = true, new("2027-02-01") })
	}
	add(apiv1.YieldKind_YIELD_KIND_STABLECOIN, 94, pool)
	add(apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING, 20, pool)
	add(apiv1.YieldKind_YIELD_KIND_US_TREASURY, 6, bond)
	add(apiv1.YieldKind_YIELD_KIND_MONEY_MARKET, 1, bond)
	add(apiv1.YieldKind_YIELD_KIND_OFZ, 40, bond)
	add(apiv1.YieldKind_YIELD_KIND_CORPORATE_BOND, 400, bond)

	text, _ := callYields(t, &fakeYields{rates: resp}, "eye_get_yield_rates", nil)
	if t.Logf("default answer: %d bytes", len(text)); len(text) > 25_000 {
		t.Errorf("the default answer takes %d bytes", len(text))
	}
	out := decodeObject(t, text)
	wantAll(t, out["yield_note"].(string), "10 of 94 stablecoin", "10 of 20 liquid_staking", "10 of 40 ofz", "10 of 400 corporate_bond", "and 104 more")
	if note := out["yield_note"].(string); strings.Contains(note, "of 6 us_treasury") {
		t.Errorf("an uncut kind is called cut: %s", note)
	}
	if row := firstRow(out); row["name"] != "SOME-LONG-INSTRUMENT-NAME-000" {
		t.Errorf("first row = %v", row["name"])
	}

	out, note := callRates(t, resp, map[string]any{"limit": float64(500), "kinds": []any{"corporate_bond"}})
	if strings.Contains(note, "Shown are only") {
		t.Errorf("nothing is cut, but the note says so: %s", note)
	}
	kinds := out["kinds"].([]any)
	if last := kinds[len(kinds)-1].(map[string]any); last["shown"] != float64(400) {
		t.Errorf("shown = %v", last["shown"])
	}
}

func TestYieldRates_Request(t *testing.T) {
	f := &fakeYields{rates: testRates()}
	text, isErr := callYields(t, f, "eye_get_yield_rates", map[string]any{
		"kinds": []any{"ofz", "stablecoin"}, "chains": []any{"Ethereum"}, "protocols": []any{"aave-v3"}, "min_size_usd": "1000000",
	})
	if isErr {
		t.Fatal(text)
	}
	r := f.ratesReq
	if len(r.GetKinds()) != 2 || r.GetKinds()[0] != apiv1.YieldKind_YIELD_KIND_OFZ || r.GetChains()[0] != "Ethereum" ||
		r.GetProtocols()[0] != "aave-v3" || r.GetMinSizeUsd() != "1000000" {
		t.Errorf("request = %v", r)
	}
	// A filter by chain leaves bonds out by itself: they are not missing.
	if strings.Contains(text, "No rate matches for: stablecoin, ofz") || !strings.Contains(text, "No rate matches for: stablecoin.") {
		t.Errorf("answer = %s", text)
	}

	f = &fakeYields{rates: testRates()}
	callYields(t, f, "eye_get_yield_rates", nil)
	if f.ratesReq.MinSizeUsd != nil || len(f.ratesReq.GetKinds()) != 0 {
		t.Errorf("a call without arguments asks %v", f.ratesReq)
	}
	// Read as absent, each of these would answer a question nobody asked.
	for _, args := range []map[string]any{
		{"kinds": "ofz"}, {"kinds": []any{"junk"}}, {"kinds": []any{""}}, {"chains": "Ethereum"},
		{"min_size_usd": float64(5)}, {"limit": float64(0)}, {"limit": 1.5}, {"limit": "many"},
	} {
		f := &fakeYields{rates: testRates()}
		if text, isErr := callYields(t, f, "eye_get_yield_rates", args); !isErr || f.ratesReq != nil {
			t.Errorf("%v is not refused: %s", args, text)
		}
	}
}

func rateJump(pool string) *apiv1.YieldAlert {
	return &apiv1.YieldAlert{
		Kind: apiv1.YieldAlertKind_YIELD_ALERT_KIND_RATE_JUMP, PoolId: pool, PoolKind: apiv1.YieldKind_YIELD_KIND_STABLECOIN,
		Name: "USDC", Chain: "Base", Protocol: "lender", StartedOn: "2026-06-14", LastCheckedOn: "2026-06-15", RaisedAt: timestamppb.New(yieldDay),
		Measure: &apiv1.YieldAlertMeasure{Figures: &apiv1.YieldAlertMeasure_Rate{Rate: &apiv1.PoolRateJump{
			BaseRate: "9.5", MeanRate: "4.0", Points: "5.5", MeanFromPublisher: true}}},
	}
}

func outflow(pool string, change1d, change7d *string, coins bool) *apiv1.YieldAlert {
	a := rateJump(pool)
	a.Kind = apiv1.YieldAlertKind_YIELD_ALERT_KIND_OUTFLOW
	measured := apiv1.OutflowMeasure_OUTFLOW_MEASURE_SIZE
	if coins {
		measured = apiv1.OutflowMeasure_OUTFLOW_MEASURE_COINS
	}
	a.Measure = &apiv1.YieldAlertMeasure{Figures: &apiv1.YieldAlertMeasure_Outflow{Outflow: &apiv1.PoolOutflow{
		Change_1DPercent: change1d, Change_7DPercent: change7d, InCoins: coins, Measured: measured}}}
	return a
}

func callAlerts(t *testing.T, resp *apiv1.GetYieldAlertsResponse, args map[string]any) (map[string]any, string) {
	t.Helper()
	text, isErr := callYields(t, &fakeYields{alerts: resp}, "eye_get_yield_alerts", args)
	if isErr {
		t.Fatal(text)
	}
	out := decodeObject(t, text)
	return out, out["alert_note"].(string)
}

func TestYieldAlerts_Rows(t *testing.T) {
	ended := outflow("p2", nil, new("-31.5"), true)
	ended.EndedOn, ended.EndedBecause = new("2026-06-15"), apiv1.YieldAlertEnd_YIELD_ALERT_END_MEASURE_CHANGED
	out, note := callAlerts(t, &apiv1.GetYieldAlertsResponse{
		CheckedOn: new("2026-06-15"), Alerts: []*apiv1.YieldAlert{rateJump("p1"), ended},
		Checks: []*apiv1.YieldAlertCheck{{
			PoolId: "p1", Kind: apiv1.YieldAlertKind_YIELD_ALERT_KIND_RATE_JUMP, State: apiv1.YieldAlertState_YIELD_ALERT_STATE_ORDINARY,
			Measure: &apiv1.YieldAlertMeasure{Figures: &apiv1.YieldAlertMeasure_Rate{Rate: &apiv1.PoolRateJump{BaseRate: "4.2", MeanRate: "4.1", Points: "0.1"}}},
		}, {
			PoolId: "p2", Kind: apiv1.YieldAlertKind_YIELD_ALERT_KIND_OUTFLOW, State: apiv1.YieldAlertState_YIELD_ALERT_STATE_OVER_LIMIT,
		}},
	}, map[string]any{"include_ended": true})
	rows := out["alerts"].([]any)
	jump, fall := rows[0].(map[string]any), rows[1].(map[string]any)
	if start := jump["at_start"].(map[string]any); jump["kind"] != "rate_jump" || jump["open"] != true ||
		start["points_from_mean"] != "5.5" || start["mean_from_publisher"] != true {
		t.Errorf("jump = %v", jump)
	}
	if latest := jump["latest"].(map[string]any); latest["state"] != "ordinary" || latest["figures"].(map[string]any)["base_rate"] != "4.2" {
		t.Errorf("latest = %v", latest)
	}
	start := fall["at_start"].(map[string]any)
	if fall["open"] != false || fall["ended_on"] != "2026-06-15" || start["change_7d_percent"] != "-31.5" || start["measured"] != "coins" || fall["ended_because"] != "measure_changed" {
		t.Errorf("fall = %v", fall)
	}
	if v, ok := fall["latest"]; ok {
		t.Errorf("an event that is over has a latest check: %v", v)
	}
	if v, ok := start["change_1d_percent"]; ok {
		t.Errorf("a day that was not measured has the change %v", v)
	}
	wantAll(t, note, "Last checked: 2026-06-15", "2 alerts (open or ended, raised in the last 30 days): 1 outflow, 1 rate jump; 1 ended",
		"did not end by a measured return to normal: measure_changed: 1", "does not say where the money went")
	if strings.Contains(note, "new loans") || strings.Contains(note, "NOBODY CHECKS") {
		t.Errorf("note = %s", note)
	}
}

// TestYieldAlerts_Measure: an outflow by deposits is not explained away by new
// loans, one by size may be, and an ordinary end needs no remark.
func TestYieldAlerts_Measure(t *testing.T) {
	bySize, byDeposits := outflow("p1", new("-12"), nil, false), outflow("p2", new("-12"), nil, false)
	byDeposits.GetMeasure().GetOutflow().Measured = apiv1.OutflowMeasure_OUTFLOW_MEASURE_DEPOSITS
	byDeposits.EndedOn, byDeposits.EndedBecause = new("2026-06-15"), apiv1.YieldAlertEnd_YIELD_ALERT_END_ORDINARY
	out, note := callAlerts(t, &apiv1.GetYieldAlertsResponse{CheckedOn: new("2026-06-15"), Alerts: []*apiv1.YieldAlert{bySize, byDeposits}}, nil)
	for i, want := range []string{"size", "deposits"} {
		if got := out["alerts"].([]any)[i].(map[string]any)["at_start"].(map[string]any)["measured"]; got != want {
			t.Errorf("measured = %v, want %s", got, want)
		}
	}
	wantAll(t, note, "1 outflow counted in the size of the pool", "new loans",
		"NOBODY CHECKS for rate_jump", "NOBODY CHECKS for outflow")
	if strings.Contains(note, "return to normal") {
		t.Errorf("an ordinary end is remarked on: %s", note)
	}
}

// TestYieldAlerts_SilenceIsNotCalm: an empty list says what stands behind it.
func TestYieldAlerts_SilenceIsNotCalm(t *testing.T) {
	check := func(kind apiv1.YieldAlertKind, state apiv1.YieldAlertState, reason string) *apiv1.YieldAlertCheck {
		c := &apiv1.YieldAlertCheck{Kind: kind, State: state}
		if reason != "" {
			c.Reason = &reason
		}
		return c
	}
	const out, jump = apiv1.YieldAlertKind_YIELD_ALERT_KIND_OUTFLOW, apiv1.YieldAlertKind_YIELD_ALERT_KIND_RATE_JUMP
	resp := &apiv1.GetYieldAlertsResponse{CheckedOn: new("2026-06-15"), Stale: true, Checks: []*apiv1.YieldAlertCheck{
		check(out, apiv1.YieldAlertState_YIELD_ALERT_STATE_NOT_ENOUGH_DATA, "fewer than 7 days on record"),
		check(jump, apiv1.YieldAlertState_YIELD_ALERT_STATE_ORDINARY, ""),
		check(out, apiv1.YieldAlertState_YIELD_ALERT_STATE_OVER_LIMIT, ""),
		check(out, apiv1.YieldAlertState(99), ""),
	}}
	answer, note := callAlerts(t, resp, nil)
	wantAll(t, note, "STALE: the last recorded day is 2026-06-15", "No alert (open now)",
		"NOT MEASURED for outflow: 2 of 3 pools (fewer than 7 days on record: 1; no reason given: 1)")
	if strings.Contains(note, "NOT MEASURED for rate_jump") {
		t.Errorf("note = %s", note)
	}
	checks := answer["checks"].([]any)
	first := checks[0].(map[string]any)
	if len(checks) != 2 || first["over_limit"] != float64(1) || first["ordinary"] != float64(0) || first["not_enough_data"] != float64(2) {
		t.Errorf("checks = %v", checks)
	}

	answer, note = callAlerts(t, &apiv1.GetYieldAlertsResponse{Stale: true}, nil)
	wantAll(t, note, "NOTHING IS ON RECORD")
	if answer["stale"] != true || answer["alerts_total"] != float64(0) {
		t.Errorf("answer = %v", answer)
	}
	if healthy, _ := callAlerts(t, &apiv1.GetYieldAlertsResponse{CheckedOn: new("2026-06-15")}, nil); healthy["stale"] != false {
		t.Errorf("a false stale is not printed: %v", healthy)
	}
}

func TestYieldAlerts_Request(t *testing.T) {
	f := &fakeYields{alerts: &apiv1.GetYieldAlertsResponse{CheckedOn: new("2026-06-15")}}
	text, _ := callYields(t, f, "eye_get_yield_alerts", map[string]any{"raised_since": "2026-06-14T00:00:00Z"})
	if f.alertsReq.GetIncludeEnded() || f.alertsReq.GetRaisedSince().AsTime().Day() != 14 {
		t.Errorf("request = %v", f.alertsReq)
	}
	wantAll(t, text, "raised since 2026-06-14T00:00:00Z", "pass include_ended=true")
	text, _ = callYields(t, f, "eye_get_yield_alerts", map[string]any{"raised_since": "2026-06-14T00:00:00Z", "include_ended": true})
	if !f.alertsReq.GetIncludeEnded() || strings.Contains(text, "NOT listed") {
		t.Errorf("request = %v, answer %s", f.alertsReq, text)
	}
	for _, args := range []map[string]any{{"include_ended": "yes"}, {"raised_since": "yesterday"}, {"raised_since": float64(1)}, {"limit": float64(-1)}} {
		f := &fakeYields{alerts: &apiv1.GetYieldAlertsResponse{}}
		if text, isErr := callYields(t, f, "eye_get_yield_alerts", args); !isErr || f.alertsReq != nil {
			t.Errorf("%v is not refused: %s", args, text)
		}
	}
}

// TestYieldAlerts_DefaultFitsAnAgent: the backend sends two checks for every
// pool; they come back as counts, and a long list of alerts is cut and counted.
func TestYieldAlerts_DefaultFitsAnAgent(t *testing.T) {
	resp := &apiv1.GetYieldAlertsResponse{CheckedOn: new("2026-06-15")}
	for i := range 120 {
		pool := fmt.Sprintf("747c1d2a-c668-4682-b9f9-296708a3%04d", i)
		resp.Alerts = append(resp.Alerts, outflow(pool, new("-12.34"), new("-23.45"), false))
		for _, a := range []*apiv1.YieldAlert{rateJump(pool), outflow(pool, new("-1.23"), new("-2.34"), false)} {
			resp.Checks = append(resp.Checks, &apiv1.YieldAlertCheck{PoolId: pool, Kind: a.GetKind(),
				State: apiv1.YieldAlertState_YIELD_ALERT_STATE_NOT_ENOUGH_DATA, Reason: new("fewer than 7 days on record"), Measure: a.GetMeasure()})
		}
	}
	text, _ := callYields(t, &fakeYields{alerts: resp}, "eye_get_yield_alerts", nil)
	if t.Logf("default answer: %d bytes", len(text)); len(text) > 13_000 {
		t.Errorf("the default answer takes %d bytes", len(text))
	}
	out := decodeObject(t, text)
	if len(out["alerts"].([]any)) != 20 || out["alerts_total"] != float64(120) {
		t.Errorf("shown %d of %v", len(out["alerts"].([]any)), out["alerts_total"])
	}
	wantAll(t, out["alert_note"].(string), "120 alerts", "Shown are the newest 20")
}

// TestYieldDescriptionsDoNotAdvise: the warnings that make the tools an
// observation and not a recommendation.
func TestYieldDescriptionsDoNotAdvise(t *testing.T) {
	tools := New(config.Config{}, &backend.Clients{}).ListTools()
	wantAll(t, tools["eye_get_yield_rates"].Tool.Description, "A HIGH RATE IS A SIGN OF RISK", "never advises where to invest", "do not rank by rate")
	wantAll(t, tools["eye_get_yield_alerts"].Tool.Description, "not advice", "include_ended=true", "does not mean that all is well")
}
