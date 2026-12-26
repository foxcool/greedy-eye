//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetHeatmap_ChangeBaseIntegration: through the real store and handlers, the
// change is measured from the last quote at or before the start of the window.
func TestGetHeatmap_ChangeBaseIntegration(t *testing.T) {
	const day = 24 * time.Hour
	type quote struct {
		age    time.Duration
		last   string
		source string
	}
	const w24, w7, w30 = apiv1.HeatmapWindow_HEATMAP_WINDOW_24H, apiv1.HeatmapWindow_HEATMAP_WINDOW_7D, apiv1.HeatmapWindow_HEATMAP_WINDOW_30D
	known := func(pct float64) *float64 { return &pct }

	for _, tc := range []struct {
		name   string
		quotes []quote
		window apiv1.HeatmapWindow
		want   *float64 // nil: not known
	}{
		{"once a day, 24h", []quote{{25 * time.Hour, "100", "a"}, {time.Hour, "110", "a"}}, w24, known(10)},
		{"once a day, 7d", []quote{{8 * day, "50", "a"}, {7*day + time.Hour, "100", "a"}, {6 * day, "105", "a"}, {time.Hour, "110", "a"}}, w7, known(10)},
		{"once a day, 30d", []quote{{30*day + time.Hour, "100", "a"}, {29 * day, "105", "a"}, {time.Hour, "110", "a"}}, w30, known(10)},
		{"Monday after Friday's close", []quote{{63 * time.Hour, "100", "a"}, {time.Hour, "110", "a"}}, w24, known(10)},
		{"the last before the window wins over the first in it", []quote{{25 * time.Hour, "100", "a"}, {23 * time.Hour, "105", "a"}, {0, "110", "a"}}, w24, known(10)},
		{"another source quoted last before the window", []quote{{40 * time.Hour, "50", "a"}, {25 * time.Hour, "100", "b"}, {0, "110", "a"}}, w24, known(10)},
		{"an abandoned quote is no base, the first in the window is", []quote{{90 * day, "1", "a"}, {20 * time.Hour, "100", "a"}, {0, "110", "a"}}, w24, known(10)},
		{"an abandoned quote is no base, and there is no other", []quote{{90 * day, "1", "a"}, {0, "110", "a"}}, w24, nil},
		{"just under 15 days older than the window", []quote{{16*day - time.Minute, "100", "a"}, {0, "110", "a"}}, w24, known(10)},
		{"just over 15 days older than the window", []quote{{16*day + time.Minute, "100", "a"}, {0, "110", "a"}}, w24, nil},
		{"a new asset with some quotes", []quote{{5 * time.Hour, "100", "a"}, {0, "110", "a"}}, w24, known(10)},
		{"a new asset with one quote", []quote{{0, "110", "a"}}, w24, nil},
		{"no quote since the window began", []quote{{50 * time.Hour, "100", "a"}, {30 * time.Hour, "110", "a"}}, w24, nil},
		{"a zero base", []quote{{25 * time.Hour, "0", "a"}, {0, "110", "a"}}, w24, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := getTestPool(t)
			ctx := context.Background()
			log := slog.New(slog.DiscardHandler)
			pfStore, mdStore := NewPortfolioStore(pool), NewMarketDataStore(pool)

			user := createTestUser(t, NewUserStore(pool))
			usd := createTestAsset(t, mdStore, "Base USD")
			asset := createTestAsset(t, mdStore, "Base Share")
			account, err := pfStore.CreateAccount(ctx, &entity.Account{
				UserID: user.ID, Name: "base-manual", Type: entity.AccountTypeManual,
				Capabilities: []entity.AccountCapability{entity.CapabilityManualPositions},
			})
			require.NoError(t, err)
			_, err = pfStore.CreateHolding(ctx, entitytest.Holding(entity.Holding{
				AssetID: asset.ID, AccountID: account.ID, Amount: decimal.NewFromInt(2),
			}, entitytest.HoldingState{Source: entity.SourceManual}))
			require.NoError(t, err)

			now := time.Now().UTC()
			for _, q := range tc.quotes {
				_, err := mdStore.CreatePrice(ctx, &entity.StoredPrice{
					SourceID: q.source, AssetID: asset.ID, BaseAssetID: usd.ID, Interval: "latest",
					Last: decimal.RequireFromString(q.last), Timestamp: now.Add(-q.age),
				})
				require.NoError(t, err)
			}

			md := marketdata.NewHandler(mdStore, log)
			pf := portfolio.NewHandler(pfStore, log).WithMarketDataClient(md)
			resp, err := analytics.NewHandler(pf, log).WithMarketDataClient(md).GetHeatmap(
				middleware.ContextWithUser(ctx, user), connect.NewRequest(&apiv1.GetHeatmapRequest{
					Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE, QuoteAssetId: usd.ID, Window: tc.window,
				}))
			require.NoError(t, err)

			require.Len(t, resp.Msg.Nodes, 1)
			node := resp.Msg.Nodes[0]
			assert.InDelta(t, 220, node.Size, 1e-9, "the size is of the current quote")
			if tc.want == nil {
				assert.Nil(t, node.ColorValue)
				assert.Equal(t, uint32(1), resp.Msg.Breadth.NoHistoryCount)
				return
			}
			if assert.NotNil(t, node.ColorValue) {
				assert.InDelta(t, *tc.want, *node.ColorValue, 1e-9)
			}
			assert.Zero(t, resp.Msg.Breadth.NoHistoryCount)
		})
	}
}

// TestGetPriceInForce: both bounds are inclusive, only the pair asked for
// answers, and whichever source spoke last wins.
func TestGetPriceInForce(t *testing.T) {
	ctx := context.Background()
	s := NewMarketDataStore(getTestPool(t))
	asset, usd, eur := createTestAsset(t, s, "Force Share"), createTestAsset(t, s, "Force USD"), createTestAsset(t, s, "Force EUR")
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	put := func(source, base string, when time.Time) string {
		t.Helper()
		p, err := s.CreatePrice(ctx, &entity.StoredPrice{
			SourceID: source, AssetID: asset.ID, BaseAssetID: base, Interval: "latest",
			Last: decimal.NewFromInt(1), Timestamp: when,
		})
		require.NoError(t, err)
		return p.ID
	}
	old := put("a", usd.ID, at.Add(-48*time.Hour))
	put("b", usd.ID, at.Add(-3*time.Hour))
	last := put("c", usd.ID, at.Add(-2*time.Hour))
	put("b", eur.ID, at.Add(-time.Hour))
	exact := put("a", usd.ID, at)
	put("c", usd.ID, at.Add(time.Second))

	for name, tc := range map[string]struct {
		base          string
		at, notBefore time.Time
		want          string // empty: ErrNotFound
	}{
		"at the moment itself":     {usd.ID, at, at.Add(-24 * time.Hour), exact},
		"the source that is last":  {usd.ID, at.Add(-time.Second), at.Add(-24 * time.Hour), last},
		"on the bound":             {usd.ID, at.Add(-24 * time.Hour), at.Add(-48 * time.Hour), old},
		"past the bound":           {usd.ID, at.Add(-24 * time.Hour), at.Add(-48*time.Hour + time.Second), ""},
		"nothing in the pair then": {eur.ID, at.Add(-2 * time.Hour), at.Add(-72 * time.Hour), ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := s.GetPriceInForce(ctx, asset.ID, tc.base, tc.at, tc.notBefore)
			if tc.want == "" {
				require.ErrorIs(t, err, store.ErrNotFound)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.ID)
		})
	}
}
