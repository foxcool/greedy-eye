package entity

import "strings"

// StablecoinContracts are the contracts one large stablecoin is issued under, by
// our name of the chain.
type StablecoinContracts struct {
	CoinID    string // CoinGecko coin id
	Contracts map[string]string
}

// IssuedStablecoins lets a yield pool find its coin on a chain where no wallet here
// has held it, so that the contract is not bound to the asset.
//
// Every contract was read on 2026-12-27 from what the issuer itself publishes: the
// page named beside the coin. A wrong one would show a stranger's pool as the
// coin's, so a contract the issuer does not name stays out, however well known.
// Left out for that reason: bridged versions (USDC.e, Binance-Peg USDT and USDC,
// DAI outside Ethereum), USDT0, which another company issues against locked USDT,
// and USDe on chains its page does not name (Avalanche, Hyperliquid, Ink, Monad,
// Plasma, Robinhood Chain).
//
// A chain is listed when a pool of 5 million dollars or more takes the coin there,
// or a pool of any size and wallets are read on that chain.
var IssuedStablecoins = []StablecoinContracts{
	// https://tether.to/en/supported-protocols
	{CoinID: "tether", Contracts: map[string]string{
		"eth":       "0xdac17f958d2ee523a2206206994597c13d831ec7",
		"avalanche": "0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7",
		"solana":    "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB",
		"ton":       "0:b113a994b5024a16719f69139328eb759596c38a25f59028b146fecdc3621dfe",
		"tron":      "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
	}},
	// https://developers.circle.com/stablecoins/usdc-contract-addresses
	{CoinID: "usd-coin", Contracts: map[string]string{
		"eth":         "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48",
		"arbitrum":    "0xaf88d065e77c8cc2239327c5edb3a432268e5831",
		"arc":         "0x3600000000000000000000000000000000000000",
		"avalanche":   "0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e",
		"base":        "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913",
		"hyperliquid": "0xb88339cb7199b77e23db6e890353e22632ba630f",
		"ink":         "0x2d270e6886d130d724215a266106e6832161eaed",
		"linea":       "0x176211869ca2b568f2a7d4ee941e073a821ee1ff",
		"monad":       "0x754704bc059f8c67012fed69bc8a327a5aafb603",
		"optimism":    "0x0b2c639c533813f4aa9d7837caf62653d097ff85",
		"pharos":      "0xc879c018db60520f4355c26ed1a6d572cdac1815",
		"polygon":     "0x3c499c542cef5e3811e1192ce70d8cc03d5c3359",
		"solana":      "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
		"sui":         "0xdba34672e30cb065b1f93e3ab55318768fd6fef66c15942c9f7cb846e2f900e7::usdc::USDC",
		"xlayer":      "0xb6ceceab302e2e4948951ee7843fc24e92933061",
	}},
	// https://chainlog.sky.money, and for the other chains, where Sky's own bridge
	// issues it, https://github.com/sky-ecosystem/spells-mainnet (src/test/addresses_*.sol)
	// and https://github.com/sky-ecosystem/sky-oapp-oft (deployments/solana-mainnet)
	{CoinID: "usds", Contracts: map[string]string{
		"eth":      "0xdc035d45d973e3ec169d2276ddab16f1e407384f",
		"arbitrum": "0x6491c05a82219b8d1479057361ff1654749b876b",
		"base":     "0x820c137fa70c8691f0e44dc420a5e53c168921dc",
		"solana":   "USDSwr9ApdHk5bvJKMjzff41FfuX8bSxdKcR81vTwcA",
	}},
	// https://chainlog.sky.money (MCD_DAI)
	{CoinID: "dai", Contracts: map[string]string{
		"eth": "0x6b175474e89094c44da98b954eedeac495271d0f",
	}},
	// https://docs.ethena.fi/solution-design/key-addresses
	{CoinID: "ethena-usde", Contracts: map[string]string{
		"eth":       "0x4c9edd5852cd905f086c759e8383e09bff1e68b3",
		"base":      "0x5d3a1ff2b6bab83b63cd9ad0787074081a52ef34",
		"berachain": "0x5d3a1ff2b6bab83b63cd9ad0787074081a52ef34",
		"bsc":       "0x5d3a1ff2b6bab83b63cd9ad0787074081a52ef34",
		"solana":    "DEkqHyPN7GMRJ5cArtQFAWefqbZb33Hyf6s5iCwjEonT",
		"xlayer":    "0x5d3a1ff2b6bab83b63cd9ad0787074081a52ef34",
	}},
	// https://docs.paxos.com/guides/stablecoin/pyusd/mainnet
	{CoinID: "paypal-usd", Contracts: map[string]string{
		"eth":    "0x6c3ea9036406852006290770bedfcaba0e23a0e8",
		"solana": "2b1kV6DkPAnxd5ixfnxCpjxmKwqjjaYmCZfHsFu24GXo",
		"stable": "0x28f1f38a9f7db1f769a71af0a13e8bace2ab0e9f",
	}},
}

var issuedCoinIDs = func() map[AssetRef]string {
	out := map[AssetRef]string{}
	for _, coin := range IssuedStablecoins {
		for chain, contract := range coin.Contracts {
			out[AssetRef{Source: OnchainSource(chain), Ref: contract}] = coin.CoinID
		}
	}
	return out
}()

// IssuedStablecoin returns the coin id of the listed stablecoin a contract belongs
// to. It goes by the contract alone, which a counterfeit cannot copy.
func IssuedStablecoin(contract AssetRef) (coinID string, ok bool) {
	// The capitals of an EVM address are a checksum. Anywhere else case is identity.
	if len(contract.Ref) == len("0x")+40 && strings.HasPrefix(contract.Ref, "0x") {
		contract.Ref = strings.ToLower(contract.Ref)
	}
	coinID, ok = issuedCoinIDs[contract]
	return coinID, ok
}
