package analytics

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// --- Fakes ---

type fakeStore struct {
	portfolios map[string]*entity.Portfolio
	accounts   map[string]*entity.Account
	holdings   []*entity.Holding
}

func (f *fakeStore) GetPortfolio(_ context.Context, id string) (*entity.Portfolio, error) {
	if p, ok := f.portfolios[id]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("portfolio %s: %w", id, store.ErrNotFound)
}

func (f *fakeStore) GetAccount(_ context.Context, id string) (*entity.Account, error) {
	if a, ok := f.accounts[id]; ok {
		return a, nil
	}
	return nil, fmt.Errorf("account %s: %w", id, store.ErrNotFound)
}

func (f *fakeStore) ListHoldings(_ context.Context, opts portfolio.ListHoldingsOpts) ([]*entity.Holding, string, error) {
	var out []*entity.Holding
	for _, h := range f.holdings {
		if opts.PortfolioID != "" && h.PortfolioID != opts.PortfolioID {
			continue
		}
		if opts.UserID != "" && !f.ownedBy(h, opts.UserID) {
			continue
		}
		if opts.HideExcluded && h.Excluded() {
			continue
		}
		if opts.OmitUncounted && f.outOfTotals(h) { // nothing is marked here
			continue
		}
		if opts.In != nil && !f.in(h, *opts.In) {
			continue
		}
		out = append(out, h)
	}
	// Pages like the real store: the token is the offset of the next row.
	start := 0
	if opts.PageToken != "" {
		var err error
		if start, err = strconv.Atoi(opts.PageToken); err != nil {
			return nil, "", fmt.Errorf("page token %q: %w", opts.PageToken, err)
		}
	}
	out = out[min(start, len(out)):]
	if opts.PageSize > 0 && len(out) > opts.PageSize {
		return out[:opts.PageSize], strconv.Itoa(start + opts.PageSize), nil
	}
	return out, "", nil
}

// client serves the fake through the real portfolio RPCs, so analytics is
// tested against the same scoping and proto mapping it gets in production.
func (f *fakeStore) client() PortfolioClient {
	return portfolio.NewHandler(agreementStore{inner: f}, testLogger())
}

// pricedClient is client with market data: a map of somebody else's portfolio asks
// the portfolio service which markets are too thin.
func (f *fakeStore) pricedClient(md *fakeMD) PortfolioClient {
	return portfolio.NewHandler(agreementStore{inner: f}, testLogger()).WithMarketDataClient(agreementMD{inner: md})
}

// ownedBy mirrors the real store's user scoping: by the owning portfolio,
// falling back to the account owner for holdings outside any portfolio.
func (f *fakeStore) ownedBy(h *entity.Holding, userID string) bool {
	if h.PortfolioID != "" {
		p, ok := f.portfolios[h.PortfolioID]
		return ok && p.UserID == userID
	}
	a, ok := f.accounts[h.AccountID]
	return ok && a.UserID == userID
}

// in mirrors the real store's set filter.
func (f *fakeStore) in(h *entity.Holding, set portfolio.AccountSet) bool {
	pid := h.PortfolioID
	if a, ok := f.accounts[h.AccountID]; ok {
		pid = cmp.Or(pid, a.PortfolioID)
	}
	if pid == "" {
		return f.ownedBy(h, set.WithoutPortfolioOf)
	}
	return slices.Contains(set.PortfolioIDs, pid)
}

func (f *fakeStore) ListPortfolios(_ context.Context, opts portfolio.ListPortfoliosOpts) ([]*entity.Portfolio, string, error) {
	var out []*entity.Portfolio
	for id, p := range f.portfolios {
		if p.UserID == opts.UserID {
			own := *p
			own.ID = id
			out = append(out, &own)
		}
	}
	return out, "", nil // nobody shares anything here
}

func (f *fakeStore) UncountedPortfolios(_ context.Context, userID string) (out []string, err error) {
	for id, p := range f.portfolios {
		if p.UserID == userID && p.ExcludedFromTotals { // nothing is marked here
			out = append(out, id)
		}
	}
	return out, nil
}

// outOfTotals mirrors the real store's totals filter: the holding's own
// portfolio, else the one it inherits from its account.
func (f *fakeStore) outOfTotals(h *entity.Holding) bool {
	pid := h.PortfolioID
	if pid == "" {
		if a, ok := f.accounts[h.AccountID]; ok {
			pid = a.PortfolioID
		}
	}
	p, ok := f.portfolios[pid]
	return ok && p.ExcludedFromTotals
}

// fakeMD serves assets and prices from maps keyed by "assetID|baseAssetID";
// latest prices with empty base ("assetID|") answer any-base lookups.
type fakeMD struct {
	undated bool // leave prices without a time as they are
	assets  map[string]*apiv1.Asset
	latest  map[string]*apiv1.Price
	hist    map[string]*apiv1.Price
	// pricing is the attempt log keyed by asset id. Empty means no asset has an
	// attempt record, which leaves every unpriced reason at NO_QUOTE — the state
	// every test written before the attempt log was read expects.
	pricing map[string]*apiv1.AssetPricingStatus
}

