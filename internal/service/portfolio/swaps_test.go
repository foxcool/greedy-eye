package portfolio

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
)

var swapStart = utcDay(2026, 3, 10)

// swapEvent is a movement of amount whole units on a chain, after the start.
func swapEvent(id, chain string, dir entity.LedgerDirection, asset, amount string, after time.Duration) *entity.LedgerEvent {
	leg := spendLeg(asset, dir, entity.LedgerRolePrincipal, amount)
	leg.Chain = chain
	return &entity.LedgerEvent{ID: id, Kind: entity.LedgerKindTransferOut, ExecutedAt: swapStart.Add(after), Legs: []entity.LedgerLeg{leg}}
}

func sent(id, asset, amount string, after time.Duration) *entity.LedgerEvent {
	return swapEvent(id, "eth", entity.LedgerOut, asset, amount, after)
}

func came(id, asset, amount string, after time.Duration) *entity.LedgerEvent {
	return swapEvent(id, "bsc", entity.LedgerIn, asset, amount, after)
}

// swapPrices prices usdt and eth; "gap" has prices, none near these dates.
func swapPrices() spendingPrices {
	p := pricedAssets(dollars)
	has := p.has
	p.has = func(id string) bool { return id == "gap" || has(id) }
	return p
}

// suggestedPairs is outflow → suggested arrival, "" for one listed without any.
func suggestedPairs(found []swap) map[string]string {
	out := map[string]string{}
	for _, s := range found {
		out[s.out.ID] = ""
		if a := s.suggested(); a != nil {
			out[s.out.ID] = a.event.ID
		}
	}
	return out
}

type swapEvents = []*entity.LedgerEvent

