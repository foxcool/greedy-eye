package entity

import (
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