func (f *fakeMD) GetAsset(_ context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	if a, ok := f.assets[req.Msg.Id]; ok {
		return connect.NewResponse(a), nil
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("asset %s not found", req.Msg.Id))
}

func (f *fakeMD) GetLatestPrice(_ context.Context, req *connect.Request[apiv1.GetLatestPriceRequest]) (*connect.Response[apiv1.Price], error) {
	if p, ok := f.latest[req.Msg.AssetId+"|"+req.Msg.BaseAssetId]; ok {
		return connect.NewResponse(p), nil
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no price"))
}

func (f *fakeMD) GetPricingStatus(_ context.Context, req *connect.Request[apiv1.GetPricingStatusRequest]) (*connect.Response[apiv1.GetPricingStatusResponse], error) {
	resp := &apiv1.GetPricingStatusResponse{}
	for _, id := range req.Msg.GetAssetIds() {
		if st, ok := f.pricing[id]; ok {
			resp.Statuses = append(resp.Statuses, st)
		}
	}
	return connect.NewResponse(resp), nil
}

func (f *fakeMD) ListPriceHistory(_ context.Context, req *connect.Request[apiv1.ListPriceHistoryRequest]) (*connect.Response[apiv1.ListPriceHistoryResponse], error) {
	resp := &apiv1.ListPriceHistoryResponse{}
	if p, ok := f.hist[req.Msg.AssetId+"|"+req.Msg.BaseAssetId]; ok {
		resp.Prices = []*apiv1.Price{p}
	}
	return connect.NewResponse(resp), nil
}

// ListAssets answers the id-filtered read the heatmap labels assets with; an
// id the fake does not know is absent, as in the catalogue.
func (f *fakeMD) ListAssets(_ context.Context, req *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	resp := &apiv1.ListAssetsResponse{}
	for _, id := range req.Msg.GetIds() {
		if a, ok := f.assets[id]; ok {
			if len(req.Msg.GetRefSources()) == 0 && len(a.ExternalRefs) > 0 {
				// Refs come only to a caller that names their namespaces.
				a = proto.Clone(a).(*apiv1.Asset)
				a.ExternalRefs = nil
			}
			resp.Assets = append(resp.Assets, a)
		}
	}
	return connect.NewResponse(resp), nil
}

// fakeNow dates the latest prices a fixture left undated.
var fakeNow = timestamppb.Now()

// GetPrices answers each lookup from the same maps the single-pair reads use,
// so every fixture prices the same whichever way it is read. A stored price
// always has a time, so an undated one gets it here: a latest price now, a
// window's first price at the start of the window.
func (f *fakeMD) GetPrices(ctx context.Context, req *connect.Request[apiv1.GetPricesRequest]) (*connect.Response[apiv1.GetPricesResponse], error) {
	resp := &apiv1.GetPricesResponse{}
	for _, l := range req.Msg.GetLookups() {
		r := &apiv1.PriceLookupResult{Lookup: l}
		if l.From != nil {
			r.Price = f.dated(f.hist[l.AssetId+"|"+l.BaseAssetId], l.From)
		} else {
			r.Price = f.dated(f.latest[l.AssetId+"|"+l.BaseAssetId], fakeNow)
		}
		resp.Results = append(resp.Results, r)
	}
	return connect.NewResponse(resp), nil
}

func (f *fakeMD) dated(p *apiv1.Price, at *timestamppb.Timestamp) *apiv1.Price {
	if p == nil || p.Timestamp != nil || f.undated {
		return p
	}
	p = proto.CloneOf(p)
	p.Timestamp = at
	return p
}

// --- Helpers ---

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func userCtx(userID string) context.Context {
	return middleware.ContextWithUser(context.Background(), &entity.User{ID: userID})
}

func price(asset, base, last string, decimals uint32) *apiv1.Price {
	return &apiv1.Price{
		AssetId: asset, BaseAssetId: base,
		Last: last, Decimals: decimals,
	}
}

func strPtr(s string) *string { return &s }

func dec(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		panic(err)
	}
	return d
}

