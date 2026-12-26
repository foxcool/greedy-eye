package portfolio

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
)

const (
	// burnWindowMonths is how many complete calendar months the observed burn
	// looks back over. The window is fixed: a month that is not covered leaves
	// it and no older one takes its place, or a reader that stopped would keep
	// a burn from months long gone.
	burnWindowMonths = 6
	// minCoveredMonths is how many of them it takes to call an average a burn.
	minCoveredMonths = 3
)

// spendingKey is what one report row groups. The category is empty for the
// outflows nobody has classified.
type spendingKey struct {
	month      time.Time
	categoryID string
}

// spendingRow is the sums of one month x category, in cents of the display
// currency: they are rounded once, here, so that every figure made of rows
// adds up from what the rows show.
type spendingRow struct {
	spendingKey
	regular        decimal.Decimal // what enters the average
	oneOff         decimal.Decimal
	events         int
	unvaluedEvents int
	// par is what the row takes at par, by whether it enters the average.
	parRegular, parOneOff parSpending
	// gapEvents are the regular outflows whose asset has prices, only none near
	// the date: money the row is short of.
	gapEvents int
}

func (r spendingRow) value() decimal.Decimal { return r.regular.Add(r.oneOff) }

// parSpending is the outflows whose stablecoins had no price near their date and
// were valued at par, and the money that rests on that.
type parSpending struct {
	events int
	value  decimal.Decimal
}

func (p parSpending) plus(o parSpending) parSpending {
	return parSpending{events: p.events + o.events, value: p.value.Add(o.value)}
}

// unvaluedSpending is the outflows of one asset that had no price near them.
type unvaluedSpending struct {
	assetID string
	events  int
	gap     bool
}

type spendingReport struct {
	rows     []spendingRow
	unvalued []unvaluedSpending
	toOthers transfersToOthers
}

// transfersToOthers is what was left out of the rows on another person's word.
type transfersToOthers struct {
	events, unvalued int
	value            decimal.Decimal
	named            []*apiv1.TransferToOther
}

// maxNamedTransfers caps how many transfers a report names; the count is exact.
const maxNamedTransfers = 100

func (t *transfersToOthers) add(e *entity.LedgerEvent, value decimal.Decimal, complete bool) {
	t.events++
	t.value = t.value.Add(value)
	named := &apiv1.TransferToOther{EventId: e.ID, AccountId: e.AccountID, ExecutedAt: timestamppb.New(e.ExecutedAt), Counterparty: e.Counterparty}
	if complete {
		named.Value = new(spendingCents(value))
	} else {
		t.unvalued++
	}
	t.named = append(t.named, named)
}

func (t transfersToOthers) toProto() *apiv1.TransfersToOthers {
	if t.events == 0 {
		return nil
	}
	latest := slices.Clone(t.named)
	slices.SortFunc(latest, func(a, b *apiv1.TransferToOther) int {
		return cmp.Or(b.ExecutedAt.AsTime().Compare(a.ExecutedAt.AsTime()), cmp.Compare(b.EventId, a.EventId))
	})
	latest = latest[:min(len(latest), maxNamedTransfers)]
	return &apiv1.TransfersToOthers{Latest: latest, Events: intToI32(t.events), Value: spendingCents(t.value), UnvaluedEvents: intToI32(t.unvalued)}
}

// spendingPrices is what the report asks about prices: the unit price of an
// asset on a date, what a listed stablecoin is worth at par when there is none,
// and whether the asset is priced at all, which tells a hole in our prices from
// a token nobody prices.
type spendingPrices struct {
	at  eventPrice
	par eventPrice
	has func(assetID string) bool
}

// judgedOutflows is outflows of one owner's accounts and what that owner's
// transfers are told by.
type judgedOutflows struct {
	events []*entity.LedgerEvent
	known  addresses
}

