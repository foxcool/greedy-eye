package portfolio

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

func utcDay(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 12, 0, 0, 0, time.UTC)
}

// outflowOf is an unclassified transfer out of amount whole units of the asset.
func outflowOf(at time.Time, asset, amount string) *entity.LedgerEvent {
	return &entity.LedgerEvent{
		ID: asset + at.String(), Kind: entity.LedgerKindTransferOut, ExecutedAt: at, Counterparty: "0xshop",
		Legs: []entity.LedgerLeg{spendLeg(asset, entity.LedgerOut, entity.LedgerRolePrincipal, amount)},
	}
}

func spendLeg(asset string, dir entity.LedgerDirection, role entity.LedgerRole, amount string) entity.LedgerLeg {
	return entity.LedgerLeg{AssetID: asset, Direction: dir, Role: role, Amount: decimal.RequireFromString(amount).Shift(6), Decimals: 6}
}

func classifiedAs(e *entity.LedgerEvent, kind entity.ExpenseKind, categoryID string) *entity.LedgerEvent {
	e.ExpenseKind, e.CategoryID = kind, categoryID
	return e
}

// pricedAssets prices each named asset the same on every date but gapDay, where
// none has a price; anything else has no price at all.
func pricedAssets(units map[string]string, gapDays ...time.Time) spendingPrices {
	return spendingPrices{
		at: func(assetID string, at time.Time) (decimal.Decimal, bool) {
			for _, d := range gapDays {
				if at.Equal(d) {
					return decimal.Zero, false
				}
			}
			unit, ok := units[assetID]
			if !ok {
				return decimal.Zero, false
			}
			return decimal.RequireFromString(unit), true
		},
		par: func(string, time.Time) (decimal.Decimal, bool) { return decimal.Zero, false },
		has: func(assetID string) bool { _, ok := units[assetID]; return ok },
	}
}

// withPar values each named asset at par on every date.
func (p spendingPrices) withPar(units map[string]string) spendingPrices {
	p.par = func(assetID string, _ time.Time) (decimal.Decimal, bool) {
		unit, ok := units[assetID]
		if !ok {
			return decimal.Zero, false
		}
		return decimal.RequireFromString(unit), true
	}
	return p
}

var dollars = map[string]string{"usdt": "1", "eth": "2000"}

// TestBuildSpendingReport_MonthSumIncludesUnclassified: a month is a row per
// category and one for what nobody has classified, and the month's sum has all
// of them.
func TestBuildSpendingReport_MonthSumIncludesUnclassified(t *testing.T) {
	report := reportOf([]*entity.LedgerEvent{
		classifiedAs(outflowOf(utcDay(2026, 10, 3), "usdt", "500"), entity.ExpenseSpend, "food"),
		classifiedAs(outflowOf(utcDay(2026, 10, 9), "usdt", "20.5"), entity.ExpenseSpend, "food"),
		classifiedAs(outflowOf(utcDay(2026, 10, 9), "eth", "0.1"), entity.ExpenseOneOff, "travel"),
		outflowOf(utcDay(2026, 10, 20), "usdt", "300"),
		outflowOf(utcDay(2026, 11, 1), "usdt", "7"),
	}, addresses{}, pricedAssets(dollars))

	require.Len(t, report.rows, 4)
	food, travel, unclassified, november := report.rows[0], report.rows[1], report.rows[2], report.rows[3]
	assert.Equal(t, "food", food.categoryID)
	assert.Equal(t, "520.5", food.value().String())
	assert.Equal(t, 2, food.events)
	assert.Equal(t, "travel", travel.categoryID)
	assert.Equal(t, "200", travel.oneOff.String())
	assert.True(t, travel.regular.IsZero(), "a one-off stays apart from what is averaged")
	assert.Empty(t, unclassified.categoryID)
	assert.Equal(t, "300", unclassified.value().String())

	october := food.value().Add(travel.value()).Add(unclassified.value())
	assert.Equal(t, "1020.5", october.String())
	assert.Equal(t, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), november.month)
	assert.Empty(t, report.unvalued)
}