// fixture: user u1 owns portfolio p1 with 2 ETH on account a1 and 0.5 BTC on a2.
// ETH: 2000 USD now, 1900 USD at window start (+5.26%).
// BTC: 40000 USD now, 42000 USD at window start (-4.76%).
func fixture() (*fakeStore, *fakeMD) {
	st := &fakeStore{
		portfolios: map[string]*entity.Portfolio{
			"p1": {ID: "p1", UserID: "u1", Name: "main"},
		},
		accounts: map[string]*entity.Account{
			"a1": {ID: "a1", UserID: "u1", Name: "wallet-1"},
			"a2": {ID: "a2", UserID: "u1", Name: "exchange-1"},
		},
		holdings: []*entity.Holding{
			{ID: "h1", AssetID: "eth", AccountID: "a1", PortfolioID: "p1", Amount: dec("2000000000000000000"), Decimals: 18},
			{ID: "h2", AssetID: "btc", AccountID: "a2", PortfolioID: "p1", Amount: dec("50000000"), Decimals: 8},
		},
	}
	md := &fakeMD{
		assets: map[string]*apiv1.Asset{
			"eth": {Id: "eth", Name: "Ethereum", Symbol: strPtr("ETH")},
			"btc": {Id: "btc", Name: "Bitcoin", Symbol: strPtr("BTC")},
			// The display currency is a catalogue row like any other: the
			// heatmap resolves it once before pricing anything.
			"USD": {Id: "USD", Name: "US Dollar", Symbol: strPtr("USD")},
			"RUB": {Id: "RUB", Name: "Russian Rouble", Symbol: strPtr("RUB")},
		},
		latest: map[string]*apiv1.Price{
			"eth|USD": price("eth", "USD", "200000", 2),
			"btc|USD": price("btc", "USD", "4000000", 2),
		},
		hist: map[string]*apiv1.Price{
			"eth|USD": price("eth", "USD", "190000", 2),
			"btc|USD": price("btc", "USD", "4200000", 2),
		},
	}
	return st, md
}

func heatmapRequest(mut ...func(*apiv1.GetHeatmapRequest)) *connect.Request[apiv1.GetHeatmapRequest] {
	msg := &apiv1.GetHeatmapRequest{
		Scope:   apiv1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO,
		ScopeId: "p1",
	}
	for _, m := range mut {
		m(msg)
	}
	return connect.NewRequest(msg)
}

// --- Tests ---

func TestGetHeatmap_FlatPortfolio(t *testing.T) {
	st, md := fixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	require.Len(t, resp.Msg.Nodes, 2)
	assert.Equal(t, "USD", resp.Msg.QuoteAssetId)

	// Sorted by size desc: BTC (0.5 * 40000 = 20000) before ETH (2 * 2000 = 4000).
	btcNode, ethNode := resp.Msg.Nodes[0], resp.Msg.Nodes[1]

	assert.Equal(t, "btc", btcNode.Id)
	assert.Equal(t, "BTC", btcNode.Label)
	assert.Equal(t, "btc", btcNode.AssetId)
	assert.Empty(t, btcNode.ParentId)
	assert.InDelta(t, 20000, btcNode.Size, 1e-9)
	assert.InDelta(t, -4.7619, btcNode.GetColorValue(), 1e-3)
	require.NotNil(t, btcNode.Price)
	assert.InDelta(t, 40000, *btcNode.Price, 1e-9)

	assert.Equal(t, "eth", ethNode.Id)
	assert.Equal(t, "ETH", ethNode.Label)
	assert.InDelta(t, 4000, ethNode.Size, 1e-9)
	assert.InDelta(t, 5.2631, ethNode.GetColorValue(), 1e-3)
}

func TestGetHeatmap_GroupByAccount(t *testing.T) {
	st, md := fixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
		m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
	}))
	require.NoError(t, err)

	// 2 group nodes + 2 leaves, groups first sorted by size desc.
	require.Len(t, resp.Msg.Nodes, 4)

	g1, g2 := resp.Msg.Nodes[0], resp.Msg.Nodes[1]
	assert.Equal(t, "a2", g1.Id)
	assert.Equal(t, "exchange-1", g1.Label)
	assert.Empty(t, g1.ParentId)
	assert.InDelta(t, 20000, g1.Size, 1e-9)
	assert.InDelta(t, -4.7619, g1.GetColorValue(), 1e-3) // single child → its color
	assert.Equal(t, "a1", g2.Id)
	assert.Equal(t, "wallet-1", g2.Label)

	leaf1, leaf2 := resp.Msg.Nodes[2], resp.Msg.Nodes[3]
	assert.Equal(t, "a2:btc", leaf1.Id)
	assert.Equal(t, "a2", leaf1.ParentId)
	assert.Equal(t, "a1:eth", leaf2.Id)
	assert.Equal(t, "a1", leaf2.ParentId)
}

func TestGetHeatmap_CrossPricedAsset(t *testing.T) {
	st, md := fixture()
	// wbtc has no USD price: latest in BTC base only, converted via BTC/USD.
	st.holdings = append(st.holdings, &entity.Holding{
		ID: "h3", AssetID: "wbtc", AccountID: "a1", PortfolioID: "p1",
		Amount: dec("100000000"), Decimals: 8, // 1 WBTC
	})
	md.assets["wbtc"] = &apiv1.Asset{Id: "wbtc", Name: "Wrapped BTC", Symbol: strPtr("WBTC")}
	md.latest["wbtc|"] = price("wbtc", "btc", "99000000", 8)   // 0.99 BTC now
	md.hist["wbtc|btc"] = price("wbtc", "btc", "100000000", 8) // 1.00 BTC at window start

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)
	require.Len(t, resp.Msg.Nodes, 3)

	// 0.99 BTC * 40000 USD = 39600 USD → largest tile.
	wbtc := resp.Msg.Nodes[0]
	assert.Equal(t, "wbtc", wbtc.Id)
	assert.InDelta(t, 39600, wbtc.Size, 1e-9)
	assert.InDelta(t, -1.0, wbtc.GetColorValue(), 1e-3) // change in BTC terms
}

