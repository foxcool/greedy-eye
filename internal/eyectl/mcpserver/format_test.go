package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestCoverageNote_NamesWhatIsMissing: the counts are in the response already,
// but a number in a nested field is easy to summarise past. The sentence has to
// carry the number that is missing and the instruction to qualify the total.
func TestCoverageNote_NamesWhatIsMissing(t *testing.T) {
	note := coverageNote(&apiv1.ValuationCoverage{
		PricedCount:   108,
		UnpricedCount: 131,
		Unpriced: []*apiv1.UnpricedHolding{
			{Symbol: "AMB", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NO_QUOTE},
			{Symbol: "RADAR", Reason: apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET},
			{Symbol: "IDEX", Reason: apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET},
		},
		UnpricedTruncated: true,
	})

	for _, want := range []string{"108 of 239", "131 holding(s) are OUT of the total", "capped sample", "priced holdings only"} {
		if !strings.Contains(note, want) {
			t.Errorf("coverage note must contain %q, got: %s", want, note)
		}
	}
	if !strings.Contains(note, "of the 3 listed, 1 have no quote yet") || !strings.Contains(note, "2 have a quote with no market") {
		t.Errorf("reasons must be counted over the disclosed sample, got: %s", note)
	}
}

// TestCoverageNote_NeverPricedIsItsOwnClaim: production reported nine ETFs as
// "no quote at all" while asked_since sat in the field beside them — the note
// folded NEVER_PRICED into the default bucket. The two say different things
// about where the gap is, and the sentence a model quotes must keep them apart.
func TestCoverageNote_NeverPricedIsItsOwnClaim(t *testing.T) {
	note := coverageNote(&apiv1.ValuationCoverage{
		UnpricedCount: 2,
		Unpriced: []*apiv1.UnpricedHolding{
			{Symbol: "FXGD", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXRU", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
		},
	})

	if !strings.Contains(note, "2 have been asked of every source available and never answered") {
		t.Errorf("NEVER_PRICED must be stated as its own reason, got: %s", note)
	}
	if strings.Contains(note, "no quote yet") {
		t.Errorf("NEVER_PRICED must not be reported as an unasked asset, got: %s", note)
	}
	if !strings.Contains(note, "not a delisting verdict") {
		t.Errorf("silence from sources is evidence, not a verdict; the note must say so: %s", note)
	}
}

// TestCoverageNote_StaleIsInTheTotal: stale holdings are IN the total and
// unpriced ones are OUT of it. A reader who reads both as "missing" subtracts
// the same doubt twice, so the wording carries the direction explicitly.
func TestCoverageNote_StaleIsInTheTotal(t *testing.T) {
	note := coverageNote(&apiv1.ValuationCoverage{PricedCount: 40, StaleCount: 3})

	if !strings.Contains(note, "3 priced holding(s) are IN the total") {
		t.Errorf("stale holdings must be reported as included, got: %s", note)
	}
	if !strings.Contains(note, "do not subtract them a second time") {
		t.Errorf("the note must block double subtraction, got: %s", note)
	}
}

// TestCoverageNote_SilentWhenNothingIsStale: a "0 stale" clause trains the
// reader to skip the sentence on the day the number is not zero.
func TestCoverageNote_SilentWhenNothingIsStale(t *testing.T) {
	note := coverageNote(&apiv1.ValuationCoverage{PricedCount: 40})

	if strings.Contains(note, "stale") || strings.Contains(note, "IN the total") {
		t.Errorf("staleness must go unmentioned when nothing is stale, got: %s", note)
	}
}

// TestCoverageNote_DatesBothAxes: a price and an amount go stale independently
// and only the price has a sweep watching it. Naming one and omitting the other
// invites the reader to assume the omitted one is current.
func TestCoverageNote_DatesBothAxes(t *testing.T) {
	fixed := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = time.Now })

	note := coverageNote(&apiv1.ValuationCoverage{
		PricedCount: 85,
		PricesAsOf:  timestamppb.New(fixed.Add(-6 * time.Hour)),
		AmountsAsOf: timestamppb.New(fixed.Add(-14 * 24 * time.Hour)),
	})

	if !strings.Contains(note, "the oldest price behind it is from 2026-08-09T06:00:00Z (6 hours ago)") {
		t.Errorf("prices_as_of must be dated and aged, got: %s", note)
	}
	if !strings.Contains(note, "the quantities were last confirmed 2026-07-26T12:00:00Z (14 days ago)") {
		t.Errorf("amounts_as_of must be spoken alongside it, got: %s", note)
	}
}

