package entity

import (
	"errors"
	"slices"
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

	// DepositsUSD and LoansUSD are what a lending market took in and lent out.
	// SizeUSD of such a market is the difference, the money left to withdraw.
	// Nil when the publisher does not list the pool as one that lends.
	DepositsUSD *decimal.Decimal
	LoansUSD    *decimal.Decimal

	// Coin identifies, for the publisher's price feed, the coin the pool takes. A
	// staking pool's size can be counted in it. Empty when it is not known.
	Coin string
	// OnlyCoin says that Coin is the one coin the pool takes, and not the first of
	// several. The daily record does not keep it: a staking pool read back from
	// there has it false.
	OnlyCoin bool
}

// YieldAnswer is one read of a publisher's pools, with what of it was not read.
type YieldAnswer struct {
	Pools []YieldPool
	// ProtocolsError is why the publisher's list of protocols was not read; empty when
	// it was. An earlier list then tells the kinds, unless StakingUnread is set.
	ProtocolsError string
	// StakingUnread says that no list of protocols has been read yet: a staking pool
	// cannot be told from a lending one, and both have YieldKindUnknown.
	StakingUnread bool
	// Unreadable are the ids of pools whose rows were skipped: a field had a wrong type,
	// or there was no size. An id is empty when it could not be read either.
	Unreadable []string
	// UnreadableProtocols counts the malformed rows of the list of protocols.
	UnreadableProtocols int
}

// MayHold reports whether the pool may be in the answer although it is not in Pools:
// its row, or one that names no pool, was skipped.
func (a YieldAnswer) MayHold(poolID string) bool {
	return slices.Contains(a.Unreadable, poolID) || slices.Contains(a.Unreadable, "")
}

// PoolLoans is what a lending market took in and lent out, in dollars.
type PoolLoans struct {
	Deposits, Loans decimal.Decimal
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

// ErrNoRateHistory is a publisher's answer that it has nothing about a pool's past.
// It is about that pool and no sign that the publisher is refusing requests.
var ErrNoRateHistory = errors.New("the publisher has no history of the pool")

// DailyRate is a pool's base rate as its publisher states it for a past UTC day.
type DailyRate struct {
	Day      time.Time
	BaseRate decimal.Decimal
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
	// Amortizing is as in BondYield; a broker can miss it.
	Amortizing bool
}

// FixedCouponOFZ reports whether an exchange ticker is a rouble OFZ with a fixed
// coupon. The Ministry of Finance numbers its series by type: 25 and 26 are
// fixed. Floating (29), amortised (46) and inflation-linked (52) ones state a
// yield that does not compare with a fixed one of the same term.
func FixedCouponOFZ(ticker string) bool {
	return strings.HasPrefix(ticker, "SU25") || strings.HasPrefix(ticker, "SU26")
}

// YieldAlertKind is what an alert is about.
type YieldAlertKind string

const (
	// YieldAlertRateJump is a base rate far from its 30-day mean.
	YieldAlertRateJump YieldAlertKind = "rate_jump"
	// YieldAlertOutflow is money leaving a pool fast.
	YieldAlertOutflow YieldAlertKind = "outflow"
)

// OutflowMeasure is what is compared to tell that money left a pool.
type OutflowMeasure string

const (
	// OutflowOfSize is the pool's size as the source states it. For a market that
	// lends and is not known to, that is the deposits nobody has borrowed.
	OutflowOfSize OutflowMeasure = "size"
	// OutflowInCoins is the amount of staked coins.
	OutflowInCoins OutflowMeasure = "coins"
	// OutflowOfDeposits is what depositors hold in a market that lends.
	OutflowOfDeposits OutflowMeasure = "deposits"
)

// YieldAlertEnd is why an event is over.
type YieldAlertEnd string

const (
	// YieldAlertEndOrdinary: measured, and within the limits again.
	YieldAlertEndOrdinary YieldAlertEnd = "ordinary"
	// YieldAlertEndPoolGone: the pool has been off the record too long to wait.
	YieldAlertEndPoolGone YieldAlertEnd = "pool_gone"
	// YieldAlertEndRuleOff: the rule that raised it was turned off.
	YieldAlertEndRuleOff YieldAlertEnd = "rule_off"
	// YieldAlertEndMeasureChanged: the pool is now measured by something else.
	YieldAlertEndMeasureChanged YieldAlertEnd = "measure_changed"
)

// YieldAlert is one event at one pool, from the day it was noticed until it
// ends. The figures are those of the day it was noticed.
type YieldAlert struct {
	ID     string
	PoolID string
	Kind   YieldAlertKind
	// StartedOn is the recorded day that raised it, LastCheckedOn the newest one
	// it was measured on, and EndedOn, when set, the one that ended it.
	StartedOn     time.Time
	LastCheckedOn time.Time
	EndedOn       *time.Time
	RaisedAt      time.Time

	// BaseRate and MeanRate explain a rate jump, in percent per year.
	BaseRate *decimal.Decimal
	MeanRate *decimal.Decimal
	// MeanFromPublisher says the mean is the publisher's and not of our record.
	// Only alerts raised before the record alone was used have it.
	MeanFromPublisher bool
	// Change1d and Change7d explain an outflow, in percent; below zero is a
	// fall. Nil when that period could not be measured.
	Change1d *decimal.Decimal
	Change7d *decimal.Decimal
	// Measure is what an outflow's change is of; empty for a rate jump.
	Measure OutflowMeasure
	// EndedBecause is empty while the event lasts, and for one that ended before
	// reasons were kept.
	EndedBecause YieldAlertEnd

	// Pool describes the pool as recorded on StartedOn. Set on read.
	Pool YieldPool
}
