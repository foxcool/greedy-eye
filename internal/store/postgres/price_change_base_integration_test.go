//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"slices"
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
// change is measured from the last quote at or before the start of the window, not
// across a gap in the quotes of a market that never shuts.
func TestGetHeatmap_ChangeBaseIntegration(t *testing.T) {
	const day = 24 * time.Hour
	type quote struct {
		age    time.Duration
		last   string
		source string
	}
	const w24, w7, w30 = apiv1.HeatmapWindow_HEATMAP_WINDOW_24H, apiv1.HeatmapWindow_HEATMAP_WINDOW_7D, apiv1.HeatmapWindow_HEATMAP_WINDOW_30D
	const crypto, stock, forex = entity.AssetTypeCryptocurrency, entity.AssetTypeStock, entity.AssetTypeForex
	hourly := func(from, to time.Duration, last string) (out []quote) {
		for age := from; age >= to; age -= time.Hour {
			out = append(out, quote{age, last, "a"})
		}
		return out
	}
	known := func(pct float64) *float64 { return &pct }

	for _, tc := range []struct {
		name   string
		typ    entity.AssetType
		quotes []quote
		window apiv1.HeatmapWindow
		want   *float64 // nil: not known
	}{
		{"every hour", crypto, slices.Concat(hourly(72*time.Hour, 24*time.Hour, "100"), hourly(23*time.Hour, 0, "110")), w24, known(10)},
		{"the last before the window wins over the first in it", crypto, []quote{{25 * time.Hour, "100", "a"}, {23 * time.Hour, "105", "a"}, {0, "110", "a"}}, w24, known(10)},
		{"another source quoted last before the window", crypto, []quote{{40 * time.Hour, "50", "a"}, {25 * time.Hour, "100", "b"}, {0, "110", "a"}}, w24, known(10)},

		{"once a day, just asked, 24h", crypto, []quote{{25 * time.Hour, "100", "a"}, {time.Hour, "110", "a"}}, w24, known(10)},
		{"once a day, about to be asked, 24h", crypto, []quote{{71 * time.Hour, "50", "a"}, {47 * time.Hour, "100", "a"}, {23 * time.Hour, "110", "a"}}, w24, known(10)},
		{"once a day, 7d", crypto, []quote{{8 * day, "50", "a"}, {7*day + time.Hour, "100", "a"}, {6 * day, "105", "a"}, {time.Hour, "110", "a"}}, w7, known(10)},
		{"once a day, 30d", crypto, []quote{{30*day + time.Hour, "100", "a"}, {29 * day, "105", "a"}, {time.Hour, "110", "a"}}, w30, known(10)},

		{"two days of silence, just over", crypto, slices.Concat(hourly(96*time.Hour, 49*time.Hour, "50"), hourly(time.Hour, 0, "110")), w24, nil},
		{"two days of silence, over for most of the window", crypto, slices.Concat(hourly(96*time.Hour, 61*time.Hour, "50"), hourly(13*time.Hour, 13*time.Hour, "100"), hourly(12*time.Hour, 0, "110")), w24, known(10)},
		{"two days of silence matter little to 7d", crypto, slices.Concat(hourly(9*day, 8*day, "100"), hourly(6*day, 0, "110")), w7, known(10)},
		{"two weeks of silence, 7d", crypto, []quote{{15 * day, "50", "a"}, {day, "105", "a"}, {0, "110", "a"}}, w7, nil},
		{"just under one and a half windows apart", crypto, []quote{{37*time.Hour - time.Minute, "100", "a"}, {time.Hour, "110", "a"}}, w24, known(10)},
		{"just over one and a half windows apart", crypto, []quote{{37*time.Hour + time.Minute, "100", "a"}, {time.Hour, "110", "a"}}, w24, nil},

		{"Monday after Friday's close", stock, []quote{{63 * time.Hour, "100", "a"}, {time.Hour, "110", "a"}}, w24, known(10)},
		{"Saturday, against Thursday's close", stock, []quote{{41 * time.Hour, "100", "a"}, {17 * time.Hour, "110", "a"}}, w24, known(10)},
		{"Sunday, no trade since Friday", stock, []quote{{65 * time.Hour, "100", "a"}, {41 * time.Hour, "110", "a"}}, w24, nil},
		{"the central bank's New Year holiday", forex, []quote{{11 * day, "100", "a"}, {time.Hour, "110", "a"}}, w24, known(10)},
		{"just under 15 days older than the window", stock, []quote{{16*day - time.Minute, "100", "a"}, {0, "110", "a"}}, w24, known(10)},
		{"just over 15 days older than the window", stock, []quote{{16*day + time.Minute, "100", "a"}, {0, "110", "a"}}, w24, nil},

		{"a new asset, quoted for most of the window", crypto, []quote{{13 * time.Hour, "100", "a"}, {0, "110", "a"}}, w24, known(10)},
		{"a new asset, quoted for less than half of it", crypto, []quote{{11 * time.Hour, "100", "a"}, {0, "110", "a"}}, w24, nil},
		{"a new share, quoted for less than half of it", stock, []quote{{5 * time.Hour, "100", "a"}, {0, "110", "a"}}, w24, nil},
		{"a new asset with one quote", crypto, []quote{{0, "110", "a"}}, w24, nil},
		{"an abandoned quote is no base, the first in the window is", crypto, []quote{{90 * day, "1", "a"}, {20 * time.Hour, "100", "a"}, {0, "110", "a"}}, w24, known(10)},
		{"an abandoned quote is no base, and there is no other", crypto, []quote{{90 * day, "1", "a"}, {0, "110", "a"}}, w24, nil},
		{"no quote since the window began", crypto, []quote{{50 * time.Hour, "100", "a"}, {30 * time.Hour, "110", "a"}}, w24, nil},
		{"a zero base", crypto, []quote{{25 * time.Hour, "0", "a"}, {0, "110", "a"}}, w24, nil},
		{"a quote dated a day ahead", crypto, []quote{{25 * time.Hour, "100", "a"}, {-day, "110", "a"}}, w24, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := getTestPool(t)
			ctx := context.Background()
			log := slog.New(slog.DiscardHandler)
			pfStore, mdStore := NewPortfolioStore(pool), NewMarketDataStore(pool)

			user := createTestUser(t, NewUserStore(pool))
			usd := createTestAsset(t, mdStore, "Base USD")
			market := entity.DefaultMarket(tc.typ)
			if market == "" {
				market = "nasdaq"
			}
			asset, err := mdStore.CreateAsset(ctx, &entity.Asset{Symbol: "BASEASSET", Name: "Base Asset", Type: tc.typ, Market: market})
			require.NoError(t, err)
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