// TestCoverageNote_SaysWhenNoSyncedAmountBacksTheTotal: amounts_as_of covers
// synced holdings only, so a portfolio kept entirely by hand leaves it unset.
// Dropping the clause would leave the sentence dating the price and silent about
// the quantities — exactly the omission it exists to close.
func TestCoverageNote_SaysWhenNoSyncedAmountBacksTheTotal(t *testing.T) {
	fixed := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = time.Now })

	note := coverageNote(&apiv1.ValuationCoverage{
		PricedCount: 3,
		PricesAsOf:  timestamppb.New(fixed.Add(-6 * time.Hour)),
		// AmountsAsOf unset: nothing in this total came from a sync.
	})

	if !strings.Contains(note, "no synced amount stands behind it") {
		t.Errorf("an absent amounts_as_of must be explained, not skipped, got: %s", note)
	}
	if !strings.Contains(note, "the oldest price behind it is from") {
		t.Errorf("the price axis is still dated, got: %s", note)
	}
}

// TestCoverageNote_FullCoverageStillSpeaks: a complete valuation says so. Silence
// would be indistinguishable from a tool that never checked.
func TestCoverageNote_FullCoverageStillSpeaks(t *testing.T) {
	note := coverageNote(&apiv1.ValuationCoverage{PricedCount: 12})
	if !strings.Contains(note, "all 12 holdings were priced") {
		t.Errorf("unexpected note: %s", note)
	}

	empty := coverageNote(&apiv1.ValuationCoverage{})
	if !strings.Contains(empty, "values nothing") {
		t.Errorf("an empty scope must not read as a complete valuation: %s", empty)
	}

	if got := coverageNote(nil); got != "" {
		t.Errorf("a response without coverage says nothing rather than inventing it, got: %s", got)
	}
}

// TestAge_SingularAtOne: production printed "1 hours ago" on the first live
// call. The note is quoted verbatim by a model, and a sentence that cannot
// count reads as machine output rather than as a claim.
func TestAge_SingularAtOne(t *testing.T) {
	fixed := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = time.Now })

	cases := []struct {
		ago  time.Duration
		want string
	}{
		{time.Minute, "1 minute ago"},
		{2 * time.Minute, "2 minutes ago"},
		{time.Hour, "1 hour ago"},
		{6 * time.Hour, "6 hours ago"},
		{24 * time.Hour, "24 hours ago"}, // still hours below the 48h cut
		{48 * time.Hour, "2 days ago"},
		{72 * time.Hour, "3 days ago"},
	}
	for _, c := range cases {
		if got := age(fixed.Add(-c.ago)); got != c.want {
			t.Errorf("age(-%s) = %q, want %q", c.ago, got, c.want)
		}
	}
}

