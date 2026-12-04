package marketdata

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

const (
	coverUSD        = "00000000-0000-0000-0000-0000000000d0"
	coverUSDT       = "00000000-0000-0000-0000-0000000000d7"
	coverDeep       = "00000000-0000-0000-0000-00000000000a"
	coverThin       = "00000000-0000-0000-0000-00000000000b"
	coverUSDTDeep   = "00000000-0000-0000-0000-00000000000c"
	coverNoRate     = "00000000-0000-0000-0000-00000000000e"
	coverNoRateBase = "00000000-0000-0000-0000-0000000000ee"

	coverBudget = 60
)

// quoteWithVolume is a traded quote with turnover in its own base, at 0 decimals.
func quoteWithVolume(assetID, baseID string, volume int64) *entity.StoredPrice {
	return &entity.StoredPrice{
		AssetID: assetID, SourceID: "binance", BaseAssetID: baseID,
		Last:       decimal.NewFromInt(1),
		Volume:     decimal.NewNullDecimal(decimal.NewFromInt(volume)),
		Provenance: entity.PriceProvenanceTraded,
		Timestamp:  time.Now(),
	}
}

func coverStore(t *testing.T) *mockStore {
	t.Helper()
	s := &mockStore{}
	// The display currency resolves by identity (forex USD); registered before
	// expectBaseAsset so this id, the one the quotes are priced in, wins.
	s.On("GetOrCreateAssetBySymbol", mock.Anything, "USD", "USD", entity.AssetTypeForex).
		Return(&entity.Asset{ID: coverUSD, Symbol: "USD", Market: "forex", Type: entity.AssetTypeForex}, nil)
	expectBaseAsset(s)
	expectExternalRefs(s)
	s.On("FreshTradedQuotes", mock.Anything, "fake", mock.Anything).Return([]*entity.StoredPrice{
		quoteWithVolume(coverDeep, coverUSD, 5_000_000),
		quoteWithVolume(coverThin, coverUSD, 40_000),
		quoteWithVolume(coverUSDTDeep, coverUSDT, 5_000_000),
		quoteWithVolume(coverNoRate, coverNoRateBase, 5_000_000),
	}, nil)
	// USDT converts to USD; the other base has no rate and so proves nothing.
	s.On("GetLatestPrice", mock.Anything, coverUSDT, coverUSD, "").Return(&entity.StoredPrice{
		AssetID: coverUSDT, BaseAssetID: coverUSD, Last: decimal.NewFromInt(1),
	}, nil)
	s.On("GetLatestPrice", mock.Anything, mock.Anything, mock.Anything, "").Return(nil, store.ErrNotFound).Maybe()
	return s
}

