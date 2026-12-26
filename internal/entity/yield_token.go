package entity

import (
	"maps"
	"slices"
)

// YieldToken is a token whose holder already earns what a pool pays: staked ETH,
// a savings token. The publisher of rates does not state it, so it is listed here.
type YieldToken struct {
	// Protocol and PoolSymbol name the pools whose rate the token earns, as the
	// publisher of rates spells them. The symbol picks among one protocol's pools
	// and is never compared with an asset's.
	Protocol, PoolSymbol string
	// CoinID is the CoinGecko coin id and Contracts the token's contracts, by our
	// name of the chain. Either identifies the asset.
	CoinID    string
	Contracts map[string]string
}

// EarnsFrom reports whether the token's holder earns the rate of the pool.
func (t YieldToken) EarnsFrom(p YieldPool) bool {
	return t.Protocol == p.Protocol && t.PoolSymbol == p.Symbol
}

// YieldTokens are the large ones only. A token missing here is shown as one of
// which nothing is known, never as one that earns nothing.
//
// Contracts are those CoinGecko listed at https://www.coingecko.com/en/coins/<CoinID>,
// checked on 2026-12-26 against the protocol's own documents, its bridge or a block
// explorer. A wrong one would call a stranger's token earning, so check a new one the
// same way. The daily record logs an entry that matches no pool any more.
var YieldTokens = []YieldToken{
	{Protocol: "lido", PoolSymbol: "STETH", CoinID: "staked-ether", Contracts: map[string]string{
		"eth": "0xae7ab96520de3a18e5e111b5eaab095312d7fe84",
	}},
	{Protocol: "lido", PoolSymbol: "STETH", CoinID: "wrapped-steth", Contracts: map[string]string{
		"eth": "0x7f39c581f595b53c5cb19bd0b3f8da6c935e2ca0",
	}},
	{Protocol: "binance-staked-eth", PoolSymbol: "WBETH", CoinID: "wrapped-beacon-eth", Contracts: map[string]string{
		"eth": "0xa2e3356610840701bdf5611a53974510ae27e2e1",
		"bsc": "0xa2e3356610840701bdf5611a53974510ae27e2e1",
	}},
	{Protocol: "ether.fi-stake", PoolSymbol: "WEETH", CoinID: "wrapped-eeth", Contracts: map[string]string{
		"eth":       "0xcd5fe23c85820f7b72d0926fc9b05b43e359b7ee",
		"base":      "0x04c0599ae5a44757c0af6f9ec3b93da8976c150a",
		"optimism":  "0x5a7facb970d094b6c7ff1df0ea68d99e6e73cbff",
		"linea":     "0x1bf74c010e6320bab11e2e5a532b5ac15e0b8aa6",
		"bsc":       "0x04c0599ae5a44757c0af6f9ec3b93da8976c150a",
		"avalanche": "0xa3d68b74bf0528fdd07263c60d6488749044914b",
	}},
	{Protocol: "rocket-pool", PoolSymbol: "RETH", CoinID: "rocket-pool-eth", Contracts: map[string]string{
		"eth":      "0xae78736cd615f374d3085123a210448e74fc6393",
		"base":     "0xb6fe221fe9eef5aba221c348ba20a1bf5e73624c",
		"arbitrum": "0xec70dcb4a1efa46b8f2d97c310c9c4790ba5ffa8",
		"optimism": "0x9bcef72be871e61ed4fbbc7630889bee758eb81d",
		"polygon":  "0x0266f4f08d82372cf0fcbccc0ff74309089c74d1",
	}},
	{Protocol: "kelp", PoolSymbol: "RSETH", CoinID: "kelp-dao-restaked-eth", Contracts: map[string]string{
		"eth":       "0xa1290d69c65a6fe4df752f95823fae25cb99e5a7",
		"base":      "0x1bc71130a0e39942a7658878169764bbd8a45993",
		"arbitrum":  "0x4186bfc76e2e237523cbc30fd220fe055156b41f",
		"optimism":  "0x4186bfc76e2e237523cbc30fd220fe055156b41f",
		"linea":     "0x4186bfc76e2e237523cbc30fd220fe055156b41f",
		"avalanche": "0xc430c78da6e4af49bd115f0329d154bb135f1363",
	}},
	{Protocol: "coinbase-wrapped-staked-eth", PoolSymbol: "CBETH", CoinID: "coinbase-wrapped-staked-eth", Contracts: map[string]string{
		"eth":      "0xbe9895146f7af43049ca1c1ae358b0541ea49704",
		"base":     "0x2ae3f1ec7f1f5012cfeab0185bfc7aa3cf0dec22",
		"arbitrum": "0x1debd73e752beaf79865fd6446b0c970eae7732f",
		"optimism": "0xaddb6a0412de1ba0f936dcaeb8aaa24578dcf3b2",
		"polygon":  "0x4b4327db1600b8b1440163f667e199cef35385f5",
	}},
	{Protocol: "jito-liquid-staking", PoolSymbol: "JITOSOL", CoinID: "jito-staked-sol", Contracts: map[string]string{
		"base":   "0x97be14dd8f994a5364573bc035d85309e7cb34de",
		"solana": "J1toso1uCk3RLmjorhTtrVwY9HJ7X8V9yYac6Y7kGCPn",
	}},
	{Protocol: "binance-staked-sol", PoolSymbol: "BNSOL", CoinID: "binance-staked-sol", Contracts: map[string]string{
		"solana": "BNso1VUJnh4zcfpZa6986Ea66P6TCp59hvtNJ8b1X85",
	}},
	{Protocol: "jupiter-staked-sol", PoolSymbol: "JUPSOL", CoinID: "jupiter-staked-sol", Contracts: map[string]string{
		"solana": "jupSoLaHXQiZZTSfEWMTRRgpnyFm8f6sZdosWBjx93v",
	}},
	{Protocol: "marinade-liquid-staking", PoolSymbol: "MSOL", CoinID: "msol", Contracts: map[string]string{
		"solana": "mSoLzYCxHdYgdzU16g5QSh3i5K3z3KZK7ytfqcJm7So",
	}},
	{Protocol: "benqi-staked-avax", PoolSymbol: "SAVAX", CoinID: "benqi-liquid-staked-avax", Contracts: map[string]string{
		"avalanche": "0x2b2c81e08f1af8835a78bb2a90ae924ace0ea4be",
	}},
	{Protocol: "tonstakers-lsd", PoolSymbol: "TSTON", CoinID: "tonstakers", Contracts: map[string]string{
		"ton": "0:bdf3fa8098d129b54b4f73b5bac5d1e1fd91eb054169c3916dfc8ccd536d1000",
	}},
	{Protocol: "sky-lending", PoolSymbol: "SUSDS", CoinID: "susds", Contracts: map[string]string{
		"eth":      "0xa3931d71877c0e7a3148cb7eb4463524fec27fbd",
		"base":     "0x5875eee11cf8398102fdad704c9e96607675467a",
		"arbitrum": "0xddb46999f8891663a8f2828d25298f70416d7610",
		"optimism": "0xb5b2dc7fd34c249f4be7fb1fcea07950784229e0",
	}},
	{Protocol: "sky-lending", PoolSymbol: "SDAI", CoinID: "savings-dai", Contracts: map[string]string{
		"eth":      "0x83f20f44975d03b1b09e64809b757c47f942beea",
		"base":     "0x99ac4484e8a1dbd6a185380b3a811913ac884d87",
		"optimism": "0x2218a117083f5b482b0bb821d27056ba9c04b1d3",
	}},
	{Protocol: "ethena-usde", PoolSymbol: "SUSDE", CoinID: "ethena-staked-usde", Contracts: map[string]string{
		"eth":       "0x9d39a5de30e57443bff2a8307a4256c8797a3497",
		"base":      "0x211cc4dd073734da055fbf44a2b4667d5e5fe5d2",
		"arbitrum":  "0x211cc4dd073734da055fbf44a2b4667d5e5fe5d2",
		"optimism":  "0x211cc4dd073734da055fbf44a2b4667d5e5fe5d2",
		"linea":     "0x211cc4dd073734da055fbf44a2b4667d5e5fe5d2",
		"bsc":       "0x211cc4dd073734da055fbf44a2b4667d5e5fe5d2",
		"avalanche": "0x211cc4dd073734da055fbf44a2b4667d5e5fe5d2",
		"solana":    "Eh6XEPhSwoLv5wFApukmnaVSHQ6sAnoD9BmgmwQoN2sN",
		"ton":       "0:d0e545323c7acb7102653c073377f7e3c67f122eb94d430a250739f109d4a57d",
	}},
	{Protocol: "maple", PoolSymbol: "USDC", CoinID: "syrupusdc", Contracts: map[string]string{
		"eth":      "0x80ac24aa929eaf5013f6436cda2a7ba190f5cc0b",
		"base":     "0x660975730059246a68521a3e2fbd4740173100f5",
		"arbitrum": "0x41ca7586cc1311807b4605fbb748a3b8862b42b5",
		"solana":   "AvZZF1YaZDziPY2RCK4oJrRVrbN3mTD9NL24hPeaZeUj",
	}},
	{Protocol: "maple", PoolSymbol: "USDT", CoinID: "syrupusdt", Contracts: map[string]string{
		"eth": "0x356b8d89c1e1239cbbb9de4815c39a1474d5ba7d",
		"bsc": "0x8e9d4cea39299323fe8eda678cad449718556c4e",
	}},
}

// plainCoins are coins that pay their holder nothing by being held, by CoinGecko
// coin id, beside the listed stablecoins.
var plainCoins = []string{
	"ethereum", "weth", "solana", "the-open-network", "binancecoin", "tron",
	"avalanche-2", "hyperliquid", "chainlink", "usds",
}

// PlainCoinIDs are the coins known to pay nothing by themselves. A coin that is not
// here is not known to earn: most are simply not listed.
func PlainCoinIDs() []string {
	return slices.Concat(slices.Collect(maps.Keys(stablecoinPegs)), plainCoins)
}

// AssetRef is an identity in an external namespace, as in AssetExternalRef.
type AssetRef struct{ Source, Ref string }

// BoundAsset is the catalogue row an AssetRef is bound to.
type BoundAsset struct {
	Ref     AssetRef
	AssetID string
	// CanonicalID is the asset the row is linked to, or the row itself.
	CanonicalID string
}