// TestCoverageNote_ProductionShapes pins the two shapes production actually
// produces, whole. The clauses are tested separately above; this one exists
// because the sentence is read by a model as one string, and a defect that only
// shows up in how the parts join would pass every test that checks a part.
func TestCoverageNote_ProductionShapes(t *testing.T) {
	fixed := time.Date(2026, 8, 9, 8, 0, 0, 0, time.UTC)
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = time.Now })

	// The `stocks` portfolio on production: nine FinEx ETFs, every source asked
	// since 2026-08-07, nothing priced. This is the case that read as "no quote
	// at all" before, which was the opposite of what the data said.
	stocks := coverageNote(&apiv1.ValuationCoverage{
		UnpricedCount: 9,
		Unpriced: []*apiv1.UnpricedHolding{
			{Symbol: "FXRU", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXGD", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXRL", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXUS", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXDM", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXIM", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXWO", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXTB", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "FXCN", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
		},
	})
	wantStocks := "Coverage: 0 of 9 holdings priced. 9 holding(s) are OUT of the total — of the 9 listed, " +
		"9 have been asked of every source available and never answered (evidence of silence, not a delisting verdict). " +
		"Any total from this result covers priced holdings only; say so when reporting it."
	if stocks != wantStocks {
		t.Errorf("stocks note:\n got: %s\nwant: %s", stocks, wantStocks)
	}

	// The `crypto` portfolio: a mixed, capped sample, priced quantities two weeks
	// old and prices from this morning — the case where dating one axis and not
	// the other would mislead.
	crypto := coverageNote(&apiv1.ValuationCoverage{
		PricedCount:   85,
		UnpricedCount: 71,
		Unpriced: []*apiv1.UnpricedHolding{
			{Symbol: "NFT", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED},
			{Symbol: "TSTON", Reason: apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET},
			{Symbol: "DYM", Reason: apiv1.UnpricedReason_UNPRICED_REASON_NO_QUOTE},
		},
		UnpricedTruncated: true,
		StaleCount:        2,
		PricesAsOf:        timestamppb.New(fixed.Add(-2 * time.Hour)),
		AmountsAsOf:       timestamppb.New(fixed.Add(-14 * 24 * time.Hour)),
	})
	wantCrypto := "Coverage: 85 of 156 holdings priced. 71 holding(s) are OUT of the total — of the 3 listed, " +
		"1 have no quote yet, 1 have been asked of every source available and never answered " +
		"(evidence of silence, not a delisting verdict), 1 have a quote with no market behind it; " +
		"the list is a capped sample of a larger set — use eye_list_unpriced_holdings to walk all of them. " +
		"2 priced holding(s) are IN the total on a quote older than this instance's freshness policy — " +
		"they are named, not removed, so do not subtract them a second time. " +
		"Dating this total: the oldest price behind it is from 2026-08-09T06:00:00Z (2 hours ago), " +
		"the quantities were last confirmed 2026-07-26T08:00:00Z (14 days ago). " +
		"Any total from this result covers priced holdings only; say so when reporting it."
	if crypto != wantCrypto {
		t.Errorf("crypto note:\n got: %s\nwant: %s", crypto, wantCrypto)
	}
}

// TestResultProtoWith_AddsFieldsAndDropsEmptyOnes: enrichment lands at the top
// level next to the proto fields, and an empty derived value is omitted rather
// than shown as an empty string a model might read as "none".
func TestResultProtoWith_AddsFieldsAndDropsEmptyOnes(t *testing.T) {
	res, err := resultProtoWith(&apiv1.PortfolioValueResponse{
		PortfolioId:      "p1",
		TotalValueAmount: "756870",
		Decimals:         2,
	}, map[string]any{
		"total_value_human": "7568.70",
		"coverage_note":     "",
	})
	if err != nil {
		t.Fatalf("resultProtoWith: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(textOf(t, res)), &m); err != nil {
		t.Fatalf("tool result is not JSON: %v", err)
	}
	if m["total_value_human"] != "7568.70" {
		t.Errorf("derived field missing: %v", m)
	}
	if _, ok := m["coverage_note"]; ok {
		t.Errorf("an empty derived field must be omitted: %v", m)
	}
	if m["portfolio_id"] != "p1" {
		t.Errorf("proto fields must survive enrichment: %v", m)
	}
}

// textOf extracts the single text payload of a tool result.
func textOf(t *testing.T, res any) string {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var envelope struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(b, &envelope); err != nil {
		t.Fatalf("unmarshal result envelope: %v", err)
	}
	if len(envelope.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(envelope.Content))
	}
	return envelope.Content[0].Text
}

