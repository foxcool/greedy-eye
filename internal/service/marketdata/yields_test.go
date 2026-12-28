package marketdata

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeYieldSource struct {
	pools []entity.YieldPool
	// lacks is what an answer says it was read without, takes how long a read lasts.
	lacks    entity.YieldAnswer
	takes    time.Duration
	err      error
	prices   map[string]decimal.Decimal
	priceErr error
	loans    map[string]entity.PoolLoans
	loansErr error
	// loanCalls counts the reads of loans, calls those of pools.
	loanCalls int
	calls     int
	asked     []string
	// pastCalls are the pools whose history was asked for, in order.
	past      map[string][]entity.DailyRate
	pastErr   map[string]error
	pastCalls []string
}

func (f *fakeYieldSource) Loans(context.Context) (map[string]entity.PoolLoans, error) {
	f.loanCalls++
	if f.loansErr != nil {
		return nil, f.loansErr
	}
	return f.loans, nil
}

func (f *fakeYieldSource) RateHistory(_ context.Context, id string) ([]entity.DailyRate, error) {
	f.pastCalls = append(f.pastCalls, id)
	return f.past[id], f.pastErr[id]
}

func (f *fakeYieldSource) YieldPools(ctx context.Context) (entity.YieldAnswer, error) {
	f.calls++
	if f.takes > 0 {
		select {
		case <-time.After(f.takes):
		case <-ctx.Done():
			return entity.YieldAnswer{}, ctx.Err()
		}
	}
	answer := f.lacks
	answer.Pools = f.pools
	return answer, f.err
}

// CoinRef takes the coin for a contract on Ethereum.
func (f *fakeYieldSource) CoinRef(coin string) (entity.AssetRef, bool) {
	return entity.AssetRef{Source: "onchain:eth", Ref: coin}, coin != ""
}

func (f *fakeYieldSource) CoinPrices(_ context.Context, coins []string) (map[string]decimal.Decimal, error) {
	f.asked = coins
	return f.prices, f.priceErr
}

type fakeYieldStore struct {
	latest   []entity.YieldSnapshot
	followed []string
	bound    []entity.BoundAsset
	written  []entity.YieldSnapshot
	err      error
}

func (f *fakeYieldStore) RecordYieldSnapshots(_ context.Context, rows []entity.YieldSnapshot) (int, error) {
	f.written = append(f.written, rows...)
	return len(rows), f.err
}

func (f *fakeYieldStore) AssetsByRefs(_ context.Context, refs []entity.AssetRef, _ []string) ([]entity.BoundAsset, error) {
	var out []entity.BoundAsset
	for _, b := range f.bound {
		if slices.Contains(refs, b.Ref) {
			out = append(out, b)
		}
	}
	return out, f.err
}

func (f *fakeYieldStore) LatestYieldSnapshots(context.Context, int) ([]entity.YieldSnapshot, error) {
	return f.latest, f.err
}

func (f *fakeYieldStore) YieldHistory(context.Context, int) ([]entity.YieldSnapshot, error) {
	return nil, f.err
}

func (f *fakeYieldStore) ListYieldAlerts(context.Context, ListYieldAlertsOpts) ([]entity.YieldAlert, error) {
	return nil, f.err
}

func (f *fakeYieldStore) ApplyYieldAlerts(context.Context, YieldAlertChanges) (int, error) {
	return 0, f.err
}

func (f *fakeYieldStore) PoolsWithoutRateHistory(context.Context, time.Time, int) ([]string, error) {
	return nil, f.err
}

func (f *fakeYieldStore) RateHistoryFailed(context.Context, string, time.Time) error { return f.err }

func (f *fakeYieldStore) SaveRateHistory(context.Context, string, string, time.Time, []entity.DailyRate) error {
	return f.err
}

func (f *fakeYieldStore) RateHistory(context.Context, time.Time) (map[string][]entity.DailyRate, error) {
	return nil, f.err
}

func (f *fakeYieldStore) YieldPoolsAtLeast(context.Context, time.Time, decimal.Decimal) ([]string, error) {
	return f.followed, f.err
}

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func decPtr(s string) *decimal.Decimal {
	if s == "" {
		return nil
	}
	d := dec(s)
	return &d
}

