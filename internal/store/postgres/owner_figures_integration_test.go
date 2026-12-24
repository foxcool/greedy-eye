//go:build integration

package postgres

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
)

// The figures of an owner who marked nothing, as they were before people had
// marks: the expected values were read off the code that had none, by this same
// test. One portfolio is excluded from totals, one account is in no portfolio,
// and all positions but one name no portfolio of their own.
func TestOwnersFigures_AsBeforeMarks(t *testing.T) {
	f := newRunwayFixture(t)
	f.hold(t, f.manual, f.usdt, "40", entity.LiquidityLiquid)
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE holdings SET portfolio_id = $1 WHERE account_id = $2 AND asset_id = (SELECT id FROM assets WHERE name = 'Runway ETH' ORDER BY created_at DESC LIMIT 1)", f.main.ID, f.hot.ID)
	require.NoError(t, err)
	at := f.months[1].AddDate(0, 0, 9)
	f.spend(t, f.cold.ID, "0xshop", "70", at, entity.ExpenseSpend, f.food)
	f.spend(t, f.manual.ID, "0xshop", "60", at, entity.ExpenseSpend, f.food)
	f.spend(t, f.hot.ID, "0xcold", "5000", at, "", "")
	f.spend(t, f.hot.ID, "0xshop", "30", at, "", "")

	ctx := middleware.ContextWithUser(f.ctx, f.user)
	quote := &f.usd.ID
	for _, c := range []struct {
		name                                       string
		all                                        bool
		total, liquid, income, burn, spent, months string
	}{
		{"without the excluded portfolio", false, "1464000", "1254000", "120000", "101500", "609000", "13.7"},
		{"with it", true, "2064000", "1854000", "240000", "102667", "616000", "22.4"},
	} {
		liquidity, err := f.handler.GetLiquidity(ctx, connect.NewRequest(&apiv1.GetLiquidityRequest{QuoteAssetId: quote, IncludeExcludedPortfolios: &c.all}))
		require.NoError(t, err)
		burn, err := f.handler.GetBurn(ctx, connect.NewRequest(&apiv1.GetBurnRequest{QuoteAssetId: quote, IncludeExcludedPortfolios: &c.all}))
		require.NoError(t, err)
		report, err := f.handler.GetSpendingReport(ctx, connect.NewRequest(&apiv1.GetSpendingReportRequest{QuoteAssetId: quote, IncludeExcludedPortfolios: &c.all,
			From: timestamppb.New(f.months[0]), To: timestamppb.New(f.months[len(f.months)-1].AddDate(0, 1, 0))}))
		require.NoError(t, err)
		runway := f.runway(t, f.user, &c.all)
		for _, l := range liquidity.Msg.ByLiquidity {
			if l.Liquidity == string(entity.LiquidityLiquid) {
				assert.Equal(t, c.liquid, l.Value, c.name)
			}
		}
		assert.Equal(t, c.total, runway.TotalValue, c.name)
		assert.Equal(t, c.liquid, runway.LiquidValue, c.name)
		assert.Equal(t, c.income, runway.IncomeNetValue, c.name)
		assert.Equal(t, c.burn, burn.Msg.GetMonthlyValue(), c.name)
		assert.Equal(t, c.spent, report.Msg.Value, c.name)
		assert.Equal(t, c.months, runway.Months.GetMonths(), c.name)
	}
	balance, err := f.analytics.GetHeatmap(ctx, connect.NewRequest(&apiv1.GetHeatmapRequest{Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE, QuoteAssetId: f.usd.ID, GroupBy: apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_PORTFOLIO}))
	require.NoError(t, err)
	var drawn float64
	for _, n := range balance.Msg.Nodes {
		if n.ParentId == "" {
			drawn += n.Size
		}
	}
	assert.InDelta(t, 14640, drawn, 0.01)
}