func TestGetHeatmap_SkipsUnpricedAndExcluded(t *testing.T) {
	st, md := fixture()
	st.holdings = append(st.holdings,
		&entity.Holding{ID: "h3", AssetID: "mystery", AccountID: "a1", PortfolioID: "p1", Amount: dec("100"), Decimals: 0},
		entitytest.Holding(entity.Holding{ID: "h4", AssetID: "eth", AccountID: "a1", PortfolioID: "p1", Amount: dec("1000000000000000000"), Decimals: 18}, entitytest.HoldingState{Excluded: true}),
	)

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)
	require.Len(t, resp.Msg.Nodes, 2) // mystery skipped, excluded ETH not counted

	assert.InDelta(t, 4000, resp.Msg.Nodes[1].Size, 1e-9) // still 2 ETH, not 3

	// Skipped is not the same as absent: the map has to say what it did not draw.
	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	assert.Equal(t, uint32(2), cov.PricedCount)
	assert.Equal(t, uint32(1), cov.UnpricedCount, "the excluded holding is quarantined, not unpriced")
	require.Len(t, cov.Unpriced, 1)
	assert.Equal(t, "h3", cov.Unpriced[0].HoldingId)
	assert.Equal(t, "mystery", cov.Unpriced[0].AssetId)
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_NO_QUOTE, cov.Unpriced[0].Reason)
	assert.False(t, cov.UnpricedTruncated)
}

// TestGetHeatmap_CoverageCapsTheList: the count stays exact while the list is a
// bounded sample — a poisoned wallet can hold hundreds of unpriceable tokens, and
// the response is read by a browser.
func TestGetHeatmap_CoverageCapsTheList(t *testing.T) {
	st, md := fixture()
	for i := range maxUnpricedDisclosed + 7 {
		st.holdings = append(st.holdings, &entity.Holding{
			ID:      fmt.Sprintf("h-junk-%d", i),
			AssetID: fmt.Sprintf("junk-%d", i),
			// No price and no asset row: the label degrades to the id.
			AccountID: "a1", PortfolioID: "p1", Amount: dec("1"), Decimals: 0,
		})
	}

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	assert.Equal(t, uint32(maxUnpricedDisclosed+7), cov.UnpricedCount, "the count is never a sample")
	assert.Len(t, cov.Unpriced, maxUnpricedDisclosed)
	assert.True(t, cov.UnpricedTruncated)
}

// TestGetHeatmap_FullCoverageReportsNothingMissing: a map that drew everything
// says so with counts, not with silence.
func TestGetHeatmap_FullCoverageReportsNothingMissing(t *testing.T) {
	st, md := fixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	assert.Equal(t, uint32(2), cov.PricedCount)
	assert.Zero(t, cov.UnpricedCount)
	assert.Empty(t, cov.Unpriced)
	assert.False(t, cov.UnpricedTruncated)
}

// TestGetHeatmap_AmountAgeIgnoresUnsweptRows: the map dates its quantities by the
// same rule as the total, and for the same reason — a hand-entered amount has no
// sweep behind it, so its age says nothing about whether the map is being kept
// current, and letting it set the date freezes the date.
func TestGetHeatmap_AmountAgeIgnoresUnsweptRows(t *testing.T) {
	ancient := time.Date(2025, 8, 1, 12, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 8, 4, 6, 15, 0, 0, time.UTC)

	st, md := fixture()
	st.holdings[0].UpdatedAt = recent
	require.NoError(t, st.holdings[0].StampSource(entity.SourceSync))
	st.holdings[1].UpdatedAt = ancient
	require.NoError(t, st.holdings[1].StampSource(entity.SourceManual))

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	assert.Equal(t, uint32(2), cov.PricedCount, "both tiles are drawn; only the dating changes")
	require.NotNil(t, cov.GetAmountsAsOf())
	assert.Equal(t, recent, cov.GetAmountsAsOf().AsTime())
}

