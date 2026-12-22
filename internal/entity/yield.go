package entity

import (
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// YieldKind is the group a yield belongs to. Rates are compared, and medians
// taken, only within one kind.
type YieldKind string

const (
	// YieldKindUnknown marks a pool whose protocol the publisher's own protocol
	// list does not name. It is never served; the daily job reports large ones,
	// so a renamed protocol is noticed instead of vanishing.
	YieldKindUnknown YieldKind = ""
	// YieldKindStablecoin is a pool holding one stablecoin.
	YieldKindStablecoin YieldKind = "stablecoin"
	// YieldKindLiquidStaking is a token that stands for staked coins.
	YieldKindLiquidStaking YieldKind = "liquid_staking"
)

// YieldPool is what a publisher says about one DeFi pool at one moment. It is
// never an asset, and its rate is never a price.
//
// Rates are percent per year. A nil rate is one the publisher did not state,
// which is a different fact from a rate of zero.
type YieldPool struct {
	ID       string
	Kind     YieldKind
	Chain    string
	Protocol string
	Symbol   string
	// Note tells apart pools that share a protocol and a symbol, such as the
	// fund behind a tokenised one. Empty when the publisher gives none.
	Note string
	// Currency is the national currency the rate is earned in, an ISO code.
	// Empty when the rate is earned in a coin or the currency is not known.
	Currency string

	SizeUSD    decimal.Decimal
	Rate       *decimal.Decimal
	BaseRate   *decimal.Decimal
	RewardRate *decimal.Decimal
	// MeanRate30d is the publisher's own 30-day mean of Rate.
	MeanRate30d *decimal.Decimal

	// Coin identifies, for the publisher's price feed, the staked coin the
	// pool's size can be counted in. Empty when it cannot.
	Coin string
}

// YieldSnapshot is a pool as recorded on one UTC day.
type YieldSnapshot struct {
	YieldPool
	Day time.Time
	// CoinPriceUSD is the price of Coin when the size was read: SizeUSD divided
	// by it is the amount of coins, which a price move leaves alone.
	CoinPriceUSD *decimal.Decimal
	RecordedAt   time.Time
}

const (
	// YieldKindTreasury is a US Treasury constant-maturity rate.
	YieldKindTreasury YieldKind = "us_treasury"
	// YieldKindMoneyMarket is an overnight money market rate.
	YieldKindMoneyMarket YieldKind = "money_market"
	// YieldKindOFZ is a Russian government bond with a fixed coupon.
	YieldKindOFZ YieldKind = "ofz"
	// YieldKindCorporate is a corporate bond that passed the source's own checks
	// of risk and liquidity.
	YieldKindCorporate YieldKind = "corporate_bond"
)

// BondYield is what one bond yields, as its publisher states it.
type BondYield struct {
	ID   string
	Kind YieldKind
	Name string
	ISIN string
	// Currency is the currency of the nominal, an ISO code: the yield is earned
	// in it even when the trade settles in roubles.
	Currency string
	// Yield is percent per year; nil when the publisher states none, as for a
	// bond that has not traded.
	Yield *decimal.Decimal
	// YieldTo is the day Yield is calculated to: the offer or the maturity. Zero
	// when the publisher does not settle which.
	YieldTo  time.Time
	Maturity time.Time
	// Offer is the day of the offer Yield is calculated to; zero when it is
	// calculated to the maturity.
	Offer time.Time
	// Call is the date a broker attaches to a bond that may end early; zero when
	// it gives none. For an offer to sell back it falls some days before it.
	Call time.Time
	// Amortizing bonds repay the nominal in parts, so their money returns before
	// Maturity.
	Amortizing bool
	// ObservedAt is when the publisher's price behind Yield was made.
	ObservedAt time.Time
}

// BondTerms is what an exchange says a bond's yield is calculated to.
type BondTerms struct {
	YieldTo time.Time
	// Offer is set when YieldTo is an offer and not the maturity.
	Offer bool
	// Indexed bonds have a nominal that follows inflation or gold: their yield
	// is on top of that and does not compare with a plain one.
	Indexed bool
}

// FixedCouponOFZ reports whether an exchange ticker is a rouble OFZ with a fixed
// coupon. The Ministry of Finance numbers its series by type: 25 and 26 are
// fixed. Floating (29), amortised (46) and inflation-linked (52) ones state a
// yield that does not compare with a fixed one of the same term.
func FixedCouponOFZ(ticker string) bool {
	return strings.HasPrefix(ticker, "SU25") || strings.HasPrefix(ticker, "SU26")
}
