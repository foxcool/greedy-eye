//go:build integration

package postgres

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/defillama"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testYields = marketdata.YieldConfig{
	MinSizeUSD:       decimal.NewFromInt(50_000_000),
	HighRateMultiple: decimal.NewFromInt(2),
	RewardShare:      decimal.New(5, -1),
}

// recordedDefillama replays the answers in the adapter's testdata. While down
// is set every request fails.
func recordedDefillama(t *testing.T, down *atomic.Bool) *defillama.Client {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile("../../adapter/defillama/testdata/" + name)
		require.NoError(t, err)
		return b
	}
	pools, protocols := read("pools.json"), read("protocols.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/pools":
			_, _ = w.Write(pools)
		case r.URL.Path == "/protocols":
			_, _ = w.Write(protocols)
		default:
			_, _ = w.Write([]byte(`{"coins":{}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return defillama.NewClient(defillama.Config{PoolsURL: srv.URL, ProtocolsURL: srv.URL, CoinsURL: srv.URL})
}

func yieldRates(t *testing.T, h *marketdata.Handler, req *apiv1.GetYieldRatesRequest) *apiv1.GetYieldRatesResponse {
	t.Helper()
	ctx := middleware.ContextWithUser(t.Context(), &entity.User{ID: "u"})
	resp, err := h.GetYieldRates(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	return resp.Msg
}

// describe is one listed pool as "symbol chain marks".
func describe(resp *apiv1.GetYieldRatesResponse) []string {
	var out []string
	for _, r := range resp.Rates {
		line := r.Name + " " + r.GetPool().Chain
		if r.GetPool().MostlyRewards {
			line += " rewards"
		}
		if r.GetPool().UnusuallyHigh {
			line += " high"
		}
		if r.NotFound {
			line += " gone"
		}
		out = append(out, line)
	}
	return out
}

func TestGetYieldRates_RecordedAnswer(t *testing.T) {
	st := NewMarketDataStore(getTestPool(t))
	var down atomic.Bool
	client := recordedDefillama(t, &down)
	h := marketdata.NewHandler(st, slog.Default()).WithYields(client, st, testYields)

	// The same list, order and marks as a jq selection over testdata/pools.json:
	// single exposure, size at least 50 million, rate not zero, stablecoin or a
	// protocol of a staking category, sorted by size and then id.
	all := []string{
		"STETH Ethereum", "WBETH Ethereum", "SUSDS Ethereum", "USDT Ethereum",
		"STEAKUSDG Robinhood Chain rewards", "JITOSOL Solana", "USDT Ethereum",
		"SUSDS Arbitrum", "USDS Arbitrum", "SLISBNB BSC", "RSETH Ethereum",
		"USDD Tron rewards", "WBETH BSC", "EURSAFO Arbitrum", "USDC Hyperliquid L1 high",
		"WSRUSD Ethereum", "STUSDS Ethereum high", "USDC Pharos high",
	}
	resp := yieldRates(t, h, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, all, describe(resp))
	require.Len(t, resp.Groups, 2)
	assert.Equal(t, "4.167605", resp.Groups[0].GetMedianRate())
	assert.EqualValues(t, 12, resp.Groups[0].Count)
	assert.Equal(t, "2.44076", resp.Groups[1].GetMedianRate())
	assert.Equal(t, "50000000", resp.MinSizeUsd)

	lower := "30000000"
	assert.Equal(t, []string{"JITOSOL Solana", "BSOL Solana"}, describe(yieldRates(t, h, &apiv1.GetYieldRatesRequest{
		Kinds: []apiv1.YieldKind{apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING}, Chains: []string{"solana"}, MinSizeUsd: &lower,
	})))
	assert.Equal(t, []string{"SUSDS Ethereum", "SUSDS Arbitrum", "STUSDS Ethereum high"}, describe(yieldRates(t, h,
		&apiv1.GetYieldRatesRequest{Protocols: []string{"sky-lending"}})))

	// Recorded, then restarted with the source down: the same list from the
	// record, dated and marked.
	report, err := h.SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 19, report.Written, "the listed pools and the large one that pays nothing")
	down.Store(true)
	restarted := marketdata.NewHandler(st, slog.Default()).WithYields(client, st, testYields)
	fromRecord := yieldRates(t, restarted, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, all, describe(fromRecord))
	assert.True(t, fromRecord.Sources[0].Available)
	assert.True(t, fromRecord.Sources[0].RefreshFailed)
	assert.WithinDuration(t, time.Now(), fromRecord.Sources[0].ReadAt.AsTime(), time.Minute)
	assert.Equal(t, resp.Rates[4].GetPool().GetRewardRate(), fromRecord.Rates[4].GetPool().GetRewardRate())
	assert.Nil(t, fromRecord.Rates[0].GetPool().RewardRate, "missing stays missing through the table")
	assert.Equal(t, "EUR", fromRecord.Rates[13].GetCurrency())

	_, err = restarted.SnapshotYields(t.Context())
	assert.Error(t, err, "no record from a source that is down")
}

type stubYields struct {
	pools    []entity.YieldPool
	price    string
	priceErr error
}

func (s *stubYields) YieldPools(context.Context) ([]entity.YieldPool, error) { return s.pools, nil }

func (s *stubYields) CoinPrices(context.Context, []string) (map[string]decimal.Decimal, error) {
	if s.priceErr != nil {
		return nil, s.priceErr
	}
	return map[string]decimal.Decimal{"eth": decimal.RequireFromString(s.price)}, nil
}

func yieldPool(id string, kind entity.YieldKind, size int64, rate string) entity.YieldPool {
	r := decimal.RequireFromString(rate)
	p := entity.YieldPool{ID: id, Kind: kind, Chain: "Ethereum", Protocol: "p", Symbol: strings.ToUpper(id),
		SizeUSD: decimal.NewFromInt(size), Rate: &r}
	if kind == entity.YieldKindLiquidStaking {
		p.Coin = "eth"
	}
	return p
}

// TestYieldSnapshots_OneRowPerPoolAndDay: the first row of the day stands; one
// without a coin price is replaced whole by the first run that has it.
func TestYieldSnapshots_OneRowPerPoolAndDay(t *testing.T) {
	pool := getTestPool(t)
	st := NewMarketDataStore(pool)
	src := &stubYields{
		pools: []entity.YieldPool{
			yieldPool("stable", entity.YieldKindStablecoin, 60_000_000, "4"),
			yieldPool("staked", entity.YieldKindLiquidStaking, 100_000_000, "3"),
		},
		priceErr: errors.New("prices down"),
	}
	run := func() int {
		t.Helper()
		report, err := marketdata.NewHandler(st, slog.Default()).WithYields(src, st, testYields).SnapshotYields(t.Context())
		require.NoError(t, err)
		return report.Written
	}
	size := func(id string) string {
		t.Helper()
		var n int
		var got decimal.Decimal
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT COUNT(*), MAX(size_usd) FROM yield_pool_snapshots WHERE pool_id = $1`, id).Scan(&n, &got))
		assert.Equal(t, 1, n, "one row for %s", id)
		return got.String()
	}

	assert.Equal(t, 2, run())
	src.priceErr, src.price = nil, "2000"
	for i := range src.pools {
		src.pools[i].SizeUSD = src.pools[i].SizeUSD.Add(decimal.NewFromInt(1))
	}
	assert.Equal(t, 1, run(), "only the row that lacked a price")
	assert.Equal(t, "60000000", size("stable"))
	assert.Equal(t, "100000001", size("staked"), "size and price come from one reading")

	src.price = "1000"
	assert.Equal(t, 0, run())
	latest, err := st.LatestYieldSnapshots(t.Context(), 7)
	require.NoError(t, err)
	require.Len(t, latest, 2)
	assert.Equal(t, "2000", latest[1].CoinPriceUSD.String())
}

