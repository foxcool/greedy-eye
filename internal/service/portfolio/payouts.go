package portfolio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/assetread"
	"github.com/foxcool/greedy-eye/internal/entity"
)

const (
	payoutDaysDefault = 90
	payoutDaysMax     = 365
	// payoutStale is the age a schedule is called stale at. It is read daily.
	payoutStale = 7 * 24 * time.Hour
	// payoutUndatedDays is how long after its record date a dividend with no payment
	// date is listed. A Russian issuer pays within 25 working days of it, which with
	// the January holidays is up to 46 days.
	payoutUndatedDays = 50
)

// PayoutStore reads the payout schedules market data keeps.
type PayoutStore interface {
	// PayoutSchedules returns the schedule of each asset bound to source, by asset
	// id. One not read yet is there with no ReadAt and no Problem.
	PayoutSchedules(ctx context.Context, source string, assetIDs []string) (map[string]*entity.PayoutSchedule, error)
}

// WithPayouts returns a new Handler that serves payout schedules. With off set the
// source is turned off in the settings, and nothing of it is shown.
func (h *Handler) WithPayouts(store PayoutStore, off bool) *Handler {
	copied := h.clone()
	copied.payouts, copied.payoutsOff = store, off
	return copied
}

// heldPaper is a paper with what is held of it in everything asked about.
type heldPaper struct {
	asset    *apiv1.Asset
	quantity decimal.Decimal
}

func (h *Handler) GetUpcomingPayouts(ctx context.Context, req *connect.Request[apiv1.GetUpcomingPayoutsRequest]) (*connect.Response[apiv1.GetUpcomingPayoutsResponse], error) {
	if h.payouts == nil || h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("payout schedules are not configured"))
	}
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	days := cmp.Or(req.Msg.GetDays(), payoutDaysDefault)
	if days > payoutDaysMax {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("days must be at most %d", payoutDaysMax))
	}
	var over counted
	if id := req.Msg.GetPortfolioId(); id != "" {
		over, err = h.countedOne(ctx, id)
	} else {
		over, err = h.countedFor(ctx, user.ID, inTotal, false)
	}
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	last := today.AddDate(0, 0, int(days)-1)
	resp := &apiv1.GetUpcomingPayoutsResponse{
		Source: entity.PayoutSource, TurnedOff: h.payoutsOff,
		FromDate: today.Format(time.DateOnly), ToDate: last.Format(time.DateOnly),
		LostPortfolioIds: over.lost, Portfolios: over.toProto(),
	}
	if h.payoutsOff {
		return connect.NewResponse(resp), nil
	}
	papers, err := h.papersHeld(ctx, over)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(papers))
	for i, p := range papers {
		ids[i] = p.asset.Id
	}
	schedules, err := h.payouts.PayoutSchedules(ctx, entity.PayoutSource, ids)
	if err != nil {
		return nil, toConnectError(err)
	}
	for _, p := range papers {
		schedule := schedules[p.asset.Id]
		resp.Papers = append(resp.Papers, payoutPaperToProto(p, schedule, now))
		if schedule == nil {
			continue
		}
		for _, payout := range schedule.Payouts {
			switch {
			case !upcoming(payout, today, last):
			case payout.Kind == entity.PayoutOffer:
				resp.Offers = append(resp.Offers, &apiv1.BondOffer{AssetId: p.asset.Id, Date: payout.On().Format(time.DateOnly), SourceType: payout.SourceType})
			default:
				resp.Payouts = append(resp.Payouts, payoutToProto(payout, p, today))
			}
		}
	}
	// Stable: those of one day stay by symbol, as the papers are.
	slices.SortStableFunc(resp.Payouts, func(a, b *apiv1.UpcomingPayout) int { return cmp.Compare(a.Date, b.Date) })
	slices.SortStableFunc(resp.Offers, func(a, b *apiv1.BondOffer) int { return cmp.Compare(a.Date, b.Date) })
	return connect.NewResponse(resp), nil
}

// papersHeld is the shares, funds and bonds held in the set, by symbol, each once.
// What a total leaves out by a verdict or by hand is left out here too.
func (h *Handler) papersHeld(ctx context.Context, over counted) ([]heldPaper, error) {
	set := over.all()
	holdings, err := h.allHoldings(ctx, ListHoldingsOpts{In: &set})
	if err != nil {
		return nil, toConnectError(err)
	}
	quarantined, err := h.assetQuarantine(ctx, holdings)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("get asset verdicts: %w", err))
	}
	quantities := map[string]decimal.Decimal{}
	var ids []string
	for _, hld := range holdings {
		if excludedByCurrentVerdict(hld, quarantined) {
			continue
		}
		sum, seen := quantities[hld.AssetID]
		if !seen {
			ids = append(ids, hld.AssetID)
		}
		quantities[hld.AssetID] = sum.Add(hld.Amount.Shift(-entity.DecI32(hld.Decimals)))
	}
	var out []heldPaper
	err = assetread.Each(ctx, h.mdClient, ids, func(a *apiv1.Asset) {
		switch a.GetType() {
		case apiv1.AssetType_ASSET_TYPE_STOCK, apiv1.AssetType_ASSET_TYPE_FUND, apiv1.AssetType_ASSET_TYPE_BOND:
			if q := quantities[a.GetId()]; q.IsPositive() {
				out = append(out, heldPaper{asset: a, quantity: q})
			}
		}
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("get assets: %w", err))
	}
	slices.SortFunc(out, func(a, b heldPaper) int {
		return cmp.Or(cmp.Compare(a.asset.GetSymbol(), b.asset.GetSymbol()), cmp.Compare(a.asset.Id, b.asset.Id))
	})
	return out, nil
}

