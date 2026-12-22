package defillama

import "strings"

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

// stakedCoin names the coin a staking pool's size can be counted in, as the
// price feed knows it, or "" when the row does not say. The first underlying
// token is taken, so the same coin is used every day.
//
// The native address is ambiguous: a staked-ETH token issued on another chain
// carries it as well, meaning ETH and not that chain's coin. The symbol settles
// that one case.
func stakedCoin(row poolRow) string {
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
