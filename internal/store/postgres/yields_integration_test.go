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
	HighPremium:      decimal.NewFromInt(5),
	AlertRatePoints:  decimal.New(15, -1),
	AlertOutflow1d:   decimal.NewFromInt(10),
	AlertOutflow7d:   decimal.NewFromInt(20),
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

// recordedWeek writes a pool's rows for the given number of days before today,
// all of one size and rate.
func recordedWeek(t *testing.T, st *MarketDataStore, days int, pools ...entity.YieldPool) time.Time {
	t.Helper()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	var rows []entity.YieldSnapshot
	for back := 1; back <= days; back++ {
		for _, p := range pools {
			s := entity.YieldSnapshot{YieldPool: p, Day: today.AddDate(0, 0, -back), RecordedAt: time.Now().AddDate(0, 0, -back)}
			if p.Coin != "" {
				price := decimal.NewFromInt(2000)
				s.CoinPriceUSD = &price
			}
			rows = append(rows, s)
		}
	}
	_, err := st.RecordYieldSnapshots(t.Context(), rows)
	require.NoError(t, err)
	return today
}

func yieldAlerts(t *testing.T, h *marketdata.Handler, req *apiv1.GetYieldAlertsRequest) *apiv1.GetYieldAlertsResponse {
	t.Helper()
	ctx := middleware.ContextWithUser(t.Context(), &entity.User{ID: "u"})
	resp, err := h.GetYieldAlerts(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	return resp.Msg
}

// TestYieldAlerts_OneEventOneAlert: the job on a real database, twice a day.
func TestYieldAlerts_OneEventOneAlert(t *testing.T) {
	st := NewMarketDataStore(getTestPool(t))
	leaving := yieldPool("leaving", entity.YieldKindStablecoin, 100_000_000, "4")
	leaving.Note = "Fund A"
	staked := yieldPool("staked", entity.YieldKindLiquidStaking, 200_000_000, "3")
	today := recordedWeek(t, st, 8, leaving, staked, yieldPool("steady", entity.YieldKindStablecoin, 90_000_000, "4"))

	leaving.SizeUSD = decimal.NewFromInt(75_000_000)
	// The coin lost a fifth of its price and the pool as many dollars: no coin left.
	staked.SizeUSD = decimal.NewFromInt(160_000_000)
	src := &stubYields{price: "1600", pools: []entity.YieldPool{leaving, staked, yieldPool("steady", entity.YieldKindStablecoin, 90_000_000, "4")}}
	h := marketdata.NewHandler(st, slog.Default()).WithYields(src, st, testYields)

	report, err := h.SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, report.Raised)
	report, err = h.SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Zero(t, report.Raised+report.Written, "a second run on the same day adds nothing")

	resp := yieldAlerts(t, h, &apiv1.GetYieldAlertsRequest{})
	require.Len(t, resp.Alerts, 1)
	a := resp.Alerts[0]
	assert.Equal(t, "leaving", a.PoolId)
	assert.Equal(t, apiv1.YieldAlertKind_YIELD_ALERT_KIND_OUTFLOW, a.Kind)
	assert.Equal(t, "-25", a.Measure.GetOutflow().GetChange_1DPercent())
	assert.Equal(t, "-25", a.Measure.GetOutflow().GetChange_7DPercent())
	assert.False(t, a.Measure.GetOutflow().InCoins)
	assert.Equal(t, today.Format(time.DateOnly), a.StartedOn)
	assert.Equal(t, "Fund A", a.GetNote())
	assert.Equal(t, "LEAVING", a.Name)
	assert.Equal(t, today.Format(time.DateOnly), resp.GetCheckedOn())
	assert.False(t, resp.Stale)
	assert.Len(t, resp.Checks, 6)
}

func TestYieldAlerts_ShortHistoryAndSourceDown(t *testing.T) {
	st := NewMarketDataStore(getTestPool(t))
	pool := yieldPool("p", entity.YieldKindStablecoin, 100_000_000, "4")
	recordedWeek(t, st, 6, pool)
	pool.SizeUSD = decimal.NewFromInt(60_000_000)
	h := marketdata.NewHandler(st, slog.Default()).WithYields(&stubYields{price: "2000", pools: []entity.YieldPool{pool}}, st, testYields)
	report, err := h.SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Zero(t, report.Raised)
	var reasons []string
	for _, c := range yieldAlerts(t, h, &apiv1.GetYieldAlertsRequest{}).Checks {
		assert.Equal(t, apiv1.YieldAlertState_YIELD_ALERT_STATE_NOT_ENOUGH_DATA, c.State)
		reasons = append(reasons, c.GetReason())
	}
	assert.Contains(t, reasons, "fewer than 7 days on record")

	// The source is down: whatever the old record looks like, nothing is raised.
	st = NewMarketDataStore(getTestPool(t))
	today := recordedWeek(t, st, 12, yieldPool("p", entity.YieldKindStablecoin, 100_000_000, "4"))
	_, err = testDB.Pool.Exec(t.Context(), `UPDATE yield_pool_snapshots SET size_usd = 10 WHERE day = $1`, today.AddDate(0, 0, -1))
	require.NoError(t, err)
	var down atomic.Bool
	down.Store(true)
	h = marketdata.NewHandler(st, slog.Default()).WithYields(recordedDefillama(t, &down), st, testYields)
	_, err = h.SnapshotYields(t.Context())
	require.Error(t, err)
	assert.Empty(t, yieldAlerts(t, h, &apiv1.GetYieldAlertsRequest{IncludeEnded: true}).Alerts)
}