// TestFetchExternalPrices_MeteredSourceYieldsToDeepTradedQuotes: a plan-metered
// source skips assets another source quotes from a real market, counts them,
// and still asks once a day.
func TestFetchExternalPrices_MeteredSourceYieldsToDeepTradedQuotes(t *testing.T) {
	paid := testAsset("paid-1")
	s := coverStore(t)

	var opts StalePricingOpts
	s.On("ListStalePricingTargets", mock.Anything, mock.MatchedBy(func(o StalePricingOpts) bool {
		return o.Limit == coverBudget
	})).Run(func(args mock.Arguments) { opts = args.Get(1).(StalePricingOpts) }).
		Return([]*entity.Asset{paid}, nil)
	// Reported as the store counts it, not as len(Covered).
	s.On("CountCoveredTargets", mock.Anything, mock.Anything).Return(5, nil)
	s.On("CreatePrices", mock.Anything, mock.Anything).Return(1, 0, nil)
	s.On("RecordPriceAttempts", mock.Anything, mock.Anything).Return(nil)

	p := &fakePriceProvider{budget: coverBudget, hasBudget: true, prices: map[string]bool{"paid-1": true}}
	h := newHandler(s).WithProvider("fake", p).WithRefreshWindow(time.Hour)

	resp, err := h.FetchExternalPrices(syncContext(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{coverDeep, coverUSDTDeep}, opts.Covered,
		"thin and unconvertible quotes do not cover")
	assert.WithinDuration(t, time.Now().Add(dueSlack-coverRecheck), opts.CoveredRecheckBefore, time.Second)
	assert.Equal(t, map[string]int32{"fake": 5}, resp.Msg.CoveredAssets)
}

// TestFetchExternalPrices_AllCoveredIsAnIdleReason: a source whose whole due
// set is covered says so instead of reading as "nothing due".
func TestFetchExternalPrices_AllCoveredIsAnIdleReason(t *testing.T) {
	s := coverStore(t)
	s.On("ListStalePricingTargets", mock.Anything, mock.Anything).Return([]*entity.Asset{}, nil)
	s.On("CountCoveredTargets", mock.Anything, mock.Anything).Return(3, nil)

	p := &fakePriceProvider{budget: coverBudget, hasBudget: true}
	h := newHandler(s).WithProvider("fake", p).WithRefreshWindow(time.Hour)

	resp, err := h.FetchExternalPrices(syncContext(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "covered", resp.Msg.IdleSources["fake"])
	assert.Equal(t, int32(3), resp.Msg.CoveredAssets["fake"])
}

// TestFetchExternalPrices_UnmeteredSourceDoesNotYield: without a plan budget
// nothing is scarce, so nothing is looked up or skipped.
func TestFetchExternalPrices_UnmeteredSourceDoesNotYield(t *testing.T) {
	s := &mockStore{}
	expectBaseAsset(s)
	expectExternalRefs(s)
	s.On("ListStalePricingTargets", mock.Anything, mock.MatchedBy(func(o StalePricingOpts) bool {
		return len(o.Covered) == 0
	})).Return([]*entity.Asset{}, nil)
	s.On("SweepSchedule", mock.Anything, mock.Anything).Return([]*entity.SourceSchedule{}, nil).Maybe()

	h := newHandler(s).WithProvider("fake", &fakePriceProvider{}).WithRefreshWindow(time.Hour)
	_, err := h.FetchExternalPrices(syncContext(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(t, err)
	s.AssertNotCalled(t, "FreshTradedQuotes", mock.Anything, mock.Anything, mock.Anything)
}

// orderedProvider records when the sweep reached it.
type orderedProvider struct {
	*fakePriceProvider
	name string
	log  *[]string
}

func (p *orderedProvider) FetchPrices(ctx context.Context, assets []*entity.Asset) ([]entity.StoredPrice, error) {
	*p.log = append(*p.log, p.name)
	return p.fakePriceProvider.FetchPrices(ctx, assets)
}

// TestFetchExternalPrices_SweepOrderIsFixed: unmetered sources run before
// plan-metered ones, each group by name, so a metered source always judges
// coverage after this run's free quotes have landed. Repeated because map
// order differs between runs.
func TestFetchExternalPrices_SweepOrderIsFixed(t *testing.T) {
	for range 20 {
		s := &mockStore{}
		expectBaseAsset(s)
		expectExternalRefs(s)
		s.On("ListStalePricingTargets", mock.Anything, mock.Anything).Return([]*entity.Asset{testAsset("a-1")}, nil)
		s.On("FreshTradedQuotes", mock.Anything, mock.Anything, mock.Anything).Return([]*entity.StoredPrice{}, nil).Maybe()
		s.On("CountCoveredTargets", mock.Anything, mock.Anything).Return(0, nil).Maybe()
		s.On("CreatePrices", mock.Anything, mock.Anything).Return(1, 0, nil).Maybe()
		s.On("RecordPriceAttempts", mock.Anything, mock.Anything).Return(nil).Maybe()

		var got []string
		h := newHandler(s).WithRefreshWindow(time.Hour)
		for _, p := range []struct {
			name    string
			metered bool
		}{{"a-metered", true}, {"z-free", false}, {"c-metered", true}, {"b-free", false}} {
			fake := &fakePriceProvider{budget: coverBudget, hasBudget: p.metered}
			h = h.WithProvider(p.name, &orderedProvider{fakePriceProvider: fake, name: p.name, log: &got})
		}

		_, err := h.FetchExternalPrices(syncContext(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
		require.NoError(t, err)
		require.Equal(t, []string{"b-free", "z-free", "a-metered", "c-metered"}, got)
	}
}

// tradedProvider quotes every asset it is asked about from a deep market.
type tradedProvider struct{ fakePriceProvider }

func (p *tradedProvider) FetchPrices(_ context.Context, assets []*entity.Asset) ([]entity.StoredPrice, error) {
	out := make([]entity.StoredPrice, 0, len(assets))
	for _, a := range assets {
		out = append(out, entity.StoredPrice{
			AssetID: a.ID, SourceID: "free", Last: decimal.NewFromInt(1),
			Volume:     decimal.NewNullDecimal(decimal.NewFromInt(5_000_000)),
			Provenance: entity.PriceProvenanceTraded, Timestamp: time.Now(),
		})
	}
	return out, nil
}

// TestFetchExternalPrices_MeteredSourceSeesThisRunsQuotes: prices are stored
// after every source has run, so a metered source must take the quotes an
// earlier source fetched in this run into account, not only stored ones.
func TestFetchExternalPrices_MeteredSourceSeesThisRunsQuotes(t *testing.T) {
	s := &mockStore{}
	s.On("GetOrCreateAssetBySymbol", mock.Anything, "USD", "USD", entity.AssetTypeForex).
		Return(&entity.Asset{ID: coverUSD, Symbol: "USD", Market: "forex", Type: entity.AssetTypeForex}, nil)
	expectExternalRefs(s)
	s.On("FreshTradedQuotes", mock.Anything, "paid", mock.Anything).Return([]*entity.StoredPrice{}, nil)
	var meteredOpts StalePricingOpts
	s.On("ListStalePricingTargets", mock.Anything, mock.MatchedBy(func(o StalePricingOpts) bool {
		return o.SourceID == "paid"
	})).Run(func(args mock.Arguments) { meteredOpts = args.Get(1).(StalePricingOpts) }).
		Return([]*entity.Asset{}, nil)
	s.On("ListStalePricingTargets", mock.Anything, mock.Anything).Return([]*entity.Asset{testAsset(coverDeep)}, nil)
	s.On("CountCoveredTargets", mock.Anything, mock.Anything).Return(1, nil).Maybe()
	s.On("SweepSchedule", mock.Anything, mock.Anything).Return([]*entity.SourceSchedule{}, nil).Maybe()
	s.On("CreatePrices", mock.Anything, mock.Anything).Return(1, 0, nil)
	s.On("RecordPriceAttempts", mock.Anything, mock.Anything).Return(nil)

	h := newHandler(s).WithRefreshWindow(time.Hour).
		WithProvider("free", &tradedProvider{}).
		WithProvider("paid", &fakePriceProvider{budget: coverBudget, hasBudget: true})

	_, err := h.FetchExternalPrices(syncContext(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(t, err)
	assert.Equal(t, []string{coverDeep}, meteredOpts.Covered)
}

// TestWithRunQuotes: a run price replaces the stored quote of its (asset,
// source); only traded prices with a volume and stamped within the window
// cover; the asking source's own prices never do.
func TestWithRunQuotes(t *testing.T) {
	now := time.Now()
	since := now.Add(-coverFreshness)
	vol := decimal.NewNullDecimal(decimal.NewFromInt(1))
	storedA := &entity.StoredPrice{AssetID: "a", SourceID: "binance", Provenance: entity.PriceProvenanceTraded, Volume: vol, Timestamp: now}
	storedB := &entity.StoredPrice{AssetID: "b", SourceID: "binance", Provenance: entity.PriceProvenanceTraded, Volume: vol, Timestamp: now}
	untradedA := &entity.StoredPrice{AssetID: "a", SourceID: "binance", Timestamp: now}
	tradedC := &entity.StoredPrice{AssetID: "c", SourceID: "moex", Provenance: entity.PriceProvenanceTraded, Volume: vol, Timestamp: now}
	noVolumeD := &entity.StoredPrice{AssetID: "d", SourceID: "moex", Provenance: entity.PriceProvenanceTraded, Timestamp: now}
	own := &entity.StoredPrice{AssetID: "e", SourceID: "coingecko", Provenance: entity.PriceProvenanceTraded, Volume: vol, Timestamp: now}
	// A traded print with a volume, but older than the window: the store would
	// not return this row, so the run must not count it either.
	staleF := &entity.StoredPrice{AssetID: "f", SourceID: "moex", Provenance: entity.PriceProvenanceTraded, Volume: vol, Timestamp: since.Add(-time.Second)}
	edgeG := &entity.StoredPrice{AssetID: "g", SourceID: "moex", Provenance: entity.PriceProvenanceTraded, Volume: vol, Timestamp: since}

	got := withRunQuotes([]*entity.StoredPrice{storedA, storedB}, map[string][]*entity.StoredPrice{
		"binance":   {untradedA},
		"moex":      {tradedC, noVolumeD, staleF, edgeG},
		"coingecko": {own},
	}, "coingecko", since)
	assert.ElementsMatch(t, []*entity.StoredPrice{storedB, tradedC, edgeG}, got)
}
