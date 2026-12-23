package coingecko

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedMarkets serves testdata/coins_markets_top.json and records every
// request it saw.
func recordedMarkets(t *testing.T) (*Provider, *[]*http.Request) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", "coins_markets_top.json"))
	require.NoError(t, err)
	var seen []*http.Request
	p := serveProvider(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		_, _ = w.Write(body)
	})
	return p, &seen
}

// All three windows come from one page, so a map costs one request whatever
// its size and window.
func TestTopByMarketCap_OneRequest(t *testing.T) {
	p, seen := recordedMarkets(t)

	before := time.Now()
	got, err := p.TopByMarketCap(context.Background(), 5)
	require.NoError(t, err)

	require.Len(t, *seen, 1, "one request per ranking read")
	r := (*seen)[0]
	assert.Equal(t, "/coins/markets", r.URL.Path)
	q := r.URL.Query()
	assert.Equal(t, "usd", q.Get("vs_currency"))
	assert.Equal(t, "market_cap_desc", q.Get("order"))
	assert.Equal(t, "5", q.Get("per_page"))
	assert.Equal(t, "1", q.Get("page"))
	assert.Equal(t, "24h,7d,30d", q.Get("price_change_percentage"))
	assert.Empty(t, q.Get("ids"), "the ranking is the market's, not a list we name")

	assert.Equal(t, ProviderName, got.Source)
	assert.False(t, got.ReadAt.Before(before), "read time is when the source answered")

	// The unranked fresh listing is not part of a ranking.
	require.Len(t, got.Coins, 4)
	btc := got.Coins[0]
	assert.Equal(t, "bitcoin", btc.CoinID)
	assert.Equal(t, "BTC", btc.Symbol)
	assert.Equal(t, "Bitcoin", btc.Name)
	assert.Equal(t, 1, btc.Rank)
	assert.InDelta(t, 91234.5, btc.Price, 1e-9)
	assert.InDelta(t, 1.81e12, btc.MarketCap, 1)
	assert.InDelta(t, 4.821e10, btc.Volume24h, 1)
	require.NotNil(t, btc.Change24h)
	require.NotNil(t, btc.Change7d)
	require.NotNil(t, btc.Change30d)
	assert.InDelta(t, -0.8826, *btc.Change24h, 1e-9)
	assert.InDelta(t, 3.4102, *btc.Change7d, 1e-9)
	assert.InDelta(t, -12.0517, *btc.Change30d, 1e-9)

	sol := got.Coins[3]
	assert.Equal(t, 4, sol.Rank)
	assert.Nil(t, sol.Change30d, "a window the source did not report stays absent, not zero")
}

