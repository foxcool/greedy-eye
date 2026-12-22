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
	income, err := h.netIncome(ctx, quoteAssetID, from, to, includeExcluded)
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
		Notes:                      runwayNotes(money, income.unvalued, burn.Msg.GetUnread()),
	}
	if share, ok := money.stableShare(); ok {
		out.LiquidStableShare = new(share.StringFixed(stableShareDecimals))
	}
	return connect.NewResponse(out), nil
}

// periodIncome is the net income of a period and how many of its events have an
// asset no price was found for.
type periodIncome struct {
	net      decimal.Decimal
	unvalued int32
}

// netIncome sums the income reports of the caller's portfolios and of the
// accounts outside any, which hold money the liquid sum counts and spending the
// burn does.
func (h *Handler) netIncome(ctx context.Context, quoteAssetID string, from, to time.Time, includeExcluded bool) (periodIncome, error) {
	var requests []*apiv1.GetIncomeReportRequest
	err := eachPage(func(token *string) (string, int, error) {
		resp, err := h.pfClient.ListPortfolios(ctx, connect.NewRequest(&apiv1.ListPortfoliosRequest{PageSize: &h.holdingsPageSize, PageToken: token}))
		if err != nil {
			return "", 0, err
		}
		for _, p := range resp.Msg.GetPortfolios() {
			if includeExcluded || !p.GetExcludedFromTotals() {
				requests = append(requests, &apiv1.GetIncomeReportRequest{PortfolioId: &p.Id})
			}
		}
		return resp.Msg.GetNextPageToken(), len(resp.Msg.GetPortfolios()), nil
	})
	if err != nil {
		return periodIncome{}, err
	}
	err = eachPage(func(token *string) (string, int, error) {
		resp, err := h.pfClient.ListAccounts(ctx, connect.NewRequest(&apiv1.ListAccountsRequest{PageSize: &h.holdingsPageSize, PageToken: token}))
		if err != nil {
			return "", 0, err
		}
		for _, a := range resp.Msg.GetAccounts() {
			// A service account is a provider key and earns nothing.
			if a.GetPortfolioId() == "" && a.GetType() != apiv1.AccountType_ACCOUNT_TYPE_SERVICE {
				requests = append(requests, &apiv1.GetIncomeReportRequest{AccountId: &a.Id})
			}
		}
		return resp.Msg.GetNextPageToken(), len(resp.Msg.GetAccounts()), nil
	})
	if err != nil {
		return periodIncome{}, err
	}

	var out periodIncome
	unvalued := map[string]bool{} // by event: a report lists one once per unpriced asset
	for _, req := range requests {
		req.From, req.To, req.QuoteAssetId = timestamppb.New(from), timestamppb.New(to), &quoteAssetID
		resp, err := h.pfClient.GetIncomeReport(ctx, connect.NewRequest(req))
		if err != nil {
			return periodIncome{}, err
		}
		net, err := unscaled(resp.Msg.GetNetValue(), resp.Msg.GetValueDecimals())
		if err != nil {
			return periodIncome{}, connect.NewError(connect.CodeInternal, err)
		}
		out.net = out.net.Add(net)
		for _, u := range resp.Msg.GetUnvalued() {
			unvalued[u.GetEventId()] = true
		}
	}
	out.unvalued = int32(len(unvalued)) // #nosec G115 -- bounded by the event count
	return out, nil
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
