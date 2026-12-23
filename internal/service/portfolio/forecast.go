package portfolio

import (
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
)

// maxForecastMonths bounds the horizon: past ten years burn x N says nothing.
const maxForecastMonths = 120

// forecastHorizon is the days [from, to) a forecast of so many months covers.
// The bounds are stated on the GetExpenseForecast RPC.
func forecastHorizon(now time.Time, months int) (from, to time.Time) {
	now = now.UTC()
	from = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	to = from.AddDate(0, months, 0)
	if to.Day() != from.Day() {
		// The month has no such day and AddDate ran into the next one: stop at
		// its first day, so the short month is in whole.
		to = monthOf(to)
	}
	return from, to
}

// forecastPlan is a plan with its value in the display currency, rounded to
// cents; valued is false when its currency has no usable rate.
type forecastPlan struct {
	plan   *entity.PlannedExpense
	value  decimal.Decimal
	valued bool
}

// expenseForecast is the two terms of a forecast and what neither includes.
type expenseForecast struct {
	from, to time.Time
	// burn and total are nil when no monthly figure applies: planned alone must
	// not pass for the money needed.
	burn, total *decimal.Decimal
	planned     decimal.Decimal
	counted     []forecastPlan
	unvalued    []forecastPlan
	overdue     []forecastPlan
}

// buildForecast adds the monthly burn times months to the plans of the horizon.
// A plan before it is overdue, one after it is not this forecast's. A nil
// monthly burn is an unknown one. rates answers for the present.
func buildForecast(plans []*entity.PlannedExpense, monthlyBurn *decimal.Decimal, months int, now time.Time, rates eventPrice) expenseForecast {
	var out expenseForecast
	out.from, out.to = forecastHorizon(now, months)
	for _, p := range plans {
		if !p.Date.Before(out.to) {
			continue
		}
		unit, valued := rates(p.CurrencyAssetID, now)
		row := forecastPlan{plan: p, value: p.Amount.Mul(unit).Round(incomeValueDecimals), valued: valued}
		switch {
		case p.Date.Before(out.from):
			out.overdue = append(out.overdue, row)
		case !valued:
			out.unvalued = append(out.unvalued, row)
		default:
			out.counted = append(out.counted, row)
			out.planned = out.planned.Add(row.value)
		}
	}
	if monthlyBurn != nil {
		out.burn = new(monthlyBurn.Mul(decimal.NewFromInt(int64(months))))
		out.total = new(out.burn.Add(out.planned))
	}
	return out
}
