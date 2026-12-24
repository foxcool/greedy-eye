package analytics

import (
	"context"
	"fmt"
	"sort"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A total and a heatmap are two renderings of one statement about money, and
// they are computed by two independent implementations: portfolio.unitPrice and
// analytics.assetPricing each resolve a quote, each apply the market-depth gate,
// each classify the failure and each assemble a ValuationCoverage.
//
// Ф0 already paid for this shape once. Способ #6 was the frontend recomputing
// the total by its own rules, so a gate fixed on the server was undone by the
// client, and the rule that came out of it was: у числа один автор. That rule
// was applied to the frontend and not between two backend services.
//
// Until the duplication is removed (personal-psu.4), this test is what makes a
// divergence loud. It asserts nothing about WHICH pricing rule is right — only
// that both surfaces answer under the same one, so a change to the rule cannot
// land in one copy and not the other.

// agreementStore adapts the analytics fake to the much wider portfolio.Store.
// The embedded interface is nil on purpose: a method this test does not
// implement panics when called rather than quietly answering zero, so the
// fixture cannot drift into exercising a path it never set up.
type agreementStore struct {
	portfolio.Store
	inner *fakeStore
}

func (s agreementStore) GetPortfolio(ctx context.Context, id string) (*entity.Portfolio, error) {
	return s.inner.GetPortfolio(ctx, id)
}

func (s agreementStore) UncountedPortfolios(ctx context.Context, userID string) ([]string, error) {
	return s.inner.UncountedPortfolios(ctx, userID)
}

func (s agreementStore) GetAccount(ctx context.Context, id string) (*entity.Account, error) {
	return s.inner.GetAccount(ctx, id)
}

func (s agreementStore) ListHoldings(ctx context.Context, opts portfolio.ListHoldingsOpts) ([]*entity.Holding, string, error) {
	return s.inner.ListHoldings(ctx, opts)
}

func (s agreementStore) ListPortfolios(ctx context.Context, opts portfolio.ListPortfoliosOpts) ([]*entity.Portfolio, string, error) {
	return s.inner.ListPortfolios(ctx, opts)
}

// Nobody shares anything here; access is tested against the real store.
func (agreementStore) SharedPortfolio(context.Context, string, string) (*entity.Portfolio, error) {
	return nil, store.ErrNotFound
}

func (agreementStore) SharedAccount(context.Context, string, string) (*entity.SharedAccount, error) {
	return nil, nil
}

// agreementMD does the same for the wider portfolio.MarketDataClient.
type agreementMD struct {
	portfolio.MarketDataClient
	inner *fakeMD
}

func (m agreementMD) GetAsset(ctx context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	return m.inner.GetAsset(ctx, req)
}

func (m agreementMD) ListAssets(_ context.Context, req *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	resp := &apiv1.ListAssetsResponse{}
	for _, id := range req.Msg.Ids {
		if asset := m.inner.assets[id]; asset != nil {
			resp.Assets = append(resp.Assets, asset)
		}
	}
	return connect.NewResponse(resp), nil
}

func (m agreementMD) GetLatestPrice(ctx context.Context, req *connect.Request[apiv1.GetLatestPriceRequest]) (*connect.Response[apiv1.Price], error) {
	return m.inner.GetLatestPrice(ctx, req)
}

func (m agreementMD) GetPrices(ctx context.Context, req *connect.Request[apiv1.GetPricesRequest]) (*connect.Response[apiv1.GetPricesResponse], error) {
	return m.inner.GetPrices(ctx, req)
}

func (m agreementMD) ListPriceHistory(ctx context.Context, req *connect.Request[apiv1.ListPriceHistoryRequest]) (*connect.Response[apiv1.ListPriceHistoryResponse], error) {
	return m.inner.ListPriceHistory(ctx, req)
}

func (m agreementMD) GetPricingStatus(ctx context.Context, req *connect.Request[apiv1.GetPricingStatusRequest]) (*connect.Response[apiv1.GetPricingStatusResponse], error) {
	return m.inner.GetPricingStatus(ctx, req)
}

// volumePrice is a quote carrying a reported 24h volume, which is the evidence
// the market-depth gate reads.
func volumePrice(asset, base, last, volume string, decimals uint32) *apiv1.Price {
	p := price(asset, base, last, decimals)
	p.Volume = &volume
	return p
}

// agreementFixture spans every branch the two implementations both have to
// walk, because a branch only one of them exercises proves nothing about
// agreement:
//
//   - eth   priced directly in the quote asset
//   - sol   priced through a cross rate (quoted in EUR, EUR/USD known)
//   - mnep  a real quote off a market too thin to sell into (ADR-009)
//   - ghost no quote in any base
//   - orph  quoted, in a base nothing converts to USD (NO_CROSS_RATE)
//   - scam  quarantined: out of the total by decision, and out of coverage,
//     which is a different statement from unpriced
//   - freed quarantined at the last sync, legit by now: the stored flag still
//     says excluded, and both surfaces count it
//   - aside excluded by a person, whatever its verdict: out of both
func agreementFixture() (*fakeStore, *fakeMD) {
	st := &fakeStore{
		portfolios: map[string]*entity.Portfolio{
			"p1": {ID: "p1", UserID: "u1", Name: "main"},
		},
		accounts: map[string]*entity.Account{
			"a1": {ID: "a1", UserID: "u1", Name: "wallet-1"},
		},
		holdings: []*entity.Holding{
			{ID: "h-eth", AssetID: "eth", AccountID: "a1", PortfolioID: "p1", Amount: dec("200"), Decimals: 2},
			{ID: "h-sol", AssetID: "sol", AccountID: "a1", PortfolioID: "p1", Amount: dec("1000"), Decimals: 2},
			{ID: "h-mnep", AssetID: "mnep", AccountID: "a1", PortfolioID: "p1", Amount: dec("30000000"), Decimals: 2},
			{ID: "h-ghost", AssetID: "ghost", AccountID: "a1", PortfolioID: "p1", Amount: dec("500"), Decimals: 2},
			{ID: "h-orph", AssetID: "orph", AccountID: "a1", PortfolioID: "p1", Amount: dec("400"), Decimals: 2},
			{ID: "h-twin", AssetID: "twin", AccountID: "a1", PortfolioID: "p1", Amount: dec("300"), Decimals: 2},
			entitytest.Holding(entity.Holding{ID: "h-scam", AssetID: "scam", AccountID: "a1", PortfolioID: "p1", Amount: dec("999"), Decimals: 2}, entitytest.HoldingState{Excluded: true}),
			entitytest.Holding(entity.Holding{ID: "h-freed", AssetID: "freed", AccountID: "a1", PortfolioID: "p1", Amount: dec("700"), Decimals: 2},
				entitytest.HoldingState{Source: entity.SourceSync, Excluded: true, ExcludedSource: entity.ExcludedByQuarantine}),
			entitytest.Holding(entity.Holding{ID: "h-aside", AssetID: "aside", AccountID: "a1", PortfolioID: "p1", Amount: dec("800"), Decimals: 2},
				entitytest.HoldingState{Source: entity.SourceSync, Excluded: true, ExcludedSource: entity.ExcludedByUser}),
		},
	}
	md := &fakeMD{
		assets: map[string]*apiv1.Asset{
			"eth":   {Id: "eth", Name: "Ethereum", Symbol: strPtr("ETH")},
			"sol":   {Id: "sol", Name: "Solana", Symbol: strPtr("SOL")},
			"mnep":  {Id: "mnep", Name: "Minereum", Symbol: strPtr("MNEP")},
			"ghost": {Id: "ghost", Name: "Ghost", Symbol: strPtr("GHOST")},
			"orph":  {Id: "orph", Name: "Orphaned Quote", Symbol: strPtr("ORPH")},
			"twin":  {Id: "twin", Name: "Contested", Symbol: strPtr("TWIN")},
			"scam":  {Id: "scam", Name: "Counterfeit", Symbol: strPtr("USDT"), IdentityVerdict: strPtr("scam")},
			"freed": {Id: "freed", Name: "Cleared", Symbol: strPtr("FREED"), IdentityVerdict: strPtr("legit")},
			"aside": {Id: "aside", Name: "Set Aside", Symbol: strPtr("ASIDE"), IdentityVerdict: strPtr("legit")},
			"USD":   {Id: "USD", Name: "US Dollar", Symbol: strPtr("USD")},
		},
		latest: map[string]*apiv1.Price{
			// Direct: a market deep enough to sell into — $5bn a day, so the bulk
			// fixture below (2,004 ETH, about $4M) stays a small share of it.
			"eth|USD": volumePrice("eth", "USD", "200000", "500000000000", 2),
			"eth|":    volumePrice("eth", "USD", "200000", "500000000000", 2),
			// Cross: quoted in EUR only, with a EUR/USD rate to convert through.
			"sol|":    volumePrice("sol", "eur", "10000", "900000000", 2),
			"eur|USD": price("eur", "USD", "110", 2),
			// Thin: a real print off a market that cannot absorb the position.
			"mnep|USD": volumePrice("mnep", "USD", "1", "4065500", 2),
			"mnep|":    volumePrice("mnep", "USD", "1", "4065500", 2),
			// Quarantined, and priced — so that a surface counting it would
			// visibly disagree rather than coincidentally match.
			"scam|USD":  volumePrice("scam", "USD", "100", "800000000", 2),
			"scam|":     volumePrice("scam", "USD", "100", "800000000", 2),
			"freed|USD": volumePrice("freed", "USD", "10000", "900000000", 2),
			"freed|":    volumePrice("freed", "USD", "10000", "900000000", 2),
			"aside|USD": volumePrice("aside", "USD", "10000", "900000000", 2),
			"aside|":    volumePrice("aside", "USD", "10000", "900000000", 2),
			// Quoted in a base with no rate to USD in either direction: the
			// USDT-twin shape, where the asset is priced and only the
			// conversion is missing.
			"orph|": volumePrice("orph", "xyz", "10000", "900000000", 2),
			// "ghost" deliberately absent from every key.
		},
		hist: map[string]*apiv1.Price{},
		// Another live asset claims its ticker, so no source is asked; the
		// sweep never reaches it and no price key exists.
		pricing: map[string]*apiv1.AssetPricingStatus{
			"twin": {AssetId: "twin", AmbiguousTicker: true},
		},
	}
	return st, md
}

func TestTotalAndHeatmapAgree(t *testing.T) {
	st, md := agreementFixture()
	assertAgreement(t, st, md, 5800.0, 3)
}

// Past one page both surfaces must still read the same set: a total that counts
// rows the map never read is the silent-gap failure.
func TestTotalAndHeatmapAgree_MoreThanOnePage(t *testing.T) {
	st, md := agreementFixture()
	for i := range holdingsPageSize + 1 {
		st.holdings = append(st.holdings, &entity.Holding{
			ID: fmt.Sprintf("bulk-%d", i), AssetID: "eth", AccountID: "a1", PortfolioID: "p1",
			Amount: dec("200"), Decimals: 2,
		})
	}
	// 2 ETH at 2000 each per bulk row, on top of the base fixture.
	assertAgreement(t, st, md, 5800.0+float64(holdingsPageSize+1)*4000.0, uint32(3+holdingsPageSize+1))
}

func assertAgreement(t *testing.T, st *fakeStore, md *fakeMD, wantTotal float64, wantPriced uint32) {
	t.Helper()
	ctx := userCtx("u1")

	// The map reads its holdings from the handler that values the total, as the
	// running service does.
	value := portfolio.NewHandler(agreementStore{inner: st}, testLogger()).
		WithMarketDataClient(agreementMD{inner: md})
	heat := NewHandler(value, testLogger()).WithMarketDataClient(md)

	valueResp, err := value.CalculatePortfolioValue(ctx, connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: "p1",
	}))
	require.NoError(t, err)

	heatResp, err := heat.GetHeatmap(ctx, heatmapRequest())
	require.NoError(t, err)

	// The total is a raw integer scaled by its own decimals; the map draws
	// float sizes. Compare them as money.
	total := dec(valueResp.Msg.TotalValueAmount).Shift(-int32(valueResp.Msg.Decimals))
	drawn := decimal.Zero
	for _, n := range heatResp.Msg.Nodes {
		require.NotEmpty(t, n.AssetId, "flat map draws leaves only")
		drawn = drawn.Add(decimal.NewFromFloat(n.Size))
	}
	assert.InDelta(t, total.InexactFloat64(), drawn.InexactFloat64(), 1e-6,
		"the total and the sum of the tiles are the same number said twice")

	vc, hc := valueResp.Msg.Coverage, heatResp.Msg.Coverage
	require.NotNil(t, vc)
	require.NotNil(t, hc)

	assert.Equal(t, vc.PricedCount, hc.PricedCount, "same positions entered both")
	assert.Equal(t, vc.UnpricedCount, hc.UnpricedCount, "same positions were left out of both")

	assert.Equal(t, unpricedReasons(vc), unpricedReasons(hc),
		"a position kept out of the total and out of the map is kept out FOR THE SAME REASON")

	// Anchors, so that a change making both surfaces equally wrong still fails.
	assert.Equal(t, wantPriced, vc.PricedCount, "eth direct + sol crossed + freed released")
	assert.Equal(t, uint32(4), vc.UnpricedCount, "mnep thin + ghost unquoted + orph unconvertible + twin contested")

	// The reasons are compared as a multiset above; this names the one the
	// split exists for, so a regression collapsing it back into NO_QUOTE fails
	// here rather than silently agreeing on the wrong reason in both surfaces.
	assert.Contains(t, unpricedReasons(vc), "orph:UNPRICED_REASON_NO_CROSS_RATE",
		"an asset priced in an unconvertible base is not an asset nobody priced")
	assert.Contains(t, unpricedReasons(vc), "twin:UNPRICED_REASON_AMBIGUOUS_TICKER",
		"a contested ticker is named as such, not as a gap nobody looked at")
	assert.Equal(t, uint32(2), valueResp.Msg.ExcludedCount, "the quarantined holding and the one a person set aside are disclosed")
	assert.Equal(t, wantTotal, total.InexactFloat64(), "2 ETH at 2000, 10 SOL at 100 EUR crossed at 1.10, 7 FREED at 100")
}

// unpricedReasons is the multiset of reasons a coverage block discloses, as a
// sorted list of "assetID:REASON" so two blocks can be compared without
// depending on the order either surface happened to walk its holdings in.
func unpricedReasons(c *apiv1.ValuationCoverage) []string {
	out := make([]string, 0, len(c.Unpriced))
	for _, u := range c.Unpriced {
		out = append(out, u.AssetId+":"+u.Reason.String())
	}
	sort.Strings(out)
	return out
}
