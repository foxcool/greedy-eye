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
	"github.com/jackc/pgx/v5"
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
	pools, protocols, loans := read("pools.json"), read("protocols.json"), read("lend_borrow.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/pools":
			_, _ = w.Write(pools)
		case r.URL.Path == "/lendBorrow":
			_, _ = w.Write(loans)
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
	loans    map[string]entity.PoolLoans
	loansErr error
	price    string
	priceErr error
}

func (*stubYields) CoinRef(string) (entity.AssetRef, bool) { return entity.AssetRef{}, false }

func (s *stubYields) YieldPools(context.Context) (entity.YieldAnswer, error) {
	return entity.YieldAnswer{Pools: s.pools}, nil
}

func (s *stubYields) Loans(context.Context) (map[string]entity.PoolLoans, error) {
	return s.loans, s.loansErr
}

func (s *stubYields) CoinPrices(context.Context, []string) (map[string]decimal.Decimal, error) {
	if s.priceErr != nil {
		return nil, s.priceErr
	}
	return map[string]decimal.Decimal{"eth": decimal.RequireFromString(s.price)}, nil
}

func (s *stubYields) RateHistory(context.Context, string) ([]entity.DailyRate, error) {
	return nil, errors.New("not asked for here")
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

// TestYieldSnapshots_LoansReadLater: the first run could not read the loans, so
// a later one replaces the market's row whole, and only that row, only once.
func TestYieldSnapshots_LoansReadLater(t *testing.T) {
	st := NewMarketDataStore(getTestPool(t))
	src := &stubYields{price: "2000", loansErr: errors.New("down"), pools: []entity.YieldPool{
		yieldPool("market", entity.YieldKindStablecoin, 100_000_000, "4"), yieldPool("vault", entity.YieldKindStablecoin, 90_000_000, "4"),
	}}
	run := func() marketdata.YieldSnapshotReport {
		t.Helper()
		report, err := marketdata.NewHandler(st, slog.Default()).WithYields(src, st, testYields).SnapshotYields(t.Context())
		require.NoError(t, err)
		return report
	}
	assert.Equal(t, 2, run().Written)

	src.loansErr = nil
	src.loans = map[string]entity.PoolLoans{"market": {Deposits: decimal.NewFromInt(300_000_000), Loans: decimal.NewFromInt(199_000_000)}}
	src.pools[0].SizeUSD = decimal.NewFromInt(101_000_000)
	src.pools[1].SizeUSD = decimal.NewFromInt(91_000_000)
	assert.Equal(t, 1, run().Written)
	src.pools[0].SizeUSD = decimal.NewFromInt(102_000_000)
	assert.Zero(t, run().Written)

	rows, err := st.LatestYieldSnapshots(t.Context(), 7)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, "101000000", rows[0].SizeUSD.String())
	assert.Equal(t, "300000000", rows[0].DepositsUSD.String())
	assert.Equal(t, "199000000", rows[0].LoansUSD.String())
	assert.Equal(t, "90000000", rows[1].SizeUSD.String())
	assert.Nil(t, rows[1].DepositsUSD)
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
	assert.Equal(t, apiv1.OutflowMeasure_OUTFLOW_MEASURE_SIZE, a.Measure.GetOutflow().Measured)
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

	leaving := raise(entity.YieldAlertOutflow, 5)
	leaving.Measure = entity.OutflowOfDeposits
	jump := raise(entity.YieldAlertRateJump, 5)
	jump.BaseRate, jump.MeanRate, jump.MeanFromPublisher = num("9"), num("4.25"), true
	assert.Equal(t, 2, apply(marketdata.YieldAlertChanges{Day: day(5), Raised: []entity.YieldAlert{jump, leaving}}))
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

	apply(marketdata.YieldAlertChanges{Day: day(3), Checked: []string{got.ID},
		Ended: map[string]entity.YieldAlertEnd{byKind[entity.YieldAlertOutflow].ID: entity.YieldAlertEndPoolGone}})
	apply(marketdata.YieldAlertChanges{Day: day(2), Ended: map[string]entity.YieldAlertEnd{got.ID: entity.YieldAlertEndOrdinary}})
	assert.Empty(t, list(marketdata.ListYieldAlertsOpts{}))
	for _, a := range list(marketdata.ListYieldAlertsOpts{IncludeEnded: true}) {
		if a.Kind == entity.YieldAlertRateJump {
			assert.True(t, a.EndedOn.Equal(day(2)))
			assert.True(t, a.LastCheckedOn.Equal(day(2)))
			assert.Equal(t, entity.YieldAlertEndOrdinary, a.EndedBecause)
			assert.Empty(t, a.Measure)
		} else {
			assert.True(t, a.EndedOn.Equal(day(3)))
			assert.True(t, a.LastCheckedOn.Equal(day(5)), "lost, so not measured when it ended")
			assert.Equal(t, entity.YieldAlertEndPoolGone, a.EndedBecause)
			assert.Equal(t, entity.OutflowOfDeposits, a.Measure)
		}
	}
	assert.Equal(t, 1, apply(marketdata.YieldAlertChanges{Day: day(1), Raised: []entity.YieldAlert{raise(entity.YieldAlertRateJump, 1)}}))
	assert.Len(t, list(marketdata.ListYieldAlertsOpts{IncludeEnded: true, Since: day(1)}), 1)

	again := list(marketdata.ListYieldAlertsOpts{})[0].ID
	apply(marketdata.YieldAlertChanges{Day: day(1), Ended: map[string]entity.YieldAlertEnd{again: entity.YieldAlertEndOrdinary}})
	assert.Zero(t, apply(marketdata.YieldAlertChanges{Day: day(1), Raised: []entity.YieldAlert{raise(entity.YieldAlertRateJump, 1)}}),
		"one event a day, even after it ended")
}

