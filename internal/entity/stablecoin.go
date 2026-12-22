package entity

// stablecoinPegs are the stablecoins one unit of which may stand for one unit
// of the currency it is pegged to, by CoinGecko coin id. Curated like the coin
// ids themselves (ADR-014): an id says which coin an asset is because a person
// or the curated list bound it, while a ticker is a claim any counterfeit makes.
//
// Listed: coins redeemable for reserves and long on the market, Dai among them
// although crypto backs part of it. Left out on purpose: algorithmic and
// synthetic ones (frax, usdd, ethena-usde), those that trade off par by design
// or lack of reserves (liquity-usd, true-usd), and usds, which is too new.
//
// Being listed is not being priced: a stored price always says more than a peg.
var stablecoinPegs = map[string]string{
	"tether":            "USD",
	"usd-coin":          "USD",
	"dai":               "USD",
	"binance-usd":       "USD",
	"first-digital-usd": "USD",
	"gemini-dollar":     "USD",
	"paxos-standard":    "USD",
	"paypal-usd":        "USD",
}

// StablecoinPeg returns the symbol of the currency a CoinGecko coin id is
// pegged to, and false for a coin that is not a listed stablecoin.
func StablecoinPeg(coinID string) (string, bool) {
	currency, ok := stablecoinPegs[coinID]
	return currency, ok
}
