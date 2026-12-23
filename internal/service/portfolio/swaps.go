package portfolio

import (
	"cmp"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
)

// A swap across chains is two transactions with nothing in common in the ledger:
// an outflow to the service's contract, and an arrival on another chain. What
// follows only guesses which arrival answers which outflow, so it never takes
// anything off a sum: the owner confirms a pair, or says it was spending.

// swapWindow is how long after an outflow its arrival is looked for. Swap
// services usually deliver within a few minutes; the rest is room for a slow
// chain. A wider window mostly adds unrelated arrivals to choose from.
const swapWindow = 15 * time.Minute

// swapDust is the smallest amount, in units of the asset, taken for an arrival
// when values cannot be compared. Spammers follow a real transfer with tiny
// amounts of a real stablecoin, many within the window. When both sides have a value
// swapTolerance decides instead, so a small amount of a dear coin is not dust.
var swapDust = decimal.New(1, -2)

// swapTolerance is how far apart, as a share of the outflow, the two values may
// be. Services keep a small share, and our own price of a thinly traded token may
// be a few percent off; beyond a tenth it is taken for another transfer.
var swapTolerance = decimal.New(1, -1)

// swap is an outflow that may have come back to the owner on another chain.
type swap struct {
	out    *entity.LedgerEvent
	value  decimal.Decimal
	valued bool // every movement of out has a value
	// lost says the owner confirmed an arrival that is gone from the ledger.
	lost     bool
	arrivals []swapArrival // the free ones that fit, soonest first
}

// swapArrival is one event that may be what a swap brought.
type swapArrival struct {
	event  *entity.LedgerEvent
	value  decimal.Decimal
	valued bool
	// suggested marks the likeliest one. An arrival is suggested for one
	// outflow at most.
	suggested bool
}

func (s swap) suggested() *swapArrival {
	if i := slices.IndexFunc(s.arrivals, func(a swapArrival) bool { return a.suggested }); i >= 0 {
		return &s.arrivals[i]
	}
	return nil
}

// loss is what the swap cost: the value sent less the value that came. False
// when either has none.
func (s swap) loss(a swapArrival) (decimal.Decimal, bool) {
	return s.value.Sub(a.value), s.valued && a.valued
}

// eventChain is the chain the event's assets moved on, empty when it names none
// or several.
func eventChain(e *entity.LedgerEvent) string {
	var chain string
	for i, l := range e.Legs {
		if i > 0 && l.Chain != chain {
			return ""
		}
		chain = l.Chain
	}
	return chain
}

// mayAnswer reports whether the arrival came where and when a swap's would.
func mayAnswer(out, arrival *entity.LedgerEvent) bool {
	from, to := eventChain(out), eventChain(arrival)
	after := arrival.ExecutedAt.Sub(out.ExecutedAt)
	return from != "" && to != "" && from != to && after >= 0 && after <= swapWindow
}

// arrivalLost reports whether the owner confirmed an arrival for the event and
// it is gone since. One marked an own transfer by hand never had any.
func arrivalLost(e *entity.LedgerEvent) bool {
	return e.ExpenseKind == entity.ExpenseOwnTransfer && !e.ArrivalConfirmedAt.IsZero() && e.ArrivalEventID == ""
}

// findSwaps pairs the outflows nobody has classified with the arrivals that may
// answer them. An outflow is returned when an arrival is suggested for it, when
// the arrival it was confirmed with is gone, or when it is the one named by
// asked, whatever its classification.
//
// An arrival must be in assets we price, none of them quarantined: a token
// that calls itself USDT is no proceeds. One confirmed for an outflow answers no
// other. Values pair first, the closest before the rest; what has no value to
// compare goes in order of time, first out, first in.
func findSwaps(outflows, arrivals []*entity.LedgerEvent, assets map[string]*apiv1.Asset, prices spendingPrices, asked string) []swap {
	taken := map[string]bool{}
	for _, e := range outflows {
		if e.ArrivalEventID != "" && e.ID != asked {
			taken[e.ArrivalEventID] = true
		}
	}
	quarantined := func(e *entity.LedgerEvent) bool {
		return slices.ContainsFunc(e.Legs, func(l entity.LedgerLeg) bool {
			return scamfilter.Quarantines(scamfilter.Verdict(assets[l.AssetID].GetIdentityVerdict()))
		})
	}
	var proceeds []swapArrival
	for _, e := range arrivals {
		unpriced := slices.ContainsFunc(e.Legs, func(l entity.LedgerLeg) bool { return !prices.has(l.AssetID) })
		if taken[e.ID] || unpriced || quarantined(e) {
			continue
		}
		v := valueEvent(e, prices)
		proceeds = append(proceeds, swapArrival{event: e, value: v.value, valued: v.complete()})
	}
	slices.SortStableFunc(proceeds, func(a, b swapArrival) int { return a.event.ExecutedAt.Compare(b.event.ExecutedAt) })

	var found []swap
	for _, e := range outflows {
		lost := arrivalLost(e)
		if e.ExpenseKind != "" && !lost && e.ID != asked || quarantined(e) {
			continue
		}
		v := valueEvent(e, prices)
		s := swap{out: e, value: v.value, valued: v.complete(), lost: lost}
		for _, a := range proceeds {
			if mayAnswer(e, a.event) && s.fits(a) {
				s.arrivals = append(s.arrivals, a)
			}
		}
		if len(s.arrivals) > 0 || lost {
			found = append(found, s)
		}
	}
	suggestArrivals(found, prices)
	return slices.DeleteFunc(found, func(s swap) bool { return s.suggested() == nil && !s.lost && s.out.ID != asked })
}

