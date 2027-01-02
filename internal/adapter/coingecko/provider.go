package coingecko

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/shopspring/decimal"
)

const (
	// ProviderName is the canonical source identifier for CoinGecko prices.
	ProviderName = "coingecko"

	sourceID      = ProviderName
	priceDecimals = uint32(8)
	interval      = "latest"

	// cgQuoteCurrency is the currency code used in CoinGecko API requests.
	// Prices are returned in USD; the internal base_asset_id UUID is stored separately.
	cgQuoteCurrency = "usd"
)

// nativeCoinID maps lowercase asset symbols → CoinGecko coin ID for native/major coins.
// Symbols are not unique on CoinGecko; this covers well-known cases. A coin id
// bound to the row wins over it (assetCoinID).
var nativeCoinID = map[string]string{
	"eth":    "ethereum",
	"weth":   "weth",
	"steth":  "staked-ether",
	"wsteth": "wrapped-steth",
	"reth":   "rocket-pool-eth",
	"cbeth":  "coinbase-wrapped-staked-eth",
	"btc":    "bitcoin",
	"wbtc":   "wrapped-bitcoin",
	"bnb":    "binancecoin",
	"matic":  "matic-network",
	"pol":    "polygon-ecosystem-token",
	"avax":   "avalanche-2",
	"sol":    "solana",
	"ftm":    "fantom",
	"op":     "optimism",
	"arb":    "arbitrum",
	"usdt":   "tether",
	"usdc":   "usd-coin",
	"dai":    "dai",
	"usds":   "usds", // Sky; sperax-usd has this ticker too
	"busd":   "binance-usd",
	"frax":   "frax",
	"lusd":   "liquity-usd",
	"tusd":   "true-usd",
	"usdd":   "usdd",
	"link":   "chainlink",
	"uni":    "uniswap",
	"aave":   "aave",
	"mkr":    "maker",
	"comp":   "compound-governance-token",
	"crv":    "curve-dao-token",
	"cvx":    "convex-finance",
	"bal":    "balancer",
	"sushi":  "sushi",
	"xsushi": "xsushi",
	"1inch":  "1inch",
	"yfi":    "yearn-finance",
	"snx":    "havven",
	"ldo":    "lido-dao",
	"rpl":    "rocket-pool",
	"dydx":   "dydx",
	"imx":    "immutable-x",
	"grt":    "the-graph",
	"enj":    "enjincoin",
	"sand":   "the-sandbox",
	"mana":   "decentraland",
	"axs":    "axie-infinity",
	"chz":    "chiliz",
	"bat":    "basic-attention-token",
	"lrc":    "loopring",
	"zrx":    "0x",
	"shib":   "shiba-inu",
	"pepe":   "pepe",
	"doge":   "dogecoin",
	"atom":   "cosmos",
	"akt":    "akash-network",
	"osmo":   "osmosis",
	"dot":    "polkadot",
	"ada":    "cardano",
	"trx":    "tron",
	"xlm":    "stellar",
	"amb":    "amber",
	"ton":    "the-open-network",
	"tston":  "tonstakers",
	"xmr":    "monero",
	"xtz":    "tezos",
	"dash":   "dash",
	"glmr":   "moonbeam",
	"astr":   "astar",
	"ksm":    "kusama",
	"tao":    "bittensor",
	"hdx":    "hydradx",
	"velo":   "velo",
	"fil":    "filecoin",
	"ens":    "ethereum-name-service",
	"gtc":    "gitcoin",
	// Aave receipt tokens redeem 1:1 for the underlying; stkAAVE has no own
	// CoinGecko listing, so it is priced as AAVE.
	"stkaave":  "aave",
	"ausdc":    "aave-usdc",
	"adai":     "aave-dai",
	"alink":    "aave-link",
	"amkr":     "aave-mkr",
	"auni":     "aave-uni",
	"ayfi":     "aave-yfi",
	"aethusdc": "aave-v3-usdc",
	"aethdai":  "aave-v3-dai",
	"aethweth": "aave-v3-weth",
	"aoptdai":  "aave-v3-dai",
	"aweth":    "aave-v3-weth",
}