// The page note is the only thing standing between a partial worklist and a
// reader announcing it as the whole one. The rows cannot carry that: a short
// page is ordinary here, since the tail is recomputed live and anything priced
// since the last call drops out.
func TestUnpricedPageNote(t *testing.T) {
	t.Run("more remain says so and carries the token", func(t *testing.T) {
		got := unpricedPageNote(100, "Y3Vyc29y")
		if !strings.Contains(got, "MORE REMAIN") {
			t.Errorf("a continuing walk must say so, got: %s", got)
		}
		if !strings.Contains(got, "Y3Vyc29y") {
			t.Errorf("the note must carry the token to continue with, got: %s", got)
		}
		if !strings.Contains(got, "Do not report this page as the full set") {
			t.Errorf("the note must forbid reporting a page as the set, got: %s", got)
		}
	})

	t.Run("last page is stated, not left to inference", func(t *testing.T) {
		got := unpricedPageNote(7, "")
		if !strings.Contains(got, "last page") {
			t.Errorf("completeness must be stated, got: %s", got)
		}
		if strings.Contains(got, "MORE REMAIN") {
			t.Errorf("a finished walk must not claim more remain, got: %s", got)
		}
	})

	t.Run("empty result does not read as a broken query", func(t *testing.T) {
		got := unpricedPageNote(0, "")
		if !strings.Contains(got, "every position in scope has a usable quote") {
			t.Errorf("an empty tail is an answer, not an absence, got: %s", got)
		}
	})
}

// A truncated sample that admits the cap without naming a way past it is what
// left the tail unworked. Now that a tool exists, the note has to point at it.
func TestTruncatedSampleNamesTheWayOut(t *testing.T) {
	cov := &apiv1.ValuationCoverage{
		PricedCount:       1,
		UnpricedCount:     71,
		UnpricedTruncated: true,
		Unpriced: []*apiv1.UnpricedHolding{
			{Reason: apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET},
		},
	}
	got := unpricedReasons(cov)
	if !strings.Contains(got, "eye_list_unpriced_holdings") {
		t.Errorf("a capped sample must name the tool that walks the rest, got: %s", got)
	}
}

// TestSyncNote_ZeroSkipsAreSpoken: the counters exist because a skip used to be
// silence, and proto JSON drops a zero. If the note only spoke when something
// was skipped, "nothing was skipped" would look exactly like "this build does
// not count skips" — reinstating the ambiguity the fields were added to end.
func TestSyncNote_ZeroSkipsAreSpoken(t *testing.T) {
	note := syncNote(&apiv1.SyncAccountResponse{
		AssetsUpserted:   12,
		HoldingsUpserted: 42,
		HoldingsZeroed:   3,
	})

	for _, want := range []string{"Wrote or confirmed 42 holding(s)", "zeroed 3", "12 asset(s)", "No position was skipped"} {
		if !strings.Contains(note, want) {
			t.Errorf("sync note must contain %q, got: %s", want, note)
		}
	}
	if strings.Contains(note, "GUESSED") || strings.Contains(note, "account(s) were created") ||
		strings.Contains(note, "ANOTHER type") {
		t.Errorf("clauses for absent counts must stay silent, got: %s", note)
	}
}

// TestSyncNote_SkipHoldsBackRemoval: the three counters are not symmetric and
// the note must not flatten them. A skip is the only one that changes what the
// snapshot is allowed to do — paper that fell out of the catalogue is still
// owned, so the sync may not zero it.
func TestSyncNote_SkipHoldsBackRemoval(t *testing.T) {
	note := syncNote(&apiv1.SyncAccountResponse{
		HoldingsUpserted:        21,
		PositionsSkipped:        2,
		AssetsDefaultedMarket:   7,
		AccountsCreated:         2,
		PositionsTypeMismatched: 3,
		Errors:                  []string{"tinvest: instrument not in catalogue"},
	})

	for _, want := range []string{
		"2 position(s) the source reported could NOT be named",
		"no holding was removed on its word",
		"7 asset(s) were filed under a market GUESSED",
		"holds nothing back",
		"2 account(s) were created",
		"never merged",
		"3 position(s) landed on an asset the catalogue holds under ANOTHER type",
		"admin UpdateAsset",
		"1 per-item error(s)",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("sync note must contain %q, got: %s", want, note)
		}
	}
	if strings.Contains(note, "No position was skipped") {
		t.Errorf("the reassuring clause must not appear when positions were skipped, got: %s", note)
	}
}