func TestYieldAlerts_StoredLifeOfAnEvent(t *testing.T) {
	st := NewMarketDataStore(getTestPool(t))
	today := recordedWeek(t, st, 8, yieldPool("p", entity.YieldKindStablecoin, 100_000_000, "4"))
	day := func(back int) time.Time { return today.AddDate(0, 0, -back) }
	num := func(s string) *decimal.Decimal { d := decimal.RequireFromString(s); return &d }
	raise := func(kind entity.YieldAlertKind, back int) entity.YieldAlert {
		return entity.YieldAlert{PoolID: "p", Kind: kind, StartedOn: day(back), LastCheckedOn: day(back), RaisedAt: day(back).Add(time.Hour)}
	}
	apply := func(c marketdata.YieldAlertChanges) int {
		t.Helper()
		n, err := st.ApplyYieldAlerts(t.Context(), c)
		require.NoError(t, err)
		return n
	}
	list := func(o marketdata.ListYieldAlertsOpts) []entity.YieldAlert {
		t.Helper()
		out, err := st.ListYieldAlerts(t.Context(), o)
		require.NoError(t, err)
		return out
	}

	jump := raise(entity.YieldAlertRateJump, 5)
	jump.BaseRate, jump.MeanRate, jump.MeanFromPublisher = num("9"), num("4.25"), true
	assert.Equal(t, 2, apply(marketdata.YieldAlertChanges{Day: day(5), Raised: []entity.YieldAlert{jump, raise(entity.YieldAlertOutflow, 5)}}))
	assert.Zero(t, apply(marketdata.YieldAlertChanges{Day: day(4), Raised: []entity.YieldAlert{raise(entity.YieldAlertRateJump, 4)}}),
		"an open event is not raised again, on any day")

	open := list(marketdata.ListYieldAlertsOpts{})
	require.Len(t, open, 2)
	byKind := map[entity.YieldAlertKind]entity.YieldAlert{}
	for _, a := range open {
		byKind[a.Kind] = a
	}
	got := byKind[entity.YieldAlertRateJump]
	assert.Equal(t, "4.25", got.MeanRate.String())
	assert.True(t, got.MeanFromPublisher)
	assert.Nil(t, got.Change1d)
	assert.Equal(t, "P", got.Pool.Symbol)

	apply(marketdata.YieldAlertChanges{Day: day(3), Checked: []string{got.ID}, Lost: []string{byKind[entity.YieldAlertOutflow].ID}})
	apply(marketdata.YieldAlertChanges{Day: day(2), Ended: []string{got.ID}})
	assert.Empty(t, list(marketdata.ListYieldAlertsOpts{}))
	for _, a := range list(marketdata.ListYieldAlertsOpts{IncludeEnded: true}) {
		if a.Kind == entity.YieldAlertRateJump {
			assert.True(t, a.EndedOn.Equal(day(2)))
			assert.True(t, a.LastCheckedOn.Equal(day(2)))
		} else {
			assert.True(t, a.EndedOn.Equal(day(3)))
			assert.True(t, a.LastCheckedOn.Equal(day(5)), "lost, so not measured when it ended")
		}
	}
	assert.Equal(t, 1, apply(marketdata.YieldAlertChanges{Day: day(1), Raised: []entity.YieldAlert{raise(entity.YieldAlertRateJump, 1)}}))
	assert.Len(t, list(marketdata.ListYieldAlertsOpts{IncludeEnded: true, Since: day(1)}), 1)

	again := list(marketdata.ListYieldAlertsOpts{})[0].ID
	apply(marketdata.YieldAlertChanges{Day: day(1), Ended: []string{again}})
	assert.Zero(t, apply(marketdata.YieldAlertChanges{Day: day(1), Raised: []entity.YieldAlert{raise(entity.YieldAlertRateJump, 1)}}),
		"one event a day, even after it ended")
}