// upcoming says whether an entry is listed on today, last being the furthest day
// asked about.
func upcoming(p entity.Payout, today, last time.Time) bool {
	from := today
	if p.DueOn.IsZero() {
		from = today.AddDate(0, 0, -payoutUndatedDays)
	}
	on := p.On()
	return !on.Before(from) && !on.After(last)
}

func payoutToProto(p entity.Payout, paper heldPaper, today time.Time) *apiv1.UpcomingPayout {
	out := &apiv1.UpcomingPayout{
		AssetId: paper.asset.Id, Kind: apiv1.PayoutKind_PAYOUT_KIND_COUPON, Status: apiv1.PayoutStatus_PAYOUT_STATUS_SCHEDULED,
		Date: p.On().Format(time.DateOnly), DateBasis: apiv1.PayoutDateBasis_PAYOUT_DATE_BASIS_PAYMENT,
		PaymentDate: dayString(p.DueOn), RecordDate: dayString(p.RecordOn), LastBuyDate: dayString(p.LastBuyOn), DeclaredDate: dayString(p.DeclaredOn),
		RecordDatePassed: passed(p.RecordOn, today), LastBuyDatePassed: passed(p.LastBuyOn, today),
		Tax: payoutTax(p, paper.asset.GetType()), SourceType: p.SourceType,
	}
	if p.DueOn.IsZero() {
		out.DateBasis = apiv1.PayoutDateBasis_PAYOUT_DATE_BASIS_RECORD
	}
	if p.Kind == entity.PayoutDividend {
		out.Kind = apiv1.PayoutKind_PAYOUT_KIND_DIVIDEND
		out.Status = apiv1.PayoutStatus_PAYOUT_STATUS_NOT_CONFIRMED
		// The source lists some dividends before they are declared, with the day they
		// are to be.
		if !p.DeclaredOn.IsZero() && !p.DeclaredOn.After(today) {
			out.Status = apiv1.PayoutStatus_PAYOUT_STATUS_DECLARED
		}
	}
	if p.Cancelled {
		out.Status = apiv1.PayoutStatus_PAYOUT_STATUS_CANCELLED
	}
	if p.Amount != nil {
		out.AmountPerPaper, out.Currency = new(p.Amount.String()), &p.Currency
		if !p.Cancelled {
			out.AmountIfHeld = new(p.Amount.Mul(paper.quantity).String())
		}
	}
	return out
}

// payoutTax says whether tax is off an amount, where amounts of the source were
// compared with what issuers declared: see docs/providers.md. Its contract is silent.
func payoutTax(p entity.Payout, paper apiv1.AssetType) apiv1.PayoutTax {
	checked := p.Amount != nil && (p.Kind == entity.PayoutCoupon && p.Currency == "RUB" ||
		p.Kind == entity.PayoutDividend && paper == apiv1.AssetType_ASSET_TYPE_STOCK && (p.Currency == "RUB" || p.Currency == "USD"))
	if checked {
		return apiv1.PayoutTax_PAYOUT_TAX_BEFORE
	}
	return apiv1.PayoutTax_PAYOUT_TAX_NOT_STATED
}

func payoutPaperToProto(p heldPaper, schedule *entity.PayoutSchedule, now time.Time) *apiv1.PayoutPaper {
	out := &apiv1.PayoutPaper{
		AssetId: p.asset.Id, Symbol: p.asset.GetSymbol(), Name: p.asset.GetName(), Type: p.asset.GetType(), Quantity: p.quantity.String(),
	}
	if schedule == nil {
		out.Gap = apiv1.PayoutGap_PAYOUT_GAP_NOT_BOUND
		return out
	}
	switch schedule.Problem {
	case entity.PayoutProblemNone:
		if schedule.ReadAt.IsZero() {
			out.Gap = apiv1.PayoutGap_PAYOUT_GAP_NOT_READ_YET
		}
	case entity.PayoutUnknownPaper:
		out.Gap = apiv1.PayoutGap_PAYOUT_GAP_UNKNOWN_PAPER
	case entity.PayoutNoAccount:
		out.Gap = apiv1.PayoutGap_PAYOUT_GAP_NO_ACCOUNT
	default:
		out.Gap = apiv1.PayoutGap_PAYOUT_GAP_UNREADABLE
	}
	if !schedule.ReadAt.IsZero() {
		out.ReadAt = timestamppb.New(schedule.ReadAt)
		out.Stale = now.Sub(schedule.ReadAt) > payoutStale
	}
	return out
}

func dayString(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	return new(t.Format(time.DateOnly))
}

func passed(day, today time.Time) *bool {
	if day.IsZero() {
		return nil
	}
	return new(day.Before(today))
}
