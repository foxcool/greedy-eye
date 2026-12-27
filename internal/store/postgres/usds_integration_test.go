//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	usdsETH   = "0xdc035d45d973e3ec169d2276ddab16f1e407384f"
	otherUSDS = "0x00000000000000000000000000000000000000d5" // of an invented coin with the ticker
)

// usdsHandler has the curated list of the binary and a catalogue in which two coins
// have the ticker USDS.
func usdsHandler(t *testing.T, s *MarketDataStore) *marketdata.Handler {
	t.Helper()
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/coins/list" {
			http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "usds", "symbol": "usds", "platforms": map[string]string{"ethereum": usdsETH}},
			{"id": "other-usds", "symbol": "usds", "platforms": map[string]string{"ethereum": otherUSDS}},
		})
	}))
	t.Cleanup(feed.Close)
	return marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).
		WithProvider(coingecko.ProviderName, coingecko.NewProvider(coingecko.NewClient(coingecko.Config{BaseURL: feed.URL}))).
		WithCuratedCoinIDs(coingecko.CuratedCoinIDs())
}

// Sky's coin is not the only one with the ticker USDS, so the daily pass gives its id
// only to a row nothing says is another coin.
func TestSeedCuratedCoinIDs_USDS(t *testing.T) {
	tests := []struct {
		name        string
		source, ref string
		bound       bool
		reason      marketdata.ReferenceConflictReason
	}{
		{name: "known by an exchange alone", source: "binance", ref: "USDSUSDT", bound: true},
		{name: "Sky's contract", source: "onchain:eth", ref: usdsETH, bound: true},
		{name: "another coin's contract", source: "onchain:eth", ref: otherUSDS, reason: marketdata.ReferenceContractOther},
		{name: "a contract nobody lists", source: "onchain:eth", ref: "0x00000000000000000000000000000000000000d6", reason: marketdata.ReferenceContractUnlisted},
		{name: "another coin's id", source: entity.SourceCoinGecko, ref: "other-usds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMarketDataStore(getTestPool(t))
			row := referenceRow(t, s, "USDS", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
			bindRef(t, s, row.ID, tt.source, tt.ref)

			report, err := usdsHandler(t, s).SeedCuratedCoinIDs(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tt.reason, report.Contracts["USDS"])
			want := ""
			if tt.bound {
				want = row.ID
			}
			assert.Equal(t, want, coinOwner(t, s, "usds"))
		})
	}
}

// The path of a coin held at an exchange: no contract of it is known, the daily pass
// names the coin, and the recorded pools that take USDS on any chain find it. A
// counterfeit with the ticker finds none.
func TestGetYieldRates_PoolsOfUSDS(t *testing.T) {
	s := NewMarketDataStore(getTestPool(t))
	usds := referenceRow(t, s, "USDS", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	bindRef(t, s, usds.ID, "binance", "USDSUSDT")
	fake := referenceRow(t, s, "USDS", entity.ContractMarket("eth", otherUSDS), entity.AssetTypeCryptocurrency)
	bindRef(t, s, fake.ID, "onchain:eth", otherUSDS)

	client := recordedDefillama(t, &atomic.Bool{})
	h := usdsHandler(t, s).WithYields(client, s, testYields)
	matched := func() map[string][]string {
		out := map[string][]string{}
		for _, r := range yieldRates(t, h, &apiv1.GetYieldRatesRequest{}).Rates {
			if id := r.GetPool().GetAssetId(); id != "" {
				out[id] = append(out[id], r.Name+" "+r.GetPool().Chain)
			}
		}
		return out
	}
	assert.Empty(t, matched())

	_, err := h.SeedCuratedCoinIDs(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{
		usds.ID: {"SUSDS Ethereum", "SUSDS Arbitrum", "USDS Arbitrum", "STUSDS Ethereum"},
	}, matched())
}