// fits reports whether the arrival is worth about what was sent; without both
// values, whether it is more than dust.
func (s swap) fits(a swapArrival) bool {
	if loss, ok := s.loss(a); ok {
		return s.value.IsPositive() && loss.Abs().LessThanOrEqual(s.value.Mul(swapTolerance))
	}
	return slices.ContainsFunc(a.event.Legs, func(l entity.LedgerLeg) bool {
		return l.Amount.Shift(-entity.DecI32(l.Decimals)).GreaterThanOrEqual(swapDust)
	})
}

// suggestArrivals marks at most one arrival per swap, and none twice.
func suggestArrivals(found []swap, prices spendingPrices) {
	type pair struct {
		swap, arrival int
		// off is how far the values are apart, as a share; compared says it is known.
		off      decimal.Decimal
		compared bool
		// rank puts money first: what nobody prices may be a spoofed token
		// copying the real outflow, and must not take its arrival.
		rank int
	}
	var pairs []pair
	for i, s := range found {
		rank := 0
		switch {
		case s.lost:
			rank = 2
		case slices.ContainsFunc(s.out.Legs, func(l entity.LedgerLeg) bool { return !prices.has(l.AssetID) }):
			rank = 1
		}
		for j, a := range s.arrivals {
			p := pair{swap: i, arrival: j, rank: rank}
			if loss, ok := s.loss(a); ok {
				p.off, p.compared = loss.Abs().Div(s.value), true
			}
			pairs = append(pairs, p)
		}
	}
	slices.SortStableFunc(pairs, func(a, b pair) int {
		sa, sb := found[a.swap], found[b.swap]
		return cmp.Or(
			cmp.Compare(a.rank, b.rank),
			falseFirst(!a.compared, !b.compared),
			a.off.Cmp(b.off),
			sa.out.ExecutedAt.Compare(sb.out.ExecutedAt),
			sa.arrivals[a.arrival].event.ExecutedAt.Compare(sb.arrivals[b.arrival].event.ExecutedAt),
			cmp.Compare(sa.out.ID, sb.out.ID),
		)
	})
	paired, used := map[int]bool{}, map[string]bool{}
	for _, p := range pairs {
		a := &found[p.swap].arrivals[p.arrival]
		if paired[p.swap] || used[a.event.ID] {
			continue
		}
		paired[p.swap], used[a.event.ID], a.suggested = true, true, true
	}
}

// swapSum is the part of a spending sum that may be the owner's own money.
type swapSum struct {
	events   int
	unvalued int // of them, those with a movement that has no value
	value    decimal.Decimal
}

func (s swapSum) plus(o swapSum) swapSum {
	return swapSum{events: s.events + o.events, unvalued: s.unvalued + o.unvalued, value: s.value.Add(o.value)}
}

// sumSwaps adds up per month the swaps among the events of a spending sum. One
// that lost its arrival is not in it: it is still an own transfer.
func sumSwaps(found []swap, counted []*entity.LedgerEvent) map[time.Time]swapSum {
	in := make(map[string]bool, len(counted))
	for _, e := range counted {
		in[e.ID] = true
	}
	out := map[time.Time]swapSum{}
	for _, s := range found {
		if !in[s.out.ID] || s.lost || s.suggested() == nil {
			continue
		}
		one := swapSum{events: 1, value: s.value}
		if !s.valued {
			one.unvalued = 1
		}
		month := monthOf(s.out.ExecutedAt)
		out[month] = out[month].plus(one)
	}
	for month, s := range out {
		s.value = s.value.Round(incomeValueDecimals)
		out[month] = s
	}
	return out
}