// TestYieldAlerts_RaisedBeforeMeasuresWereKept: such a row says coins or size by
// its old column.
func TestYieldAlerts_RaisedBeforeMeasuresWereKept(t *testing.T) {
	pool := getTestPool(t)
	st := NewMarketDataStore(pool)
	today := recordedWeek(t, st, 1, yieldPool("a", entity.YieldKindStablecoin, 100_000_000, "4"), yieldPool("b", entity.YieldKindStablecoin, 100_000_000, "4"))
	for i, id := range []string{"a", "b"} {
		_, err := pool.Exec(t.Context(), `INSERT INTO yield_alerts (id, pool_id, kind, started_on, last_checked_on, raised_at, in_coins)
			VALUES (gen_random_uuid(), $1, 'outflow', $2, $2, now() - make_interval(secs => $3), $4)`, id, today.AddDate(0, 0, -1), i, id == "b")
		require.NoError(t, err)
	}
	got, err := st.ListYieldAlerts(t.Context(), marketdata.ListYieldAlertsOpts{})
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, entity.OutflowOfSize, got[0].Measure)
	assert.Equal(t, entity.OutflowInCoins, got[1].Measure)
}

// TestYieldSnapshots_RepairLosesNothing: a later reading that has one missing
// value and lacks another the row already holds does not replace it, either way
// round; one that has both does.
func TestYieldSnapshots_RepairLosesNothing(t *testing.T) {
	st := NewMarketDataStore(getTestPool(t))
	today := time.Now().UTC().Truncate(24 * time.Hour)
	num := func(n int64) *decimal.Decimal { d := decimal.NewFromInt(n); return &d }
	row := func(id string, size int64, price, deposits *decimal.Decimal) entity.YieldSnapshot {
		s := entity.YieldSnapshot{YieldPool: yieldPool(id, entity.YieldKindLiquidStaking, size, "3"), Day: today, RecordedAt: time.Now(), CoinPriceUSD: price}
		if deposits != nil {
			s.DepositsUSD, s.LoansUSD = deposits, num(1)
		}
		return s
	}
	write := func(rows ...entity.YieldSnapshot) int {
		t.Helper()
		n, err := st.RecordYieldSnapshots(t.Context(), rows)
		require.NoError(t, err)
		return n
	}
	write(row("deposits", 1, nil, num(300)), row("price", 1, num(2000), nil))
	assert.Zero(t, write(row("deposits", 2, num(2000), nil), row("price", 2, nil, num(300))))
	assert.Equal(t, 2, write(row("deposits", 3, num(2000), num(300)), row("price", 3, num(2000), num(300))))

	rows, err := st.LatestYieldSnapshots(t.Context(), 1)
	require.NoError(t, err)
	for _, r := range rows {
		assert.Equal(t, "3", r.SizeUSD.String(), r.ID)
		assert.NotNil(t, r.DepositsUSD, r.ID)
		assert.NotNil(t, r.CoinPriceUSD, r.ID)
	}
}