// buildSpendingReport sums outflow events into rows of month (UTC) x category.
//
// An event is spending unless it is not an outflow candidate, is classified as
// an own transfer or a duplicate, or went to one of the owner's own addresses,
// which outranks its classification as it does in ClassifyOutflows. An
// unclassified one is spending. A fee leg is not, and an event with nothing
// else is no event here.
//
// A movement with no price is valued at par when its asset is a listed
// stablecoin, and the row says how much rests on that. Any other adds to no
// value: its event is counted on the row and its asset is named.
//
// An unclassified one to an account of somebody else that is as good as the
// owner's (addresses.others) is not spending, and is summed apart: it is left out
// on another person's word.
func buildSpendingReport(judged []judgedOutflows, prices spendingPrices) spendingReport {
	rows := map[spendingKey]*spendingRow{}
	unvalued := map[string]*unvaluedSpending{}
	var toOthers transfersToOthers

	eachOutflow := func(e *entity.LedgerEvent, known addresses) {
		if !e.IsOutflowCandidate() {
			return
		}
		kind, categoryID, _ := applyOwnTransfer(e.ExpenseKind, e.CategoryID, e.Counterparty, known.own)
		if kind != "" && !kind.IsSpending() {
			return
		}

		v := valueEvent(e, prices)
		if !v.moved {
			return
		}
		if kind == "" && known.others[normalizeAddress(e.Counterparty)] {
			toOthers.add(e, v.value, v.complete())
			return
		}

		key := spendingKey{month: monthOf(e.ExecutedAt), categoryID: categoryID}
		row := rows[key]
		if row == nil {
			row = &spendingRow{spendingKey: key}
			rows[key] = row
		}
		row.events++
		if kind == entity.ExpenseOneOff {
			row.oneOff, row.parOneOff = row.oneOff.Add(v.value), row.parOneOff.plus(v.par)
		} else {
			row.regular, row.parRegular = row.regular.Add(v.value), row.parRegular.plus(v.par)
		}
		gap := false
		for assetID := range v.noUnit {
			u := unvalued[assetID]
			if u == nil {
				u = &unvaluedSpending{assetID: assetID, gap: prices.has(assetID)}
				unvalued[assetID] = u
			}
			u.events++
			gap = gap || u.gap
		}
		if !v.complete() {
			row.unvaluedEvents++
		}
		if gap && kind != entity.ExpenseOneOff {
			row.gapEvents++
		}
	}
	for _, j := range judged {
		for _, e := range j.events {
			eachOutflow(e, j.known)
		}
	}

	var report spendingReport
	for _, row := range rows {
		row.regular, row.oneOff = row.regular.Round(incomeValueDecimals), row.oneOff.Round(incomeValueDecimals)
		row.parRegular.value = row.parRegular.value.Round(incomeValueDecimals)
		row.parOneOff.value = row.parOneOff.value.Round(incomeValueDecimals)
		report.rows = append(report.rows, *row)
	}
	slices.SortFunc(report.rows, func(a, b spendingRow) int {
		return cmp.Or(
			a.month.Compare(b.month),
			falseFirst(a.categoryID == "", b.categoryID == ""), // unclassified last
			cmp.Compare(a.categoryID, b.categoryID),
		)
	})
	toOthers.value = toOthers.value.Round(incomeValueDecimals)
	report.toOthers = toOthers
	for _, u := range unvalued {
		report.unvalued = append(report.unvalued, *u)
	}
	slices.SortFunc(report.unvalued, func(a, b unvaluedSpending) int {
		return cmp.Or(
			falseFirst(!a.gap, !b.gap), // real money before what nobody prices
			cmp.Compare(b.events, a.events),
			cmp.Compare(a.assetID, b.assetID),
		)
	})
	return report
}

// eventValue is what an event's movements are worth, fees aside.
type eventValue struct {
	value  decimal.Decimal
	par    parSpending
	moved  bool            // it has a movement that is no fee
	noUnit map[string]bool // assets with no price near the date, in no value
}

// complete reports whether value has every movement.
func (v eventValue) complete() bool { return v.moved && len(v.noUnit) == 0 }