// TestSyncNote_DoubledPositions: the note carries the server's words on every
// position that may be counted twice, and leaves the choice to the user.
func TestSyncNote_DoubledPositions(t *testing.T) {
	note := syncNote(&apiv1.SyncAccountResponse{DoubledPositions: []*apiv1.DoubledPosition{
		{Message: "AAA may be counted more than once"}, {Message: "BBB may be counted more than once"},
	}})
	for _, want := range []string{"AAA may be counted", "BBB may be counted", "Ask the user which to delete"} {
		if !strings.Contains(note, want) {
			t.Errorf("sync note must contain %q, got: %s", want, note)
		}
	}
}

// TestHealthNote_DisabledAccountStillDoubles: a disabled account is not at fault,
// but its positions count, so the note carries the warning about them.
func TestHealthNote_DisabledAccountStillDoubles(t *testing.T) {
	note := healthNote(&apiv1.GetAccountHealthResponse{Accounts: []*apiv1.AccountHealth{{
		AccountName: "old", State: apiv1.HealthState_HEALTH_STATE_DISABLED, Reasons: []*apiv1.HealthReason{
			{Kind: apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED, Message: "disabled"},
			{Kind: apiv1.HealthReasonKind_HEALTH_REASON_KIND_DOUBLED_POSITIONS, Message: "AAA may be counted more than once"},
		},
	}}})
	for _, want := range []string{"disabled by its owner", "AAA may be counted more than once"} {
		if !strings.Contains(note, want) {
			t.Errorf("health note must contain %q, got: %s", want, note)
		}
	}
}

// TestSyncNote_NilIsEmpty: resultProtoWith drops empty strings, so a nil
// response must produce no note rather than a sentence about nothing.
func TestSyncNote_NilIsEmpty(t *testing.T) {
	if got := syncNote(nil); got != "" {
		t.Errorf("nil response must produce no note, got: %s", got)
	}
}

// TestHealthNote_HealthIsSpoken: an empty list of problems is the answer
// "everything works" only if the note says it; otherwise it is
// indistinguishable from a client that does not know about health at all.
func TestHealthNote_HealthIsSpoken(t *testing.T) {
	note := healthNote(&apiv1.GetAccountHealthResponse{
		Accounts: []*apiv1.AccountHealth{
			{AccountName: "binance", State: apiv1.HealthState_HEALTH_STATE_OK},
			{AccountName: "ton", State: apiv1.HealthState_HEALTH_STATE_OK},
		},
		Sources:      []*apiv1.SourceHealth{{Provider: "moex", State: apiv1.HealthState_HEALTH_STATE_OK}},
		SourcesState: apiv1.HealthState_HEALTH_STATE_OK,
	})

	for _, want := range []string{"All 2 accounts OK", "All 1 price source usable"} {
		if !strings.Contains(note, want) {
			t.Errorf("health note must contain %q, got: %s", want, note)
		}
	}
}