// TestGetHeatmap_SkipsThinMarket: a quote with no market behind it does not draw a
// node. MNEP would otherwise render as the second-largest tile on the dev map,
// $4,175 of area over a market that turns over $40k a day.
//
// The coverage block distinguishes it from a position with no quote at all: one
// is a decision about the asset, the other a gap to close upstream.
func TestGetHeatmap_SkipsThinMarket(t *testing.T) {
	st, md := fixture()
	st.holdings = append(st.holdings, &entity.Holding{
		ID: "h3", AssetID: "mnep", AccountID: "a1", PortfolioID: "p1",
		Amount: dec("30000000000000"), Decimals: 8, // 300,000 units
	})
	md.assets["mnep"] = &apiv1.Asset{Id: "mnep", Name: "Minereum Polygon", Symbol: strPtr("MNEP")}
	thin := price("mnep", "USD", "1391886", 8) // $0.01391886
	thin.Volume = strPtr("4065500000000")      // $40,655 of 24h volume
	md.latest["mnep|USD"] = thin

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)
	require.Len(t, resp.Msg.Nodes, 2, "the thin asset draws no tile")
	for _, n := range resp.Msg.Nodes {
		assert.NotEqual(t, "mnep", n.Id)
	}

	require.Len(t, resp.Msg.Coverage.Unpriced, 1)
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET, resp.Msg.Coverage.Unpriced[0].Reason,
		"a quote with no market behind it is not the same absence as no quote")
	assert.Equal(t, "MNEP", resp.Msg.Coverage.Unpriced[0].Symbol, "the label the map already resolved")
}

// TestGetHeatmap_KeepsAssetWithoutReportedVolume: the mirror case. A source that
// reports no volume says nothing about the market, and Aave receipt tokens (real
// money, no market of their own) must keep their tile.
func TestGetHeatmap_KeepsAssetWithoutReportedVolume(t *testing.T) {
	st, md := fixture()
	st.holdings = append(st.holdings, &entity.Holding{
		ID: "h3", AssetID: "ausdc", AccountID: "a1", PortfolioID: "p1",
		Amount: dec("63500000000"), Decimals: 8, // 635 units
	})
	md.assets["ausdc"] = &apiv1.Asset{Id: "ausdc", Name: "Aave USDC", Symbol: strPtr("aUSDC")}
	md.latest["ausdc|USD"] = price("ausdc", "USD", "100000000", 8) // $1.00, no volume field

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)
	require.Len(t, resp.Msg.Nodes, 3)

	var found bool
	for _, n := range resp.Msg.Nodes {
		if n.Id == "ausdc" {
			found = true
			assert.InDelta(t, 635, n.Size, 1e-9)
		}
	}
	assert.True(t, found, "an unreported volume is not a reason to drop the position")
}

func TestGetHeatmap_MissingHistoryMeansNoColor(t *testing.T) {
	st, md := fixture()
	delete(md.hist, "eth|USD")

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)
	assert.Nil(t, resp.Msg.Nodes[1].ColorValue)
}

func TestGetHeatmap_OwnershipEnforced(t *testing.T) {
	st, md := fixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	_, err := h.GetHeatmap(userCtx("intruder"), heatmapRequest())
	require.Error(t, err)
	// EnsureOwner reports NotFound so foreign IDs look like missing ones.
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestGetHeatmap_Validation(t *testing.T) {
	st, md := fixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	ctx := userCtx("u1")

	tests := []struct {
		name string
		mut  func(*apiv1.GetHeatmapRequest)
		code connect.Code
	}{
		{"scope required", func(m *apiv1.GetHeatmapRequest) {
			m.Scope = apiv1.HeatmapScope_HEATMAP_SCOPE_UNSPECIFIED
		}, connect.CodeInvalidArgument},
		{"basket scope not implemented", func(m *apiv1.GetHeatmapRequest) {
			m.Scope = apiv1.HeatmapScope_HEATMAP_SCOPE_BASKET
		}, connect.CodeUnimplemented},
		{"scope_id required", func(m *apiv1.GetHeatmapRequest) {
			m.ScopeId = ""
		}, connect.CodeInvalidArgument},
		{"market cap size metric rejected", func(m *apiv1.GetHeatmapRequest) {
			m.SizeMetric = apiv1.HeatmapSizeMetric_HEATMAP_SIZE_METRIC_MARKET_CAP
		}, connect.CodeInvalidArgument},
		{"pnl color metric not implemented", func(m *apiv1.GetHeatmapRequest) {
			m.ColorMetric = apiv1.HeatmapColorMetric_HEATMAP_COLOR_METRIC_PNL_PCT
		}, connect.CodeUnimplemented},
		{"sector grouping not implemented", func(m *apiv1.GetHeatmapRequest) {
			m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_SECTOR
		}, connect.CodeUnimplemented},
		{"unknown portfolio", func(m *apiv1.GetHeatmapRequest) {
			m.ScopeId = "nope"
		}, connect.CodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := h.GetHeatmap(ctx, heatmapRequest(tt.mut))
			require.Error(t, err)
			assert.Equal(t, tt.code, connect.CodeOf(err))
		})
	}
}

