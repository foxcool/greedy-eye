package entity

import (
	"errors"
	"time"

	"github.com/shopspring/decimal"
)

// PayoutSource is where payout schedules are read, by provider slug, which is also
// the namespace papers are bound to it in.
const PayoutSource = "tinvest"

// PayoutKind is what a paper's schedule announces.
type PayoutKind string

const (
	PayoutDividend PayoutKind = "dividend"
	PayoutCoupon   PayoutKind = "coupon"
	// PayoutOffer is a day the issuer or the holder may end the bond early. No
	// money is paid by itself then.
	PayoutOffer PayoutKind = "offer"
)

// Payout is one entry of a paper's schedule, as its source states it. It is a
// plan and never income: the ledger records what was received. Dates are days, in
// UTC; a zero one was not stated.
type Payout struct {
	Kind PayoutKind
	// DueOn is when the money is paid; for an offer, the day of the offer.
	DueOn time.Time
	// RecordOn is the day whose holders are paid, LastBuyOn the last day to buy
	// and still be one of them.
	RecordOn, LastBuyOn time.Time
	DeclaredOn          time.Time
	// Amount is per paper. Nil when not known: a coupon not set yet, or a source
	// that states zero.
	Amount *decimal.Decimal
	// Currency is an ISO code, empty with no Amount.
	Currency string
	// SourceType is the source's own word for the sort of payout.
	SourceType string
	Cancelled  bool
}

// On is the day the entry stands at in a calendar: DueOn, else RecordOn.
func (p Payout) On() time.Time {
	if p.DueOn.IsZero() {
		return p.RecordOn
	}
	return p.DueOn
}

// ErrUnknownPaper is a source's answer that it does not know a paper. It is about
// that paper and no sign that the source is failing.
var ErrUnknownPaper = errors.New("the source does not know the paper")

// PayoutProblem is why the latest attempt to read a schedule gave none.
type PayoutProblem string

const (
	PayoutProblemNone PayoutProblem = ""
	// PayoutUnreadable: the source did not answer, or not in full.
	PayoutUnreadable PayoutProblem = "unreadable"
	// PayoutUnknownPaper: see ErrUnknownPaper.
	PayoutUnknownPaper PayoutProblem = "unknown_paper"
	// PayoutNoAccount: this instance has no usable account at the source.
	PayoutNoAccount PayoutProblem = "no_account"
)

// PaperRef is a paper in the namespace of the source its schedule is read from.
type PaperRef struct {
	Ref  string
	Bond bool
}

// PayoutSchedule is what is known of one asset's payouts.
type PayoutSchedule struct {
	// ReadAt is when Payouts were read; zero when they never were.
	ReadAt time.Time
	// Problem is that of the latest attempt; Payouts are then of an earlier one.
	Problem PayoutProblem
	Payouts []Payout
}