// Provider adapts *Client to marketdata.PriceProvider.
type Provider struct {
	client    *Client
	contracts *contractIndex
	log       *slog.Logger
}

// CuratedCoinIDs returns the curated map as upper-case symbol -> coin id, a
// copy the caller may keep. It authors coin ids on assets ahead of the market
// ranking (ADR-014).
func CuratedCoinIDs() map[string]string {
	out := make(map[string]string, len(nativeCoinID))
	for symbol, id := range nativeCoinID {
		out[strings.ToUpper(symbol)] = id
	}
	return out
}

// NewProvider wraps a *Client as a CoinGecko price provider.
func NewProvider(c *Client) *Provider {
	return &Provider{client: c, contracts: newContractIndex(c), log: slog.Default()}
}

// BudgetExemptSymbols reports the curated coins one /coins/markets request
// covers regardless of how many are asked for. Refreshing them costs a single
// request, so an unattended sweep does not budget them.
func (p *Provider) BudgetExemptSymbols() []string {
	out := make([]string, 0, len(nativeCoinID))
	for symbol := range nativeCoinID {
		out = append(out, strings.ToUpper(symbol))
	}
	return out
}

// BudgetExemptCoinIDs reports that rows bound to a coin id share the curated
// coins' request, which carries marketsPageSize ids.
func (p *Provider) BudgetExemptCoinIDs() (refSource string, perRequest int) {
	return entity.SourceCoinGecko, marketsPageSize
}

// AssetBudget converts what is left of the plan's period allowance into a
// number of assets this sweep may ask about.
//
// The share is proportional: spending the remainder evenly over the rest of the
// period is what keeps a monthly allowance from being gone in the first week.
// One request is reserved for the curated batch, and the rest buy contract
// lookups at this tier's batch size.
func (p *Provider) AssetBudget(now time.Time, window time.Duration) (int, bool) {
	remaining, periodEnd, ok := p.client.budget.Remaining()
	if !ok {
		return 0, false
	}

	left := periodEnd.Sub(now)
	if left <= 0 || window <= 0 {
		return 0, true
	}

	requests := int(float64(remaining) * (float64(window) / float64(left)))
	// Always leave room for the curated batch: it is one request and covers the
	// assets that matter most.
	if requests <= 1 {
		return 0, true
	}
	return (requests - 1) * p.client.contractBatchSize(), true
}

// Trouble reports how the requests of this provider's credential have been going.
func (p *Provider) Trouble() (entity.ProviderTrouble, bool) { return p.client.requests.Trouble() }

// Unusable reports why this provider's credential cannot carry a sweep now.
//
// Distinct from AssetBudget returning zero, which is a statement about the long
// tail — "nothing outside the curated batch is worth a request" — and leaves the
// curated batch itself going out, because one call covers it whatever happens.
// That reasoning holds only while a call is possible at all. When the plan is
// spent or the credential is pausing after refusals, the curated batch is
// refused too, and its assets are then recorded as misses: the holdings carrying
// most of the portfolio's value back themselves out of the rotation because of
// an allowance they have nothing to do with.
func (p *Provider) Unusable() (string, bool) { return p.client.budget.Unusable() }

// UnusableUntil reports the same as Unusable with the deadline as a value, for
// the account health surface.
func (p *Provider) UnusableUntil() (string, time.Time, bool) {
	return p.client.budget.UnusableUntil()
}

// BaseAssetSymbol returns the ticker of the quote currency used by CoinGecko ("USD").
func (p *Provider) BaseAssetSymbol() string { return "USD" }

// BaseAssetType reports that CoinGecko's quote currency (USD) is fiat (forex).
func (p *Provider) BaseAssetType() entity.AssetType { return entity.AssetTypeForex }

// Binding admits the global crypto market (priced by coin id) and contract
// markets (a token priced by its own contract address).
func (p *Provider) Binding() entity.PriceBinding {
	return entity.PriceBinding{Markets: []string{entity.MarketCrypto}, ContractMarkets: true}
}