// TestBuildSpendingReport_WhatIsNotSpending: money that stayed the owner's, was
// counted already, came back as something else or paid for gas is in no row.
func TestBuildSpendingReport_WhatIsNotSpending(t *testing.T) {
	at := utcDay(2026, 10, 3)
	toOwn := outflowOf(at, "usdt", "100")
	toOwn.Counterparty = "0xCold"
	boughtFromOwn := classifiedAs(outflowOf(at, "usdt", "100"), entity.ExpenseSpend, "food")
	boughtFromOwn.Counterparty = "0xcold"
	swap := outflowOf(at, "usdt", "100")
	swap.Legs = append(swap.Legs, spendLeg("eth", entity.LedgerIn, entity.LedgerRoleCounter, "1"))
	gasOnly := outflowOf(at, "eth", "1")
	gasOnly.Legs[0].Role = entity.LedgerRoleFee
	tax := outflowOf(at, "usdt", "100")
	tax.Kind = entity.LedgerKindIncome

	for name, e := range map[string]*entity.LedgerEvent{
		"classified as an own transfer":              classifiedAs(outflowOf(at, "usdt", "100"), entity.ExpenseOwnTransfer, ""),
		"a duplicate":                                classifiedAs(outflowOf(at, "usdt", "100"), entity.ExpenseDuplicate, ""),
		"sent to an own address":                     toOwn,
		"sent to an own address, classified a spend": boughtFromOwn,
		"a swap":                         swap,
		"gas alone":                      gasOnly,
		"a tax the income report counts": tax,
	} {
		t.Run(name, func(t *testing.T) {
			report := reportOf([]*entity.LedgerEvent{e}, addresses{own: map[string]bool{"0xcold": true}}, pricedAssets(dollars))
			assert.Empty(t, report.rows)
			assert.Empty(t, report.unvalued)
		})
	}

	t.Run("gas beside a spend", func(t *testing.T) {
		e := outflowOf(at, "usdt", "100")
		e.Legs = append(e.Legs, spendLeg("eth", entity.LedgerOut, entity.LedgerRoleFee, "1"))
		report := reportOf([]*entity.LedgerEvent{e}, addresses{}, pricedAssets(dollars))
		require.Len(t, report.rows, 1)
		assert.Equal(t, "100", report.rows[0].value().String())
	})
}

// TestBuildSpendingReport_UnpricedIsNamed: an outflow with no price adds to no
// value and is counted and named, and a hole in the prices of an asset we do
// price is told from a token nobody prices.
func TestBuildSpendingReport_UnpricedIsNamed(t *testing.T) {
	gapDay := utcDay(2026, 10, 25)
	both := outflowOf(utcDay(2026, 10, 5), "usdt", "10")
	both.Legs = append(both.Legs, spendLeg("spam", entity.LedgerOut, entity.LedgerRolePrincipal, "999"))
	report := reportOf([]*entity.LedgerEvent{
		both,
		outflowOf(utcDay(2026, 10, 6), "spam", "999"),
		outflowOf(gapDay, "usdt", "500"),
	}, addresses{}, pricedAssets(dollars, gapDay))

	require.Len(t, report.rows, 1)
	row := report.rows[0]
	assert.Equal(t, "10", row.value().String(), "the priced movement of a mixed event still counts")
	assert.Equal(t, 3, row.events)
	assert.Equal(t, 3, row.unvaluedEvents)
	assert.Equal(t, 1, row.gapEvents)
	assert.Equal(t, []unvaluedSpending{
		{assetID: "usdt", events: 1, gap: true},
		{assetID: "spam", events: 2},
	}, report.unvalued)
}