// stablePool is a stablecoin pool of size millions; an empty rate is missing.
func stablePool(id, millions, rate string) entity.YieldPool {
	return entity.YieldPool{ID: id, Kind: entity.YieldKindStablecoin, Chain: "Ethereum", Protocol: "aave-v3",
		Symbol: "USDC", Currency: "USD", SizeUSD: dec(millions).Shift(6), Rate: decPtr(rate), BaseRate: decPtr(rate)}
}

func stakingPool(id, millions, rate, coin string) entity.YieldPool {
	return entity.YieldPool{ID: id, Kind: entity.YieldKindLiquidStaking, Chain: "Ethereum", Protocol: "lido",
		Symbol: "STETH", SizeUSD: dec(millions).Shift(6), Rate: decPtr(rate), Coin: coin, OnlyCoin: coin != ""}
}

var testYieldConfig = YieldConfig{MinSizeUSD: dec("50000000"), HighRateMultiple: dec("2"), RewardShare: dec("0.5"), HighPremium: dec("5"),
	AlertRatePoints: dec("1.5"), AlertOutflow1d: dec("10"), AlertOutflow7d: dec("20")}

var yieldNow = time.Date(2026, 12, 22, 13, 10, 0, 0, time.UTC)

func yieldHandler(src YieldSource, st YieldStore) *Handler {
	h := NewHandler(nil, slog.New(slog.DiscardHandler)).WithYields(src, st, testYieldConfig)
	h.yields.cache.now = func() time.Time { return yieldNow }
	return h
}

func getYields(t *testing.T, h *Handler, req *apiv1.GetYieldRatesRequest) *apiv1.GetYieldRatesResponse {
	t.Helper()
	resp, err := h.GetYieldRates(yieldUser(t), connect.NewRequest(req))
	require.NoError(t, err)
	return resp.Msg
}

func yieldUser(t *testing.T) context.Context {
	return middleware.ContextWithUser(t.Context(), &entity.User{ID: "u"})
}

func rateIDs(resp *apiv1.GetYieldRatesResponse) []string {
	ids := make([]string, 0, len(resp.Rates))
	for _, r := range resp.Rates {
		ids = append(ids, r.Id)
	}
	return ids
}

func rateByID(t *testing.T, resp *apiv1.GetYieldRatesResponse, id string) *apiv1.YieldRate {
	t.Helper()
	for _, r := range resp.Rates {
		if r.Id == id {
			return r
		}
	}
	require.Failf(t, "rate not listed", "id %s", id)
	return nil
}

func TestGetYieldRates_LargestFirstWhateverTheRate(t *testing.T) {
	src := &fakeYieldSource{pools: []entity.YieldPool{
		stablePool("small-high", "51", "26"), stablePool("tie-b", "100", "3"),
		stablePool("large-low", "3000", "1"), stablePool("tie-a", "100", "4"),
	}}
	resp := getYields(t, yieldHandler(src, &fakeYieldStore{}), &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, []string{"large-low", "tie-a", "tie-b", "small-high"}, rateIDs(resp))
}

func TestGetYieldRates_ZeroIsLeftOutAndMissingIsShown(t *testing.T) {
	src := &fakeYieldSource{pools: []entity.YieldPool{
		stablePool("zero", "300", "0"), stablePool("missing", "200", ""), stablePool("paid", "100", "4"),
	}}
	resp := getYields(t, yieldHandler(src, &fakeYieldStore{}), &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, []string{"missing", "paid"}, rateIDs(resp))
	assert.Nil(t, resp.Rates[0].Rate)
	assert.False(t, resp.Rates[0].GetPool().UnusuallyHigh)
	assert.EqualValues(t, 1, resp.Groups[0].Count)
	assert.Equal(t, "4", resp.Groups[0].GetMedianRate(), "neither a zero nor a missing rate enters the median")
}