// TestHealthNote_NamesEachProblemWithItsDeadline: every account and source
// that is not OK gets its own sentence with the server's reasons, and a pause
// carries its deadline — whether to wait or to act depends on it.
func TestHealthNote_NamesEachProblemWithItsDeadline(t *testing.T) {
	until := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	note := healthNote(&apiv1.GetAccountHealthResponse{
		Accounts: []*apiv1.AccountHealth{
			{AccountName: "ok", State: apiv1.HealthState_HEALTH_STATE_OK},
			{AccountName: "dot", State: apiv1.HealthState_HEALTH_STATE_DEGRADED, Reasons: []*apiv1.HealthReason{
				{Kind: apiv1.HealthReasonKind_HEALTH_REASON_KIND_CHAIN_FAILING, Message: "hydration has failed 13 sync(s) in a row"},
			}},
		},
		Sources: []*apiv1.SourceHealth{
			{Provider: "coingecko", State: apiv1.HealthState_HEALTH_STATE_UNUSABLE, Reasons: []*apiv1.HealthReason{
				{Kind: apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_PAUSED, Message: "plan spent", Until: timestamppb.New(until)},
			}},
		},
		SourcesState: apiv1.HealthState_HEALTH_STATE_UNUSABLE,
	})

	for _, want := range []string{
		`Account "dot" is degraded: hydration has failed 13 sync(s) in a row.`,
		"1 of 2 accounts OK",
		"Price source coingecko is unusable: plan spent (until 2026-11-01T00:00:00Z).",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("health note must contain %q, got: %s", want, note)
		}
	}
	if strings.Contains(note, `"ok"`) || strings.Contains(note, "All ") {
		t.Errorf("healthy entries must stay silent when something is wrong, got: %s", note)
	}
}

// TestHealthNote_UnknownSourcesAreNotFine: an instance that cannot read its
// sources must not have that summarised as "no source is unwell".
func TestHealthNote_UnknownSourcesAreNotFine(t *testing.T) {
	note := healthNote(&apiv1.GetAccountHealthResponse{
		Accounts:     []*apiv1.AccountHealth{{AccountName: "a", State: apiv1.HealthState_HEALTH_STATE_OK}},
		SourcesState: apiv1.HealthState_HEALTH_STATE_UNKNOWN,
	})

	if !strings.Contains(note, "cannot tell") {
		t.Errorf("unknown sources must be spoken as unknown, got: %s", note)
	}
	if strings.Contains(note, "usable.") {
		t.Errorf("unknown sources must not read as usable, got: %s", note)
	}
}

// TestHealthNote_AnUnheardSourceIsNamed: one source nobody has asked does not
// turn the note into "cannot tell" about all of them.
func TestHealthNote_AnUnheardSourceIsNamed(t *testing.T) {
	note := healthNote(&apiv1.GetAccountHealthResponse{
		Sources: []*apiv1.SourceHealth{
			{Provider: "moex", State: apiv1.HealthState_HEALTH_STATE_OK},
			{Provider: "cbr", State: apiv1.HealthState_HEALTH_STATE_UNKNOWN, Reasons: []*apiv1.HealthReason{
				{Kind: apiv1.HealthReasonKind_HEALTH_REASON_KIND_NO_RECENT_ANSWER, Message: "nobody asked"},
			}},
		},
		SourcesState: apiv1.HealthState_HEALTH_STATE_UNKNOWN,
	})
	if want := "Price source cbr is of unknown health: nobody asked."; !strings.Contains(note, want) {
		t.Errorf("health note must contain %q, got: %s", want, note)
	}
	if strings.Contains(note, "this instance cannot tell") || strings.Contains(note, "All ") {
		t.Errorf("only the unheard source is unknown, got: %s", note)
	}
}

// TestHealthNote_NothingIsNotAllFine: zero accounts or zero sources is not
// "all OK" — no source at all means nothing can be priced.
func TestHealthNote_NothingIsNotAllFine(t *testing.T) {
	note := healthNote(&apiv1.GetAccountHealthResponse{SourcesState: apiv1.HealthState_HEALTH_STATE_OK})
	for _, want := range []string{"No account to report on.", "No price source is reachable"} {
		if !strings.Contains(note, want) {
			t.Errorf("health note must contain %q, got: %s", want, note)
		}
	}
	if strings.Contains(note, "All 0") {
		t.Errorf("an empty list must not read as all fine, got: %s", note)
	}
}