// TestYieldAlerts_OldColumnIsStillWritten: the version before measures reads
// coins from it, and would call them dollars.
func TestYieldAlerts_OldColumnIsStillWritten(t *testing.T) {
	pool := getTestPool(t)
	st := NewMarketDataStore(pool)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	var raised []entity.YieldAlert
	for id, m := range map[string]entity.OutflowMeasure{"a": entity.OutflowInCoins, "b": entity.OutflowOfDeposits, "c": entity.OutflowOfSize} {
		raised = append(raised, entity.YieldAlert{PoolID: id, Kind: entity.YieldAlertOutflow, StartedOn: today, LastCheckedOn: today, RaisedAt: today, Measure: m})
	}
	_, err := st.ApplyYieldAlerts(t.Context(), marketdata.YieldAlertChanges{Day: today, Raised: raised})
	require.NoError(t, err)
	var inCoins string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT string_agg(pool_id, ',') FROM yield_alerts WHERE in_coins`).Scan(&inCoins))
	assert.Equal(t, "a", inCoins)
}

// TestRateHistory_BesideTheRecord: what a publisher states of the past is kept with
// its source, a pool is handed out until it was read, and our record stays as it was.
func TestRateHistory_BesideTheRecord(t *testing.T) {
	ctx, pool := t.Context(), getTestPool(t)
	st := NewMarketDataStore(pool)
	day := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	row := func(d time.Time, p entity.YieldPool) entity.YieldSnapshot {
		p.BaseRate = p.Rate
		return entity.YieldSnapshot{YieldPool: p, Day: d, RecordedAt: d.Add(time.Hour)}
	}
	noRate := yieldPool("norate", entity.YieldKindStablecoin, 60_000_000, "1")
	noRate.Rate = nil
	_, err := st.RecordYieldSnapshots(ctx, []entity.YieldSnapshot{
		row(day.AddDate(0, 0, -1), yieldPool("gone", entity.YieldKindStablecoin, 90_000_000, "5")),
		row(day, yieldPool("small", entity.YieldKindStablecoin, 70_000_000, "5")),
		row(day, yieldPool("large", entity.YieldKindLiquidStaking, 80_000_000, "3")),
		row(day, yieldPool("collateral", entity.YieldKindStablecoin, 95_000_000, "0")),
		row(day, noRate),
	})
	require.NoError(t, err)
	at := day.Add(14 * time.Hour)
	leftAt := func(now time.Time) []string {
		ids, err := st.PoolsWithoutRateHistory(ctx, now.Add(-24*time.Hour), 2)
		require.NoError(t, err)
		return ids
	}
	assert.Equal(t, []string{"large", "small", "norate"}, leftAt(at), "those listed today")

	// Each failure is counted: not again within a day, then last, then never.
	require.NoError(t, st.RateHistoryFailed(ctx, "large", at))
	assert.Equal(t, []string{"small", "norate"}, leftAt(at.Add(23*time.Hour)))
	assert.Equal(t, []string{"small", "norate", "large"}, leftAt(at.Add(24*time.Hour)))
	require.NoError(t, st.RateHistoryFailed(ctx, "norate", at))
	require.NoError(t, st.RateHistoryFailed(ctx, "norate", at.Add(24*time.Hour)))
	assert.Equal(t, []string{"small", "large"}, leftAt(at.AddDate(1, 0, 0)))

	require.NoError(t, st.SaveRateHistory(ctx, "small", "publisher/chart", at, []entity.DailyRate{
		{Day: day.AddDate(0, 0, -9), BaseRate: decimal.RequireFromString("1.25")},
		{Day: day, BaseRate: decimal.RequireFromString("99")},
	}))
	require.NoError(t, st.SaveRateHistory(ctx, "large", "publisher/chart", at, nil))
	assert.Empty(t, leftAt(at.AddDate(1, 0, 0)), "no rates mark a pool as read too, and so after a failure")

	past, err := st.RateHistory(ctx, day.AddDate(0, 0, -5))
	require.NoError(t, err)
	require.Len(t, past["small"], 1, "since the day asked for")
	assert.True(t, past["small"][0].Day.Equal(day))
	var sources int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM yield_rate_history WHERE source = 'publisher/chart' AND read_at = $1`, at).Scan(&sources))
	assert.Equal(t, 2, sources)

	own, err := st.YieldHistory(ctx, 30)
	require.NoError(t, err)
	assert.Len(t, own, 5)
	for _, s := range own {
		if s.ID == "small" {
			assert.Equal(t, "5", s.BaseRate.String(), "the same day of our record")
		}
	}
}