func TestGetYieldRates_Filters(t *testing.T) {
	base := stablePool("base", "90", "4")
	base.Chain = "Base"
	morpho := stablePool("morpho", "80", "4")
	morpho.Protocol = "morpho-blue"
	src := &fakeYieldSource{pools: []entity.YieldPool{
		base, morpho, stablePool("edge", "50", "4"), stablePool("below", "49.999999", "4"), stakingPool("staked", "70", "3", ""),
	}}
	h := yieldHandler(src, &fakeYieldStore{})
	size := func(s string) *string { return &s }

	for name, tc := range map[string]struct {
		req  *apiv1.GetYieldRatesRequest
		want []string
	}{
		"defaults":   {&apiv1.GetYieldRatesRequest{}, []string{"base", "morpho", "staked", "edge"}},
		"kind":       {&apiv1.GetYieldRatesRequest{Kinds: []apiv1.YieldKind{apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING}}, []string{"staked"}},
		"chain":      {&apiv1.GetYieldRatesRequest{Chains: []string{"base"}}, []string{"base"}},
		"protocol":   {&apiv1.GetYieldRatesRequest{Protocols: []string{"MORPHO-blue", "lido"}}, []string{"morpho", "staked"}},
		"lower size": {&apiv1.GetYieldRatesRequest{MinSizeUsd: size("0")}, []string{"base", "morpho", "staked", "edge", "below"}},
		"no match":   {&apiv1.GetYieldRatesRequest{Chains: []string{"Nowhere"}}, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, rateIDs(getYields(t, h, tc.req)))
		})
	}
	assert.Equal(t, 1, src.calls, "filters are applied to the cached answer")
}