func TestTopByMarketCap_DropsRankOutsideInt32(t *testing.T) {
	p := serveProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"id":"bitcoin","symbol":"btc","market_cap_rank":1},
			{"id":"huge","symbol":"hug","market_cap_rank":2147483648}
		]`))
	})
	got, err := p.TopByMarketCap(context.Background(), 5)
	require.NoError(t, err)
	require.Len(t, got.Coins, 1)
	assert.Equal(t, "bitcoin", got.Coins[0].CoinID)
}

func TestTopByMarketCap_RejectsSizeOutsidePage(t *testing.T) {
	p, seen := recordedMarkets(t)
	for _, n := range []int{0, marketsPageSize + 1} {
		_, err := p.TopByMarketCap(context.Background(), n)
		assert.Error(t, err, "n=%d", n)
	}
	assert.Empty(t, *seen, "a size one page cannot carry is refused before any request")
}

// The caller moves to another key only on a refusal, so a dead key must read
// as one.
func TestTopByMarketCap_RejectedKey(t *testing.T) {
	p := serveProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	_, err := p.TopByMarketCap(context.Background(), 5)
	require.Error(t, err)
	assert.True(t, spend.KeyRefused(err))
}

func boundTo(id string) []entity.AssetExternalRef {
	return []entity.AssetExternalRef{{Source: entity.SourceCoinGecko, Ref: id}}
}

func TestRankedCoinID(t *testing.T) {
	p := NewProvider(NewClient(Config{}))
	tests := []struct {
		name  string
		asset *entity.Asset
		want  string
		ok    bool
	}{
		{"curated coin", &entity.Asset{Symbol: "BTC", Market: entity.MarketCrypto}, "bitcoin", true},
		{"symbol case does not matter", &entity.Asset{Symbol: "eth", Market: entity.MarketCrypto}, "ethereum", true},
		{"contract row with a famous ticker", &entity.Asset{Symbol: "USDT", Market: "onchain:eth/0xdead"}, "", false},
		{"equity with a crypto ticker", &entity.Asset{Symbol: "SOL", Market: "moex"}, "", false},
		{"symbol outside the curated map", &entity.Asset{Symbol: "ZZZ", Market: entity.MarketCrypto}, "", false},
		{"bound coin outside the curated map", &entity.Asset{Symbol: "HYPE", Market: entity.MarketCrypto, ExternalRefs: boundTo("hyperliquid")}, "hyperliquid", true},
		{"a binding wins over the curated map", &entity.Asset{Symbol: "VELO", Market: entity.MarketCrypto, ExternalRefs: boundTo("velodrome-finance")}, "velodrome-finance", true},
		{"a binding on a contract row prices nothing", &entity.Asset{Symbol: "HYPE", Market: "onchain:eth/0xdead", ExternalRefs: boundTo("hyperliquid")}, "", false},
		{"a contract ref is not a coin id", &entity.Asset{Symbol: "ZZZ", Market: entity.MarketCrypto,
			ExternalRefs: []entity.AssetExternalRef{{Source: "onchain:eth", Ref: "0xdead"}}}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := p.RankedCoinID(tt.asset)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

var _ entity.MarketRanker = (*Provider)(nil)

// rankedFeed answers a by-id read with every coin asked about, ranked by its
// place in the list, and records the ids of each request.
func rankedFeed(t *testing.T) (*Provider, *[][]string) {
	t.Helper()
	var asked [][]string
	p := serveProvider(t, func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(r.URL.Query().Get("ids"), ",")
		asked = append(asked, ids)
		assert.Equal(t, "24h,7d,30d", r.URL.Query().Get("price_change_percentage"))
		var items []string
		for i, id := range ids {
			items = append(items, fmt.Sprintf(`{"id":%q,"symbol":"s","name":"N","current_price":2,"market_cap":3,"market_cap_rank":%d,
				"total_volume":4,"price_change_percentage_24h_in_currency":1.5,"price_change_percentage_7d_in_currency":-2.5}`, id, i+1))
		}
		_, _ = fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
	})
	return p, &asked
}

func coinRows(n int) []*entity.Asset {
	rows := make([]*entity.Asset, n)
	for i := range rows {
		id := fmt.Sprintf("held-%d", i)
		rows[i] = &entity.Asset{ID: "row-" + id, Symbol: "X", Market: entity.MarketCrypto, ExternalRefs: boundTo(id)}
	}
	return rows
}

func TestFetchPricesAndRanked_SharesTheRequest(t *testing.T) {
	p, asked := rankedFeed(t)
	prices, ranked, err := p.FetchPricesAndRanked(t.Context(), coinRows(1), []string{"bitcoin", "held-0"})
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"held-0", "bitcoin"}}, *asked, "one request, no id twice")
	require.Len(t, prices, 1, "only the assets get prices")
	assert.Equal(t, "row-held-0", prices[0].AssetID)

	require.Len(t, ranked, 2)
	btc := ranked[0]
	require.NotNil(t, btc.Change24h)
	require.NotNil(t, btc.Change7d)
	assert.Equal(t, entity.RankedCoin{CoinID: "bitcoin", Symbol: "S", Name: "N", Rank: 2, Price: 2, MarketCap: 3, Volume24h: 4,
		Change24h: btc.Change24h, Change7d: btc.Change7d}, btc)
	assert.InDelta(t, 1.5, *btc.Change24h, 1e-9)
	assert.InDelta(t, -2.5, *btc.Change7d, 1e-9)
}

// The ranking never adds a request: not of its own, not a second page.
func TestFetchPricesAndRanked_NeverAddsARequest(t *testing.T) {
	for _, tt := range []struct {
		name         string
		assets       []*entity.Asset
		wantRequests int
		wantRanked   bool
	}{
		{"no asset priced by id", []*entity.Asset{{ID: "a", Symbol: "ZZZ", Market: entity.MarketCrypto}}, 0, false},
		{"room for both ids", coinRows(marketsPageSize - 2), 1, true},
		{"room for one of two", coinRows(marketsPageSize - 1), 1, false},
		{"a full page", coinRows(marketsPageSize), 1, false},
		{"room on the second page", coinRows(marketsPageSize + 1), 2, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, asked := rankedFeed(t)
			_, ranked, err := p.FetchPricesAndRanked(t.Context(), tt.assets, []string{"bitcoin", "ethereum"})
			require.NoError(t, err)
			assert.Len(t, *asked, tt.wantRequests)
			if tt.wantRanked {
				assert.Len(t, ranked, 2)
			} else {
				assert.Nil(t, ranked, "a part of the ranking is not the ranking")
			}
		})
	}
}