// FetchPrices fetches prices from CoinGecko for the given assets.
//
// Strategy:
//  1. Coins → the coin id bound to the row, else the curated one for its
//     symbol, one /coins/markets request for all of them
//  2. Assets bound to a contract → token_price on the platform their chain maps
//     to, one request per platform; address and chain both come from one
//     "onchain:<chain>" external ref (see contractRoute)
//  3. Unknown symbols, contracts with no chain, and chains CoinGecko does not
//     list → skipped, because a guessed platform prices somebody else's token
//
// Asked reports which of these assets CoinGecko is actually asked about: a
// coin with an id, or a contract this adapter can route to a platform.
//
// The remainder is dropped by FetchPrices without a request — a token not
// created from a contract, one with no on-chain binding, or one whose oldest
// binding is on a chain CoinGecko does not list. Recording those as misses charges the
// provider's silence to assets it was never handed, and the back-off doubles
// per miss up to a week.
//
// It mirrors the split in FetchPrices rather than sharing it, because the two
// answer different questions: this one only needs to know WHETHER an asset is
// routable, the other needs the route. Keeping the predicate in one place would
// mean building the whole platform grouping twice per sweep.
func (p *Provider) Asked(assets []*entity.Asset) []*entity.Asset {
	out := make([]*entity.Asset, 0, len(assets))
	for _, a := range assets {
		if _, ok := assetCoinID(a); ok {
			out = append(out, a)
			continue
		}
		if r, _ := contractRoute(a); r.platform == "" {
			continue
		}
		out = append(out, a)
	}
	return out
}

func (p *Provider) FetchPrices(ctx context.Context, assets []*entity.Asset) ([]entity.StoredPrice, error) {
	prices, _, err := p.FetchPricesAndRanked(ctx, assets, nil)
	return prices, err
}