func TestGetYieldRates_BadRequests(t *testing.T) {
	h := yieldHandler(&fakeYieldSource{}, &fakeYieldStore{})
	for _, size := range []string{"", "-1", "lots", "1e999999999"} {
		_, err := h.GetYieldRates(yieldUser(t), connect.NewRequest(&apiv1.GetYieldRatesRequest{MinSizeUsd: &size}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), size)
	}
	_, err := h.GetYieldRates(yieldUser(t), connect.NewRequest(&apiv1.GetYieldRatesRequest{Kinds: []apiv1.YieldKind{0}}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = h.GetYieldRates(t.Context(), connect.NewRequest(&apiv1.GetYieldRatesRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = NewHandler(nil, slog.Default()).GetYieldRates(yieldUser(t), connect.NewRequest(&apiv1.GetYieldRatesRequest{}))
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
}

func TestMostlyRewards(t *testing.T) {
	for _, tc := range []struct {
		rate, reward string
		want         bool
	}{
		{"6", "3", false}, // exactly half
		{"6", "3.00001", true},
		{"6", "", false},
		{"", "3", false},
		{"0", "0", false},
		{"-1", "5", true}, // the base loses more than the rewards bring
	} {
		p := entity.YieldPool{Rate: decPtr(tc.rate), RewardRate: decPtr(tc.reward)}
		assert.Equal(t, tc.want, mostlyRewards(p, dec("0.5")), "%+v", tc)
	}
}

func TestUnusuallyHigh(t *testing.T) {
	for _, tc := range []struct {
		rate, median string
		want         bool
	}{
		{"8.5", "4.25", false}, // exactly twice
		{"8.50001", "4.25", true},
		{"", "4.25", false},
		{"5", "", false},
		{"5", "0", false},
		{"-1", "-3", false},
	} {
		p := entity.YieldPool{Rate: decPtr(tc.rate)}
		assert.Equal(t, tc.want, unusuallyHigh(p, dec("2"), decPtr(tc.median)), "%+v", tc)
	}
}

func TestMedian(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   string
	}{
		{[]string{"4"}, "4"},
		{[]string{"5", "3"}, "4"},
		{[]string{"4", "651650.29919", "3"}, "4"},
		{[]string{"4", "-90", "3", "5"}, "3.5"},
	} {
		var values []decimal.Decimal
		for _, v := range tc.values {
			values = append(values, dec(v))
		}
		assert.Equal(t, tc.want, median(values).String(), "%v", tc.values)
	}
	assert.Nil(t, median(nil))
}

// TestGetYieldRates_MarksDoNotDependOnFilters: a pool is unusual for its kind,
// not for the page it is shown on.
func TestGetYieldRates_MarksDoNotDependOnFilters(t *testing.T) {
	outlier := stablePool("outlier", "60", "9")
	outlier.Chain = "Base"
	small := stablePool("small", "1", "90")
	src := &fakeYieldSource{pools: []entity.YieldPool{
		stablePool("a", "300", "4"), stablePool("b", "200", "4"), outlier, small,
		stakingPool("staked", "100", "30", ""),
	}}
	h := yieldHandler(src, &fakeYieldStore{})

	zero := "0"
	for name, req := range map[string]*apiv1.GetYieldRatesRequest{
		"all": {}, "one chain": {Chains: []string{"Base"}}, "every size": {MinSizeUsd: &zero},
	} {
		resp := getYields(t, h, req)
		assert.True(t, rateByID(t, resp, "outlier").GetPool().UnusuallyHigh, name)
		assert.Equal(t, "4", resp.Groups[0].GetMedianRate(), name)
	}
	resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
	assert.False(t, rateByID(t, resp, "staked").GetPool().UnusuallyHigh, "kinds are not compared with each other")
}

func TestGetYieldRates_RefreshFailureServesLastRead(t *testing.T) {
	now := yieldNow
	src := &fakeYieldSource{pools: []entity.YieldPool{stablePool("a", "100", "4")}}
	h := yieldHandler(src, &fakeYieldStore{})
	h.yields.cache.now = func() time.Time { return now }

	getYields(t, h, &apiv1.GetYieldRatesRequest{})
	now = now.Add(yieldTTL - time.Minute)
	assert.False(t, getYields(t, h, &apiv1.GetYieldRatesRequest{}).Sources[0].RefreshFailed)
	assert.Equal(t, 1, src.calls)

	now = now.Add(2 * time.Minute)
	src.err = errors.New("down")
	resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, 2, src.calls)
	assert.True(t, resp.Sources[0].Available)
	assert.True(t, resp.Sources[0].RefreshFailed)
	assert.Equal(t, yieldNow, resp.Sources[0].ReadAt.AsTime())
	assert.Equal(t, yieldNow, rateByID(t, resp, "a").ReadAt.AsTime())
	assert.False(t, resp.Rates[0].NotFound)
}

func recordedOn(day string, p entity.YieldPool) entity.YieldSnapshot {
	d, err := time.Parse(time.DateOnly, day)
	if err != nil {
		panic(err)
	}
	return entity.YieldSnapshot{YieldPool: p, Day: d, RecordedAt: d.Add(time.Hour)}
}

// TestGetYieldRates_RecordStandsInAfterRestart: nothing in memory and the
// source down.
func TestGetYieldRates_RecordStandsInAfterRestart(t *testing.T) {
	src := &fakeYieldSource{err: errors.New("down")}
	st := &fakeYieldStore{latest: []entity.YieldSnapshot{
		recordedOn("2026-12-20", stablePool("current", "100", "4")),
		recordedOn("2026-12-18", stablePool("gone", "200", "5")),
	}}
	resp := getYields(t, yieldHandler(src, st), &apiv1.GetYieldRatesRequest{})
	require.Equal(t, []string{"gone", "current"}, rateIDs(resp))
	assert.True(t, resp.Sources[0].Available)
	assert.True(t, resp.Sources[0].RefreshFailed)
	assert.Equal(t, "2026-12-20", resp.Sources[0].ReadAt.AsTime().Format(time.DateOnly))
	assert.True(t, resp.Rates[0].NotFound)
	assert.Equal(t, "2026-12-18", resp.Rates[0].ReadAt.AsTime().Format(time.DateOnly))
	assert.False(t, resp.Rates[1].NotFound)
	assert.Equal(t, "4", resp.Groups[0].GetMedianRate())
}

func TestGetYieldRates_NothingKnown(t *testing.T) {
	resp := getYields(t, yieldHandler(&fakeYieldSource{err: errors.New("down")}, &fakeYieldStore{}), &apiv1.GetYieldRatesRequest{})
	assert.Empty(t, resp.Rates)
	assert.False(t, resp.Sources[0].Available)
	assert.NotEmpty(t, resp.Sources[0].GetUnavailableReason())
	assert.Nil(t, resp.Sources[0].ReadAt)
}

func TestGetYieldRates_PoolGoneFromTheAnswer(t *testing.T) {
	shrunk := stablePool("shrunk", "10", "4")
	src := &fakeYieldSource{pools: []entity.YieldPool{stablePool("a", "100", "4"), shrunk}}
	st := &fakeYieldStore{latest: []entity.YieldSnapshot{
		recordedOn("2026-12-22", stablePool("a", "90", "3")),
		recordedOn("2026-12-21", stablePool("gone", "200", "50")),
		recordedOn("2026-12-21", stablePool("shrunk", "60", "4")),
	}}
	resp := getYields(t, yieldHandler(src, st), &apiv1.GetYieldRatesRequest{})
	require.Equal(t, []string{"gone", "a"}, rateIDs(resp), "a pool that only shrank is found, and below the limit")
	assert.True(t, resp.Rates[0].NotFound)
	assert.Equal(t, "2026-12-21", resp.Rates[0].ReadAt.AsTime().Format(time.DateOnly))
	assert.False(t, resp.Rates[1].NotFound)
	assert.Equal(t, "100000000", resp.Rates[1].GetPool().SizeUsd, "the live value, not the recorded one")
	assert.Equal(t, "4", resp.Groups[0].GetMedianRate(), "a pool that is gone does not enter the median")
}

func TestGetYieldRates_StoreFailureIsAnError(t *testing.T) {
	_, err := yieldHandler(&fakeYieldSource{}, &fakeYieldStore{err: errors.New("db")}).
		GetYieldRates(yieldUser(t), connect.NewRequest(&apiv1.GetYieldRatesRequest{}))
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

// TestRenamedProtocolKeepsItsKind: the source stopped describing the protocol
// of a pool this instance has already recorded as staking.
func TestRenamedProtocolKeepsItsKind(t *testing.T) {
	renamed := stakingPool("known", "100", "3", "coingecko:ethereum")
	stranger := stakingPool("stranger", "90", "3", "")
	renamed.Kind, stranger.Kind = entity.YieldKindUnknown, entity.YieldKindUnknown
	stranger.Protocol = "newcomer"
	src := &fakeYieldSource{pools: []entity.YieldPool{renamed, stranger}}
	st := &fakeYieldStore{latest: []entity.YieldSnapshot{recordedOn("2026-12-21", stakingPool("known", "100", "3", ""))}}
	h := yieldHandler(src, st)

	resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, []string{"known"}, rateIDs(resp))
	assert.False(t, resp.Rates[0].NotFound)

	report, err := h.SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"newcomer STETH"}, report.Unclassified)
	require.Len(t, st.written, 1)
	assert.Equal(t, entity.YieldKindLiquidStaking, st.written[0].Kind)
}

