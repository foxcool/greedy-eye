package coingecko

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
)

// rankedMarketItem is the part of a /coins/markets row a ranking reads. The
// window changes are pointers because the source answers null for a window it
// has no history for, and zero would draw that as "flat".
type rankedMarketItem struct {
	ID            string   `json:"id"`
	Symbol        string   `json:"symbol"`
	Name          string   `json:"name"`
	CurrentPrice  float64  `json:"current_price"`
	MarketCap     float64  `json:"market_cap"`
	MarketCapRank *int     `json:"market_cap_rank"`
	TotalVolume   float64  `json:"total_volume"`
	Change24h     *float64 `json:"price_change_percentage_24h_in_currency"`
	Change7d      *float64 `json:"price_change_percentage_7d_in_currency"`
	Change30d     *float64 `json:"price_change_percentage_30d_in_currency"`
}

// rankingWindows are the change windows a ranking carries.
const rankingWindows = "24h,7d,30d"

// ranked is the item as a ranking lists it. A coin without a rank has no
// capitalisation the source vouches for and is not part of one. A rank past
// int32 is no rank the source means, and the API carries ranks as int32.
func (it rankedMarketItem) ranked() (entity.RankedCoin, bool) {
	if it.MarketCapRank == nil || *it.MarketCapRank < 1 || *it.MarketCapRank > math.MaxInt32 {
		return entity.RankedCoin{}, false
	}
	return entity.RankedCoin{
		CoinID:    it.ID,
		Symbol:    strings.ToUpper(it.Symbol),
		Name:      it.Name,
		Rank:      *it.MarketCapRank,
		Price:     it.CurrentPrice,
		MarketCap: it.MarketCap,
		Volume24h: it.TotalVolume,
		Change24h: it.Change24h,
		Change7d:  it.Change7d,
		Change30d: it.Change30d,
	}, true
}

// TopByMarketCap reads the n largest coins by capitalisation, in USD, with
// rank, capitalisation, 24h volume and the 24h/7d/30d changes.
//
// One request whatever n and whichever window the caller draws: the endpoint
// returns all three windows on one page of up to marketsPageSize coins, and a
// page costs one call of the plan however many rows it carries. A larger n
// would need a second page and is refused rather than silently doubling the
// cost.
func (p *Provider) TopByMarketCap(ctx context.Context, n int) (entity.MarketRanking, error) {
	if n < 1 || n > marketsPageSize {
		return entity.MarketRanking{}, fmt.Errorf("ranking size %d outside 1..%d", n, marketsPageSize)
	}
	c := p.client
	query := url.Values{
		"vs_currency":             {cgQuoteCurrency},
		"order":                   {"market_cap_desc"},
		"per_page":                {strconv.Itoa(n)},
		"page":                    {"1"},
		"sparkline":               {"false"},
		"price_change_percentage": {rankingWindows},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/coins/markets?"+query.Encode(), nil)
	if err != nil {
		return entity.MarketRanking{}, fmt.Errorf("create request: %w", err)
	}
	c.authenticate(req)

	resp, err := c.requests.Do(c.httpClient, req)
	if err != nil {
		return entity.MarketRanking{}, fmt.Errorf("do request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return entity.MarketRanking{}, c.statusError(resp.StatusCode)
	}

	var items []rankedMarketItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return entity.MarketRanking{}, fmt.Errorf("decode response: %w", err)
	}

	out := entity.MarketRanking{
		Source: ProviderName,
		Coins:  make([]entity.RankedCoin, 0, len(items)),
		ReadAt: time.Now(),
	}
	for _, it := range items {
		if coin, ok := it.ranked(); ok { // the unranked trail the page
			out.Coins = append(out.Coins, coin)
		}
	}
	return out, nil
}

// RankedCoinID names a coin only on the coin-id path: a contract-priced token
// is asked about by address, and the ranking does not carry addresses.
func (p *Provider) RankedCoinID(a *entity.Asset) (string, bool) {
	return assetCoinID(a)
}

// assetCoinID is the one rule for which assets are priced by coin id, and by
// which: the id bound to the row, else the curated one for its symbol.
//
// The global crypto market only. A per-contract row merely carrying a famous
// ticker is an unverified instrument, and pricing it as the coin is how a
// counterfeit USDT was valued as the real one.
//
// The curated map is the fallback for rows the reference job has not bound: it
// has not run, the provider was down, or it left the ticker to an admin. The
// map can go once every row it still prices carries a binding.
func assetCoinID(a *entity.Asset) (string, bool) {
	if a.Market != entity.MarketCrypto {
		return "", false
	}
	for _, r := range a.ExternalRefs {
		if r.Source == entity.SourceCoinGecko && r.Ref != "" {
			return r.Ref, true
		}
	}
	id, ok := nativeCoinID[strings.ToLower(a.Symbol)]
	return id, ok
}
