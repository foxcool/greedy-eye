// Package quoting answers one question about an asset: what is it worth per
// token in a given quote currency, and which stored price row says so?
//
// It is the one implementation of that rule, shared by the portfolio total and
// the heatmap so the two cannot answer differently. A sibling of pricefresh and
// marketdepth: one small package carrying one pricing rule, reading a narrow
// port rather than a service client. See ADR-010 for why the base of a pair is
// not the currency of a total.
package quoting

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/marketdepth"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/shopspring/decimal"
)

// PriceReader is the one thing this package needs from market data: the latest
// stored price of an asset, either in a named base or in whatever base it was
// last quoted in. Both *marketdata.Handler (monolith) and
// apiv1connect.MarketDataServiceClient (microservice) satisfy it as-is, which is
// why the callers pass their own client straight in.
type PriceReader interface {
	GetLatestPrice(context.Context, *connect.Request[apiv1.GetLatestPriceRequest]) (*connect.Response[apiv1.Price], error)
}

// AssetResolver is the second thing this package needs from market data: the
// catalogue row a quote currency names. Satisfied by the same clients as
// PriceReader.
type AssetResolver interface {
	GetAsset(context.Context, *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error)
}

// ResolveQuote turns the asset a valuation is expressed in — a ticker from the
// valuation policy, or an ID named by the request — into the UUID stored price
// rows are keyed by.
//
// Call it ONCE per valuation, not once per holding. A price carries
// base_asset_id as a UUID while the policy stores a symbol, so an unresolved
// quote never equals the base of any row: every asset would take the cross-rate
// path, spend two lookups discovering there is no USD/USD rate, and only then
// find the direct quote it already had. Resolving up front also moves the
// failure to where it can be read — an unknown display currency fails the
// request naming itself, instead of turning every holding into NO_QUOTE, which
// says "nobody priced these" about a catalogue that priced them all.
func ResolveQuote(ctx context.Context, r AssetResolver, quoteAsset string) (string, error) {
	resp, err := r.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: quoteAsset}))
	if err != nil {
		return "", err
	}
	return resp.Msg.Id, nil
}

// dollarSymbol is the currency most sources and every stored central bank rate
// quote in, which makes it the one currency others meet through.
const dollarSymbol = "USD"

// Currencies is what a valuation is made in: the asset it is expressed in, and the
// dollar that prices in a third currency are converted through. Dollar is empty
// when nothing is to be: the valuation is in dollars, or the catalogue has none.
type Currencies struct {
	Quote, Dollar string
}

// ResolveCurrencies is ResolveQuote for a valuation that prices holdings. In
// dollars it is the same single read, so a valuation there has nothing more to
// fail on. Call it once per valuation.
func ResolveCurrencies(ctx context.Context, r AssetResolver, quoteAsset string) (Currencies, error) {
	resp, err := r.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: quoteAsset}))
	if err != nil {
		return Currencies{}, err
	}
	in := Currencies{Quote: resp.Msg.GetId()}
	if resp.Msg.GetType() == apiv1.AssetType_ASSET_TYPE_FOREX && resp.Msg.GetSymbol() == dollarSymbol {
		return in, nil
	}
	dollarID, err := ResolveQuote(ctx, r, dollarSymbol)
	if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return Currencies{}, err
	}
	if dollarID != in.Quote {
		in.Dollar = dollarID
	}
	return in, nil
}

// Quote is one usable way to express an asset in the quote currency: the price
// row it rests on, the rate converting that row's base, the per-token value that
// falls out, and the base itself — the heatmap reads change in the pair the
// asset actually trades in.
type Quote struct {
	Unit   decimal.Decimal
	Row    *apiv1.Price
	Rate   decimal.Decimal
	BaseID string
	// ValueBase is the price in its own base, before conversion; change is
	// computed there so a moving cross rate does not read as a moving asset.
	// The portfolio total ignores it — two fields are cheaper than two
	// implementations.
	ValueBase decimal.Decimal
}