// TestBuildSpendingReport_ParOnlyWithoutAPrice: a price near the date always
// wins over par; without one a listed stablecoin is valued at par and the row
// says how many outflows and how much money rest on it. A token that only calls
// itself the same stays unvalued.
func TestBuildSpendingReport_ParOnlyWithoutAPrice(t *testing.T) {
	gapDay := utcDay(2026, 10, 25)
	prices := pricedAssets(map[string]string{"usdt": "0.97"}, gapDay).withPar(map[string]string{"usdt": "1"})
	mixed := outflowOf(gapDay, "usdt", "300")
	mixed.Legs = append(mixed.Legs, spendLeg("usdt", entity.LedgerOut, entity.LedgerRolePrincipal, "200"))
	report := reportOf([]*entity.LedgerEvent{
		outflowOf(utcDay(2026, 10, 5), "usdt", "100"),
		mixed,
		classifiedAs(outflowOf(gapDay, "usdt", "40"), entity.ExpenseOneOff, "travel"),
		outflowOf(gapDay, "fake-usdt", "7000"),
	}, addresses{}, prices)

	require.Len(t, report.rows, 2)
	travel, unclassified := report.rows[0], report.rows[1]
	assert.Equal(t, "597", unclassified.value().String(), "100 at the stored 0.97, 500 at par")
	assert.Equal(t, 1, unclassified.parRegular.events, "two movements of one event are one outflow")
	assert.Equal(t, "500", unclassified.parRegular.value.String())
	assert.Zero(t, unclassified.gapEvents)
	assert.Equal(t, "40", travel.parOneOff.value.String())
	assert.Zero(t, travel.parRegular.events)
	assert.Equal(t, []unvaluedSpending{{assetID: "fake-usdt", events: 1}}, report.unvalued)
}

// TestBuildSpendingReport_ParInAnotherCurrency: par is one unit of the peg
// currency, worth what that currency is worth in the display one.
func TestBuildSpendingReport_ParInAnotherCurrency(t *testing.T) {
	prices := pricedAssets(nil).withPar(map[string]string{"usdt": "90.5"})
	report := reportOf([]*entity.LedgerEvent{outflowOf(utcDay(2026, 10, 5), "usdt", "100")}, addresses{}, prices)
	require.Len(t, report.rows, 1)
	assert.Equal(t, "9050", report.rows[0].value().String())
	assert.Equal(t, "9050", report.rows[0].parRegular.value.String())
}

// TestPeggedTo: the bound coin id says which coin an asset is, not its symbol,
// and a quarantined asset is no coin at all.
func TestPeggedTo(t *testing.T) {
	asset := func(verdict, source, ref string) *apiv1.Asset {
		symbol := "USDT"
		a := &apiv1.Asset{Name: "Tether", Symbol: &symbol, IdentityVerdict: &verdict}
		if ref != "" {
			a.ExternalRefs = []*apiv1.AssetExternalRef{{Source: "onchain:bsc", Ref: "0xc0"}, {Source: source, Ref: ref}}
		}
		return a
	}
	for name, tc := range map[string]struct {
		asset *apiv1.Asset
		want  string
	}{
		"bound to a listed coin":               {asset("legit", "coingecko", "tether"), "USD"},
		"not scored yet":                       {asset("", "coingecko", "tether"), "USD"},
		"same symbol and name, no coin id":     {asset("legit", "", ""), ""},
		"a listed id in another namespace":     {asset("legit", "onchain:eth", "tether"), ""},
		"a coin that is no listed stablecoin":  {asset("legit", "coingecko", "ethena-usde"), ""},
		"a scam that carries the coin id":      {asset("scam", "coingecko", "tether"), ""},
		"an impersonation that carries the id": {asset("impersonation", "coingecko", "tether"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := peggedTo(tc.asset)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want != "", ok)
		})
	}
}

// TestBuildSpendingReport_MonthIsUTC: a spend late on the last evening of a
// month elsewhere is filed by its UTC date.
func TestBuildSpendingReport_MonthIsUTC(t *testing.T) {
	west := time.FixedZone("west", -5*3600)
	report := reportOf([]*entity.LedgerEvent{
		outflowOf(time.Date(2026, 10, 31, 22, 0, 0, 0, west), "usdt", "1"),
	}, addresses{}, pricedAssets(dollars))
	require.Len(t, report.rows, 1)
	assert.Equal(t, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), report.rows[0].month)
}

