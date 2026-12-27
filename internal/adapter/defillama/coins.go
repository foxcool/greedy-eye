package defillama

import (
	"strings"

	"github.com/foxcool/greedy-eye/internal/adapter/internal/tonaddr"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// nativeCoin is the address the publisher writes for a chain's own coin.
const nativeCoin = "0x0000000000000000000000000000000000000000"

// priceChains maps chain names as the pools spell them to the ones the price
// feed uses, where lower-casing the name is not enough.
var priceChains = map[string]string{
	"avalanche":      "avax",
	"gnosis":         "xdai",
	"hyperliquid l1": "hyperliquid",
	"op mainnet":     "optimism",
	"zksync era":     "era",
}

// coinOf names the coin a pool takes, as the price feed knows it, or "" when the
// row does not say. The first underlying token is taken, so the same coin is used
// every day.
//
// The native address is ambiguous: a staked-ETH token issued on another chain
// carries it as well, meaning ETH and not that chain's coin. The symbol settles
// that one case.
func coinOf(row poolRow) string {
	if len(row.Underlying) == 0 || row.Underlying[0] == "" {
		return ""
	}
	token := row.Underlying[0]
	if strings.HasPrefix(token, "coingecko:") {
		return token
	}
	if token == nativeCoin && strings.Contains(strings.ToUpper(row.Symbol), "ETH") {
		return "coingecko:ethereum"
	}
	chain := strings.ToLower(row.Chain)
	if mapped, ok := priceChains[chain]; ok {
		chain = mapped
	}
	// A comma would split the request's list of coins.
	if chain == "" || strings.ContainsAny(chain+token, " ,") {
		return ""
	}
	return chain + ":" + token
}

// nativeCoins maps what the pools write for a chain's own coin, wrapped ones
// among them, to its CoinGecko id: staking protocols take the coin itself.
var nativeCoins = map[string]string{
	"ethereum:" + nativeCoin:                                 "ethereum",
	"bsc:" + nativeCoin:                                      "binancecoin",
	"avax:" + nativeCoin:                                     "avalanche-2",
	"avax:0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7":        "avalanche-2",
	"hyperliquid:0x5555555555555555555555555555555555555555": "hyperliquid",
	"solana:So11111111111111111111111111111111111111112":     "solana",
	"ton:EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c":   "the-open-network",
	"tron:TNUC9Qb1rRpS5CbWLmNMxXBjyFoydXjWFR":                "tron",
}

// ourChains maps the price feed's chain names to those of our on-chain refs,
// where they differ.
var ourChains = map[string]string{"ethereum": "eth", "avax": "avalanche", "era": "zksync"}

// CoinRef translates entity.YieldPool.Coin into the identity an asset of the
// catalogue would be bound by.
func (c *Client) CoinRef(coin string) (entity.AssetRef, bool) {
	if id, ok := nativeCoins[coin]; ok {
		return entity.AssetRef{Source: entity.SourceCoinGecko, Ref: id}, true
	}
	chain, token, ok := strings.Cut(coin, ":")
	if !ok || chain == "" || token == "" || token == nativeCoin {
		return entity.AssetRef{}, false
	}
	if chain == entity.SourceCoinGecko {
		return entity.AssetRef{Source: chain, Ref: token}, true
	}
	if ours, ok := ourChains[chain]; ok {
		chain = ours
	}
	if chain == "ton" {
		// The pools write either form of an address, refs keep the raw one.
		if token, ok = tonaddr.Raw(token); !ok {
			return entity.AssetRef{}, false
		}
	}
	return entity.AssetRef{Source: entity.OnchainSource(chain), Ref: token}, true
}

// dollarCoins are dollar-denominated tokens whose symbol does not contain USD.
var dollarCoins = map[string]bool{
	"DAI": true, "SDAI": true, "GHO": true, "SGHO": true, "FRAX": true, "SFRAX": true,
	"OUSG": true, "USAT": true, "USTB": true, "USTBL": true, "USCC": true,
}

// pegCurrency reads the currency a stablecoin is pegged to from its symbol. The
// publisher marks a pool as stable without saying to what, and a rate compared
// with another currency's risk-free rate is wrong, so a symbol that does not
// settle it gives "" rather than a guess of USD.
func pegCurrency(symbol string) string {
	s := strings.ToUpper(symbol)
	usd := strings.Contains(s, "USD") || dollarCoins[s]
	eur := strings.Contains(s, "EUR")
	switch {
	case usd && !eur:
		return "USD"
	case eur && !usd:
		return "EUR"
	default:
		return ""
	}
}