func valueEvent(e *entity.LedgerEvent, prices spendingPrices) eventValue {
	out := eventValue{noUnit: map[string]bool{}}
	for _, l := range e.Legs {
		if l.Role == entity.LedgerRoleFee {
			continue
		}
		out.moved = true
		amount := l.Amount.Shift(-entity.DecI32(l.Decimals))
		unit, priced := prices.at(l.AssetID, e.ExecutedAt)
		if !priced {
			if unit, priced = prices.par(l.AssetID, e.ExecutedAt); !priced {
				out.noUnit[l.AssetID] = true
				continue
			}
			out.par = parSpending{events: 1, value: out.par.value.Add(amount.Mul(unit))}
		}
		out.value = out.value.Add(amount.Mul(unit))
	}
	return out
}

// falseFirst orders false before true.
func falseFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

// monthOf is the first instant of at's calendar month.
//
// shortcut: UTC, as the income report has it; the owner's own time zone matters
// once a spend near midnight must land in the month they remember.
func monthOf(at time.Time) time.Time {
	at = at.UTC()
	return time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// burnWindow is the first day of each of the last burnWindowMonths complete
// months before now, oldest first.
func burnWindow(now time.Time) []time.Time {
	current := monthOf(now)
	out := make([]time.Time, 0, burnWindowMonths)
	for i := burnWindowMonths; i > 0; i-- {
		out = append(out, current.AddDate(0, -i, 0))
	}
	return out
}

// completeMonths is the first day of each calendar month that [from, to) touches
// and that is over by now, oldest first.
func completeMonths(from, to, now time.Time) []time.Time {
	var out []time.Time
	for m := monthOf(from); m.Before(to) && m.Before(monthOf(now)); m = m.AddDate(0, 1, 0) {
		out = append(out, m)
	}
	return out
}

// monthsText names months given oldest first. Three or more in a row are a range, so
// that a report since the year 1 does not list them all.
func monthsText(months []time.Time) string {
	const layout = "2006-01"
	var out []string
	for i := 0; i < len(months); {
		last := i
		for last+1 < len(months) && months[last+1].Equal(months[last].AddDate(0, 1, 0)) {
			last++
		}
		if last-i >= 2 {
			out = append(out, months[i].Format(layout)+" to "+months[last].Format(layout))
			i = last + 1
			continue
		}
		out = append(out, months[i].Format(layout))
		i++
	}
	return strings.Join(out, ", ")
}

// readHistory is one transfer history a wallet's spending is read from: one
// account on one chain.
type readHistory struct {
	name string // "<account> on <chain>"
	// coveredUntil is the time every movement before which is in the ledger;
	// zero when no read has said, or not for all of the account's addresses.
	coveredUntil time.Time
	// forGuest leaves out of a gap how far the account is read.
	forGuest bool
}

// gap says why the history does not vouch for what was spent up to until; empty
// when it does.
func (h readHistory) gap(until time.Time) string {
	switch {
	case !h.coveredUntil.Before(until):
		return ""
	case h.forGuest:
		return h.name + ": what was spent may be missing"
	case h.coveredUntil.IsZero():
		return h.name + ": no complete read has confirmed how far the history goes"
	default:
		return fmt.Sprintf("%s: read only up to %s", h.name, h.coveredUntil.UTC().Format(time.DateOnly))
	}
}

// readInFull says whether every account counted is read, and up to until.
func (c spendingCoverage) readInFull(until time.Time) bool {
	return len(c.unread) == c.elsewhere && !slices.ContainsFunc(c.histories, func(h readHistory) bool { return h.gap(until) != "" })
}

// readLag is how far behind the present a history may be and still count as read
// up to it: accounts are read hours apart, and one that failed is retried within
// a day.
const readLag = 24 * time.Hour

// periodGaps is coverageGaps for the period [from, to) of a report, which may go
// on past now.
func periodGaps(from, to, now time.Time, c spendingCoverage) []string {
	if len(c.histories) == 0 {
		return []string{noHistory}
	}
	var out []string
	if c.firstEvent.IsZero() || from.Before(c.firstEvent) {
		out = append(out, "the period began before the first recorded event")
	}
	if read := now.Add(-readLag); to.After(read) {
		to = read
	}
	for _, h := range c.histories {
		if gap := h.gap(to); gap != "" {
			out = append(out, gap)
		}
	}
	return out
}

const noHistory = "no wallet's transfer history is being read"

// coverageGaps says for each month why the ledger cannot vouch for its
// spending; an empty list means it can. A month needs every history being read
// to reach its end, and to have begun after the first event: before that the
// ledger has nothing to say, and a silent month is not one with no spending.
func coverageGaps(months []time.Time, histories []readHistory, firstEvent time.Time) map[time.Time][]string {
	out := map[time.Time][]string{}
	for _, month := range months {
		if len(histories) == 0 && firstEvent.IsZero() {
			out[month] = append(out[month], noHistory)
			continue
		}
		if firstEvent.IsZero() || month.Before(firstEvent) {
			out[month] = append(out[month], "it began before the first recorded event")
		}
		for _, h := range histories {
			if gap := h.gap(month.AddDate(0, 1, 0)); gap != "" {
				out[month] = append(out[month], gap)
			}
		}
	}
	return out
}

// burnMonth is one month of the window.
type burnMonth struct {
	month                         time.Time
	gaps                          []string // why it is not covered; empty when it is
	regular, unclassified, oneOff decimal.Decimal
	par                           parSpending // the part of regular valued at par
	unvaluedEvents                int
}

// observedBurn is the average the covered months give. known is false when too
// few are covered, and reason says so.
type observedBurn struct {
	months  []burnMonth
	covered int
	known   bool
	reason  string
	// seen is whether any month has regular spending, a covered one or not.
	seen                  bool
	monthly, unclassified decimal.Decimal
	// share is unclassified as a fraction of monthly, zero when nothing was spent.
	share decimal.Decimal
	// par is the outflows of the covered months valued at par, and the part of
	// monthly that rests on them.
	par parSpending
}

// buildObservedBurn averages the regular spending of the covered months. gaps
// is what coverageGaps found; a month in which a regular spend lacks a price it
// should have joins them here, because its sum is known to be short.
func buildObservedBurn(report spendingReport, months []time.Time, gaps map[time.Time][]string) observedBurn {
	byMonth := map[time.Time]*burnMonth{}
	var out observedBurn
	for _, m := range months {
		byMonth[m] = &burnMonth{month: m, gaps: slices.Clone(gaps[m])}
	}
	unpriced := map[time.Time]int{}
	for _, row := range report.rows {
		m := byMonth[row.month]
		if m == nil {
			continue
		}
		m.regular, m.oneOff = m.regular.Add(row.regular), m.oneOff.Add(row.oneOff)
		m.unvaluedEvents += row.unvaluedEvents
		m.par = m.par.plus(row.parRegular)
		if row.categoryID == "" {
			m.unclassified = m.unclassified.Add(row.regular)
		}
		unpriced[row.month] += row.gapEvents
	}

	var regular, unclassified decimal.Decimal
	var par parSpending
	for _, month := range months {
		m := byMonth[month]
		out.seen = out.seen || m.regular.IsPositive() || unpriced[month] > 0
		if n := unpriced[month]; n > 0 {
			m.gaps = append(m.gaps, fmt.Sprintf("%d outflow(s) in an asset we do price have no price near their date", n))
		}
		if len(m.gaps) == 0 {
			out.covered++
			regular, unclassified, par = regular.Add(m.regular), unclassified.Add(m.unclassified), par.plus(m.par)
		}
		out.months = append(out.months, *m)
	}
	if out.covered < minCoveredMonths {
		out.reason = fmt.Sprintf("only %d of the last %d complete months are covered, at least %d are needed",
			out.covered, len(months), minCoveredMonths)
		return out
	}
	n := decimal.NewFromInt(int64(out.covered))
	out.known = true
	out.monthly = regular.DivRound(n, incomeValueDecimals)
	out.unclassified = unclassified.DivRound(n, incomeValueDecimals)
	out.par = parSpending{events: par.events, value: par.value.DivRound(n, incomeValueDecimals)}
	if regular.IsPositive() {
		out.share = unclassified.DivRound(regular, burnShareDecimals)
	}
	return out
}

// burnShareDecimals scales the unclassified share: hundredths of a percent.
const burnShareDecimals = 4