func TestLatestYieldSnapshots_WindowAndFollowed(t *testing.T) {
	st := NewMarketDataStore(getTestPool(t))
	day := func(n int) time.Time { return time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC) }
	row := func(id string, d int, size int64) entity.YieldSnapshot {
		return entity.YieldSnapshot{YieldPool: yieldPool(id, entity.YieldKindStablecoin, size, "4"), Day: day(d), RecordedAt: day(d)}
	}
	latest, err := st.LatestYieldSnapshots(t.Context(), 7)
	require.NoError(t, err)
	assert.Empty(t, latest)

	_, err = st.RecordYieldSnapshots(t.Context(), []entity.YieldSnapshot{
		row("kept", 10, 60), row("kept", 15, 45), row("kept", 20, 40), row("edge", 13, 70), row("old", 12, 80),
	})
	require.NoError(t, err)

	latest, err = st.LatestYieldSnapshots(t.Context(), 7)
	require.NoError(t, err)
	require.Len(t, latest, 2, "seven days back from the newest record, not from today")
	assert.Equal(t, "edge", latest[0].ID)
	assert.Equal(t, "40", latest[1].SizeUSD.String(), "the newest row of the pool")
	assert.Equal(t, day(20), latest[1].Day.UTC())

	ids, err := st.YieldPoolsAtLeast(t.Context(), day(13), decimal.NewFromInt(50))
	require.NoError(t, err)
	assert.Equal(t, []string{"edge"}, ids, "kept was large only before the window")
}
