//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// marketStand is the price sweep, the reference job and the market map over one
// database and a source that counts its requests.
type marketStand struct {
	t      *testing.T
	s      *MarketDataStore
	pf     *PortfolioStore
	user   *entity.User
	feed   string
	period time.Duration
	byID   [][]string // ids of each by-id request
	tops   int        // ranking requests
	down   bool
	spent  bool // the source rejects the key, for rankings only
	order  []string
	silent string // a coin by-id answers leave out

	md         *marketdata.Handler
	mapHandler *analytics.Handler
}

func newMarketStand(t *testing.T, period time.Duration, coins ...string) *marketStand {
	t.Helper()
	pool := getTestPool(t)
	st := &marketStand{t: t, s: NewMarketDataStore(pool), pf: NewPortfolioStore(pool), period: period,
		user: createTestUser(t, NewUserStore(pool))}
	item := func(id string, rank int) map[string]any {
		return map[string]any{"id": id, "symbol": id, "name": id, "current_price": 10, "market_cap": 1000 - rank,
			"market_cap_rank": rank, "total_volume": 5, "price_change_percentage_24h_in_currency": 1}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := r.URL.Query().Get("ids")
		if ids == "" {
			st.tops++
			st.order = append(st.order, "ranking")
		} else {
			st.byID = append(st.byID, strings.Split(ids, ","))
			st.order = append(st.order, "prices")
		}
		if st.spent && ids == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if st.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		out := []map[string]any{}
		for i, id := range coins {
			if ids == "" || id != st.silent && strings.Contains(","+ids+",", ","+id+",") {
				out = append(out, item(id, i+1))
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	st.feed = srv.URL
	st.restart()
	return st
}

// restart rebuilds every handler, so nothing kept in memory survives.
func (st *marketStand) restart() {
	log := slog.New(slog.DiscardHandler)
	p := coingecko.NewProvider(coingecko.NewClient(coingecko.Config{BaseURL: st.feed, APIKey: "k"}))
	st.md = marketdata.NewHandler(st.s, log).
		WithProvider(coingecko.ProviderName, p).
		WithRefreshWindow(time.Hour).
		WithHoldingProvenance(st.pf).
		WithCuratedCoinIDs(map[string]string{"BTC": "bitcoin"}).
		WithReferenceRanking(providerRanking{p}).
		WithReferencePrices(st.s, NewSettingsStore(testDB.Pool), st.period)
	st.mapHandler = analytics.NewHandler(portfolio.NewHandler(st.pf, log).WithMarketDataClient(st.md), log).
		WithMarketDataClient(st.md).
		WithMarketRankingSource(providerRanking{p}).
		WithMarketSnapshots(st.s, st.period > 0)
}

func (st *marketStand) daily() {
	st.t.Helper()
	_, err := st.md.SyncReferenceCatalogue(syncCtx())
	require.NoError(st.t, err)
}

func (st *marketStand) sweep() *apiv1.FetchExternalPricesResponse {
	st.t.Helper()
	resp, err := st.md.FetchExternalPrices(syncCtx(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(st.t, err)
	return resp.Msg
}

func (st *marketStand) open() *apiv1.GetHeatmapResponse {
	st.t.Helper()
	resp, err := st.mapHandler.GetHeatmap(middleware.ContextWithUser(context.Background(), st.user),
		connect.NewRequest(&apiv1.GetHeatmapRequest{Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_MARKET}))
	require.NoError(st.t, err)
	return resp.Msg
}

// age moves everything recorded so far into the past.
func (st *marketStand) age(d time.Duration) {
	st.t.Helper()
	ctx := context.Background()
	_, err := testDB.Pool.Exec(ctx, `UPDATE market_ranking_snapshots
		SET ranked_at = ranked_at - $1::interval, read_at = read_at - $1::interval, asked_at = asked_at - $1::interval`, d)
	require.NoError(st.t, err)
	_, err = testDB.Pool.Exec(ctx, `UPDATE price_fetch_attempts SET next_attempt_at = next_attempt_at - $1::interval`, d)
	require.NoError(st.t, err)
}

func (st *marketStand) snapshot() *entity.MarketSnapshot {
	st.t.Helper()
	got, err := st.s.GetMarketSnapshot(context.Background(), entity.SourceCoinGecko)
	require.NoError(st.t, err)
	return got
}

func (st *marketStand) hold(coinID string) {
	st.t.Helper()
	ctx := context.Background()
	account, err := st.pf.CreateAccount(ctx, &entity.Account{UserID: st.user.ID, Name: "cold", Type: entity.AccountTypeManual})
	require.NoError(st.t, err)
	_, err = st.pf.CreateHolding(ctx, entitytest.Holding(entity.Holding{
		AssetID: coinOwner(st.t, st.s, coinID), AccountID: account.ID, Amount: decimal.NewFromInt(1),
	}, entitytest.HoldingState{Source: entity.SourceManual}))
	require.NoError(st.t, err)
}

// An hour is one request however often the map is opened or the process
// restarted: the sweep's by-id request prices the rows and refreshes the map.
func TestReferencePrices_OneRequestAnHour(t *testing.T) {
	st := newMarketStand(t, time.Hour, "bitcoin", "hyperliquid", "solana")
	// The job leaves a coin with two rows to an admin; the map still draws it.
	referenceRow(t, st.s, "SOLANA", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	referenceRow(t, st.s, "SOLANA", entity.MarketCrypto, entity.AssetTypeFund)
	usd := referenceRow(t, st.s, "USD", entity.MarketForex, entity.AssetTypeForex)
	st.daily()
	require.Equal(t, 1, st.tops)
	require.Empty(t, st.byID)
	st.hold("hyperliquid")

	for hour := 1; hour <= 2; hour++ {
		st.age(2 * time.Hour)
		ranked := st.snapshot().RankedAt
		before := time.Now()
		msg := st.sweep()
		assert.Empty(t, msg.Errors)
		for range 3 {
			st.restart()
			resp := st.open()
			require.Len(t, resp.Nodes, 3)
			assert.Equal(t, "coingecko:bitcoin", resp.Nodes[0].Id)
			assert.True(t, resp.Nodes[1].Held)
			assert.False(t, resp.SourceReadAt.AsTime().Before(before.Truncate(time.Microsecond)), "the values are this sweep's")
			assert.True(t, resp.MembershipReadAt.AsTime().Equal(ranked), "the membership is the daily job's")
			st.sweep()
		}
		require.Len(t, st.byID, hour, "one request an hour")
		assert.ElementsMatch(t, []string{"bitcoin", "hyperliquid", "solana"}, st.byID[hour-1])
		assert.Equal(t, 1, st.tops, "and no ranking request beside the daily one")
	}

	price, err := st.s.GetLatestPrice(context.Background(), coinOwner(t, st.s, "hyperliquid"), usd.ID, coingecko.ProviderName)
	require.NoError(t, err)
	assert.True(t, price.Last.IsPositive())

	// The source down: the last map with its time, and the next sweep asks again.
	st.age(2 * time.Hour)
	kept := st.snapshot()
	st.down = true
	st.sweep()
	st.sweep()
	assert.Len(t, st.byID, 4)
	resp := st.open()
	assert.Len(t, resp.Nodes, 3)
	assert.True(t, resp.SourceReadAt.AsTime().Equal(kept.ReadAt))
}

// Off, and between two refreshes of a longer period, only the coins nobody holds
// lose their price; the holding and the curated coin do not notice.
func TestReferencePrices_HeldBackOnlyWithoutInterest(t *testing.T) {
	for name, period := range map[string]time.Duration{"off": 0, "every 4 hours": 4 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			st := newMarketStand(t, period, "bitcoin", "hyperliquid", "near", "sui")
			referenceRow(t, st.s, "BTC", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
			bindRef(t, st.s, assetNamed(t, "BTC"), entity.SourceCoinGecko, "bitcoin")
			st.daily()
			st.hold("hyperliquid")
			_, err := NewSettingsStore(testDB.Pool).SetUserSetting(context.Background(), &entity.UserSetting{
				UserID: st.user.ID, Key: pricefresh.SettingKey, Value: `{"display_currency":"near"}`})
			require.NoError(t, err)
			// Just read, and clear of the slack before a period boundary.
			_, err = testDB.Pool.Exec(context.Background(), `UPDATE market_ranking_snapshots SET read_at = NOW() + interval '5 minutes'`)
			require.NoError(t, err)
			kept := st.snapshot()

			st.sweep()
			require.Len(t, st.byID, 1)
			assert.ElementsMatch(t, []string{"bitcoin", "hyperliquid", "near"}, st.byID[0])
			assert.Equal(t, kept, st.snapshot(), "the ranking is not refreshed")

			st.age(5 * time.Hour)
			st.sweep()
			require.Len(t, st.byID, 2)
			if period == 0 {
				assert.ElementsMatch(t, []string{"bitcoin", "hyperliquid", "near"}, st.byID[1], "off stays off")
				sched, err := st.md.GetSweepSchedule(syncCtx(), connect.NewRequest(&apiv1.GetSweepScheduleRequest{}))
				require.NoError(t, err)
				assert.Zero(t, sched.Msg.Sources[0].NeverAttempted, "what is held back is not reported as waiting")
				return
			}
			assert.ElementsMatch(t, []string{"bitcoin", "hyperliquid", "near", "sui"}, st.byID[1])
			assert.True(t, st.snapshot().ReadAt.After(kept.ReadAt.Add(-5*time.Hour)))
		})
	}
}

// Whatever is in the row, the map opens, the sweep prices and nobody asks the
// source out of turn; the daily job writes over it.
func TestMarketSnapshot_CorruptIsNoSnapshot(t *testing.T) {
	for name, payload := range map[string]string{
		"empty object": `{}`,
		"null":         `null`,
		"no coins":     `{"members":["bitcoin"],"coins":[]}`,
		"another type": `{"members":"bitcoin","coins":7}`,
		"a bad rank":   `{"members":["bitcoin"],"coins":[{"coin_id":"bitcoin","rank":99999999999}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			st := newMarketStand(t, time.Hour, "bitcoin")
			st.daily()
			_, err := testDB.Pool.Exec(context.Background(), `UPDATE market_ranking_snapshots SET payload = $1::jsonb`, payload)
			require.NoError(t, err)
			_, err = st.s.GetMarketSnapshot(context.Background(), entity.SourceCoinGecko)
			require.ErrorIs(t, err, store.ErrCorrupt)

			resp := st.open()
			assert.Empty(t, resp.Nodes)
			assert.Nil(t, resp.SourceReadAt)
			assert.Equal(t, apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_STORED_UNREADABLE, resp.EmptyReason)
			assert.Empty(t, st.sweep().Errors)
			assert.Len(t, st.byID, 1, "the sweep's own request")
			assert.Equal(t, 1, st.tops)

			st.daily()
			assert.Len(t, st.open().Nodes, 1)
		})
	}
}

// A coin one answer leaves out stays on the map with its last values and their
// time, and takes fresh ones as soon as it is back.
func TestReferencePrices_PartialAnswerKeepsTheRest(t *testing.T) {
	st := newMarketStand(t, time.Hour, "bitcoin", "sui")
	st.daily()
	st.age(2 * time.Hour)
	before := st.snapshot().ReadAt
	st.silent = "sui"
	for range 2 {
		st.sweep()
		resp := st.open()
		require.Len(t, resp.Nodes, 2)
		assert.Nil(t, resp.Nodes[0].ReadAt)
		assert.True(t, resp.SourceReadAt.AsTime().After(before))
		require.NotNil(t, resp.Nodes[1].ReadAt)
		assert.True(t, resp.Nodes[1].ReadAt.AsTime().Equal(before), "still dated by the read that had it")
	}
	st.silent = ""
	st.age(2 * time.Hour)
	st.sweep()
	assert.Nil(t, st.open().Nodes[1].ReadAt)
}

// A new instance does not wait a day for the reference job: the first sweep reads
// the ranking once, and neither a restart nor another sweep reads it again.
func TestFirstRanking_OneRequest(t *testing.T) {
	st := newMarketStand(t, time.Hour, "bitcoin", "sui")
	resp := st.open()
	assert.Empty(t, resp.Nodes)
	assert.Equal(t, apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_NOT_READ_YET, resp.EmptyReason)
	assert.Zero(t, st.tops, "opening the map asks nobody")

	st.sweep()
	st.restart()
	st.sweep()
	assert.Equal(t, 1, st.tops)
	resp = st.open()
	assert.Len(t, resp.Nodes, 2)
	assert.Equal(t, apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_UNSPECIFIED, resp.EmptyReason)

	st.age(30 * time.Hour)
	st.sweep()
	assert.Equal(t, 1, st.tops, "after the first read only the daily job picks the coins")
}

// A failed first read is retried hourly, not per sweep or restart, the map says
// how it failed, and the holdings are asked about first and priced regardless.
func TestFirstRanking_FailureIsHourlyAndSparesHoldings(t *testing.T) {
	st := newMarketStand(t, time.Hour, "bitcoin")
	usd := referenceRow(t, st.s, "USD", entity.MarketForex, entity.AssetTypeForex)
	btc := referenceRow(t, st.s, "BTC", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	st.spent = true

	for hour := 1; hour <= 2; hour++ {
		for range 3 {
			assert.Empty(t, st.sweep().Errors)
			st.restart()
		}
		assert.Equal(t, hour, st.tops, "one ask an hour")
		assert.Equal(t, apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_SOURCE_REFUSED, st.open().EmptyReason)
		st.age(time.Hour)
	}
	assert.Equal(t, []string{"prices", "ranking", "prices", "ranking"}, st.order)
	_, err := st.s.GetLatestPrice(context.Background(), btc.ID, usd.ID, coingecko.ProviderName)
	require.NoError(t, err)

	st.spent, st.down = false, true
	st.sweep()
	assert.Equal(t, apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_SOURCE_FAILED, st.open().EmptyReason)
	st.down = false
	st.daily()
	assert.Len(t, st.open().Nodes, 1, "the daily job fills it too")
}

// Switched off, the sweep asks for no ranking.
func TestFirstRanking_Off(t *testing.T) {
	st := newMarketStand(t, 0, "bitcoin")
	st.sweep()
	assert.Zero(t, st.tops)
}

func TestSaveMarketSnapshot_OneRowNewestWins(t *testing.T) {
	s := NewMarketDataStore(getTestPool(t))
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Microsecond)
	change := -1.25
	snap := func(id string, rankedAt, readAt time.Time) entity.MarketSnapshot {
		return entity.MarketSnapshot{
			MarketRanking: entity.MarketRanking{Source: "coingecko", ReadAt: readAt, Coins: []entity.RankedCoin{
				{CoinID: id, Symbol: "S", Name: "N", Rank: 1, Price: 0.1, MarketCap: 2, Volume24h: 3, Change24h: &change},
			}},
			Members: []string{id, "left-out"}, RankedAt: rankedAt,
		}
	}
	_, err := s.GetMarketSnapshot(ctx, "coingecko")
	var none *entity.NoRankingError
	require.ErrorAs(t, err, &none)

	first := snap("first", at, at)
	require.NoError(t, s.SaveMarketSnapshot(ctx, first))
	newer := snap("newer", at.Add(time.Hour), at.Add(time.Hour))
	require.NoError(t, s.SaveMarketSnapshot(ctx, newer))
	// A sweep that read the first membership finishes after the daily job.
	require.NoError(t, s.SaveMarketSnapshot(ctx, snap("first", at, at.Add(2*time.Hour))))

	got, err := s.GetMarketSnapshot(ctx, "coingecko")
	require.NoError(t, err)
	got.ReadAt, got.RankedAt = got.ReadAt.UTC(), got.RankedAt.UTC()
	assert.Equal(t, &newer, got)
	var n int
	require.NoError(t, testDB.Pool.QueryRow(ctx, `SELECT count(*) FROM market_ranking_snapshots`).Scan(&n))
	assert.Equal(t, 1, n)

	require.ErrorIs(t, s.SaveMarketSnapshot(ctx, entity.MarketSnapshot{}), store.ErrInvalidArgument)
}

func assetNamed(t *testing.T, symbol string) string {
	t.Helper()
	var id string
	require.NoError(t, testDB.Pool.QueryRow(context.Background(), `SELECT id FROM assets WHERE symbol = $1`, symbol).Scan(&id))
	return id
}