func TestBurnWindow_LastSixCompleteMonths(t *testing.T) {
	months := burnWindow(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	require.Len(t, months, 6)
	assert.Equal(t, time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC), months[0])
	assert.Equal(t, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), months[5], "the running month is not complete")
}

var burnNow = utcDay(2026, 12, 22)

// spendEachMonth is one regular spend of the amount in each month of the window.
func spendEachMonth(months []time.Time, amounts ...string) []*entity.LedgerEvent {
	var out []*entity.LedgerEvent
	for i, amount := range amounts {
		out = append(out, classifiedAs(outflowOf(months[i].AddDate(0, 0, 9), "usdt", amount), entity.ExpenseSpend, "food"))
	}
	return out
}

// TestBuildObservedBurn_OneOffIsNotAveraged: six covered months, one of them
// with a one-off, average to the regular spending alone.
func TestBuildObservedBurn_OneOffIsNotAveraged(t *testing.T) {
	months := burnWindow(burnNow)
	events := append(spendEachMonth(months, "1000", "1000", "1000", "1000", "1000", "1600"),
		classifiedAs(outflowOf(months[2].AddDate(0, 0, 1), "usdt", "9000"), entity.ExpenseOneOff, "travel"))

	got := buildObservedBurn(reportOf(events, addresses{}, pricedAssets(dollars)), months, nil)
	require.True(t, got.known, got.reason)
	assert.Equal(t, 6, got.covered)
	assert.Equal(t, "1100", got.monthly.String())
	assert.Equal(t, "9000", got.months[2].oneOff.String(), "the one-off is shown beside the average")
	assert.True(t, got.unclassified.IsZero())
}

// TestBuildObservedBurn_TwoCoveredMonthsAreUnknown: two covered months are too
// few to call a burn, three are enough, and an uncovered month is left out of
// the average rather than counted as zero.
func TestBuildObservedBurn_TwoCoveredMonthsAreUnknown(t *testing.T) {
	months := burnWindow(burnNow)
	report := reportOf(spendEachMonth(months, "900", "1000", "1100", "50"), addresses{}, pricedAssets(dollars))
	uncovered := func(from int) map[time.Time][]string {
		gaps := map[time.Time][]string{}
		for _, m := range months[from:] {
			gaps[m] = []string{"not read"}
		}
		return gaps
	}

	two := buildObservedBurn(report, months, uncovered(2))
	assert.False(t, two.known)
	assert.Equal(t, 2, two.covered)
	assert.Contains(t, two.reason, "only 2 of the last 6")
	assert.Len(t, two.months, 6, "every month of the window is still shown")

	three := buildObservedBurn(report, months, uncovered(3))
	require.True(t, three.known, three.reason)
	assert.Equal(t, "1000", three.monthly.String())
	assert.Empty(t, three.reason)
}

// TestBuildObservedBurn_CoveredMonthWithoutSpendingIsZero: a covered month in
// which nothing was spent is an observation and lowers the average.
func TestBuildObservedBurn_CoveredMonthWithoutSpendingIsZero(t *testing.T) {
	months := burnWindow(burnNow)
	got := buildObservedBurn(reportOf(spendEachMonth(months, "600"), addresses{}, pricedAssets(dollars)), months, nil)
	require.True(t, got.known)
	assert.Equal(t, "100", got.monthly.String())
}

// TestBuildObservedBurn_UnclassifiedShare: how much of the burn nobody has
// classified is part of the answer.
func TestBuildObservedBurn_UnclassifiedShare(t *testing.T) {
	months := burnWindow(burnNow)
	events := append(spendEachMonth(months, "600"), outflowOf(months[1].AddDate(0, 0, 3), "usdt", "5400"))
	got := buildObservedBurn(reportOf(events, addresses{}, pricedAssets(dollars)), months, nil)
	require.True(t, got.known)
	assert.Equal(t, "1000", got.monthly.String())
	assert.Equal(t, "900", got.unclassified.String())
	assert.Equal(t, "0.9", got.share.String())
}