// balanceFixture extends fixture with a second portfolio (extra 1 ETH on a1)
// and a portfolio-less account a3 holding 0.1 BTC (→ "unassigned" group).
func balanceFixture() (*fakeStore, *fakeMD) {
	st, md := fixture()
	st.portfolios["p2"] = &entity.Portfolio{ID: "p2", UserID: "u1", Name: "trading"}
	st.accounts["a3"] = &entity.Account{ID: "a3", UserID: "u1", Name: "cold"}
	st.holdings = append(st.holdings,
		&entity.Holding{ID: "h3", AssetID: "eth", AccountID: "a1", PortfolioID: "p2", Amount: dec("1000000000000000000"), Decimals: 18},
		&entity.Holding{ID: "h4", AssetID: "btc", AccountID: "a3", Amount: dec("10000000"), Decimals: 8},
	)
	return st, md
}

func balanceRequest(mut ...func(*apiv1.GetHeatmapRequest)) *connect.Request[apiv1.GetHeatmapRequest] {
	msg := &apiv1.GetHeatmapRequest{Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE}
	for _, m := range mut {
		m(msg)
	}
	return connect.NewRequest(msg)
}

func TestGetHeatmap_BalanceFlat(t *testing.T) {
	st, md := balanceFixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), balanceRequest())
	require.NoError(t, err)

	// Flat balance aggregates per asset across portfolios and accounts:
	// BTC 0.5 + 0.1 = 0.6 → 24000; ETH 2 + 1 = 3 → 6000.
	require.Len(t, resp.Msg.Nodes, 2)
	assert.Equal(t, "btc", resp.Msg.Nodes[0].Id)
	assert.InDelta(t, 24000, resp.Msg.Nodes[0].Size, 1e-9)
	assert.Equal(t, "eth", resp.Msg.Nodes[1].Id)
	assert.InDelta(t, 6000, resp.Msg.Nodes[1].Size, 1e-9)
}

func TestGetHeatmap_BalanceGroupByPortfolio(t *testing.T) {
	st, md := balanceFixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), balanceRequest(func(m *apiv1.GetHeatmapRequest) {
		m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_PORTFOLIO
	}))
	require.NoError(t, err)

	// Groups sorted by size desc: p1 (20000+4000), unassigned (4000), p2 (2000).
	// 3 groups + 4 leaves.
	require.Len(t, resp.Msg.Nodes, 7)

	g1, g2, g3 := resp.Msg.Nodes[0], resp.Msg.Nodes[1], resp.Msg.Nodes[2]
	assert.Equal(t, "p1", g1.Id)
	assert.Equal(t, "main", g1.Label)
	assert.InDelta(t, 24000, g1.Size, 1e-9)
	assert.Equal(t, "unassigned", g2.Id)
	assert.Equal(t, "Unassigned", g2.Label)
	assert.InDelta(t, 4000, g2.Size, 1e-9)
	assert.Equal(t, "p2", g3.Id)
	assert.Equal(t, "trading", g3.Label)
	assert.InDelta(t, 2000, g3.Size, 1e-9)

	leaf := resp.Msg.Nodes[3]
	assert.Equal(t, "p1:btc", leaf.Id)
	assert.Equal(t, "p1", leaf.ParentId)
}

func TestGetHeatmap_BalanceGroupByAccount(t *testing.T) {
	st, md := balanceFixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), balanceRequest(func(m *apiv1.GetHeatmapRequest) {
		m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
	}))
	require.NoError(t, err)

	// a1 holds 3 ETH total (two portfolios merge within the account leaf).
	require.Len(t, resp.Msg.Nodes, 6)           // 3 groups + 3 leaves
	assert.Equal(t, "a2", resp.Msg.Nodes[0].Id) // 20000
	assert.Equal(t, "a1", resp.Msg.Nodes[1].Id) // 6000
	assert.Equal(t, "a3", resp.Msg.Nodes[2].Id) // 4000
}

func TestGetHeatmap_BalanceScopesToCaller(t *testing.T) {
	st, md := balanceFixture()
	st.portfolios["px"] = &entity.Portfolio{ID: "px", UserID: "other", Name: "foreign"}
	st.holdings = append(st.holdings,
		&entity.Holding{ID: "hx", AssetID: "btc", AccountID: "ax", PortfolioID: "px", Amount: dec("100000000"), Decimals: 8},
	)
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), balanceRequest())
	require.NoError(t, err)

	// Foreign holding (1 BTC = 40000) must not leak into u1's balance.
	assert.InDelta(t, 24000, resp.Msg.Nodes[0].Size, 1e-9)
}

// paperFixture adds to balanceFixture a portfolio flagged out of totals, with
// one holding that names it and one that inherits it from its account.
func paperFixture() (*fakeStore, *fakeMD) {
	st, md := balanceFixture()
	st.portfolios["pp"] = &entity.Portfolio{ID: "pp", UserID: "u1", Name: "paper", ExcludedFromTotals: true}
	st.accounts["ap"] = &entity.Account{ID: "ap", UserID: "u1", Name: "paper venue", PortfolioID: "pp"}
	st.holdings = append(st.holdings,
		&entity.Holding{ID: "hp1", AssetID: "btc", AccountID: "a1", PortfolioID: "pp", Amount: dec("100000000"), Decimals: 8},
		&entity.Holding{ID: "hp2", AssetID: "eth", AccountID: "ap", Amount: dec("5000000000000000000"), Decimals: 18},
	)
	return st, md
}