// Candidates collects every way this asset can be expressed in quoteAssetID: the
// identity price when it IS the quote asset, its own freshest print converted
// from whatever pair it trades in, and a price quoted straight in the quote
// asset. They are the same row whenever the
// freshest print is already in the quote asset, and then there is only one
// candidate and nothing to choose between.
//
// dollarID (see Currencies) lets a valuation in another currency use what one
// in dollars uses: a base with no rate of its own to the quote asset is converted
// through the dollar, and the asset's price in dollars is a candidate too. Empty,
// neither is done.
//
// When nothing comes back, the second return says which absence it is. An asset
// nobody has priced (NoQuote) and one priced in a base this valuation cannot
// convert from (NoCrossRate) look identical in a total and ask for opposite
// work: coverage for the asset in the first case, a single missing rate in the
// second. Collapsing them hid a live failure for months — see NoCrossRate.
func Candidates(ctx context.Context, r PriceReader, log *slog.Logger, assetID, quoteAssetID, dollarID string) ([]Quote, Outcome, error) {
	one := decimal.NewFromInt(1)

	// An asset is worth one of itself. When the holding IS the display
	// currency there is no source to ask and no quote to wait for, so the
	// answer comes before any lookup.
	//
	// Latent until cash arrived: a wallet holds tokens and an exchange holds
	// crypto balances, so the display currency was never a position. Broker
	// sync brings cash in, and the USD rows fell out of a USD total reported as
	// "no source has ever answered" — a statement about coverage that cannot be
	// true of the currency the total is denominated in (personal-v2a1). A
	// holding in a DIFFERENT currency is untouched: that is a real rate, and it
	// already works.
	//
	// No Row, deliberately: nothing observed this, so it dates nothing and the
	// market-depth gate has nothing to read. Both readers already treat a
	// rowless quote that way — pricefresh.QuotedAt and marketdepth.Thin are
	// nil-safe, and the total skips a zero timestamp when dating itself.
	if assetID != "" && assetID == quoteAssetID {
		return []Quote{{Unit: one, Rate: one, BaseID: quoteAssetID, ValueBase: one}}, Priced, nil
	}

	if assetID != "" && assetID == dollarID {
		return dollarItself(ctx, r, log, dollarID, quoteAssetID)
	}

	var out []Quote
	missing := NoQuote

	baseID, value, row, ok, err := LatestAnyBase(ctx, r, log, assetID)
	if err != nil {
		return nil, NoQuote, err
	}
	direct := ok && baseID == quoteAssetID
	switch {
	case direct:
		out = append(out, Quote{Unit: value, Row: row, Rate: one, BaseID: baseID, ValueBase: value})
	case ok:
		rate, hasRate, err := rateThrough(ctx, r, log, baseID, quoteAssetID, dollarID)
		if err != nil {
			return nil, NoQuote, err
		}
		if hasRate {
			out = append(out, Quote{Unit: value.Mul(rate), Row: row, Rate: rate, BaseID: baseID, ValueBase: value})
		} else {
			// The asset IS quoted; only the conversion is missing. Provisional:
			// a price quoted straight in the quote asset, found below, still
			// prices it and clears this.
			missing = NoCrossRate
		}
	}

	if !direct {
		unit, row, ok, err := RealPrice(ctx, r, log, assetID, quoteAssetID)
		if err != nil {
			return nil, NoQuote, err
		}
		if ok {
			out = append(out, Quote{Unit: unit, Row: row, Rate: one, BaseID: quoteAssetID, ValueBase: unit})
		}
	}
	if ok && !direct && dollarID != "" && baseID != dollarID {
		inDollars, err := dollarPrice(ctx, r, log, assetID, quoteAssetID, dollarID)
		if err != nil {
			return nil, NoQuote, err
		}
		out = append(out, inDollars...)
	}
	if len(out) > 0 {
		return out, Priced, nil
	}
	return nil, missing, nil
}

