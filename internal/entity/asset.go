package entity

import (
	"slices"
	"strings"
	"time"
)

// NormalizeSymbol canonicalizes an asset symbol (trim + uppercase) so symbol lookups
// and the unique constraint are case-insensitive. Tickers are conventionally uppercase
// (BTC, USDC); applying this on every write keeps "usdc" and "USDC" the same asset.
func NormalizeSymbol(symbol string) string {
	return strings.ToUpper(NormalizeName(symbol))
}

// NormalizeName makes issuer-chosen text storable: Postgres text rejects a NUL
// byte and invalid UTF-8 outright, so one such token name failed the create and
// dropped a real position from the snapshot (personal-1vuy). Both become U+FFFD
// rather than vanishing — the label is hostile, not the holding, and the marker
// keeps the scam filter's invisible-rune signal alive on the stored text, which
// is all a later rescore sees.
func NormalizeName(s string) string {
	s = strings.ToValidUTF8(s, unrepresentable)
	return strings.TrimSpace(strings.ReplaceAll(s, "\x00", unrepresentable))
}

// unrepresentable stands in for a byte the database cannot store.
const unrepresentable = "\uFFFD"

// MarketCrypto is the global market for crypto assets. Crypto trades everywhere at
// once, so one asset row represents e.g. BTC regardless of which provider priced it;
// mapping to provider-native identifiers is the adapter's concern.
const MarketCrypto = "crypto"

// MarketForex is the implied market of cash: a currency is not listed anywhere,
// it is the thing listings are quoted in.
const MarketForex = "forex"

// NormalizeMarket canonicalizes a market identifier (trim + lowercase) so market
// lookups and the composite unique constraint are case-insensitive.
func NormalizeMarket(market string) string {
	return strings.ToLower(strings.TrimSpace(market))
}

// DefaultMarket returns the implied market for asset types that have a single
// global venue, or "" when the market must be provided explicitly (stocks, bonds
// and funds are listed per-exchange: nasdaq, moex, ...).
func DefaultMarket(t AssetType) string {
	switch t {
	case AssetTypeCryptocurrency:
		return MarketCrypto
	case AssetTypeForex:
		return MarketForex
	default:
		return ""
	}
}

// SymbolNamespace returns the markets a creation path searches, ignoring type,
// before it mints a row: type is a classification, so a symbol already known
// there under another type is that asset, not a new one.
//
// When market is the type's own global venue, crypto and forex are one
// namespace: a quote currency declared forex once and cryptocurrency later
// (USDT on Binance, 2026-06) would otherwise land on two markets and miss each
// other. An explicit venue (moex, nasdaq, a contract market) is its own.
func SymbolNamespace(market string, typ AssetType) []string {
	market = NormalizeMarket(market)
	if market != "" && market == DefaultMarket(typ) {
		return []string{MarketCrypto, MarketForex}
	}
	return []string{market}
}

// AssetSymbol is a simple string representation of an asset symbol.
// Kept for backward compatibility with existing code.
type AssetSymbol string

// AssetType represents the category of a financial instrument.
type AssetType int32

const (
	AssetTypeUnspecified AssetType = iota
	AssetTypeCryptocurrency
	AssetTypeStock
	AssetTypeBond
	AssetTypeCommodity
	AssetTypeForex
	AssetTypeFund
)

// Asset represents a financial instrument for storage/service layers.
// Identity is the composite (Symbol, Market, Type): the same ticker may exist
// on different markets (AAPL on nasdaq vs an AAPL token on crypto).
type Asset struct {
	ID     string
	Name   string
	Symbol string
	Type   AssetType
	// Market is the listing market/venue: "crypto" (global), "nasdaq", "moex",
	// "spbex".
	Market string
	// Quote is the quote currency where applicable ("" when not meaningful).
	Quote string
	Tags  []string
	// IdentityVerdict is the scam-filtering axis-1 judgement:
	// "unknown" | "legit" | "suspect" | "scam" | "impersonation". Empty is
	// treated as "unknown". Derives holdings.excluded for scam/impersonation.
	IdentityVerdict string
	// IdentityScore is the last automated score (0..1); nil for user verdicts
	// or never-scored assets.
	IdentityScore *float64
	// IdentitySignals maps each signal that fired to its weight, for UI
	// explainability; nil until first scored.
	IdentitySignals map[string]float64
	// VerdictSource is the verdict provenance: "heuristic" | "provider:<name>" |
	// "curated" | "user:<id>". Precedence user > provider > the rest is held by
	// the store's SetAssetVerdict; a user verdict is terminal.
	VerdictSource string
	// VerdictSetAt is when the current verdict was set; nil if never.
	VerdictSetAt *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// ExternalRefs are the asset's identities in external namespaces. It is
	// populated only on the pricing path, which needs the chain behind a
	// contract to pick the right provider platform — asking CoinGecko for a
	// Base address under the Ethereum platform spends a request on a certain
	// miss and, on an address collision, prices the token as an unrelated
	// Ethereum contract.
	//
	// Every other read leaves it nil. Treat nil as "not loaded", never as
	// "this asset has none".
	ExternalRefs []AssetExternalRef
	// RiskFlags are the asset's situational-risk flags (axis 2). Populated only
	// by the single-asset read behind the asset card; nil elsewhere means "not
	// loaded", never "this asset carries no risk".
	//
	// A flag never derives holdings.excluded and never reaches a valuation —
	// that separation is the axis: an identity verdict says the asset is not
	// real, a risk flag says real money may need acting on.
	RiskFlags []AssetRiskFlag
	// UnderlyingAssetID is the canonical asset this row is the same real thing
	// as, set by an admin; "" on a canonical or unlinked asset. Links form a
	// one-level star and group rows only: no price, verdict or holding
	// follows one.
	UnderlyingAssetID string
	// Underlying and Members are the two sides of the link, populated only by
	// the single-asset read; nil elsewhere means "not loaded".
	Underlying *Asset
	Members    []*Asset
}