// TestBuildObservedBurn_PriceGapUncoversTheMonth: a month short of a spend in an
// asset we price is not averaged. A token nobody prices does not cost the month,
// nor does a one-off, which was never going to be averaged.
func TestBuildObservedBurn_PriceGapUncoversTheMonth(t *testing.T) {
	months := burnWindow(burnNow)
	regularGap, oneOffGap := months[0].AddDate(0, 0, 20), months[1].AddDate(0, 0, 20)
	events := append(spendEachMonth(months, "1000", "1000", "1000", "1000", "1000", "1000"),
		outflowOf(regularGap, "usdt", "700"),
		classifiedAs(outflowOf(oneOffGap, "usdt", "700"), entity.ExpenseOneOff, "travel"),
		outflowOf(months[2].AddDate(0, 0, 5), "spam", "1"))

	got := buildObservedBurn(reportOf(events, addresses{}, pricedAssets(dollars, regularGap, oneOffGap)), months, nil)
	require.True(t, got.known)
	assert.Equal(t, 5, got.covered)
	require.Len(t, got.months[0].gaps, 1)
	assert.Contains(t, got.months[0].gaps[0], "have no price near their date")
	assert.Empty(t, got.months[1].gaps)
	assert.Empty(t, got.months[2].gaps)
	assert.Equal(t, 1, got.months[2].unvaluedEvents, "the token is still counted")
	assert.Equal(t, "1000", got.monthly.String())
}

// TestBuildObservedBurn_ParCoversTheMonth: a stablecoin with no price near its
// date no longer costs the month, an unlisted asset still does, and the average
// says how much of it rests on par. A one-off at par is in neither figure.
func TestBuildObservedBurn_ParCoversTheMonth(t *testing.T) {
	months := burnWindow(burnNow)
	stableGap, etherGap := months[0].AddDate(0, 0, 20), months[1].AddDate(0, 0, 20)
	events := append(spendEachMonth(months, "1000", "1000", "1000", "1000", "1000", "1000"),
		outflowOf(stableGap, "usdt", "500"),
		classifiedAs(outflowOf(stableGap, "usdt", "9000"), entity.ExpenseOneOff, "travel"),
		outflowOf(etherGap, "eth", "1"),
		outflowOf(etherGap, "usdt", "70"))
	prices := pricedAssets(dollars, stableGap, etherGap).withPar(map[string]string{"usdt": "1"})

	got := buildObservedBurn(reportOf(events, addresses{}, prices), months, nil)
	require.True(t, got.known, got.reason)
	assert.Equal(t, 5, got.covered)
	assert.Empty(t, got.months[0].gaps)
	assert.Equal(t, 1, got.months[0].par.events)
	assert.Equal(t, "500", got.months[0].par.value.String())
	require.Len(t, got.months[1].gaps, 1, "ether has prices and none near this date")
	assert.Equal(t, "70", got.months[1].par.value.String(), "shown on the month although it is not averaged")
	assert.Equal(t, "1100", got.monthly.String())
	assert.Equal(t, 1, got.par.events, "of the covered months")
	assert.Equal(t, "100", got.par.value.String(), "500 over five months")
}

// A period that goes on today is read when the read is a day old at most, and one
// that is over is read to its end.
func TestPeriodGaps(t *testing.T) {
	october := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	november := october.AddDate(0, 1, 0)
	long := october.AddDate(-3, 0, 0)
	for name, tc := range map[string]struct {
		now, coveredUntil, firstEvent time.Time
		want                          string // part of the one gap; empty means none
	}{
		"goes on, read this morning":   {october.AddDate(0, 0, 9), october.AddDate(0, 0, 9).Add(-5 * time.Hour), long, ""},
		"goes on, read days ago":       {october.AddDate(0, 0, 9), october.AddDate(0, 0, 7), long, "hot: read only up to 2026-10-08"},
		"over and read to its end":     {november.AddDate(0, 1, 0), november, long, ""},
		"over and not read to its end": {november.AddDate(0, 1, 0), november.Add(-time.Hour), long, "hot: read only up to"},
		"never read":                   {november, time.Time{}, long, "hot: no complete read"},
		"the ledger began inside it":   {october.AddDate(0, 0, 9), october.AddDate(0, 0, 9), october.Add(time.Hour), "before the first recorded event"},
	} {
		c := spendingCoverage{histories: []readHistory{{name: "hot", coveredUntil: tc.coveredUntil}}, firstEvent: tc.firstEvent}
		got := periodGaps(october, november, tc.now, c)
		if tc.want == "" {
			assert.Empty(t, got, name)
			continue
		}
		require.Len(t, got, 1, name)
		assert.Contains(t, got[0], tc.want, name)
	}
	assert.Len(t, periodGaps(october, november, november, spendingCoverage{}), 1, "nothing is read")
}

