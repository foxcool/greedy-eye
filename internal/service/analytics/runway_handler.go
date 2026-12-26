package analytics

import (
	"cmp"
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/foxcool/greedy-eye/internal/quoting"
)

// GetRunway says how long the caller's liquid money lasts. Every term comes from
// the portfolio service, asked for the same currency and the same portfolios;
// buildRunway divides them.
func (h *Handler) GetRunway(ctx context.Context, req *connect.Request[apiv1.GetRunwayRequest]) (*connect.Response[apiv1.GetRunwayResponse], error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}
	if _, ok := middleware.UserFromContext(ctx); !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	valuation := pricefresh.PolicyFrom(ctx, h.setClient, h.log)
	quoteAssetID, err := quoting.ResolveQuote(ctx, h.mdClient, cmp.Or(req.Msg.GetQuoteAssetId(), valuation.QuoteAsset()))
	if err != nil {
		return nil, err
	}
	includeExcluded := req.Msg.GetIncludeExcludedPortfolios()

	held, err := h.pfClient.GetLiquidity(ctx, connect.NewRequest(&apiv1.GetLiquidityRequest{
		QuoteAssetId: &quoteAssetID, IncludeExcludedPortfolios: &includeExcluded,
	}))
	if err != nil {
		return nil, err
	}
	scale := held.Msg.GetValueDecimals()
	money, err := splitLiquidity(held.Msg.GetByLiquidity(), scale)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	burn, err := h.pfClient.GetBurn(ctx, connect.NewRequest(&apiv1.GetBurnRequest{
		QuoteAssetId: &quoteAssetID, IncludeExcludedPortfolios: &includeExcluded,
	}))
	if err != nil {
		return nil, err
	}
	// Which portfolios count is the portfolio service's to say.
	portfolios := held.Msg.GetPortfolios()
	var monthlyBurn *decimal.Decimal
	if burn.Msg.MonthlyValue != nil {
		v, err := unscaled(burn.Msg.GetMonthlyValue(), burn.Msg.GetValueDecimals())
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		monthlyBurn = &v
	}

	now := h.now()
	from, to := incomePeriod(now)
	income, err := h.netIncome(ctx, includeExcluded, quoteAssetID, from, to)
	if err != nil {
		return nil, err
	}
	// Rounded before it is used, so the months follow from the figures shown.
	monthlyIncome := income.net.DivRound(decimal.NewFromInt(runwayIncomeMonths), entity.DecI32(scale))

	lasts := buildRunway(money, monthlyBurn, monthlyIncome)
	raw := func(d decimal.Decimal) string { return d.Shift(entity.DecI32(scale)).Round(0).String() }
	out := &apiv1.GetRunwayResponse{
		QuoteAssetId: quoteAssetID, ValueDecimals: scale, CalculatedAt: timestamppb.New(now),
		Months: lasts.withIncome, MonthsWithoutIncome: lasts.withoutIncome, StableMonths: lasts.stableOnly,
		TotalValue: raw(money.total()), LiquidValue: raw(money.liquid),
		LockedValue: raw(money.locked), UnflaggedValue: raw(money.unflagged),
		LiquidStableValue:  raw(money.liquidStable),
		MonthlyIncomeValue: raw(monthlyIncome), IncomeNetValue: raw(income.net),
		IncomeFrom: timestamppb.New(from), IncomeTo: timestamppb.New(to),
		UnvaluedIncomeEvents:       income.unvalued,
		Burn:                       burn.Msg,
		ExcludedCount:              held.Msg.GetExcludedCount(),
		ExcludedValue:              held.Msg.GetExcludedValue(),
		Coverage:                   held.Msg.GetCoverage(),
		IncludesExcludedPortfolios: includeExcluded,
		LostPortfolioIds:           held.Msg.GetLostPortfolioIds(),
		Notes:                      runwayNotes(money, income.unvalued, burn.Msg.GetUnread(), len(held.Msg.GetLostPortfolioIds())),
	}
	if share, ok := money.stableShare(); ok {
		out.LiquidStableShare = new(share.StringFixed(stableShareDecimals))
	}
	if out.WithinBudgets, err = h.withinBudgets(ctx, money, portfolios, monthlyIncome, quoteAssetID, scale, includeExcluded); err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

// periodIncome is the net income of a period and how many of its events have an
// asset no price was found for.
type periodIncome struct {
	net      decimal.Decimal
	unvalued int32
}

// netIncome is the income of the portfolios the liquid money is counted over,
// which the portfolio service picks by the same rule for both.
func (h *Handler) netIncome(ctx context.Context, includeExcluded bool, quoteAssetID string, from, to time.Time) (periodIncome, error) {
	resp, err := h.pfClient.GetIncomeReport(ctx, connect.NewRequest(&apiv1.GetIncomeReportRequest{
		From: timestamppb.New(from), To: timestamppb.New(to), QuoteAssetId: &quoteAssetID, IncludeExcludedPortfolios: &includeExcluded,
	}))
	if err != nil {
		return periodIncome{}, err
	}
	net, err := unscaled(resp.Msg.GetNetValue(), resp.Msg.GetValueDecimals())
	if err != nil {
		return periodIncome{}, connect.NewError(connect.CodeInternal, err)
	}
	unvalued := map[string]bool{} // by event: a report lists one once per unpriced asset
	for _, u := range resp.Msg.GetUnvalued() {
		unvalued[u.GetEventId()] = true
	}
	return periodIncome{net: net, unvalued: int32(len(unvalued))}, nil // #nosec G115 -- bounded by the event count
}

// eachPage calls read with each page token until there is no next page. A server
// that repeats its cursor, or gives one with no rows, fails the walk: a sum over
// the pages read so far would pass for the whole.
func eachPage(read func(token *string) (next string, rows int, err error)) error {
	var token *string
	for {
		next, rows, err := read(token)
		if err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		if rows == 0 || token != nil && next == *token {
			return connect.NewError(connect.CodeInternal, errors.New("the portfolio service returned a page that leads nowhere"))
		}
		token = &next
	}
}