// AssetExternalRef maps an asset to its identifier in an external namespace
// (an on-chain contract/mint, a provider coin id, a broker FIGI). Identity on a
// chain is the contract, not the symbol, so sync resolves a token by (Source,
// Ref) and a scam clone of a real ticker cannot merge into the real asset.
type AssetExternalRef struct {
	ID        string
	AssetID   string
	Source    string // "onchain:<chain>", "coingecko", "cmc", ...
	Ref       string // contract address, mint, coin id
	Origin    string // "auto" | "manual" | "seed"
	CreatedAt time.Time
}

// External-ref origins: who made a binding. Auto: a sync bound a ref its
// provider reported. Manual: an admin named a ref without sync authority. Seed:
// a system job bound a coin id, from the curated list or the market ranking
// (ADR-014).
//
// Origin is recorded and displayed; no rule reads it. A manual binding survives
// auto-discovery only because binding is insert-only: an existing (source, ref)
// is never replaced, whatever its origin. DeleteAssetExternalRef and MergeAssets
// treat every origin alike.
const (
	RefOriginAuto   = "auto"
	RefOriginManual = "manual"
	RefOriginSeed   = "seed"
)

// SourceCoinGecko is the external-ref namespace of CoinGecko coin ids.
const SourceCoinGecko = "coingecko"

// CoinIDSources are the namespaces IsCoinIDSource accepts, in their stored
// (lower-case) spelling.
var CoinIDSources = []string{SourceCoinGecko, "cmc"}

// IsCoinIDSource reports whether source is a namespace of provider coin ids
// ("coingecko", "cmc"). An id there names which coin an asset IS, so it is
// authored by a curated list, the market ranking or an admin, never by an
// account sync (ADR-014).
func IsCoinIDSource(source string) bool {
	return slices.Contains(CoinIDSources, strings.ToLower(strings.TrimSpace(source)))
}

// OnchainSource builds the external-ref source namespace for a chain's
// contract/mint space, keeping the same address on two chains distinct.
func OnchainSource(chain string) string {
	return OnchainPrefix + strings.ToLower(strings.TrimSpace(chain))
}

// OnchainPrefix starts both an on-chain ref source ("onchain:<chain>") and a
// contract market ("onchain:<chain>/<address>"). It is the one spelling of the
// rule; the store builds its SQL predicates from it.
const OnchainPrefix = "onchain:"

// ChainFromOnchainSource extracts the chain from an "onchain:<chain>" ref
// source; ok is false for any other namespace (coingecko, broker ID spaces).
func ChainFromOnchainSource(source string) (chain string, ok bool) {
	chain, ok = strings.CutPrefix(strings.ToLower(strings.TrimSpace(source)), OnchainPrefix)
	return chain, ok && chain != ""
}

// InOnchainNamespace reports whether a ref source claims the onchain namespace,
// with or without a chain, so a chainless "onchain:" can be refused rather than
// stored under a prefix the store would read as onchain.
func InOnchainNamespace(source string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(source)), OnchainPrefix)
}

// ContractMarket is the market of an asset row that stands for one specific
// unverified contract rather than for the global instrument. A token whose
// contract no provider lists cannot be proven to be the ticker it claims, so it
// gets its own identity instead of merging into the real asset and inheriting
// its price (personal-c3b). The contract is the discriminator because nothing
// else distinguishes a counterfeit: name, ticker and even the balance can be
// copied from the genuine position.
func ContractMarket(chain, address string) string {
	return NormalizeMarket(OnchainSource(chain) + "/" + address)
}

// IsContractMarket reports whether a market names one specific contract rather
// than a venue an authority assigns listings on.
//
// The distinction matters wherever an asset has to be trusted rather than merely
// found. A contract market is minted by whoever pays the gas, so a row on one
// stands for a token nobody has vouched for — fine as an identity for a holding,
// never acceptable as a quote currency, which every valuation resolves against.
func IsContractMarket(market string) bool {
	return strings.HasPrefix(NormalizeMarket(market), OnchainPrefix)
}