// dollarItself is what a dollar is worth in the quote asset. Its rate is stored
// the other way round, as the price of every other currency in dollars, so that
// price is inverted; the row kept is the observation's date and nothing more,
// its figures being of the other asset.
func dollarItself(ctx context.Context, r PriceReader, log *slog.Logger, dollarID, quoteAssetID string) ([]Quote, Outcome, error) {
	one := decimal.NewFromInt(1)
	unit, row, ok, err := RealPrice(ctx, r, log, dollarID, quoteAssetID)
	if err != nil {
		return nil, NoQuote, err
	}
	if !ok {
		inverse, of, found, err := RealPrice(ctx, r, log, quoteAssetID, dollarID)
		if err != nil || !found || inverse.IsZero() {
			return nil, NoQuote, err
		}
		unit, row = one.Div(inverse), &apiv1.Price{Timestamp: of.GetTimestamp()}
	}
	return []Quote{{Unit: unit, Row: row, Rate: one, BaseID: quoteAssetID, ValueBase: unit}}, Priced, nil
}

// dollarPrice is the asset's price in dollars converted to the quote asset, or
// nothing when it has none or the dollar has no rate.
func dollarPrice(ctx context.Context, r PriceReader, log *slog.Logger, assetID, quoteAssetID, dollarID string) ([]Quote, error) {
	value, row, ok, err := RealPrice(ctx, r, log, assetID, dollarID)
	if err != nil || !ok {
		return nil, err
	}
	rate, ok, err := CrossRate(ctx, r, log, dollarID, quoteAssetID)
	if err != nil || !ok {
		return nil, err
	}
	return []Quote{{Unit: value.Mul(rate), Row: row, Rate: rate, BaseID: dollarID, ValueBase: value}}, nil
}

// Freshest picks the most recently observed candidate. A quote with no timestamp
// sorts oldest: it cannot claim currency it never stated.
//
// Ordering by recency rather than by path is a correction: a direct quote used to
// win over a converted one, so a single stale direct row shadowed every fresher
// row in the catalogue, permanently.
//
// Panics on an empty slice; callers check Candidates for emptiness first, which
// is the unpriced case and has its own answer.
func Freshest(candidates []Quote) Quote {
	best := candidates[0]
	for _, c := range candidates[1:] {
		if pricefresh.QuotedAt(c.Row).After(pricefresh.QuotedAt(best.Row)) {
			best = c
		}
	}
	return best
}

// AnyThin reports whether any candidate's market is too small for a position
// of quantity tokens (real units) to be valued at it.
//
// A quote that survives selection still has to have a market able to take the
// position: MNEP priced $4,175 of airdropped tokens off a $40k/day market until
// this gate existed. It reads EVERY candidate that reports a volume, not only
// the one whose number is used, because the freshest row is not always the one
// carrying the evidence: a source may quote a pair without measuring it, and
// letting that row displace one that says "$40k a day" would disarm ADR-009 by
// accident. The position is valued at each candidate's own unit price and its
// volume converted with that candidate's rate, since volume is denominated in
// the candidate's own base.
//
// quantity is what the owner would have to sell of the asset (see Positions), so
// the answer is the same in every view of it: a total, a map and the unpriced list
// cannot disagree about one position.
//
// Being an OR, the gate can only tighten as sources start reporting: an asset
// whose book is thin on one venue and deep on another now leaves the total. That
// is the intended direction — the question is whether THIS position can be
// realised, not whether some market for it exists somewhere.
func AnyThin(candidates []Quote, quantity decimal.Decimal) (Quote, bool) {
	for _, c := range candidates {
		if marketdepth.Illiquid(c.Row, c.Rate, quantity.Mul(c.Unit)) {
			return c, true
		}
	}
	return Quote{}, false
}

// Positions is how many tokens (real units) of each asset one owner holds, the
// quantity AnyThin judges a market against.
type Positions map[string]decimal.Decimal

// SumPositions adds up holdings per asset. Which holdings count is the caller's
// choice: see ownerPositions of the portfolio service.
func SumPositions(holdings []*entity.Holding) Positions {
	out := Positions{}
	for _, h := range holdings {
		out[h.AssetID] = out[h.AssetID].Add(h.Amount.Shift(-entity.DecI32(h.Decimals)))
	}
	return out
}