// FetchPricesAndRanked is FetchPrices that also reads the ranking values of
// rankedIDs in the by-id request it sends for the assets. It never sends a
// request for them alone: with no asset priced by coin id, or with no room for
// all of them on the pages already paid for, ranked comes back nil.
func (p *Provider) FetchPricesAndRanked(ctx context.Context, assets []*entity.Asset, rankedIDs []string) (_ []entity.StoredPrice, ranked []entity.RankedCoin, _ error) {
	if len(assets) == 0 {
		return nil, nil, nil
	}

	// Split assets into two groups. Contract lookups are grouped by the
	// provider platform their chain maps to: one request per platform, and a
	// chain CoinGecko does not list is skipped rather than defaulted.
	type contractAsset struct {
		id      string
		address string
	}
	contractsByPlatform := map[string][]contractAsset{}
	var nativeAssets []*entity.Asset // coins looked up by coin id
	var unmappedChains []string

	for _, a := range assets {
		// A coin id wins over a contract binding: contract addresses synced from
		// L2 chains (e.g. OP on Optimism) are not listed under the Ethereum
		// platform, while the id names the canonical coin. Which rows have one
		// is assetCoinID's rule.
		if _, ok := assetCoinID(a); ok {
			nativeAssets = append(nativeAssets, a)
			continue
		}

		r, unmapped := contractRoute(a)
		if r.platform == "" {
			// Nothing to route on: not created from a contract, a contract
			// with no binding, or its oldest binding on a chain CoinGecko
			// does not list. Guessing a
			// platform is how a token gets priced as somebody else's.
			if unmapped != "" {
				unmappedChains = append(unmappedChains, unmapped)
			}
			continue
		}
		contractsByPlatform[r.platform] = append(
			contractsByPlatform[r.platform], contractAsset{id: a.ID, address: r.address})
	}

	now := time.Now()
	var result []entity.StoredPrice

	// --- Path 1: native / well-known coins by CoinGecko ID ---
	// Runs first: it is a single request covering the curated (most valuable)
	// assets, and must not be starved of rate budget by the per-contract
	// lookups below, which can burn many requests on the keyless tier.
	if len(nativeAssets) > 0 {
		// Several catalog assets may share one coin ID (e.g. duplicate USDT
		// rows) — fan the fetched price out to all of them.
		coinToAssets := make(map[string][]string, len(nativeAssets))
		coinIDs := make([]string, 0, len(nativeAssets))
		for _, a := range nativeAssets {
			cgID, _ := assetCoinID(a)
			if _, dup := coinToAssets[cgID]; !dup {
				coinIDs = append(coinIDs, cgID)
			}
			coinToAssets[cgID] = append(coinToAssets[cgID], a.ID)
		}

		extra := missingFrom(coinIDs, rankedIDs)
		complete := len(rankedIDs) > 0 && len(extra) <= pageRoom(len(coinIDs))
		if complete {
			coinIDs = append(coinIDs, extra...)
		} else if len(rankedIDs) > 0 {
			p.log.Warn("coingecko: the ranking does not fit the by-id request, its values were not refreshed",
				"ids", len(coinIDs), "ranking_ids_left_out", len(extra))
		}

		raw, err := p.client.GetMultiplePrices(ctx, coinIDs, cgQuoteCurrency)
		if err != nil {
			return result, ranked, fmt.Errorf("coingecko native lookup: %w", err)
		}
		for cgID, pd := range raw {
			for _, assetID := range coinToAssets[cgID] {
				result = append(result, storedPrice(assetID, pd, now))
			}
		}
		if complete {
			for _, id := range rankedIDs {
				if pd, ok := raw[id]; ok && pd.Ranked != nil {
					ranked = append(ranked, *pd.Ranked)
				}
			}
		}
	}

	// --- Path 2: tokens by contract address, one request per platform ---
	for platform, cas := range contractsByPlatform {
		addrs := make([]string, len(cas))
		addrToID := make(map[string]string, len(cas))
		for i, ca := range cas {
			addrs[i] = ca.address
			addrToID[strings.ToLower(ca.address)] = ca.id
		}

		pricesByAddr, err := p.client.GetTokenPricesByContract(ctx, platform, addrs, cgQuoteCurrency)
		for addr, pd := range pricesByAddr {
			assetID, ok := addrToID[strings.ToLower(addr)]
			if !ok {
				continue
			}
			result = append(result, storedPrice(assetID, pd, now))
		}
		if spend.KeyRefused(err) {
			// Returned, not logged: the caller may hold another key for what
			// is left, and only an error tells it so. Swallowed, the rest were
			// filed as misses and waited for the next sweep.
			return result, ranked, fmt.Errorf("coingecko contract lookup on %s: %w", platform, err)
		}
		if err != nil {
			// Non-fatal: the map may still hold prices from succeeded batches,
			// and the native lookup above has already been collected.
			p.log.Warn("coingecko contract lookup partially failed",
				"platform", platform, "error", err)
		}
	}

	if len(unmappedChains) > 0 {
		// One line per sweep, not per asset: an unlisted chain is a routine
		// fact about the catalogue, not an incident.
		p.log.Debug("coingecko has no platform for these chains, assets skipped",
			"count", len(unmappedChains), "chains", slices.Compact(slices.Sorted(slices.Values(unmappedChains))))
	}

	return result, ranked, nil
}

// missingFrom returns the ids absent from have, in order.
func missingFrom(have, ids []string) []string {
	var out []string
	for _, id := range ids {
		if !slices.Contains(have, id) {
			out = append(out, id)
		}
	}
	return out
}

// pageRoom is how many more ids fit the pages n ids already take.
func pageRoom(n int) int { return (marketsPageSize - n%marketsPageSize) % marketsPageSize }

// route is one contract binding CoinGecko can be asked about: the platform its
// chain maps to and the address bound on that chain.
type route struct {
	platform string
	address  string
}

