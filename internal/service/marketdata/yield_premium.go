package marketdata

import (
	"slices"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/shopspring/decimal"
)

// curvePoint is one OFZ on the rouble risk-free curve.
type curvePoint struct {
	days int
	rate decimal.Decimal
}

// riskFree holds the risk-free rates this answer has. A nil or empty one was
// not read, and a rate that needs it then has no premium.
type riskFree struct {
	treasury3M *decimal.Decimal
	keyRate    *decimal.Decimal
	ofz        []curvePoint // by term
}

func (r *riskFree) setCurve(points []curvePoint) {
	r.ofz = slices.SortedFunc(slices.Values(points), func(a, b curvePoint) int { return a.days - b.days })
}

// forTerm returns the risk-free rate a rate in currency with the given term is
// measured from. The dollar one is the 3-month Treasury whatever the term. A
// currency other than the dollar and the rouble has none.
func (r riskFree) forTerm(currency string, days int) (*decimal.Decimal, apiv1.RiskFreeBasis) {
	switch currency {
	case "USD":
		return r.treasury3M, apiv1.RiskFreeBasis_RISK_FREE_BASIS_US_TREASURY_3M
	case "RUB":
		// Without the curve a short term cannot be told from a long one.
		if len(r.ofz) == 0 {
			return nil, 0
		}
		if days < r.ofz[0].days {
			return r.keyRate, apiv1.RiskFreeBasis_RISK_FREE_BASIS_CBR_KEY_RATE
		}
		rate := interpolate(r.ofz, days)
		return &rate, apiv1.RiskFreeBasis_RISK_FREE_BASIS_OFZ_SAME_TERM
	}
	return nil, 0
}

// interpolate reads the curve at days, which is not before its first point.
func interpolate(curve []curvePoint, days int) decimal.Decimal {
	i, exact := slices.BinarySearchFunc(curve, days, func(p curvePoint, days int) int { return p.days - days })
	if exact {
		return curve[i].rate
	}
	if i == len(curve) {
		return curve[i-1].rate
	}
	from, to := curve[i-1], curve[i]
	step := to.rate.Sub(from.rate).
		Mul(decimal.NewFromInt(int64(days - from.days))).
		Div(decimal.NewFromInt(int64(to.days - from.days)))
	return from.rate.Add(step).Round(4)
}

// premium is nil when either rate is missing.
func premium(rate, riskFreeRate *decimal.Decimal, basis apiv1.RiskFreeBasis) *apiv1.Premium {
	if rate == nil || riskFreeRate == nil {
		return nil
	}
	return &apiv1.Premium{
		Basis:        basis,
		RiskFreeRate: riskFreeRate.String(),
		Points:       rate.Sub(*riskFreeRate).String(),
	}
}