// TestHealthNote_DisabledIsNamedNotCounted: a stood-down account is the
// owner's decision. The note names it with since when, but the count of
// accounts that should be working and are not leaves it out — otherwise one
// deliberate pause reads as "1 of 2 accounts OK".
func TestHealthNote_DisabledIsNamedNotCounted(t *testing.T) {
	since := time.Date(2026, 10, 8, 5, 8, 34, 0, time.UTC)
	note := healthNote(&apiv1.GetAccountHealthResponse{
		Accounts: []*apiv1.AccountHealth{
			{AccountName: "binance", State: apiv1.HealthState_HEALTH_STATE_OK},
			{AccountName: "lapsed", State: apiv1.HealthState_HEALTH_STATE_DISABLED, Reasons: []*apiv1.HealthReason{
				{Kind: apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED, Message: "disabled by its owner", Since: timestamppb.New(since)},
			}},
		},
		Sources:      []*apiv1.SourceHealth{{Provider: "moex", State: apiv1.HealthState_HEALTH_STATE_OK}},
		SourcesState: apiv1.HealthState_HEALTH_STATE_OK,
	})

	for _, want := range []string{
		`Account "lapsed" is disabled by its owner since 2026-10-08T05:08:34Z: nothing syncs it or takes it as a provider.`,
		"All 1 active account OK.",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("health note must contain %q, got: %s", want, note)
		}
	}
	if strings.Contains(note, "1 of 2") {
		t.Errorf("a disabled account must not count as one that fails, got: %s", note)
	}

	off := func(name string) *apiv1.AccountHealth {
		return &apiv1.AccountHealth{AccountName: name, State: apiv1.HealthState_HEALTH_STATE_DISABLED}
	}
	ok := []*apiv1.SourceHealth{{Provider: "moex", State: apiv1.HealthState_HEALTH_STATE_OK}}

	all := healthNote(&apiv1.GetAccountHealthResponse{
		Accounts: []*apiv1.AccountHealth{off("a"), off("b")}, Sources: ok, SourcesState: apiv1.HealthState_HEALTH_STATE_OK,
	})
	if !strings.Contains(all, "Every account reported is disabled by its owner.") || strings.Contains(all, "All 0") {
		t.Errorf("only disabled accounts must not read as all fine, got: %s", all)
	}

	// One account asked for by id: "every account" would overstate it.
	one := healthNote(&apiv1.GetAccountHealthResponse{
		Accounts: []*apiv1.AccountHealth{off("a")}, Sources: ok, SourcesState: apiv1.HealthState_HEALTH_STATE_OK,
	})
	if strings.Contains(one, "Every account") || !strings.Contains(one, `Account "a" is disabled by its owner:`) {
		t.Errorf("a single disabled account is named, not generalised, got: %s", one)
	}

	mixed := healthNote(&apiv1.GetAccountHealthResponse{
		Accounts: []*apiv1.AccountHealth{
			off("a"),
			{AccountName: "ok", State: apiv1.HealthState_HEALTH_STATE_OK},
			{AccountName: "dot", State: apiv1.HealthState_HEALTH_STATE_DEGRADED, Reasons: []*apiv1.HealthReason{{Message: "chain failing"}}},
		},
		Sources: ok, SourcesState: apiv1.HealthState_HEALTH_STATE_OK,
	})
	if !strings.Contains(mixed, "1 of 2 active accounts OK.") {
		t.Errorf("unwell is counted among active accounts only, got: %s", mixed)
	}
}

