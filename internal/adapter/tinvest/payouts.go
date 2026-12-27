package tinvest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
)

const (
	pathDividends   = "/tinkoff.public.invest.api.contract.v1.InstrumentsService/GetDividends"
	pathBondCoupons = "/tinkoff.public.invest.api.contract.v1.InstrumentsService/GetBondCoupons"
	pathBondEvents  = "/tinkoff.public.invest.api.contract.v1.InstrumentsService/GetBondEvents"

	eventTypeCall     = "EVENT_TYPE_CALL"
	eventTypeCoupon   = "EVENT_TYPE_CPN"
	dividendCancelled = "Cancelled"
)

// money is the API's MoneyValue.
type money struct {
	Quotation
	Currency string `json:"currency"`
}

// amount is nil unless a positive sum in a named currency was stated. A coupon not
// set yet arrives as zero in no currency.
func (m *money) amount() (*decimal.Decimal, string) {
	if m == nil || m.Currency == "" {
		return nil, ""
	}
	d, ok := m.Decimal()
	if !ok || !d.IsPositive() {
		return nil, ""
	}
	return &d, strings.ToUpper(m.Currency)
}

type dividend struct {
	// Net is what the API calls dividend_net. Checked on 2026-12-27, it is the
	// amount as declared, before tax: see docs/providers.md.
	Net          *money    `json:"dividendNet"`
	PaymentDate  time.Time `json:"paymentDate"`
	DeclaredDate time.Time `json:"declaredDate"`
	LastBuyDate  time.Time `json:"lastBuyDate"`
	RecordDate   time.Time `json:"recordDate"`
	Type         string    `json:"dividendType"`
}

type coupon struct {
	Number     int64     `json:"couponNumber,string"`
	Date       time.Time `json:"couponDate"`
	FixDate    time.Time `json:"fixDate"`
	PayOneBond *money    `json:"payOneBond"`
	Type       string    `json:"couponType"`
}

type bondEvent struct {
	// Number counts the events of one Type; that of a coupon is its number.
	Number  int64     `json:"eventNumber"`
	Date    time.Time `json:"eventDate"`
	PayDate time.Time `json:"payDate"`
	Type    string    `json:"eventType"`
	// Operation of an offer is "O" or "C" in the answers seen.
	Operation string `json:"operationType"`
}

// Payouts returns the schedule of one paper, by its FIGI: the dividends of a share
// or a fund whose record date is in the period, or the coupons and the offers of a
// bond. It is one request for the first and two for the second; half an answer is
// an error. A paper the API does not know is entity.ErrUnknownPaper.
func (p *Provider) Payouts(ctx context.Context, paper entity.PaperRef, from, to time.Time) ([]entity.Payout, error) {
	if paper.Bond {
		return p.bondPayouts(ctx, paper.Ref, from, to)
	}
	var answer struct {
		Dividends []dividend `json:"dividends"`
	}
	if err := p.payoutCall(ctx, pathDividends, paper.Ref, from, to, &answer); err != nil {
		return nil, err
	}
	var out []entity.Payout
	for _, d := range answer.Dividends {
		payout := entity.Payout{
			Kind: entity.PayoutDividend, DueOn: day(d.PaymentDate), RecordOn: day(d.RecordDate),
			LastBuyOn: day(d.LastBuyDate), DeclaredOn: day(d.DeclaredDate),
			SourceType: d.Type, Cancelled: strings.EqualFold(d.Type, dividendCancelled),
		}
		payout.Amount, payout.Currency = d.Net.amount()
		out = append(out, payout)
	}
	return p.dated(paper.Ref, out), nil
}

func (p *Provider) bondPayouts(ctx context.Context, figi string, from, to time.Time) ([]entity.Payout, error) {
	var coupons struct {
		Events []coupon `json:"events"`
	}
	if err := p.payoutCall(ctx, pathBondCoupons, figi, from, to, &coupons); err != nil {
		return nil, err
	}
	var events struct {
		Events []bondEvent `json:"events"`
	}
	if err := p.payoutCall(ctx, pathBondEvents, figi, from, to, &events); err != nil {
		return nil, err
	}
	// A coupon that falls on a day off is paid on the next working one. Only its
	// event says which that is. The number alone does not tell coupons apart should
	// the source repeat or omit it, so the date has to agree too.
	type couponKey struct {
		number int64
		on     time.Time
	}
	paid := map[couponKey]time.Time{}
	var out []entity.Payout
	for _, e := range events.Events {
		switch e.Type {
		case eventTypeCoupon:
			paid[couponKey{e.Number, day(e.Date)}] = day(e.PayDate)
		case eventTypeCall:
			offer := entity.Payout{Kind: entity.PayoutOffer, DueOn: day(e.Date), SourceType: e.Operation}
			if !slices.Contains(out, offer) { // an exact repeat would say nothing new
				out = append(out, offer)
			}
		}
	}
	for _, c := range coupons.Events {
		payout := entity.Payout{Kind: entity.PayoutCoupon, DueOn: paid[couponKey{c.Number, day(c.Date)}], RecordOn: day(c.FixDate), SourceType: c.Type}
		if payout.DueOn.IsZero() {
			payout.DueOn = day(c.Date)
		}
		payout.Amount, payout.Currency = c.PayOneBond.amount()
		out = append(out, payout)
	}
	return p.dated(figi, out), nil
}

func (p *Provider) payoutCall(ctx context.Context, path, figi string, from, to time.Time, out any) error {
	req := map[string]string{
		"instrumentId": figi,
		"from":         from.UTC().Format(time.RFC3339),
		"to":           to.UTC().Format(time.RFC3339),
	}
	err := p.client.post(ctx, path, req, out)
	if errors.Is(err, errNotFound) {
		return fmt.Errorf("%w: %w", entity.ErrUnknownPaper, err)
	}
	return err
}

// dated drops what has no day to stand at.
func (p *Provider) dated(figi string, payouts []entity.Payout) []entity.Payout {
	out := payouts[:0]
	for _, payout := range payouts {
		if payout.On().IsZero() {
			p.log.Warn("tinvest: a payout without a date is left out", "figi", figi, "kind", string(payout.Kind))
			continue
		}
		out = append(out, payout)
	}
	return out
}

// day is the date part. The API writes some missing dates as the epoch.
func day(t time.Time) time.Time {
	if t.Unix() <= 0 {
		return time.Time{}
	}
	return t.UTC().Truncate(24 * time.Hour)
}