// IsListedVenue reports whether a market names an exchange that publishes its
// own instrument catalogue — moex, spbex, nasdaq — as opposed to the global
// crypto market, the implied forex market, or one contract's own market.
//
// What it buys is trust in the instrument's TEXT. On a listed venue the symbol
// and the name are written by the exchange and the position binds to the venue's
// own identifier (a FIGI), so the spelling is not a claim the holder makes about
// what the asset is — the identity is already established by something stronger.
// Everywhere else the name is minted by whoever created the token, and its
// spelling is the only thing standing between a lookalike and the real asset.
//
// Defined by exclusion rather than by a list of venues, so a venue we start
// syncing tomorrow is covered the day its market name lands, and so the
// contract markets — which outnumber the venues by three orders of magnitude —
// can never pass for one.
func IsListedVenue(market string) bool {
	switch NormalizeMarket(market) {
	case "", MarketCrypto, MarketForex:
		return false
	}
	return !IsContractMarket(market)
}

// exchangeFiat are the national currencies a crypto exchange holds as cash:
// the codes of its fiat gateways and P2P desks. A curated list rather than all
// of ISO 4217, because an exchange ticker is a claim, and several ISO codes are
// also token tickers listed on the same exchanges (BOB, SOS, TOP, ALL): taking
// those for cash would price a memecoin as a currency. Checked against the
// Gate.io and Binance spot listings on 2026-12-03, which also took out RON
// (Ronin), CAD (Caduceus), BYN (NBX), NOK and COP (tokenised shares) and ARS
// (delisted, still holdable): a Ronin balance would otherwise be valued in lei.
// Stablecoins (USDT, USDC, FDUSD) are tokens, not cash, and are deliberately
// absent.
//
// A code missing here is declared cryptocurrency, and the catalogue's type
// guard still lands it on an existing forex row; the cost is a reported
// mismatch, not a wrong asset.
//
// Not shared with the T-Invest adapter's settlementCurrencies (what that broker
// settles in; no token-ticker clash there) or the CBR adapter's feedCurrencies
// (what that feed can price, including codes here dropped as token tickers).
var exchangeFiat = map[string]bool{
	"USD": true, "EUR": true, "GBP": true, "CHF": true, "JPY": true,
	"CNY": true, "HKD": true, "SGD": true, "KRW": true, "AUD": true,
	"NZD": true, "RUB": true, "UAH": true, "KZT": true, "TRY": true,
	"PLN": true, "CZK": true, "HUF": true, "SEK": true, "DKK": true,
	"BRL": true, "MXN": true, "ZAR": true, "NGN": true, "INR": true,
	"IDR": true, "VND": true, "THB": true, "PHP": true, "AED": true,
}

// IsExchangeFiat reports whether an exchange balance's ticker is a national
// currency rather than a token, so a sync declares it forex, not crypto.
func IsExchangeFiat(symbol string) bool {
	return exchangeFiat[symbol]
}

// PriceBinding is what a price source declares it may price: a price lands on
// an asset only through a binding the source can vouch for (personal-avm.1).
//
// Two kinds, because there are two kinds of listing. Where the market is a
// venue or the forex market, (symbol, market, type) already names one
// instrument, so the market is the binding and nothing needs storing. On the
// global crypto market a ticker is a claim, not a listing: the venue's own id
// is the listing, assigned by discovery, so RefSource names the
// namespace an asset must be bound in before a price from this source may land.
//
// The handler enforces it, not the adapter: an adapter is never handed an asset
// its binding does not admit.
type PriceBinding struct {
	// Markets admits assets whose market is one of these.
	Markets []string
	// ContractMarkets admits assets on one contract's own market (onchain:...).
	ContractMarkets bool
	// RefSource, when set, admits an asset to pricing only once it carries a ref
	// in this namespace. Unbound assets of an admitted market still reach
	// discovery, which is where such a ref comes from.
	RefSource string
}

// Admits reports whether the asset's market is one this binding speaks for.
func (b PriceBinding) Admits(a *Asset) bool {
	if a == nil {
		return false
	}
	if b.ContractMarkets && IsContractMarket(a.Market) {
		return true
	}
	return slices.Contains(b.Markets, NormalizeMarket(a.Market))
}

// Bound reports whether the asset may be priced: admitted, and carrying a ref
// in RefSource when the binding names one.
func (b PriceBinding) Bound(a *Asset) bool {
	if !b.Admits(a) {
		return false
	}
	if b.RefSource == "" {
		return true
	}
	return slices.ContainsFunc(a.ExternalRefs, func(r AssetExternalRef) bool { return r.Source == b.RefSource })
}

// AssetRiskFlag is a situational-risk flag on a real asset (scam-filtering
// axis 2): exploit, depeg, freeze, delisting, sanctions. Unlike an identity
// verdict it does not exclude the asset from sums — the value is real. ReviewAt
// bounds a temporary flag so it does not hang forever.
type AssetRiskFlag struct {
	ID         string
	AssetID    string
	Kind       string
	Note       string
	ActionHint string
	ReviewAt   *time.Time
	SetBy      string
	CreatedAt  time.Time
}
