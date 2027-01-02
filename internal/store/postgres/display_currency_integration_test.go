//go:build integration

package postgres

import (
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
)

// TestValuation_SameMoneyInEveryCurrency: the total, the liquidity split, the
// runway, the map and the list of unpriced holdings say the same of the same
// holdings in dollars, roubles and euros. Prices are stored as the sources store
// them: in a stablecoin off its peg, in dollars or in roubles, and currency rates
// in dollars only. A holding whose price no rate converts stays named.
func TestValuation_SameMoneyInEveryCurrency(t *testing.T) {
	base := newSpendingFixture(t)
	log := slog.New(slog.DiscardHandler)
	f := &runwayFixture{spendingFixture: base, analytics: analytics.NewHandler(base.handler, log).
		WithMarketDataClient(marketdata.NewHandler(base.assets, log)).WithSettingsClient(base.settings)}
	dollar, tether, _, _ := f.stablecoins(t)
	now := time.Now().UTC().Truncate(time.Second)
	quote := func(asset, in *entity.Asset, source, unit string, at time.Time) {
		_, err := f.assets.CreatePrice(f.ctx, &entity.StoredPrice{
			SourceID: source, AssetID: asset.ID, BaseAssetID: in.ID, Interval: "latest",
			Decimals: 8, Last: decimal.RequireFromString(unit).Shift(8), Timestamp: at,
		})
		require.NoError(t, err)
	}
	rate := func(symbol, unit string) *entity.Asset {
		a := f.currency(t, symbol, nil)
		quote(a, dollar, "cbr", unit, now)
		return a
	}
	rouble, euro, baht := rate("RUB", "0.0125"), rate("EUR", "1.25"), rate("THB", "0.03")
	quote(tether, dollar, "aggregator", "0.98", now)
	coin := func(name string) *entity.Asset { return createTestAsset(t, f.assets, name) }
	onExchange, moved, listed, fund := coin("Only in USDT"), coin("Lately in USDT"), coin("In dollars"), coin("In roubles")
	orphan, obscure, fallback := coin("No rate"), coin("Base without a rate"), coin("Dollars behind a base without a rate")
	quote(onExchange, tether, "exchange", "90", now.Add(-25*time.Hour))
	quote(onExchange, tether, "exchange", "100", now)
	quote(moved, dollar, "aggregator", "40", now.Add(-time.Hour))
	quote(moved, tether, "exchange", "50", now)
	quote(listed, dollar, "aggregator", "10", now)
	quote(fund, rouble, "moex", "800", now)
	quote(orphan, obscure, "exchange", "7", now)
	quote(fallback, obscure, "exchange", "7", now)
	quote(fallback, dollar, "aggregator", "11", now.Add(-time.Hour))
	quote(fallback, dollar, "aggregator", "12.5", now.Add(-25*time.Hour))
	for asset, units := range map[*entity.Asset]string{
		onExchange: "10", moved: "4", listed: "3", fund: "5", tether: "100", dollar: "200", baht: "1000", orphan: "1", fallback: "10",
	} {
		f.hold(t, f.hot, asset, units, entity.LiquidityLiquid)
	}
	// 980 + 196 + 30 + 50 + 98 + 200 + 30 + 110
	for display, want := range map[*entity.Asset]string{dollar: "169400", rouble: "13552000", euro: "135520"} {
		t.Run(display.Symbol, func(t *testing.T) {
			f.usd = display
			total, err := f.handler.CalculatePortfolioValue(f.owner(), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{QuoteAssetId: display.ID}))
			require.NoError(t, err)
			assert.Equal(t, want, total.Msg.TotalValueAmount)
			assert.Equal(t, uint32(8), total.Msg.Coverage.PricedCount)

			liquidity, err := f.handler.GetLiquidity(f.owner(), connect.NewRequest(&apiv1.GetLiquidityRequest{QuoteAssetId: &display.ID}))
			require.NoError(t, err)
			require.Len(t, liquidity.Msg.ByLiquidity, 1)
			assert.Equal(t, want, liquidity.Msg.ByLiquidity[0].Value)
			assert.Equal(t, want, f.runway(t, f.user, nil).LiquidValue)

			unpriced, err := f.handler.ListUnpricedHoldings(f.owner(), connect.NewRequest(&apiv1.ListUnpricedHoldingsRequest{QuoteAssetId: &display.ID}))
			require.NoError(t, err)
			for _, named := range [][]*apiv1.UnpricedHolding{unpriced.Msg.Holdings, total.Msg.Coverage.Unpriced} {
				require.Len(t, named, 1)
				assert.Equal(t, orphan.ID, named[0].AssetId)
				assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_NO_CROSS_RATE, named[0].Reason)
			}

			drawn, err := f.analytics.GetHeatmap(f.owner(), connect.NewRequest(&apiv1.GetHeatmapRequest{
				Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE, QuoteAssetId: display.ID,
			}))
			require.NoError(t, err)
			require.Len(t, drawn.Msg.Nodes, 8)
			sum := decimal.Zero
			for _, n := range drawn.Msg.Nodes {
				sum = sum.Add(decimal.NewFromFloat(n.Size))
				if change, ok := map[string]float64{onExchange.ID: 11.11, fallback.ID: -12}[n.AssetId]; ok {
					assert.InDelta(t, change, n.GetColorValue(), 0.01, "the change is the coin's own, in any currency")
				}
			}
			assert.Equal(t, uint32(1), drawn.Msg.Breadth.UpCount, "one rose and one fell")
			assert.Equal(t, want, sum.Shift(2).Round(0).String())
		})
	}
}