// TestHealthNote_DisabledSourceIsAGap: for an account DISABLED is a choice,
// for a price source it is a hole — whatever only that source priced is now
// unpriced, and the note must not let "the owner chose it" read as "fine".
func TestHealthNote_DisabledSourceIsAGap(t *testing.T) {
	note := healthNote(&apiv1.GetAccountHealthResponse{
		Accounts: []*apiv1.AccountHealth{{AccountName: "ok", State: apiv1.HealthState_HEALTH_STATE_OK}},
		Sources: []*apiv1.SourceHealth{{Provider: "binance", State: apiv1.HealthState_HEALTH_STATE_DISABLED, Reasons: []*apiv1.HealthReason{
			{Kind: apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED, Message: "a binance account that could serve prices is disabled by its owner"},
		}}},
		SourcesState: apiv1.HealthState_HEALTH_STATE_OK,
	})
	if !strings.Contains(note, "Price source binance has no enabled account to serve it, so what only it prices goes unpriced") {
		t.Errorf("a disabled source must be spoken as a gap, got: %s", note)
	}
	if strings.Contains(note, "usable.") {
		t.Errorf("a disabled source must not leave the sources reading as usable, got: %s", note)
	}
}

// Each reason asks for different work, so each gets its own clause: a priced
// position missing one exchange rate, or a contested ticker settled by a
// quarantine, read as "no quote yet" would send the reader after coverage.
func TestUnpricedReasons_EachReasonHasItsOwnClause(t *testing.T) {
	r := func(reason apiv1.UnpricedReason) *apiv1.UnpricedHolding {
		return &apiv1.UnpricedHolding{Reason: reason}
	}
	got := unpricedReasons(&apiv1.ValuationCoverage{Unpriced: []*apiv1.UnpricedHolding{
		r(apiv1.UnpricedReason_UNPRICED_REASON_NO_QUOTE),
		r(apiv1.UnpricedReason_UNPRICED_REASON_NO_CROSS_RATE),
		r(apiv1.UnpricedReason_UNPRICED_REASON_AMBIGUOUS_TICKER),
		r(apiv1.UnpricedReason_UNPRICED_REASON_AMBIGUOUS_TICKER),
	}})

	for _, want := range []string{
		"1 have no quote yet",
		"1 are priced in a currency with no rate",
		"2 share their ticker with another live asset",
		"whichever claimant is the impostor",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q in: %s", want, got)
		}
	}
}

// The reason filter accepts the short form the tool description advertises.
func TestUnpricedReasonFilter_AcceptsAmbiguousTicker(t *testing.T) {
	got, err := enumValue[apiv1.UnpricedReason](apiv1.UnpricedReason(0).Descriptor(), "reason", "ambiguous_ticker")
	if err != nil {
		t.Fatal(err)
	}
	if got != apiv1.UnpricedReason_UNPRICED_REASON_AMBIGUOUS_TICKER {
		t.Errorf("got %v", got)
	}
}

// The list says which count it explains, and a backend from before the scopes,
// which ignores in_my_runway, is not taken for one that answered.
func TestUnpricedScopeNote(t *testing.T) {
	id := "p-1"
	for _, tc := range []struct {
		asked *apiv1.ListUnpricedHoldingsRequest
		scope apiv1.UnpricedScope
		want  string
	}{
		{&apiv1.ListUnpricedHoldingsRequest{}, apiv1.UnpricedScope_UNPRICED_SCOPE_MY_TOTAL, "counts in their total."},
		{&apiv1.ListUnpricedHoldingsRequest{InMyRunway: true}, apiv1.UnpricedScope_UNPRICED_SCOPE_MY_RUNWAY, "counts in their runway."},
		{&apiv1.ListUnpricedHoldingsRequest{PortfolioId: &id}, apiv1.UnpricedScope_UNPRICED_SCOPE_PORTFOLIO, "the one portfolio"},
		{&apiv1.ListUnpricedHoldingsRequest{PortfolioId: &id}, 0, "the one portfolio"},
		{&apiv1.ListUnpricedHoldingsRequest{InMyRunway: true}, 0, "whatever in_my_runway says"},
	} {
		if got := unpricedScopeNote(tc.asked, tc.scope); !strings.Contains(got, tc.want) {
			t.Errorf("%v, %v: %s", tc.asked, tc.scope, got)
		}
	}
}