// CrossRate returns how many units of quoteID one unit of baseID is worth, using
// a direct baseID/quoteID price or, failing that, the inverse quoteID/baseID
// price.
//
// The price rows are discarded on purpose: a currency pair is not subject to the
// market-depth gate, which applies to the asset's own quote. Judging the rate
// would take down everything priced through it.
func CrossRate(ctx context.Context, r PriceReader, log *slog.Logger, baseID, quoteID string) (decimal.Decimal, bool, error) {
	if rate, _, ok, err := RealPrice(ctx, r, log, baseID, quoteID); err != nil || ok {
		return rate, ok, err
	}
	inv, _, ok, err := RealPrice(ctx, r, log, quoteID, baseID)
	if err != nil || !ok || inv.IsZero() {
		return decimal.Zero, false, err
	}
	return decimal.NewFromInt(1).Div(inv), true, nil
}

// rateThrough is CrossRate and, when the two currencies have no rate to each
// other, the rate of the base in dollars times the dollar's in the quote asset.
// Two steps and no more, so there is no path to search and no cycle. A stablecoin
// goes by its own stored rate to the dollar, off its peg or not; without one, or
// without the dollar's, there is no rate.
func rateThrough(ctx context.Context, r PriceReader, log *slog.Logger, baseID, quoteID, dollarID string) (decimal.Decimal, bool, error) {
	rate, ok, err := CrossRate(ctx, r, log, baseID, quoteID)
	if err != nil || ok || dollarID == "" || baseID == dollarID {
		return rate, ok, err
	}
	toDollar, ok, err := CrossRate(ctx, r, log, baseID, dollarID)
	if err != nil || !ok {
		return decimal.Zero, false, err
	}
	dollar, ok, err := CrossRate(ctx, r, log, dollarID, quoteID)
	return toDollar.Mul(dollar), ok, err
}

// LatestAnyBase returns the asset's most recent price regardless of base, as the
// base asset ID, the real-unit value and the price row it came from. ok is false
// when no price exists.
func LatestAnyBase(ctx context.Context, r PriceReader, log *slog.Logger, assetID string) (string, decimal.Decimal, *apiv1.Price, bool, error) {
	resp, err := r.GetLatestPrice(ctx, connect.NewRequest(&apiv1.GetLatestPriceRequest{
		AssetId: assetID, // BaseAssetId omitted → latest in any base
	}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return "", decimal.Zero, nil, false, nil
		}
		return "", decimal.Zero, nil, false, err
	}
	value, ok, err := RealUnit(resp.Msg, log, assetID)
	if err != nil || !ok {
		return "", decimal.Zero, nil, false, err
	}
	return resp.Msg.BaseAssetId, value, resp.Msg, true, nil
}

// RealPrice returns the latest price of assetID in baseID as a real-unit decimal
// (value = last / 10^decimals), together with the price row it was read from —
// callers need the market context on it, not just the number. ok is false when
// no price exists (NotFound) or the stored value is unparseable; a non-nil error
// is returned only for unexpected failures.
func RealPrice(ctx context.Context, r PriceReader, log *slog.Logger, assetID, baseID string) (decimal.Decimal, *apiv1.Price, bool, error) {
	resp, err := r.GetLatestPrice(ctx, connect.NewRequest(&apiv1.GetLatestPriceRequest{
		AssetId: assetID, BaseAssetId: baseID,
	}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return decimal.Zero, nil, false, nil
		}
		return decimal.Zero, nil, false, err
	}
	value, ok, err := RealUnit(resp.Msg, log, assetID)
	return value, resp.Msg, ok, err
}

// RealUnit converts a Price proto into a real-unit decimal (last / 10^decimals).
// ok is false when the stored value is unparseable (logged, not fatal).
func RealUnit(p *apiv1.Price, log *slog.Logger, assetID string) (decimal.Decimal, bool, error) {
	last, err := decimal.NewFromString(p.Last)
	if err != nil {
		if log != nil {
			log.Warn("skip price with unparseable last",
				"asset_id", assetID, "base_asset_id", p.BaseAssetId, "last", p.Last, "error", err)
		}
		return decimal.Zero, false, nil
	}
	return last.Shift(-entity.DecI32(p.Decimals)), true, nil
}