func TestFindSwaps(t *testing.T) {
	const minute = time.Minute
	onChain := func(e *entity.LedgerEvent, chain string) *entity.LedgerEvent {
		e.Legs[0].Chain = chain
		return e
	}
	confirmed := func(e *entity.LedgerEvent, arrival string) *entity.LedgerEvent {
		e.ExpenseKind, e.ArrivalEventID, e.ArrivalConfirmedAt = entity.ExpenseOwnTransfer, arrival, swapStart
		return e
	}
	for name, tc := range map[string]struct {
		out, in swapEvents
		want    map[string]string
	}{
		"came on another chain":         {swapEvents{sent("o", "eth", "0.1", 0)}, swapEvents{came("i", "usdt", "198", minute)}, map[string]string{"o": "i"}},
		"at the end of the window":      {swapEvents{sent("o", "usdt", "500", 0)}, swapEvents{came("i", "usdt", "499", swapWindow)}, map[string]string{"o": "i"}},
		"past the window":               {swapEvents{sent("o", "usdt", "500", 0)}, swapEvents{came("i", "usdt", "499", swapWindow+time.Second)}, nil},
		"came before it was sent":       {swapEvents{sent("o", "usdt", "500", minute)}, swapEvents{came("i", "usdt", "499", 0)}, nil},
		"on the same chain":             {swapEvents{sent("o", "usdt", "500", 0)}, swapEvents{onChain(came("i", "usdt", "499", minute), "eth")}, nil},
		"no chain named":                {swapEvents{onChain(sent("o", "usdt", "500", 0), "")}, swapEvents{came("i", "usdt", "499", minute)}, nil},
		"a tenth less":                  {swapEvents{sent("o", "usdt", "500", 0)}, swapEvents{came("i", "usdt", "450", minute)}, map[string]string{"o": "i"}},
		"more than a tenth less":        {swapEvents{sent("o", "usdt", "500", 0)}, swapEvents{came("i", "usdt", "449", minute)}, nil},
		"more than a tenth more":        {swapEvents{sent("o", "usdt", "500", 0)}, swapEvents{came("i", "usdt", "551", minute)}, nil},
		"nobody prices what came":       {swapEvents{sent("o", "usdt", "500", 0)}, swapEvents{came("i", "spoof", "500", minute)}, nil},
		"what came is quarantined":      {swapEvents{sent("o", "usdt", "500", 0)}, swapEvents{came("i", "scam", "500", minute)}, nil},
		"what was sent is quarantined":  {swapEvents{sent("o", "scam", "500", 0)}, swapEvents{came("i", "usdt", "500", minute)}, nil},
		"dust after an unpriced one":    {swapEvents{sent("o", "gap", "7", 0)}, swapEvents{came("i", "usdt", "0.0099", minute)}, nil},
		"the least that is not dust":    {swapEvents{sent("o", "gap", "7", 0)}, swapEvents{came("i", "usdt", "0.01", minute)}, map[string]string{"o": "i"}},
		"little of a dear coin":         {swapEvents{sent("o", "usdt", "10", 0)}, swapEvents{came("i", "eth", "0.005", minute)}, map[string]string{"o": "i"}},
		"classified as spending":        {swapEvents{classifiedAs(sent("o", "usdt", "500", 0), entity.ExpenseSpend, "food")}, swapEvents{came("i", "usdt", "499", minute)}, nil},
		"an own transfer by hand":       {swapEvents{classifiedAs(sent("o", "usdt", "500", 0), entity.ExpenseOwnTransfer, "")}, swapEvents{came("i", "usdt", "499", minute)}, nil},
		"confirmed":                     {swapEvents{confirmed(sent("o", "usdt", "500", 0), "i")}, swapEvents{came("i", "usdt", "499", minute)}, nil},
		"confirmed, the arrival gone":   {swapEvents{confirmed(sent("o", "usdt", "500", 0), "")}, nil, map[string]string{"o": ""}},
		"its arrival answers another":   {swapEvents{confirmed(sent("a", "usdt", "500", 0), "i"), sent("b", "usdt", "500", minute)}, swapEvents{came("i", "usdt", "499", 2*minute)}, nil},
		"one arrival for two":           {swapEvents{sent("a", "usdt", "480", 0), sent("b", "usdt", "500", minute)}, swapEvents{came("i", "usdt", "499", 2*minute)}, map[string]string{"b": "i"}},
		"each its own by value":         {swapEvents{sent("a", "usdt", "500", 0), sent("b", "usdt", "480", 1)}, swapEvents{came("i", "usdt", "479", minute), came("j", "usdt", "499", 2*minute)}, map[string]string{"a": "j", "b": "i"}},
		"without values in order":       {swapEvents{sent("a", "gap", "1", 0), sent("b", "gap", "2", 10*time.Second)}, swapEvents{came("i", "usdt", "20", minute), came("j", "usdt", "30", 2*minute)}, map[string]string{"a": "i", "b": "j"}},
		"a value takes it first":        {swapEvents{sent("a", "gap", "1", 0), sent("b", "usdt", "500", 1)}, swapEvents{came("i", "usdt", "499", minute)}, map[string]string{"b": "i"}},
		"a spoof does not take it":      {swapEvents{sent("a", "spoof", "500", 0), sent("b", "gap", "500", minute)}, swapEvents{came("i", "usdt", "499", 2*minute)}, map[string]string{"b": "i"}},
		"one that lost its own is last": {swapEvents{confirmed(sent("a", "usdt", "499", 0), ""), sent("b", "gap", "1", 1)}, swapEvents{came("i", "usdt", "499", minute)}, map[string]string{"a": "", "b": "i"}},
	} {
		t.Run(name, func(t *testing.T) {
			assets := map[string]*apiv1.Asset{"scam": {IdentityVerdict: new(string(scamfilter.VerdictScam))}}
			prices := swapPrices()
			has, at := prices.has, prices.at
			prices.has = func(id string) bool { return id == "scam" || has(id) }
			prices.at = func(id string, on time.Time) (decimal.Decimal, bool) {
				if id == "scam" {
					return decimal.NewFromInt(1), true
				}
				return at(id, on)
			}
			got := suggestedPairs(findSwaps(tc.out, tc.in, assets, prices, ""))
			if tc.want == nil {
				tc.want = map[string]string{}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestFindSwaps_OtherArrivalsStayOnTheList: the guess may be wrong, so the owner
// sees every free arrival that fits, soonest first.
func TestFindSwaps_OtherArrivalsStayOnTheList(t *testing.T) {
	found := findSwaps(swapEvents{sent("o", "usdt", "500", 0)},
		swapEvents{came("late", "usdt", "499", 5*time.Minute), came("soon", "usdt", "480", time.Minute)}, nil, swapPrices(), "")
	assert.Len(t, found, 1)
	assert.Equal(t, []string{"soon", "late"}, []string{found[0].arrivals[0].event.ID, found[0].arrivals[1].event.ID})
	assert.Equal(t, "late", found[0].suggested().event.ID, "closer in value")
	loss, ok := found[0].loss(*found[0].suggested())
	assert.True(t, ok)
	assert.Equal(t, "1", loss.String())
}

// TestSumSwaps: only what the sum beside it counts, by the month it was sent,
// and an unvalued one as a count. One that lost its arrival is an own transfer,
// so it is in no sum although another arrival fits it.
func TestSumSwaps(t *testing.T) {
	a, b, c := sent("a", "usdt", "500", 0), sent("b", "gap", "2", time.Hour), sent("c", "usdt", "70", 2*time.Hour)
	found := findSwaps(swapEvents{a, b, c}, swapEvents{
		came("i", "usdt", "499", time.Minute), came("j", "usdt", "9", time.Hour+time.Minute), came("k", "usdt", "69", 2*time.Hour+time.Minute),
	}, nil, swapPrices(), "")
	assert.Len(t, found, 3)
	lost := sent("d", "usdt", "40", 0)
	lost.ExpenseKind, lost.ArrivalConfirmedAt = entity.ExpenseOwnTransfer, swapStart
	alone := findSwaps(swapEvents{lost}, swapEvents{came("l", "usdt", "40", time.Minute)}, nil, swapPrices(), "")
	assert.NotNil(t, alone[0].suggested())
	got := sumSwaps(append(found, alone...), swapEvents{a, b, lost})
	assert.Len(t, got, 1)
	sum := got[monthOf(swapStart)]
	assert.Equal(t, 2, sum.events)
	assert.Equal(t, 1, sum.unvalued)
	assert.Equal(t, "500", sum.value.String())
}
