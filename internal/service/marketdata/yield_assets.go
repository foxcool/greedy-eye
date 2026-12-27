package marketdata

import (
	"context"
	"fmt"
	"maps"
	"slices"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
)

// matchAssets says which catalogue assets the listed pools take and which already
// earn a pool's rate. listed are the pools of the first len(listed) rates of resp.
//
// Identity is a contract or a coin id, as bound in the catalogue: a counterfeit
// with a real ticker has a contract of its own and matches nothing. The contract of a
// large stablecoin need not be bound: entity.IssuedStablecoins says whose it is, and
// the coin id finds the asset.
func (h *Handler) matchAssets(ctx context.Context, resp *apiv1.GetYieldRatesResponse, listed []observedPool) error {
	resp.AssetMatches = &apiv1.YieldAssetMatches{}

	var refs []entity.AssetRef
	coins := make([]entity.AssetRef, len(listed))  // by pool, zero when not known
	issued := make([]entity.AssetRef, len(listed)) // the coin id of a listed stablecoin, likewise
	for i, p := range listed {
		if !p.OnlyCoin {
			continue
		}
		if ref, ok := h.yields.source.CoinRef(p.Coin); ok {
			coins[i] = ref
			refs = append(refs, ref)
			if id, ok := entity.IssuedStablecoin(ref); ok {
				issued[i] = entity.AssetRef{Source: entity.SourceCoinGecko, Ref: id}
				refs = append(refs, issued[i])
			}
		}
	}
	tokens := map[entity.AssetRef]entity.YieldToken{}
	for _, token := range entity.YieldTokens {
		tokens[entity.AssetRef{Source: entity.SourceCoinGecko, Ref: token.CoinID}] = token
		for chain, contract := range token.Contracts {
			tokens[entity.AssetRef{Source: entity.OnchainSource(chain), Ref: contract}] = token
		}
	}
	for ref := range tokens {
		refs = append(refs, ref)
	}
	plain := map[entity.AssetRef]bool{}
	for _, id := range entity.PlainCoinIDs() {
		ref := entity.AssetRef{Source: entity.SourceCoinGecko, Ref: id}
		plain[ref] = true
		refs = append(refs, ref)
	}
	bound, err := h.yields.store.AssetsByRefs(ctx, refs, scamfilter.QuarantineVerdicts())
	if err != nil {
		return fmt.Errorf("match yields to assets: %w", err)
	}

	// Each row has the kind it is known by itself: a deposit receipt linked to a
	// dollar is no plain dollar.
	byRef := make(map[entity.AssetRef]entity.BoundAsset, len(bound))
	assets := map[string]*apiv1.YieldAsset{}
	known := func(id string) *apiv1.YieldAsset {
		if assets[id] == nil {
			assets[id] = &apiv1.YieldAsset{AssetId: id}
		}
		return assets[id]
	}
	for _, b := range bound {
		byRef[b.Ref] = b
		if token, ok := tokens[b.Ref]; ok {
			asset := known(b.AssetID)
			asset.Kind = apiv1.YieldAssetKind_YIELD_ASSET_KIND_YIELD_BEARING
			asset.PoolIds = nil // a row bound by several refs is met several times
			for _, p := range listed {
				if token.EarnsFrom(p.YieldPool) {
					asset.PoolIds = append(asset.PoolIds, p.ID)
				}
			}
		} else if plain[b.Ref] {
			if asset := known(b.AssetID); asset.Kind == apiv1.YieldAssetKind_YIELD_ASSET_KIND_UNSPECIFIED {
				asset.Kind = apiv1.YieldAssetKind_YIELD_ASSET_KIND_PLAIN
			}
		}
	}
	for i := range listed {
		b, ok := byRef[coins[i]]
		if !ok {
			// No wallet here has held the coin on this chain.
			b, ok = byRef[issued[i]]
		}
		if ok {
			resp.Rates[i].GetPool().AssetId = &b.CanonicalID
			known(b.CanonicalID)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(assets)) {
		resp.AssetMatches.Assets = append(resp.AssetMatches.Assets, assets[id])
	}
	return nil
}

// tokensWithoutPool names the entries of entity.YieldTokens that match no pool, by
// coin id: a renamed protocol would otherwise cost them their rate in silence.
func tokensWithoutPool(pools []entity.YieldPool) []string {
	var gone []string
	for _, token := range entity.YieldTokens {
		if !slices.ContainsFunc(pools, token.EarnsFrom) {
			gone = append(gone, token.CoinID)
		}
	}
	return gone
}
