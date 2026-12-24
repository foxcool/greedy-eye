package analytics

import (
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

const (
	// runwayIncomeMonths is how many complete months the income is averaged over.
	// Always divided by all of them: nothing says which months the income
	// history covers. A missing one counts as zero, which errs towards a shorter
	// runway unless more was withheld in it than paid.
	runwayIncomeMonths = 12

	// maxRunwayMonths is the longest runway stated as a number. A hundred years
	// is not a forecast but a denominator close to zero, where a small error in
	// the burn or the income changes the answer many times over.
	maxRunwayMonths = 1200

	// stableShareDecimals scales the stable share, as the burn scales its own.
	stableShareDecimals = 4
)

// liquiditySplit is the caller's money by how soon it can be spent. The three
// values add up to the total.
type liquiditySplit struct {
	liquid, locked, unflagged decimal.Decimal
	liquidStable              decimal.Decimal // the part of liquid that is stable
	// Non-empty liquid positions no value includes, and the stable ones of them.
	unpriced, unpricedStable uint32
}

func (s liquiditySplit) total() decimal.Decimal { return s.liquid.Add(s.locked).Add(s.unflagged) }

// stableShare is the stable part of liquid as a fraction, false when nothing is
// liquid.
func (s liquiditySplit) stableShare() (decimal.Decimal, bool) {
	if !s.liquid.IsPositive() {
		return decimal.Zero, false
	}
	return s.liquidStable.DivRound(s.liquid, stableShareDecimals), true
}

// splitLiquidity sorts valued liquidity states into the three sums. A state this
// code does not know lands with the unflagged: money is liquid only when its
// source says so.
func splitLiquidity(rows []*apiv1.LiquidityValue, scale uint32) (liquiditySplit, error) {
	var out liquiditySplit
	for _, row := range rows {
		value, err := unscaled(row.GetValue(), scale)
		if err != nil {
			return out, err
		}
		switch entity.Liquidity(row.GetLiquidity()) {
		case entity.LiquidityLiquid:
			stable, err := unscaled(row.GetStableValue(), scale)
			if err != nil {
				return out, err
			}
			out.liquid, out.liquidStable = out.liquid.Add(value), out.liquidStable.Add(stable)
			out.unpriced += row.GetUnpricedCount()
			out.unpricedStable += row.GetUnpricedStableCount()
		case entity.LiquidityStaked, entity.LiquidityUnbonding, entity.LiquidityLocked, entity.LiquidityVesting:
			out.locked = out.locked.Add(value)
		default:
			out.unflagged = out.unflagged.Add(value)
		}
	}
	return out, nil
}

// unscaled reads a value of the API, a raw integer scaled by scale.
func unscaled(raw string, scale uint32) (decimal.Decimal, error) {
	v, err := decimal.NewFromString(raw)
	if err != nil {
		return decimal.Zero, fmt.Errorf("value %q: %w", raw, err)
	}
	return v.Shift(-entity.DecI32(scale)), nil
}

// runway is the three lengths GetRunway states.
type runway struct {
	withIncome, withoutIncome, stableOnly *apiv1.RunwayMonths
}

// buildRunway divides the liquid money by what a month costs. burn is nil when
// no figure applies. Income is a month's, like the burn.
func buildRunway(money liquiditySplit, burn *decimal.Decimal, income decimal.Decimal) runway {
	all := func(s apiv1.RunwayStatus) runway {
		return runway{noMonths(s), noMonths(s), noMonths(s)}
	}
	if burn == nil {
		return all(apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN)
	}
	if !burn.IsPositive() {
		return all(apiv1.RunwayStatus_RUNWAY_STATUS_ZERO_BURN)
	}
	out := runway{
		withIncome:    noMonths(apiv1.RunwayStatus_RUNWAY_STATUS_INCOME_COVERS),
		withoutIncome: monthsOf(money.liquid, *burn, money.unpriced),
		stableOnly:    monthsOf(money.liquidStable, *burn, money.unpricedStable),
	}
	if income.LessThan(*burn) {
		out.withIncome = monthsOf(money.liquid, burn.Sub(income), money.unpriced)
	}
	return out
}

func noMonths(s apiv1.RunwayStatus) *apiv1.RunwayMonths { return &apiv1.RunwayMonths{Status: s} }

// monthsOf is how long money lasts at perMonth, which is positive, rounded down
// to a tenth. unpriced is how many positions of this money no price was found
// for: with nothing else held, zero is not an amount.
func monthsOf(money, perMonth decimal.Decimal, unpriced uint32) *apiv1.RunwayMonths {
	if money.IsZero() && unpriced > 0 {
		return noMonths(apiv1.RunwayStatus_RUNWAY_STATUS_UNPRICED)
	}
	if money.GreaterThan(perMonth.Mul(decimal.NewFromInt(maxRunwayMonths))) {
		return noMonths(apiv1.RunwayStatus_RUNWAY_STATUS_BEYOND_HORIZON)
	}
	// A broker's debt can outweigh everything liquid; that lasts no time at all.
	tenths, _ := decimal.Max(money, decimal.Zero).Shift(1).QuoRem(perMonth, 0)
	return &apiv1.RunwayMonths{
		Status: apiv1.RunwayStatus_RUNWAY_STATUS_KNOWN,
		Months: new(tenths.Shift(-1).StringFixed(1)),
	}
}

// incomePeriod is the last runwayIncomeMonths complete months (UTC) before now,
// the end exclusive.
func incomePeriod(now time.Time) (from, to time.Time) {
	now = now.UTC()
	to = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return to.AddDate(0, -runwayIncomeMonths, 0), to
}

// runwayNotes says in words what the numbers alone would let a reader miss.
func runwayNotes(money liquiditySplit, unvaluedIncome int32, unread []*apiv1.UnreadSpending, lost int) []string {
	var notes []string
	if lost > 0 {
		notes = append(notes, fmt.Sprintf("%d portfolio(s) marked to count in the runway are no longer open to you, so it is over fewer portfolios than before", lost))
	}
	if share, ok := money.stableShare(); ok {
		notes = append(notes, fmt.Sprintf(
			"%s%% of the liquid money is in currencies and listed stablecoins; the rest is counted at market price and may not sell quickly at it",
			share.Shift(2).StringFixed(1)))
	}
	if unvaluedIncome > 0 {
		// Payments and withheld taxes alike, so the direction is not known.
		notes = append(notes, fmt.Sprintf(
			"%d income event(s) have no price near their date and are not, or not fully, in the income; what is missing can be payments or withheld taxes, so the income and the runway with it may be too low or too high", unvaluedIncome))
	}
	var missed []string
	for _, u := range unread {
		if !u.GetInExcludedPortfolio() {
			continue
		}
		name := u.GetAccountName()
		if u.GetChain() != "" {
			name += " on " + u.GetChain()
		}
		missed = append(missed, name)
	}
	if len(missed) > 0 {
		notes = append(notes, "portfolios excluded from totals are counted, but the observed burn does not see what is spent from: "+
			strings.Join(missed, ", "))
	}
	return notes
}