// contractRoute picks the binding an asset is priced by: its oldest on-chain
// external ref. Address and chain are read from that SAME ref, because they are
// only meaningful together.
//
// The "contract:" tag decides only WHETHER an asset is priced by contract, never
// by WHICH one. FindOrCreateAsset writes it once, at create, and nothing keeps it
// in agreement with the refs: an asset whose counterfeit binding was replaced by
// the canonical one kept the counterfeit address in its tag, and pricing by the
// tag with the chain of a ref asked CoinGecko about the contract the asset had
// been unbound from.
//
// Both limits keep the path exactly as wide as it was. The tag marks an asset
// created FROM a contract; a global asset from an exchange or broker sync
// carries refs too. And only the oldest ref is considered: it is the one the
// asset was created from while it lives, and when its chain is one CoinGecko
// does not list the asset stays unpriced rather than falling through to a later
// ref. Later refs on a global asset are bound by a guard that compares the
// ticker across chains, not the coin, so any of them may be a lookalike, and
// pricing by one would hand that contract the real asset's quote. Widening
// either limit is its own decision (personal-rrls), not a side effect of this.
//
// Refs are loaded only on the pricing path, so an asset without them has no
// route and is skipped rather than guessed at. unmapped names the chain of the
// oldest ref when CoinGecko has no platform for it.
func contractRoute(a *entity.Asset) (r route, unmapped string) {
	if !hasContractTag(a.Tags) {
		return route{}, ""
	}
	for _, ref := range a.ExternalRefs {
		chain, ok := entity.ChainFromOnchainSource(ref.Source)
		if !ok || ref.Ref == "" {
			continue
		}
		platform, ok := chainPlatform[chain]
		if !ok {
			return route{}, chain
		}
		address, sendable := platformAddress(platform, ref.Ref)
		if !sendable {
			// Not asked rather than sent malformed: a 400 would sink the
			// platform's whole batch, and silence would be filed as a miss.
			return route{}, ""
		}
		return route{platform: platform, address: address}, ""
	}
	return route{}, ""
}

// hasContractTag reports whether the asset was created from an on-chain
// contract (FindOrCreateAsset mirrors it as a "contract:" tag).
func hasContractTag(tags []string) bool {
	for _, t := range tags {
		if strings.HasPrefix(t, "contract:") {
			return true
		}
	}
	return false
}

// scaled converts a float price to a raw integer scaled by priceDecimals as a decimal.
func scaled(v float64) decimal.Decimal {
	return decimal.NewFromFloat(v).Shift(int32(priceDecimals)).Round(0)
}

// reported carries a value only when the source actually reported one. Zero and
// absent are different claims: a token the API returns no volume for has an
// unknown market, while a genuine zero says the market is there and empty. The
// contract path used to store 0 for high and low it never asked for, which read
// as the former and meant neither.
//
// Negative is not a claim at all — BTL comes back from CoinGecko with
// market_cap = -1, which used to pass this test and get scaled into the database
// as a real number. A price, a volume and a capitalisation are all non-negative
// by construction, so anything below zero is the source failing to say.
func reported(v float64) decimal.NullDecimal {
	if v <= 0 {
		return decimal.NullDecimal{}
	}
	return decimal.NullDecimal{Decimal: scaled(v), Valid: true}
}

func storedPrice(assetID string, pd *PriceData, now time.Time) entity.StoredPrice {
	ts := pd.Timestamp
	if ts.IsZero() {
		ts = now
	}
	return entity.StoredPrice{
		SourceID: sourceID,
		AssetID:  assetID,
		// BaseAssetID is intentionally empty — resolved by FetchExternalPrices handler.
		Interval: interval,
		Decimals: priceDecimals,
		Last:     scaled(pd.Price),
		High:     reported(pd.High24h),
		Low:      reported(pd.Low24h),
		// Volume and market cap are the market behind the print. Both endpoints
		// report them and both used to drop them on the floor, which is why
		// prices.volume was NULL across the whole database, ETH included.
		Volume:    reported(pd.Volume24h),
		MarketCap: reported(pd.MarketCap),
		Timestamp: ts,
	}
}
