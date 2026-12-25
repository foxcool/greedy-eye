package portfolio

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/assetread"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/foxcool/greedy-eye/internal/quoting"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
)

// GetLiquidity splits the caller's holdings by how soon they can be spent. The
// valuation is valueHoldings', the one behind a portfolio's total; this only
// adds its results up another way.
func (h *Handler) GetLiquidity(ctx context.Context, req *connect.Request[apiv1.GetLiquidityRequest]) (*connect.Response[apiv1.GetLiquidityResponse], error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	valuation := pricefresh.PolicyFrom(ctx, h.setClient, h.log)
	quoteAssetID, err := quoting.ResolveQuote(ctx, h.mdClient, cmp.Or(req.Msg.GetQuoteAssetId(), valuation.QuoteAsset()))
	if err != nil {
		return nil, err
	}
	includeExcluded := req.Msg.GetIncludeExcludedPortfolios()
	over, err := h.countedFor(ctx, user.ID, inRunway, includeExcluded)
	if err != nil {
		return nil, err
	}

	var counted []countedHolding
	valued := holdingsValue{coverage: &apiv1.ValuationCoverage{}}
	for _, part := range over.parts {
		holdings, err := h.allHoldings(ctx, ListHoldingsOpts{In: &part.set})
		if err != nil {
			return nil, toConnectError(err)
		}
		// By the owner's positions, as the total of each portfolio is.
		of, err := h.valueHoldings(ctx, holdings, part.ownerID, quoteAssetID, valuation, func(hld *entity.Holding, value decimal.Decimal, priced bool) {
			// A zeroed row is what a sync leaves of a position that is gone.
			if !hld.Amount.IsZero() {
				counted = append(counted, countedHolding{holding: hld, value: value, priced: priced})
			}
		})
		if err != nil {
			return nil, err
		}
		valued.add(of)
	}
	stable, err := h.stableAssets(ctx, counted)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetLiquidityResponse{
		QuoteAssetId: quoteAssetID, ValueDecimals: incomeValueDecimals,
		ByLiquidity:                sumByLiquidity(counted, stable),
		ExcludedCount:              valued.excludedCount,
		ExcludedValue:              spendingCents(valued.excluded),
		Coverage:                   valued.coverage,
		IncludesExcludedPortfolios: includeExcluded,
		LostPortfolioIds:           over.lost,
		Portfolios:                 over.toProto(),
	}), nil
}

// countedHolding is a holding the valuation did not exclude.
type countedHolding struct {
	holding *entity.Holding
	value   decimal.Decimal
	priced  bool
}

// stableAssets is which of the holdings' assets are stable (see isStable).
func (h *Handler) stableAssets(ctx context.Context, counted []countedHolding) (map[string]bool, error) {
	stable := map[string]bool{}
	var ids []string
	for _, c := range counted {
		if _, seen := stable[c.holding.AssetID]; !seen {
			stable[c.holding.AssetID] = false
			ids = append(ids, c.holding.AssetID)
		}
	}
	err := assetread.Each(ctx, h.mdClient, ids, func(a *apiv1.Asset) {
		stable[a.GetId()] = isStable(a)
	}, entity.SourceCoinGecko)
	return stable, err
}

// isStable reports whether an asset is a currency or a listed stablecoin.
func isStable(a *apiv1.Asset) bool {
	if a.GetType() == apiv1.AssetType_ASSET_TYPE_FOREX {
		return !scamfilter.Quarantines(scamfilter.Verdict(a.GetIdentityVerdict()))
	}
	_, pegged := peggedTo(a)
	return pegged
}

// sumByLiquidity adds holdings up per liquidity state, ordered by state.
func sumByLiquidity(counted []countedHolding, stable map[string]bool) []*apiv1.LiquidityValue {
	type sum struct{ value, stable decimal.Decimal }
	sums := map[entity.Liquidity]*sum{}
	out := map[entity.Liquidity]*apiv1.LiquidityValue{}
	for _, c := range counted {
		state := c.holding.Liquidity
		if out[state] == nil {
			sums[state], out[state] = &sum{}, &apiv1.LiquidityValue{Liquidity: string(state)}
		}
		isStable := stable[c.holding.AssetID]
		switch {
		case !c.priced:
			out[state].UnpricedCount++
			if isStable {
				out[state].UnpricedStableCount++
			}
		case isStable:
			sums[state].stable = sums[state].stable.Add(c.value)
			fallthrough
		default:
			sums[state].value = sums[state].value.Add(c.value)
		}
	}
	rows := make([]*apiv1.LiquidityValue, 0, len(out))
	for state, row := range out {
		row.Value, row.StableValue = spendingCents(sums[state].value), spendingCents(sums[state].stable)
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b *apiv1.LiquidityValue) int { return cmp.Compare(a.Liquidity, b.Liquidity) })
	return rows
}