// TestYieldPools_MatchByContractIntegration: a pool finds its coin by contract
// through the link, and a counterfeit with the same ticker is matched to nothing.
func TestYieldPools_MatchByContractIntegration(t *testing.T) {
	pool := getTestPool(t)
	st := NewMarketDataStore(pool)
	asset := func(symbol, market, verdict string) *entity.Asset {
		t.Helper()
		a, err := st.CreateAsset(t.Context(), &entity.Asset{Symbol: symbol, Name: symbol, Market: market,
			Type: entity.AssetTypeCryptocurrency, IdentityVerdict: verdict})
		require.NoError(t, err)
		if verdict != "" {
			_, err = st.SetAssetVerdict(t.Context(), a.ID, verdict, nil, nil, "user:u")
			require.NoError(t, err)
		}
		return a
	}
	bind := func(a *entity.Asset, source, ref string) {
		t.Helper()
		_, err := st.CreateAssetExternalRef(t.Context(), &entity.AssetExternalRef{AssetID: a.ID, Source: source, Ref: ref})
		require.NoError(t, err)
	}
	const real, fake, scam = "0x00000000000000000000000000000000000000A1", "0x00000000000000000000000000000000000000f1", "0x00000000000000000000000000000000000000f2"
	canonical, member := asset("USDT", "crypto", ""), asset("USDT", "onchain:eth/"+real, "")
	counterfeit, quarantined := asset("USDT", "onchain:eth/"+fake, ""), asset("USDT", "onchain:eth/"+scam, "scam")
	bind(member, "onchain:eth", strings.ToLower(real))
	bind(counterfeit, "onchain:eth", fake)
	bind(quarantined, "onchain:eth", scam)
	_, err := st.LinkAsset(t.Context(), marketdata.LinkAssetOpts{AssetID: member.ID, UnderlyingID: canonical.ID})
	require.NoError(t, err)

	bound, err := st.AssetsByRefs(t.Context(), []entity.AssetRef{
		{Source: "onchain:eth", Ref: real}, {Source: "onchain:base", Ref: real}, {Source: "onchain:eth", Ref: scam},
	}, []string{"scam", "impersonation"})
	require.NoError(t, err)
	assert.Equal(t, []entity.BoundAsset{{Ref: entity.AssetRef{Source: "onchain:eth", Ref: real}, AssetID: member.ID,
		CanonicalID: canonical.ID}}, bound,
		"neither the other chain nor the quarantined row")

	// The recorded answer has two USDT pools on the real contract.
	const contract = "0xdAC17F958D2ee523a2206206994597C13D831ec7"
	h := marketdata.NewHandler(st, slog.New(slog.DiscardHandler)).WithYields(recordedDefillama(t, new(atomic.Bool)), st, testYields)
	resp := yieldRates(t, h, &apiv1.GetYieldRatesRequest{})
	require.NotNil(t, resp.AssetMatches)
	for _, r := range resp.Rates {
		assert.Nil(t, r.GetPool().AssetId, "four assets are called USDT and none has the contract of a pool or the coin id")
	}

	bind(canonical, "onchain:eth", contract)
	matched := 0
	for _, r := range yieldRates(t, h, &apiv1.GetYieldRatesRequest{}).Rates {
		if r.GetPool().GetAssetId() == canonical.ID {
			matched++
		}
	}
	assert.Equal(t, 2, matched, "by the bound contract alone, there is no coin id yet")

	bind(canonical, "coingecko", "tether")
	resp = yieldRates(t, h, &apiv1.GetYieldRatesRequest{})
	require.Len(t, resp.AssetMatches.Assets, 1, "the linked row is not known to be plain by itself")
	assert.Equal(t, apiv1.YieldAssetKind_YIELD_ASSET_KIND_PLAIN, resp.AssetMatches.Assets[0].Kind)

	// After a restart with the source down the record answers. It says that a
	// stablecoin pool takes one coin and cannot say so of a staking one.
	_, err = h.SnapshotYields(t.Context())
	require.NoError(t, err)
	bind(asset("ETH", "crypto", ""), "coingecko", "ethereum")
	down := new(atomic.Bool)
	down.Store(true)
	h = marketdata.NewHandler(st, slog.New(slog.DiscardHandler)).WithYields(recordedDefillama(t, down), st, testYields)
	matched = 0
	for _, r := range yieldRates(t, h, &apiv1.GetYieldRatesRequest{}).Rates {
		if r.GetPool().GetAssetId() == canonical.ID {
			matched++
		}
		if r.Kind == apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING {
			assert.Nil(t, r.GetPool().AssetId, r.Name)
		}
	}
	assert.Equal(t, 2, matched)
}

