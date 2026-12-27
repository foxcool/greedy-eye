package marketdata

import (
	"errors"
	"testing"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The contract and the assets are invented.
const testCoin = "0x00000000000000000000000000000000000000c1"

func boundCoin(source, ref, row, canonical string) entity.BoundAsset {
	return entity.BoundAsset{Ref: entity.AssetRef{Source: source, Ref: ref}, AssetID: row, CanonicalID: canonical}
}

func TestGetYieldRates_MatchesPoolsToAssets(t *testing.T) {
	usdc, unbound, ticker := stablePool("usdc", "300", "4"), stablePool("unbound", "200", "4"), stablePool("ticker", "100", "4")
	usdc.Coin, unbound.Coin = testCoin, "0x00000000000000000000000000000000000000c2"
	usdc.OnlyCoin, unbound.OnlyCoin = true, true
	staked, small := stakingPool("lido", "900", "2", "eth"), stakingPool("lido-small", "60", "2", "eth")
	odd := stablePool("odd", "70", "4")
	odd.Coin, odd.OnlyCoin = "odd", true
	several := stakingPool("several", "80", "3", "eth")
	several.Protocol, several.OnlyCoin = "restaker", false
	src := &fakeYieldSource{pools: []entity.YieldPool{usdc, unbound, ticker, small, staked, odd, several}}
	st := &fakeYieldStore{bound: []entity.BoundAsset{
		boundCoin("onchain:eth", testCoin, "usdc-row", "usdc-canonical"),
		boundCoin("coingecko", "usd-coin", "usdc-canonical", "usdc-canonical"),
		boundCoin("onchain:eth", "eth", "eth", "eth"),
		boundCoin("coingecko", "ethereum", "eth", "eth"),
		boundCoin("coingecko", "weth", "weth", "eth"),
		boundCoin("onchain:eth", "odd", "odd", "odd"),
		boundCoin("coingecko", "staked-ether", "steth", "eth"),
		boundCoin("coingecko", "tonstakers", "tston", "tston"),
	}}
	resp := getYields(t, yieldHandler(src, st), &apiv1.GetYieldRatesRequest{})

	assert.Equal(t, "usdc-canonical", rateByID(t, resp, "usdc").GetPool().GetAssetId(), "a linked row stands for its canonical")
	assert.Equal(t, "eth", rateByID(t, resp, "lido").GetPool().GetAssetId())
	assert.Nil(t, rateByID(t, resp, "unbound").GetPool().AssetId, "the ticker is a known one and does not count")
	assert.Nil(t, rateByID(t, resp, "ticker").GetPool().AssetId)

	assert.Nil(t, rateByID(t, resp, "several").GetPool().AssetId, "the first of several coins is not the one it takes")

	require.NotNil(t, resp.AssetMatches)
	got := map[string]*apiv1.YieldAsset{}
	for _, a := range resp.AssetMatches.Assets {
		got[a.AssetId] = a
	}
	require.Len(t, got, 6)
	assert.Equal(t, apiv1.YieldAssetKind_YIELD_ASSET_KIND_PLAIN, got["usdc-canonical"].Kind)
	assert.Equal(t, apiv1.YieldAssetKind_YIELD_ASSET_KIND_PLAIN, got["eth"].Kind, "staked ETH linked to it does not make ETH earn")
	assert.Equal(t, apiv1.YieldAssetKind_YIELD_ASSET_KIND_PLAIN, got["weth"].Kind, "a linked row is known by itself")
	assert.NotContains(t, got, "usdc-row", "the kind of the canonical is not that of the row")
	assert.Equal(t, apiv1.YieldAssetKind_YIELD_ASSET_KIND_UNSPECIFIED, got["odd"].Kind, "not listed is not known")
	assert.Equal(t, apiv1.YieldAssetKind_YIELD_ASSET_KIND_YIELD_BEARING, got["steth"].Kind)
	assert.Equal(t, []string{"lido", "lido-small"}, got["steth"].PoolIds, "largest first")
	assert.Equal(t, apiv1.YieldAssetKind_YIELD_ASSET_KIND_YIELD_BEARING, got["tston"].Kind)
	assert.Empty(t, got["tston"].PoolIds, "it earns, at a rate not known")
}

// TestGetYieldRates_IssuedStablecoinNeedsNoBoundContract: the asset has the coin id
// alone, as a coin held at an exchange has.
func TestGetYieldRates_IssuedStablecoinNeedsNoBoundContract(t *testing.T) {
	const usds, usdc = "0xdC035D45d973E3EC169d2276DDab16f1e407384F", "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
	take := func(id, coin string) entity.YieldPool {
		p := stablePool(id, "100", "4")
		p.Symbol, p.Coin, p.OnlyCoin = "USDS", coin, true
		return p
	}
	first := take("first of several", usds)
	first.OnlyCoin = false
	src := &fakeYieldSource{pools: []entity.YieldPool{
		take("real", usds), take("counterfeit", testCoin), take("bound itself", usdc), first,
	}}
	st := &fakeYieldStore{bound: []entity.BoundAsset{
		boundCoin("coingecko", "usds", "usds-row", "usds-row"),
		boundCoin("coingecko", "usd-coin", "usdc-row", "usdc-row"),
		boundCoin("onchain:eth", usdc, "other-row", "other-row"),
	}}
	resp := getYields(t, yieldHandler(src, st), &apiv1.GetYieldRatesRequest{})

	assert.Equal(t, "usds-row", rateByID(t, resp, "real").GetPool().GetAssetId())
	assert.Nil(t, rateByID(t, resp, "counterfeit").GetPool().AssetId, "the ticker alone names nothing")
	assert.Nil(t, rateByID(t, resp, "first of several").GetPool().AssetId)
	assert.Equal(t, "other-row", rateByID(t, resp, "bound itself").GetPool().GetAssetId(), "a binding of the contract comes first")

	// Nobody has the coin: nothing to name, and no failure.
	resp = getYields(t, yieldHandler(src, &fakeYieldStore{}), &apiv1.GetYieldRatesRequest{})
	assert.Nil(t, rateByID(t, resp, "real").GetPool().AssetId)
}

// TestGetYieldRates_MatchesArePresentWhenEmpty: a caller tells "nothing matched"
// from a server that does not match.
func TestGetYieldRates_MatchesArePresentWhenEmpty(t *testing.T) {
	h := yieldHandler(&fakeYieldSource{pools: []entity.YieldPool{stablePool("a", "100", "3")}}, &fakeYieldStore{})
	resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
	require.NotNil(t, resp.AssetMatches)
	assert.Empty(t, resp.AssetMatches.Assets)

	// No pool passes the filter, and no pool is known at all.
	resp = getYields(t, h, &apiv1.GetYieldRatesRequest{Chains: []string{"nowhere"}})
	assert.Empty(t, resp.Rates)
	assert.NotNil(t, resp.AssetMatches)
	down := yieldHandler(&fakeYieldSource{err: errors.New("down")}, &fakeYieldStore{})
	assert.NotNil(t, getYields(t, down, &apiv1.GetYieldRatesRequest{}).AssetMatches)

	resp = getYields(t, h, &apiv1.GetYieldRatesRequest{Kinds: []apiv1.YieldKind{apiv1.YieldKind_YIELD_KIND_US_TREASURY}})
	assert.Nil(t, resp.AssetMatches, "no pool was asked for")
}

func TestTokensWithoutPool(t *testing.T) {
	gone := tokensWithoutPool([]entity.YieldPool{stakingPool("lido", "900", "2", "")})
	assert.NotContains(t, gone, "staked-ether")
	assert.Contains(t, gone, "tonstakers")
	assert.Len(t, gone, len(entity.YieldTokens)-2, "both Lido tokens have the one pool")
}