func TestSnapshotYields(t *testing.T) {
	zero := stablePool("zero", "60", "0")
	src := &fakeYieldSource{
		pools: []entity.YieldPool{
			stablePool("large", "50", "4"), zero, stablePool("small", "49", "4"), stablePool("shrunk", "20", "4"),
			stakingPool("eth", "100", "3", "eth"), stakingPool("eth2", "90", "3", "eth"),
			stakingPool("odd", "80", "3", "odd"), stakingPool("nocoin", "70", "3", ""),
		},
		prices: map[string]decimal.Decimal{"eth": dec("1470.5")},
	}
	st := &fakeYieldStore{followed: []string{"shrunk"}}
	h := yieldHandler(src, st)

	report, err := h.SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, YieldSnapshotReport{Pools: 7, Written: 7, Unpriced: 2}, report)
	assert.Equal(t, []string{"eth", "odd"}, src.asked, "each coin once")

	rows := map[string]entity.YieldSnapshot{}
	for _, r := range st.written {
		rows[r.ID] = r
		assert.Equal(t, "2026-12-22", r.Day.Format(time.DateOnly))
		assert.Equal(t, yieldNow, r.RecordedAt)
	}
	assert.NotContains(t, rows, "small")
	assert.Contains(t, rows, "shrunk", "followed after it fell below the limit")
	assert.Contains(t, rows, "zero", "a rate falling to zero must be on record")
	assert.Equal(t, "1470.5", rows["eth"].CoinPriceUSD.String())
	assert.Equal(t, "1470.5", rows["eth2"].CoinPriceUSD.String())
	assert.Nil(t, rows["odd"].CoinPriceUSD)
	assert.Nil(t, rows["large"].CoinPriceUSD)

	getYields(t, h, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, 1, src.calls, "the job's read serves the next callers")
}

func TestSnapshotYields_Failures(t *testing.T) {
	src := &fakeYieldSource{pools: []entity.YieldPool{stakingPool("eth", "100", "3", "eth")}, priceErr: errors.New("no prices")}
	st := &fakeYieldStore{}
	report, err := yieldHandler(src, st).SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, YieldSnapshotReport{Pools: 1, Written: 1, Unpriced: 1, PriceError: "no prices"}, report)

	src.err = errors.New("down")
	h := yieldHandler(src, st)
	h.yields.cache.put(yieldSourceName, cachedRead[entity.YieldAnswer]{value: entity.YieldAnswer{Pools: src.pools}, readAt: yieldNow})
	st.written = nil
	_, err = h.SnapshotYields(t.Context())
	assert.ErrorContains(t, err, "down")
	assert.Empty(t, st.written, "a cached answer is not today's record")
}