// TestAssetsByRefs_CaseIntegration: the case of an EVM address does not count, that of
// any other ref does, and the lookup goes through the index.
func TestAssetsByRefs_CaseIntegration(t *testing.T) {
	st := NewMarketDataStore(getTestPool(t))
	bind := func(name, source, ref string) string {
		t.Helper()
		a := createTestAsset(t, st, name)
		_, err := st.CreateAssetExternalRef(t.Context(), &entity.AssetExternalRef{AssetID: a.ID, Source: source, Ref: ref})
		require.NoError(t, err)
		return a.ID
	}
	// The addresses are the examples of EIP-55.
	const mixed, lower = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "0xfb6916095ca1df60bb79ce92ce3ea74c37c5d359"
	storedMixed, storedLower := bind("Mixed", "onchain:eth", mixed), bind("Lower", "onchain:eth", lower)
	solana, sui := bind("Mint", "onchain:solana", "InventedMintAbc"), bind("Module", "onchain:sui", "0xaa::coin::COIN")

	for _, tc := range []struct{ source, ref, want string }{
		{"onchain:eth", strings.ToLower(mixed), storedMixed},
		{"onchain:eth", mixed, storedMixed},
		{"onchain:eth", "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359", storedLower},
		{"onchain:solana", "InventedMintAbc", solana},
		{"onchain:solana", "inventedmintabc", ""},
		{"onchain:sui", "0xaa::coin::COIN", sui},
		{"onchain:sui", "0xaa::coin::coin", ""},
	} {
		got, err := st.AssetsByRefs(t.Context(), []entity.AssetRef{{Source: tc.source, Ref: tc.ref}}, []string{"scam"})
		require.NoError(t, err)
		if tc.want == "" {
			assert.Empty(t, got, tc.ref)
			continue
		}
		require.Len(t, got, 1, tc.ref)
		assert.Equal(t, tc.want, got[0].AssetID)
		assert.Equal(t, tc.ref, got[0].Ref.Ref, "as it was asked")
	}

	// On a small table the planner would rather read it whole.
	tx, err := st.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), `SET LOCAL enable_seqscan = off`)
	require.NoError(t, err)
	rows, err := tx.Query(t.Context(), "EXPLAIN "+assetsByRefsSQL,
		[]string{"onchain:eth"}, []string{lower}, []string{lower}, []string{"scam"})
	require.NoError(t, err)
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Regexp(t, `Index Cond: .*source.*ref.*spelling`, strings.Join(plan, "\n"))
}
