// Package marketdepth answers two questions about a quote: can THIS position
// leave through the market behind the print (Illiquid, the valuation gate), and
// is there a market behind it at all (Thin, the price sweep's coverage check)?
//
// It exists because MNEP (Minereum Polygon) stood second in the dev portfolio at
// $4,175 — 300,000 airdropped units times a real CoinGecko price — while its whole
// market turned over $40,655 a day. Nothing was wrong by the system's own rules:
// the token was correctly identified, correctly priced, and correctly summed. The
// lie was in calling that print a valuation.
package marketdepth

import (
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
)

// MinVolume is the 24h volume, in quote-asset units, below which a print stops
// counting as a market. Only the price sweep reads it now (Thin): a valuation
// judges the position against the market instead (Illiquid).
//
// Chosen from the dev catalogue measured on 2026-08-02 (personal-6ae.1), not
// guessed: across 66 held assets the volume distribution is bimodal and the
// $100k–1M bucket is EMPTY (7 assets under $1k, 2 under $10k, 5 under $100k,
// then nothing until 27 assets over $1M). Any threshold inside that gap separates
// the same 14 assets; $100k is its lower edge, so it excludes the fewest.
const MinVolume = 100_000

var minVolume = decimal.NewFromInt(MinVolume)

// maxPositionShare is the largest share of a day's turnover a position may be
// and still be valued at the print.
//
// The floor above cut by the size of the MARKET and could not see the position:
// TSTON ($196 against $95.9k a day, 0.20%) and HDX ($295 against $48.7k, 0.6%)
// left the prod total although either market absorbs them in minutes, while a
// wrong binding over a deep pair (GAS on dev: $4.07M of tokens against $1.69M a
// day, 241%) passed it. Measured on 2026-12-04 over every held asset with a
// reported volume (personal-4lsz; 96 on prod, 109 on dev): real positions stop
// at 1.5% (ACT on dev, $9,053 against $604k); above that the junk starts —
// CHI 1.7% and YFIB 4.0% at a few cents each, RADAR 7.96%, MNEP 20.5% ($8,351
// against $40.7k), GAS 241%. 5% sits above every real position and below every
// piece of junk worth more than cents (ADR-009, amended).
// What it lets through is bounded by construction: a position that passes is
// worth at most 5% of a day's turnover.
var maxPositionShare = decimal.RequireFromString("0.05")

// Illiquid reports whether a position worth position (in the quote asset) is
// too large a share of the market behind p to be valued at p. rate converts
// p's own base into the quote asset, as for Thin.
//
// The position is the owner's whole holding of the asset, not one row of it:
// judged per row, a stake split across wallets passes in pieces.
//
// No reported volume is no claim, exactly as for Thin. A reported non-positive
// volume fails any position worth something.
func Illiquid(p *apiv1.Price, rate, position decimal.Decimal) bool {
	volume, ok := reportedVolume(p, rate)
	if !ok {
		return false
	}
	return position.GreaterThan(volume.Mul(maxPositionShare))
}

// Thin reports whether the market behind p is too small to treat its price as a
// valuation. rate converts p's own base asset into the quote asset the total is
// expressed in (decimal.NewFromInt(1) on the direct path), because volume is
// denominated in the base the asset actually trades in.
//
// A price with NO reported volume is NOT thin. Absence of evidence is not evidence
// of absence: the 11 no-volume assets on dev are mostly Aave receipt tokens (aUSDC,
// aETHUSDC, aWETH) — real money that has no market of its own by construction, and
// a gate keyed on "volume missing" would report them as unknown.
//
// A reported non-positive volume does count as thin. Nothing writes zero any more
// (coingecko.reported), but rows written before that and providers that never
// promised anything are not trusted to be clean.
func Thin(p *apiv1.Price, rate decimal.Decimal) bool {
	volume, ok := reportedVolume(p, rate)
	return ok && volume.LessThan(minVolume)
}

// reportedVolume is p's 24h volume in the quote asset; ok is false when p
// reports none or reports something unparseable, which is the same claim:
// we know nothing about the market.
func reportedVolume(p *apiv1.Price, rate decimal.Decimal) (decimal.Decimal, bool) {
	if p == nil || p.Volume == nil {
		return decimal.Zero, false
	}
	raw, err := decimal.NewFromString(*p.Volume)
	if err != nil {
		return decimal.Zero, false
	}
	return raw.Shift(-entity.DecI32(p.Decimals)).Mul(rate), true
}