func TestGetHeatmap_BalanceOmitsPortfoliosExcludedFromTotals(t *testing.T) {
	st, md := paperFixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), balanceRequest())
	require.NoError(t, err)

	// The paper 1 BTC and 5 ETH stay off the map: same totals as balanceFixture.
	require.Len(t, resp.Msg.Nodes, 2)
	assert.Equal(t, "btc", resp.Msg.Nodes[0].Id)
	assert.InDelta(t, 24000, resp.Msg.Nodes[0].Size, 1e-9)
	assert.Equal(t, "eth", resp.Msg.Nodes[1].Id)
	assert.InDelta(t, 6000, resp.Msg.Nodes[1].Size, 1e-9)
	assert.Equal(t, uint32(4), resp.Msg.Coverage.PricedCount, "omitted holdings are not counted as covered either")

	grouped, err := h.GetHeatmap(userCtx("u1"), balanceRequest(func(m *apiv1.GetHeatmapRequest) {
		m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_PORTFOLIO
	}))
	require.NoError(t, err)
	for _, n := range grouped.Msg.Nodes {
		assert.NotEqual(t, "pp", n.Id)
		assert.NotEqual(t, "pp", n.ParentId)
	}
}

func TestGetHeatmap_PortfolioScopeValuesAnExcludedPortfolioInFull(t *testing.T) {
	st, md := paperFixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
		m.ScopeId = "pp"
	}))
	require.NoError(t, err)

	// Only hp1 names pp directly; the fake scopes by the holding's own
	// portfolio, so the map is 1 BTC = 40000.
	require.Len(t, resp.Msg.Nodes, 1)
	assert.Equal(t, "btc", resp.Msg.Nodes[0].Id)
	assert.InDelta(t, 40000, resp.Msg.Nodes[0].Size, 1e-9)
}