// TestSnapshotYields_Loans: a market is recorded with what it took in and lent
// out, any other pool without, and a list that cannot be read costs no rows.
func TestSnapshotYields_Loans(t *testing.T) {
	src := &fakeYieldSource{
		pools: []entity.YieldPool{stablePool("market", "100", "4"), stablePool("vault", "90", "4")},
		loans: map[string]entity.PoolLoans{"market": {Deposits: dec("300000000"), Loans: dec("200000000")}, "other": {Deposits: dec("1")}},
	}
	st := &fakeYieldStore{}
	report, err := yieldHandler(src, st).SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, YieldSnapshotReport{Pools: 2, Written: 2, Lending: 1}, report)
	assert.Equal(t, "300000000", st.written[0].DepositsUSD.String())
	assert.Equal(t, "200000000", st.written[0].LoansUSD.String())
	assert.Nil(t, st.written[1].DepositsUSD)

	src.loans, src.loansErr, st.written = nil, errors.New("status 503"), nil
	report, err = yieldHandler(src, st).SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, YieldSnapshotReport{Pools: 2, Written: 2, LoansError: "status 503"}, report)
	assert.Nil(t, st.written[0].DepositsUSD)
}

// TestSwitches_OffMeansNoRequest: a source that is off is not asked at all, by
// the job or by a person, and the answer says so.
func TestSwitches_OffMeansNoRequest(t *testing.T) {
	src := &fakeYieldSource{pools: []entity.YieldPool{stablePool("p", "100", "4")}}
	with := func(change func(*YieldConfig)) *Handler {
		cfg := testYieldConfig
		change(&cfg)
		return NewHandler(nil, slog.New(slog.DiscardHandler)).WithYields(src, &fakeYieldStore{}, cfg).WithMacroSource(allSeries)
	}

	_, err := with(func(c *YieldConfig) { c.DepositsOff = true }).SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, src.calls)
	assert.Zero(t, src.loanCalls)

	off := with(func(c *YieldConfig) { c.PoolsOff = true })
	_, err = off.SnapshotYields(t.Context())
	require.ErrorContains(t, err, "turned off")
	resp := getYields(t, off, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, 1, src.calls)
	assert.Zero(t, src.loanCalls)
	assert.False(t, sourceOf(t, resp, "defillama").Available)
	assert.Contains(t, sourceOf(t, resp, "defillama").GetUnavailableReason(), "turned off")
	assert.True(t, sourceOf(t, resp, "defillama").TurnedOff)
	assert.True(t, sourceOf(t, resp, "fred").Available, "the other sources go on")
}

// TestGetYieldRates_ReadsNoLoans: they are for the daily job alone.
func TestGetYieldRates_ReadsNoLoans(t *testing.T) {
	src := &fakeYieldSource{pools: []entity.YieldPool{stablePool("p", "100", "4")}}
	h := yieldHandler(src, &fakeYieldStore{})
	for range 5 {
		getYields(t, h, &apiv1.GetYieldRatesRequest{})
	}
	assert.Equal(t, 1, src.calls)
	assert.Zero(t, src.loanCalls)
}

func TestYieldConfigValidate(t *testing.T) {
	require.NoError(t, testYieldConfig.Validate())
	off := testYieldConfig
	off.AlertRatePoints, off.AlertOutflow1d, off.AlertOutflow7d = decimal.Zero, decimal.Zero, decimal.Zero
	require.NoError(t, off.Validate(), "zero turns a rule off")
	for name, breakIt := range map[string]func(*YieldConfig){
		"zero size":     func(c *YieldConfig) { c.MinSizeUSD = decimal.Zero },
		"zero multiple": func(c *YieldConfig) { c.HighRateMultiple = decimal.Zero },
		"whole share":   func(c *YieldConfig) { c.RewardShare = dec("1") },
		"minus share":   func(c *YieldConfig) { c.RewardShare = dec("-0.1") },
		"zero premium":  func(c *YieldConfig) { c.HighPremium = decimal.Zero },
		"minus points":  func(c *YieldConfig) { c.AlertRatePoints = dec("-1.5") },
		"minus day":     func(c *YieldConfig) { c.AlertOutflow1d = dec("-10") },
		"over a whole":  func(c *YieldConfig) { c.AlertOutflow7d = dec("101") },
	} {
		c := testYieldConfig
		breakIt(&c)
		assert.Error(t, c.Validate(), name)
	}
}