func TestReadInFull(t *testing.T) {
	end := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	read := spendingCoverage{histories: []readHistory{{coveredUntil: end}}}
	assert.True(t, read.readInFull(end))
	assert.False(t, read.readInFull(end.Add(time.Second)))
	assert.True(t, spendingCoverage{}.readInFull(end), "there is nothing to read")
	assert.False(t, spendingCoverage{unread: []*apiv1.UnreadSpending{{}}}.readInFull(end))
	assert.True(t, spendingCoverage{unread: []*apiv1.UnreadSpending{{}}, elsewhere: 1}.readInFull(end), "the owner is told of it, and it is not counted")
}

func TestCoverageGaps(t *testing.T) {
	october := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	november := october.AddDate(0, 1, 0)
	long := october.AddDate(-3, 0, 0)
	cases := map[string]struct {
		histories  []readHistory
		firstEvent time.Time
		want       string // part of the one gap; empty means covered
	}{
		"read to the end of the month": {[]readHistory{{name: "hot on bsc", coveredUntil: november}}, long, ""},
		"read to a moment before it":   {[]readHistory{{name: "hot on bsc", coveredUntil: november.Add(-time.Second)}}, long, "hot on bsc: read only up to 2026-10-31"},
		"never dated":                  {[]readHistory{{name: "hot on bsc", coveredUntil: time.Time{}}}, long, "hot on bsc: no complete read"},
		"one chain of two falls short": {[]readHistory{{name: "hot on bsc", coveredUntil: november}, {name: "hot on eth", coveredUntil: october}}, long, "hot on eth: read only up to"},
		"nothing is read":              {nil, time.Time{}, "no wallet's transfer history"},
		"the first event is inside it": {[]readHistory{{name: "hot on bsc", coveredUntil: november}}, october.Add(time.Hour), "before the first recorded event"},
		"the first event opens it":     {[]readHistory{{name: "hot on bsc", coveredUntil: november}}, october, ""},
		"nothing was ever recorded":    {[]readHistory{{name: "hot on bsc", coveredUntil: november}}, time.Time{}, "before the first recorded event"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gaps := coverageGaps([]time.Time{october}, tc.histories, tc.firstEvent)[october]
			if tc.want == "" {
				assert.Empty(t, gaps)
				return
			}
			require.Len(t, gaps, 1)
			assert.Contains(t, gaps[0], tc.want)
		})
	}
}

// reportOf is the report of one owner's outflows.
func reportOf(events []*entity.LedgerEvent, known addresses, prices spendingPrices) spendingReport {
	return buildSpendingReport([]judgedOutflows{{events: events, known: known}}, prices)
}

func TestMonthsText(t *testing.T) {
	at := func(year int, months ...time.Month) (out []time.Time) {
		for _, m := range months {
			out = append(out, time.Date(year, m, 1, 0, 0, 0, 0, time.UTC))
		}
		return out
	}
	for want, months := range map[string][]time.Time{
		"":                            nil,
		"2026-03":                     at(2026, 3),
		"2026-03, 2026-04":            at(2026, 3, 4),
		"2026-03 to 2026-05":          at(2026, 3, 4, 5),
		"2026-01, 2026-03 to 2026-06": at(2026, 1, 3, 4, 5, 6),
		"2025-11 to 2026-01, 2026-03": append(at(2025, 11, 12), at(2026, 1, 3)...),
	} {
		assert.Equal(t, want, monthsText(months))
	}
}