func TestGetHeatmap_BalanceValidation(t *testing.T) {
	st, md := balanceFixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	_, err := h.GetHeatmap(userCtx("u1"), balanceRequest(func(m *apiv1.GetHeatmapRequest) {
		m.ScopeId = "p1"
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	_, err = h.GetHeatmap(context.Background(), balanceRequest())
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	// Portfolio grouping is balance-only.
	_, err = h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
		m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_PORTFOLIO
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestGetHeatmap_NoMarketDataClient(t *testing.T) {
	st, _ := fixture()
	h := NewHandler(st.client(), testLogger())

	_, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
}

func TestWindowDuration(t *testing.T) {
	assert.Equal(t, 24*time.Hour, windowDuration(apiv1.HeatmapWindow_HEATMAP_WINDOW_UNSPECIFIED))
	assert.Equal(t, 24*time.Hour, windowDuration(apiv1.HeatmapWindow_HEATMAP_WINDOW_24H))
	assert.Equal(t, 7*24*time.Hour, windowDuration(apiv1.HeatmapWindow_HEATMAP_WINDOW_7D))
	assert.Equal(t, 30*24*time.Hour, windowDuration(apiv1.HeatmapWindow_HEATMAP_WINDOW_30D))
}

// TestGetHeatmap_AmountAgeIgnoresZeroedRows: the map drops a zeroed row from its
// dating for the same reason the total does — the row is a tombstone the sync
// writes once and never revisits, so its age measures how long ago a position
// was sold rather than how current the map is (personal-hv15).
//
// Paired with the portfolio handler deliberately: the two compute this date
// independently, and a fix landing in one alone is how the map and the total
// come to disagree (personal-psu.4).
func TestGetHeatmap_AmountAgeIgnoresZeroedRows(t *testing.T) {
	frozen := time.Date(2026, 9, 6, 15, 30, 0, 0, time.UTC)
	recent := time.Date(2026, 9, 7, 5, 30, 0, 0, time.UTC)

	st, md := fixture()
	st.holdings[0].UpdatedAt = recent
	require.NoError(t, st.holdings[0].StampSource(entity.SourceSync))
	st.holdings[1].UpdatedAt = frozen
	require.NoError(t, st.holdings[1].StampSource(entity.SourceSync))
	st.holdings[1].Amount = decimal.Zero

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	assert.Equal(t, uint32(2), cov.PricedCount, "the zeroed row is still counted; only the dating changes")
	require.NotNil(t, cov.GetAmountsAsOf())
	assert.Equal(t, recent, cov.GetAmountsAsOf().AsTime())
}

// A row a sync adopted keeps its import source; only synced_at says a provider
// keeps it current. It has to survive the trip through the portfolio RPC, or
// the map stops dating by it while the total still does.
func TestGetHeatmap_AmountAgeCountsAdoptedRows(t *testing.T) {
	adopted := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 8, 4, 6, 15, 0, 0, time.UTC)

	st, md := fixture()
	st.holdings[0].UpdatedAt = recent
	require.NoError(t, st.holdings[0].StampSource(entity.SourceSync))
	st.holdings[1].UpdatedAt = adopted
	require.NoError(t, st.holdings[1].StampSource(entity.SourceLLMImport))
	st.holdings[1].SyncedAt = &adopted

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	require.NotNil(t, resp.Msg.Coverage.GetAmountsAsOf())
	assert.Equal(t, adopted, resp.Msg.Coverage.GetAmountsAsOf().AsTime())
}

// Exclusions are filtered after the RPC, which pages. A page full of
// quarantined tokens must not end the read before the real positions.
func TestGetHeatmap_ExcludedRowsDoNotCrowdOutPages(t *testing.T) {
	st, md := fixture()
	var spam []*entity.Holding
	for i := range holdingsPageSize {
		spam = append(spam, entitytest.Holding(entity.Holding{
			ID:          fmt.Sprintf("spam-%d", i),
			AssetID:     "eth",
			AccountID:   "a1",
			PortfolioID: "p1",
			Amount:      dec("1"),
			Decimals:    18,
		}, entitytest.HoldingState{
			Excluded: true,
		}))
	}
	st.holdings = append(spam, st.holdings...)

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	assert.Len(t, resp.Msg.Nodes, 2, "both real positions sit on the second page")
	assert.Equal(t, uint32(2), resp.Msg.Coverage.GetPricedCount())
}

// Swept reads Source, so an enum value the mapping misses would silently stop
// a row from dating the map.
func TestProvenanceFromProto_MapsEveryValue(t *testing.T) {
	for v, name := range apiv1.ProvenanceSource_name {
		s := apiv1.ProvenanceSource(v)
		if s == apiv1.ProvenanceSource_PROVENANCE_SOURCE_UNSPECIFIED {
			continue
		}
		assert.True(t, provenanceFromProto(s).Valid(), "%s maps to no entity source", name)
	}
}

// An admin may open any portfolio's map, as GetPortfolio allows; the holdings
// read must not narrow it back to the admin's own rows.
func TestGetHeatmap_AdminSeesForeignPortfolio(t *testing.T) {
	st, md := fixture()
	h := NewHandler(st.pricedClient(md), testLogger()).WithMarketDataClient(md)

	admin := middleware.ContextWithUser(context.Background(), &entity.User{ID: "root", Roles: []string{"admin"}})
	resp, err := h.GetHeatmap(admin, heatmapRequest())
	require.NoError(t, err)
	assert.Len(t, resp.Msg.Nodes, 2)
}

// An admin's map of a foreign portfolio gates it by that portfolio's position,
// not by the admin's own: ListHoldings without a portfolio reads the CALLER's
// holdings, and adding those would judge the owner's market by someone else's
// stake.
func TestGetHeatmap_AdminForeignPortfolioIsNotGatedByTheAdminsPosition(t *testing.T) {
	st, md := fixture()
	st.portfolios["p9"] = &entity.Portfolio{ID: "p9", UserID: "root", Name: "admin's own"}
	st.accounts["a9"] = &entity.Account{ID: "a9", UserID: "root", Name: "admin wallet"}
	// 1,000 ETH of the admin's: $2M against a $1M day.
	st.holdings = append(st.holdings, &entity.Holding{ID: "h9", AssetID: "eth", AccountID: "a9", PortfolioID: "p9",
		Amount: dec("1000000000000000000000"), Decimals: 18})
	// The owner's 2 ETH, $4,000, is 0.4% of the same day.
	md.latest["eth|USD"] = volumePrice("eth", "USD", "200000", "100000000", 2)

	h := NewHandler(st.pricedClient(md), testLogger()).WithMarketDataClient(md)
	admin := middleware.ContextWithUser(context.Background(), &entity.User{ID: "root", Roles: []string{"admin"}})
	resp, err := h.GetHeatmap(admin, heatmapRequest())
	require.NoError(t, err)
	assert.Zero(t, resp.Msg.Coverage.GetUnpricedCount(), "the owner's position is a small share of the market")
	assert.Len(t, resp.Msg.Nodes, 2)
}

// The read follows the cursor to the end: nothing past the first page may be
// dropped from the map.
func TestGetHeatmap_ReadsEveryPage(t *testing.T) {
	st, md := fixture()
	for i := range 5 {
		st.holdings = append(st.holdings, &entity.Holding{
			ID: fmt.Sprintf("extra-%d", i), AssetID: "eth", AccountID: "a1", PortfolioID: "p1",
			Amount: dec("1"), Decimals: 18,
		})
	}
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	h.holdingsPageSize = 2

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	// Nodes are per asset; the 5 extra rows fold into eth's tile.
	assert.Equal(t, uint32(len(st.holdings)), resp.Msg.Coverage.GetPricedCount())
}
