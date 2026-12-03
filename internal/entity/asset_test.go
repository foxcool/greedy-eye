package entity

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestIsListedVenue draws the line the scam filter trusts: a market that names
// an exchange publishing its own instrument catalogue, against everything a
// token's issuer can mint for itself.
func TestIsListedVenue(t *testing.T) {
	listed := []string{"moex", "spbex", "nasdaq", "MOEX", "  moex  "}
	for _, m := range listed {
		assert.True(t, IsListedVenue(m), "market %q", m)
	}

	notListed := []string{
		"",
		MarketCrypto,
		MarketForex,
		ContractMarket("eth", "0xdac17f958d2ee523a2206206994597c13d831ec7"),
		"onchain:ton/0:b113a994b5024a16719f69139328eb759596c38a25f59028b146fecdc3621dfe",
	}
	for _, m := range notListed {
		assert.False(t, IsListedVenue(m), "market %q", m)
	}
}

// TestNormalizeName pins what Postgres text cannot hold: a NUL byte and invalid
// UTF-8 both become U+FFFD instead of failing the write or disappearing, so the
// position lands and the marker is still there for the scam filter to judge.
func TestNormalizeName(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"plain name unchanged":      {"Tether USD", "Tether USD"},
		"surrounding space trimmed": {"  GTPS ", "GTPS"},
		"NUL byte marked":           {"GTPS\x00", "GTPS�"},
		"invalid UTF-8 marked":      {"BUY\xffSAFU", "BUY�SAFU"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, NormalizeName(c.in))
		})
	}
	assert.Equal(t, "GT�PS", NormalizeSymbol(" gt\x00ps"), "symbols get the same treatment before uppercasing")
}

func TestPriceBinding(t *testing.T) {
	crypto := &Asset{ID: "btc", Symbol: "BTC", Market: "Crypto"}
	contract := &Asset{ID: "tok", Symbol: "TOK", Market: ContractMarket("bsc", "0xabc")}
	moex := &Asset{ID: "sber", Symbol: "SBER", Market: "moex"}
	bound := &Asset{ID: "eth", Symbol: "ETH", Market: MarketCrypto,
		ExternalRefs: []AssetExternalRef{{Source: "binance", Ref: "ETHUSDT"}}}

	byMarket := PriceBinding{Markets: []string{MarketCrypto}}
	assert.True(t, byMarket.Admits(crypto), "market comparison is normalized")
	assert.False(t, byMarket.Admits(contract), "a contract market is not the crypto market")
	assert.False(t, byMarket.Admits(moex))
	assert.False(t, byMarket.Admits(nil))
	assert.True(t, byMarket.Bound(crypto), "with no ref namespace the market is the binding")

	withContracts := PriceBinding{Markets: []string{MarketCrypto}, ContractMarkets: true}
	assert.True(t, withContracts.Admits(contract))

	byRef := PriceBinding{Markets: []string{MarketCrypto}, RefSource: "binance"}
	assert.True(t, byRef.Admits(crypto), "an unbound asset still reaches discovery")
	assert.False(t, byRef.Bound(crypto), "but not pricing")
	assert.True(t, byRef.Bound(bound))
	assert.False(t, byRef.Bound(&Asset{Market: "moex", ExternalRefs: bound.ExternalRefs}),
		"a ref does not admit a market the binding does not speak for")
}

// TestInOnchainNamespace: a chainless "onchain:" still claims the namespace,
// which is what lets the caller refuse it instead of storing it.
func TestInOnchainNamespace(t *testing.T) {
	for _, s := range []string{"onchain:eth", " OnChain:ETH ", "onchain:", "ONCHAIN:"} {
		assert.True(t, InOnchainNamespace(s), "source %q", s)
	}
	for _, s := range []string{"coingecko", "", "chain:eth", "xonchain:eth"} {
		assert.False(t, InOnchainNamespace(s), "source %q", s)
	}
}

// TestSymbolNamespace pins where a creation path looks for an asset it would
// otherwise mint beside: crypto and forex together when the market is the
// type's own, an explicit venue alone.
func TestSymbolNamespace(t *testing.T) {
	both := []string{MarketCrypto, MarketForex}
	cases := map[string]struct {
		market string
		typ    AssetType
		want   []string
	}{
		"crypto on its own market":    {MarketCrypto, AssetTypeCryptocurrency, both},
		"forex on its own market":     {" FOREX ", AssetTypeForex, both},
		"explicit exchange":           {"moex", AssetTypeStock, []string{"moex"}},
		"forex parked on crypto":      {MarketCrypto, AssetTypeForex, []string{MarketCrypto}},
		"crypto isolated on contract": {ContractMarket("eth", "0xabc"), AssetTypeCryptocurrency, []string{ContractMarket("eth", "0xabc")}},
	}
	for name, c := range cases {
		assert.Equal(t, c.want, SymbolNamespace(c.market, c.typ), name)
	}
}

// TestIsExchangeFiat: stablecoins are tokens, and ISO codes that are also token
// tickers on the same exchanges are not taken for cash.
func TestIsExchangeFiat(t *testing.T) {
	for _, s := range []string{"USD", "EUR", "RUB", "TRY"} {
		assert.True(t, IsExchangeFiat(s), "symbol %q", s)
	}
	for _, s := range []string{"USDT", "USDC", "BUSD", "FDUSD", "USDS", "BTC", "BOB", "SOS",
		"RON", "CAD", "BYN", "NOK", "COP", "ARS", ""} {
		assert.False(t, IsExchangeFiat(s), "symbol %q", s)
	}
}
