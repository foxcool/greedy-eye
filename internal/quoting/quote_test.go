package quoting

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeReader answers GetLatestPrice from a map keyed "asset|base"; the empty
// base is the any-base lookup, exactly as the service clients behave. A key
// that is absent answers NotFound, which is the "nobody quoted it" case rather
// than an error.
type fakeReader struct {
	latest map[string]*apiv1.Price
	err    error
	calls  int
	// tickers models the service resolving a symbol to a UUID on every call
	// (marketdata.resolveAssetID). Without it a fake makes an unresolved quote
	// look unpriced, when what it really is, is priced expensively.
	tickers map[string]string
}

func (f *fakeReader) alias(id string) string {
	if to, ok := f.tickers[id]; ok {
		return to
	}
	return id
}

func (f *fakeReader) GetLatestPrice(_ context.Context, req *connect.Request[apiv1.GetLatestPriceRequest]) (*connect.Response[apiv1.Price], error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	p, ok := f.latest[f.alias(req.Msg.AssetId)+"|"+f.alias(req.Msg.BaseAssetId)]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no price"))
	}
	return connect.NewResponse(p), nil
}

// price builds a stored quote. at is when it was observed; the zero time leaves
// the row without a timestamp, which is the "cannot claim currency" case.
func price(asset, base, last string, decimals uint32, at time.Time) *apiv1.Price {
	p := &apiv1.Price{AssetId: asset, BaseAssetId: base, Last: last, Decimals: decimals}
	if !at.IsZero() {
		p.Timestamp = timestamppb.New(at)
	}
	return p
}

func TestCandidates(t *testing.T) {
	older := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		latest  map[string]*apiv1.Price
		want    []string // expected candidate unit prices, in resolution order
		freshes string   // unit price of the candidate Freshest must pick; "" when none
		missing Outcome  // which absence is reported when nothing was found
		reason  string
	}{
		{
			name: "direct only: quoted straight in the quote asset",
			latest: map[string]*apiv1.Price{
				"eth|":    price("eth", "usd", "200000", 2, newer),
				"eth|usd": price("eth", "usd", "200000", 2, newer),
			},
			want:    []string{"2000"},
			freshes: "2000",
			reason:  "the freshest print is already in the quote asset, so there is nothing to choose between",
		},
		{
			name: "cross only: quoted in another base, converted through its rate",
			latest: map[string]*apiv1.Price{
				"sol|":    price("sol", "eur", "10000", 2, newer),
				"eur|usd": price("eur", "usd", "110", 2, newer),
			},
			want:    []string{"110"},
			freshes: "110",
			reason:  "100 EUR crossed at 1.10",
		},
		{
			name: "cross through the inverse rate",
			latest: map[string]*apiv1.Price{
				"sol|":    price("sol", "eur", "10000", 2, newer),
				"usd|eur": price("usd", "eur", "50", 2, newer),
			},
			want:    []string{"200"},
			freshes: "200",
			reason:  "no EUR/USD row, so 1/(USD/EUR) = 1/0.5 converts it",
		},
		{
			name: "both paths, the freshest wins even though it is the crossed one",
			latest: map[string]*apiv1.Price{
				// Binance-shaped: current, quoted in USDT.
				"btc|":     price("btc", "usdt", "6000000", 2, newer),
				"usdt|usd": price("usdt", "usd", "100", 2, newer),
				// CoinGecko-shaped: a direct USD row frozen days earlier.
				"btc|usd": price("btc", "usd", "5000000", 2, older),
			},
			want:    []string{"60000", "50000"},
			freshes: "60000",
			reason:  "prod 2026-08-14: a stale direct row must not shadow a fresher crossed one",
		},
		{
			name: "both paths, the freshest wins when it is the direct one",
			latest: map[string]*apiv1.Price{
				"btc|":     price("btc", "usdt", "6000000", 2, older),
				"usdt|usd": price("usdt", "usd", "100", 2, older),
				"btc|usd":  price("btc", "usd", "5000000", 2, newer),
			},
			want:    []string{"60000", "50000"},
			freshes: "50000",
			reason:  "selection is by observation time, not by path — in either direction",
		},
		{
			name: "a base exists but no rate converts it: no candidate at all",
			latest: map[string]*apiv1.Price{
				// The USDT twin case: the asset IS quoted, in USDT, and the
				// USDT/USD rate is written against a different asset row.
				"ai|": price("ai", "usdt-crypto", "150", 2, newer),
			},
			want:    nil,
			freshes: "",
			missing: NoCrossRate,
			reason:  "74 holdings looked unquoted while the only thing missing was the cross rate",
		},
		{
			name:    "no price in any base",
			latest:  map[string]*apiv1.Price{},
			want:    nil,
			freshes: "",
			missing: NoQuote,
			reason:  "nobody has ever quoted it",
		},
		{
			name: "a quote with no timestamp sorts oldest",
			latest: map[string]*apiv1.Price{
				"btc|":     price("btc", "usdt", "6000000", 2, time.Time{}),
				"usdt|usd": price("usdt", "usd", "100", 2, time.Time{}),
				"btc|usd":  price("btc", "usd", "5000000", 2, older),
			},
			want:    []string{"60000", "50000"},
			freshes: "50000",
			reason:  "an undated row cannot claim currency it never stated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeReader{latest: tt.latest}
			got, missing, err := Candidates(context.Background(), r, testLogger(), assetOf(tt.latest), "usd", "")
			require.NoError(t, err)
			if len(got) > 0 {
				assert.Equal(t, Priced, missing, "candidates were found, so nothing is missing")
			}

			units := make([]string, 0, len(got))
			for _, c := range got {
				units = append(units, c.Unit.String())
			}
			assert.Equal(t, tt.want, nilIfEmpty(units), tt.reason)

			if tt.freshes == "" {
				assert.Empty(t, got, "nothing to choose between")
				assert.Equal(t, tt.missing, missing,
					"which absence this is, is the thing the coverage block reports")
				return
			}
			assert.Equal(t, tt.freshes, Freshest(got).Unit.String(), tt.reason)
		})
	}
}

// assetOf picks the asset under test out of a fixture: it is the one carrying an
// any-base key, or "ghost" when the fixture is empty.
func assetOf(latest map[string]*apiv1.Price) string {
	for k, p := range latest {
		if len(k) > 0 && k[len(k)-1] == '|' {
			return p.AssetId
		}
	}
	return "ghost"
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// TestCandidatesValueBase pins the field the heatmap reads: change is computed
// in the pair the asset trades in, so a moving cross rate does not read as a
// moving asset.
func TestCandidatesValueBase(t *testing.T) {
	at := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	r := &fakeReader{latest: map[string]*apiv1.Price{
		"sol|":    price("sol", "eur", "10000", 2, at),
		"eur|usd": price("eur", "usd", "110", 2, at),
	}}

	got, _, err := Candidates(context.Background(), r, testLogger(), "sol", "usd", "")
	require.NoError(t, err)
	require.Len(t, got, 1)

	assert.Equal(t, "110", got[0].Unit.String(), "converted into the quote asset")
	assert.Equal(t, "100", got[0].ValueBase.String(), "and kept in its own base for change")
	assert.Equal(t, "eur", got[0].BaseID, "which is the pair the map reads history in")
}

func TestCrossRate(t *testing.T) {
	at := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)

	t.Run("direct", func(t *testing.T) {
		r := &fakeReader{latest: map[string]*apiv1.Price{"eur|usd": price("eur", "usd", "110", 2, at)}}
		rate, ok, err := CrossRate(context.Background(), r, testLogger(), "eur", "usd")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "1.1", rate.String())
	})

	t.Run("inverse", func(t *testing.T) {
		r := &fakeReader{latest: map[string]*apiv1.Price{"usd|eur": price("usd", "eur", "50", 2, at)}}
		rate, ok, err := CrossRate(context.Background(), r, testLogger(), "eur", "usd")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "2", rate.String())
	})

	t.Run("a zero inverse is not a rate", func(t *testing.T) {
		r := &fakeReader{latest: map[string]*apiv1.Price{"usd|eur": price("usd", "eur", "0", 2, at)}}
		_, ok, err := CrossRate(context.Background(), r, testLogger(), "eur", "usd")
		require.NoError(t, err)
		assert.False(t, ok, "dividing by it would be worse than having no rate")
	})

	t.Run("neither direction", func(t *testing.T) {
		r := &fakeReader{latest: map[string]*apiv1.Price{}}
		_, ok, err := CrossRate(context.Background(), r, testLogger(), "eur", "usd")
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

// TestAnyThin pins that the gate reads EVERY candidate that reports a volume,
// not only the one whose number ends up being used: the freshest row is not
// always the one carrying the evidence. And that it weighs the position, not
// the market alone.
func TestAnyThin(t *testing.T) {
	at := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	one := decimal.NewFromInt(1)

	volume := func(p *apiv1.Price, v string) *apiv1.Price {
		p.Volume = &v
		return p
	}

	t.Run("a thin candidate fires even when another is chosen", func(t *testing.T) {
		fresh := Quote{Row: price("mnep", "usd", "1", 2, at), Unit: decimal.RequireFromString("0.01"), Rate: one} // no volume reported
		thin := Quote{Row: volume(price("mnep", "usd", "1", 2, at), "4065500"), Unit: decimal.RequireFromString("0.01"), Rate: one}

		// 835,132 tokens at $0.01 = $8,351 against $40,655 a day: 20.5%.
		got, isThin := AnyThin([]Quote{fresh, thin}, decimal.NewFromInt(835132))
		assert.True(t, isThin, "MNEP: $8,351 of tokens off a $40k/day market")
		assert.Same(t, thin.Row, got.Row, "the row carrying the evidence is the one returned")
	})

	t.Run("a small position in a small market passes", func(t *testing.T) {
		// TSTON on prod: ~140 tokens at $1.40 = $196 against $95,879 a day, 0.2%.
		// The absolute $100k floor took it out of the total.
		tston := Quote{Row: volume(price("tston", "usd", "140", 2, at), "9587900"), Unit: decimal.RequireFromString("1.40"), Rate: one}
		_, isThin := AnyThin([]Quote{tston}, decimal.NewFromInt(140))
		assert.False(t, isThin)
	})

	t.Run("a deep market fails a position larger than it", func(t *testing.T) {
		// GAS on dev: a wrong binding valued 4.07M of tokens off a $1.69M/day
		// pair, which the absolute floor let through.
		gas := Quote{Row: volume(price("gas", "usd", "100", 2, at), "168689300"), Unit: one, Rate: one}
		_, isThin := AnyThin([]Quote{gas}, decimal.NewFromInt(4074233))
		assert.True(t, isThin)
	})

	t.Run("a deep market passes", func(t *testing.T) {
		deep := Quote{Row: volume(price("eth", "usd", "200000", 2, at), "500000000"), Unit: decimal.NewFromInt(2000), Rate: one}
		_, isThin := AnyThin([]Quote{deep}, decimal.NewFromInt(1))
		assert.False(t, isThin)
	})

	t.Run("no volume reported is not thin", func(t *testing.T) {
		silent := Quote{Row: price("btc", "usdt", "6000000", 2, at), Unit: decimal.NewFromInt(60000), Rate: one}
		_, isThin := AnyThin([]Quote{silent}, decimal.NewFromInt(1000))
		assert.False(t, isThin, "a source that measured nothing makes no claim; absence of evidence is not evidence")
	})
}

// TestSumPositions pins that a position is the owner's holding across rows,
// each scaled by its own decimals: judged per row, a stake split across
// wallets passes the gate in pieces.
func TestSumPositions(t *testing.T) {
	got := SumPositions([]*entity.Holding{
		{AssetID: "hdx", Amount: decimal.NewFromInt(62894), Decimals: 2},           // 628.94 liquid
		{AssetID: "hdx", Amount: decimal.NewFromInt(34016000000000), Decimals: 12}, // 34.016 staked
		{AssetID: "eth", Amount: decimal.NewFromInt(15), Decimals: 1},
	})
	assert.True(t, got["hdx"].Equal(decimal.RequireFromString("662.956")), got["hdx"].String())
	assert.True(t, got["eth"].Equal(decimal.RequireFromString("1.5")))
	assert.True(t, got["none"].IsZero(), "an asset the owner does not hold weighs nothing")
}

// TestUnparseableLastIsNotAnError pins that a corrupt stored value drops the
// row rather than failing the whole valuation.
func TestUnparseableLastIsNotAnError(t *testing.T) {
	at := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	r := &fakeReader{latest: map[string]*apiv1.Price{
		"eth|":    price("eth", "usd", "not-a-number", 2, at),
		"eth|usd": price("eth", "usd", "not-a-number", 2, at),
	}}

	got, _, err := Candidates(context.Background(), r, testLogger(), "eth", "usd", "")
	require.NoError(t, err)
	assert.Empty(t, got, "an unparseable price leaves the asset unpriced, it does not fail the request")
}

// TestReaderErrorPropagates pins the other half: an unexpected transport failure
// is not silently an unpriced holding.
func TestReaderErrorPropagates(t *testing.T) {
	r := &fakeReader{err: connect.NewError(connect.CodeUnavailable, errors.New("market data down"))}
	_, _, err := Candidates(context.Background(), r, testLogger(), "eth", "usd", "")
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestOutcomeReason(t *testing.T) {
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET, ThinMarket.Reason())
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_NO_QUOTE, NoQuote.Reason(),
		"no price row anywhere is the outcome of every path that simply fails to find one")
}

// TestNoCrossRateYieldsToADirectQuote pins that the missing-rate verdict is
// provisional. The any-base path can fail to convert while a price quoted
// straight in the quote asset still exists — the asset is priced, and reporting
// NO_CROSS_RATE for it would be a false alarm about a holding that entered the
// total.
func TestNoCrossRateYieldsToADirectQuote(t *testing.T) {
	at := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	r := &fakeReader{latest: map[string]*apiv1.Price{
		// Freshest print is in a base nothing converts...
		"ai|": price("ai", "usdt-crypto", "150", 2, at),
		// ...but the catalogue also holds a direct USD row.
		"ai|usd": price("ai", "usd", "140", 2, at),
	}}

	got, missing, err := Candidates(context.Background(), r, testLogger(), "ai", "usd", "")
	require.NoError(t, err)

	require.Len(t, got, 1, "the direct row still prices it")
	assert.Equal(t, "1.4", got[0].Unit.String())
	assert.Equal(t, Priced, missing, "a priced asset reports no absence at all")
}

// TestNoCrossRateReason pins the wire value the coverage block carries, which is
// the whole point of splitting it from NO_QUOTE: the two ask for opposite work.
func TestNoCrossRateReason(t *testing.T) {
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_NO_CROSS_RATE, NoCrossRate.Reason())
	assert.NotEqual(t, NoQuote.Reason(), NoCrossRate.Reason(),
		"an unconvertible price is not the same fact as no price")
}

// fakeAssets resolves a ticker to a catalogue row, the way the market data
// service does. The ids are UUID-shaped because that is what price rows carry —
// which is the whole point of the test below.
type fakeAssets map[string]*apiv1.Asset

func (f fakeAssets) GetAsset(_ context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	if a, ok := f[req.Msg.Id]; ok {
		return connect.NewResponse(a), nil
	}
	return nil, connect.NewError(connect.CodeNotFound, errors.New("no such asset"))
}

// TestResolvedQuoteTakesTheDirectPath pins what resolving the display currency
// up front buys, and it is not only speed.
//
// A price row carries base_asset_id as a UUID while the valuation policy names
// the currency by ticker, so an unresolved quote never equals the base of any
// row. `direct` was therefore unreachable on the default path: an asset already
// quoted in the display currency still went looking for a cross rate, spent two
// lookups discovering there is no USD/USD row — there cannot be one, CHECK
// price_pair_is_not_self forbids it — and set the provisional NoCrossRate before
// the direct quote it already had cleared it again.
//
// Resolved, the same asset is one lookup and never touches that branch, so
// NoCrossRate goes back to meaning what it says.
func TestResolvedQuoteTakesTheDirectPath(t *testing.T) {
	const usdID = "019f99ff-2ad2-773d-a6a8-39b7e47c7770"
	assets := fakeAssets{"USD": {Id: usdID, Name: "US Dollar"}}

	quoteID, err := ResolveQuote(t.Context(), assets, "USD")
	require.NoError(t, err)
	require.Equal(t, usdID, quoteID, "the ticker resolves to the id price rows are keyed by")

	rows := func() *fakeReader {
		return &fakeReader{
			tickers: map[string]string{"USD": usdID},
			latest: map[string]*apiv1.Price{
				"eth|":         price("eth", usdID, "200000", 2, time.Now()),
				"eth|" + usdID: price("eth", usdID, "200000", 2, time.Now()),
			},
		}
	}

	resolved := rows()
	got, outcome, err := Candidates(t.Context(), resolved, testLogger(), "eth", quoteID, "")
	require.NoError(t, err)
	require.Equal(t, Priced, outcome)
	require.Len(t, got, 1)
	assert.Equal(t, "2000", got[0].Unit.String())
	assert.Equal(t, 1, resolved.calls, "a quote already in the display currency is one lookup")

	// The same asset with the ticker passed through: still priced, because the
	// service resolves the symbol on every call — but it pays for the cross-rate
	// path first. That is the cost this resolution removes, per asset, per
	// valuation.
	unresolved := rows()
	_, outcome, err = Candidates(t.Context(), unresolved, testLogger(), "eth", "USD", "")
	require.NoError(t, err)
	require.Equal(t, Priced, outcome)
	assert.Equal(t, 4, unresolved.calls, "unresolved, the same answer costs four lookups")
}

func TestResolveQuoteFailsLoudly(t *testing.T) {
	_, err := ResolveQuote(t.Context(), fakeAssets{}, "XYZ")
	require.Error(t, err, "an unknown display currency fails the valuation instead of unpricing every holding")
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// TestCashInTheDisplayCurrency: a holding of the currency the total is
// denominated in counts one to one, costs no lookup, and carries no row to be
// judged stale or thin. Before this, a USD position in a USD portfolio left the
// total as NEVER_PRICED and sent its owner looking for a price source that
// cannot exist (personal-v2a1).
func TestCashInTheDisplayCurrency(t *testing.T) {
	const usdID = "019e88f7-3279-7798-9eab-cb5614c73385"

	// Empty: an identity price asks nothing of the catalogue.
	r := &fakeReader{}
	got, outcome, err := Candidates(t.Context(), r, testLogger(), usdID, usdID, "")
	require.NoError(t, err)
	require.Equal(t, Priced, outcome)
	require.Len(t, got, 1)

	assert.True(t, got[0].Unit.Equal(decimal.NewFromInt(1)), "a dollar is worth a dollar")
	assert.True(t, got[0].Rate.Equal(decimal.NewFromInt(1)))
	assert.True(t, got[0].ValueBase.Equal(decimal.NewFromInt(1)))
	assert.Equal(t, usdID, got[0].BaseID)
	assert.Zero(t, r.calls, "the identity price is answered before any lookup")

	assert.Nil(t, got[0].Row, "nothing observed it, so it dates nothing")
	assert.True(t, pricefresh.QuotedAt(got[0].Row).IsZero())
	_, thin := AnyThin(got, decimal.NewFromInt(1000))
	assert.False(t, thin, "an identity price has no market to be thin")
	assert.Equal(t, got[0], Freshest(got))
}

// TestCashInAnotherCurrencyStillNeedsARate guards the other half: only the
// display currency is free. A different currency is a real quote and is still
// disclosed when nothing answers for it.
func TestCashInAnotherCurrencyStillNeedsARate(t *testing.T) {
	const usdID = "019e88f7-3279-7798-9eab-cb5614c73385"
	const rubID = "019fcd3e-220a-7e0e-a60c-1f8e2bc45f25"

	priced := &fakeReader{latest: map[string]*apiv1.Price{
		"usd|":         price("usd", rubID, "8000", 2, time.Now()),
		"usd|" + rubID: price("usd", rubID, "8000", 2, time.Now()),
	}}
	got, outcome, err := Candidates(t.Context(), priced, testLogger(), "usd", rubID, "")
	require.NoError(t, err)
	require.Equal(t, Priced, outcome)
	require.Len(t, got, 1)
	assert.Equal(t, "80", got[0].Unit.String())
	assert.NotNil(t, got[0].Row, "a cross-currency price is an observation like any other")

	_, outcome, err = Candidates(t.Context(), &fakeReader{}, testLogger(), usdID, rubID, "")
	require.NoError(t, err)
	assert.Equal(t, NoQuote, outcome, "no rate is still no rate")
}

// batchOf serves GetPrices from the same rows as GetLatestPrice.
type batchOf struct {
	*fakeReader
	requests, lookups int
}

func (b *batchOf) GetPrices(ctx context.Context, req *connect.Request[apiv1.GetPricesRequest]) (*connect.Response[apiv1.GetPricesResponse], error) {
	b.requests++
	b.lookups += len(req.Msg.Lookups)
	out := &apiv1.GetPricesResponse{}
	for _, l := range req.Msg.Lookups {
		out.Results = append(out.Results, &apiv1.PriceLookupResult{Lookup: l, Price: b.latest[l.AssetId+"|"+l.BaseAssetId]})
	}
	return connect.NewResponse(out), nil
}

// TestCandidates_ThroughTheDollar: a valuation in roubles converts a price in a
// third currency through the dollar, by rates that are stored and never assumed,
// and says which absence it met otherwise. Each case is priced from the batch too,
// which fails on any pair Prefetch did not collect.
func TestCandidates_ThroughTheDollar(t *testing.T) {
	old, at := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	rouble := price("rub", "usd", "125", 4, at)
	tether := price("usdt", "usd", "90", 2, at) // off its peg
	tests := map[string]struct {
		asset   string
		latest  map[string]*apiv1.Price
		want    []string
		missing Outcome
	}{
		"a stablecoin at its own rate, not at one": {"coin", map[string]*apiv1.Price{
			"coin|": price("coin", "usdt", "100", 0, at), "usdt|usd": tether, "rub|usd": rouble,
		}, []string{"7200"}, Priced},
		"a stablecoin with no rate is a named gap": {"coin", map[string]*apiv1.Price{
			"coin|": price("coin", "usdt", "100", 0, at), "rub|usd": rouble,
		}, nil, NoCrossRate},
		"no rate of the dollar": {"coin", map[string]*apiv1.Price{
			"coin|": price("coin", "usdt", "100", 0, at), "usdt|usd": tether,
		}, nil, NoCrossRate},
		"no third step": {"coin", map[string]*apiv1.Price{
			"coin|": price("coin", "other", "100", 0, at), "other|": price("other", "usdt", "1", 0, at), "other|usdt": price("other", "usdt", "1", 0, at),
			"usdt|usd": tether, "rub|usd": rouble,
		}, nil, NoCrossRate},
		"currencies quoted in each other": {"a", map[string]*apiv1.Price{
			"a|": price("a", "b", "2", 0, at), "b|": price("b", "a", "2", 0, at), "b|a": price("b", "a", "2", 0, at), "a|b": price("a", "b", "2", 0, at), "rub|usd": rouble,
		}, nil, NoCrossRate},
		"a rate of its own goes first": {"coin", map[string]*apiv1.Price{
			"coin|": price("coin", "usdt", "100", 0, at), "usdt|rub": price("usdt", "rub", "75", 0, at), "usdt|usd": tether, "rub|usd": rouble,
		}, []string{"7500"}, Priced},
		"an older price in dollars stands in": {"coin", map[string]*apiv1.Price{
			"coin|": price("coin", "other", "100", 0, at), "coin|usd": price("coin", "usd", "50", 0, old), "rub|usd": rouble,
		}, []string{"4000"}, Priced},
		"dollars in hand":      {"usd", map[string]*apiv1.Price{"rub|usd": rouble}, []string{"80"}, Priced},
		"dollars with no rate": {"usd", nil, nil, NoQuote},
		"nobody prices it":     {"spam", map[string]*apiv1.Price{"rub|usd": rouble}, nil, NoQuote},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			batch := &batchOf{fakeReader: &fakeReader{latest: tt.latest}}
			collected, err := Prefetch(t.Context(), batch, []string{tt.asset}, "rub", "usd")
			require.NoError(t, err)
			for _, r := range []PriceReader{batch, collected} {
				got, missing, err := Candidates(t.Context(), r, testLogger(), tt.asset, "rub", "usd")
				require.NoError(t, err)
				var units []string
				for _, q := range got {
					units = append(units, q.Unit.String())
				}
				assert.Equal(t, tt.want, units)
				assert.Equal(t, tt.missing, missing)
			}
		})
	}
}

// TestDollarsInHand_AreDatedByTheRate: the rate is the rouble's row inverted, and
// only its date may be read off it: its figures are of the other asset.
func TestDollarsInHand_AreDatedByTheRate(t *testing.T) {
	at := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	row := price("rub", "usd", "125", 4, at)
	row.Volume = new("1")
	got, _, err := Candidates(t.Context(), &fakeReader{latest: map[string]*apiv1.Price{"rub|usd": row}}, testLogger(), "usd", "rub", "usd")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, at, pricefresh.QuotedAt(got[0].Row))
	_, thin := AnyThin(got, decimal.NewFromInt(1000))
	assert.False(t, thin)
}

// TestPrefetch_Reads: two requests whatever the size of the set, each rate asked
// once, and in dollars nothing beyond what the one-step rule needs.
func TestPrefetch_Reads(t *testing.T) {
	latest := map[string]*apiv1.Price{}
	var ids []string
	for i := range 50 {
		id := "coin" + strconv.Itoa(i)
		ids = append(ids, id)
		latest[id+"|"] = price(id, "usdt", "100", 0, time.Now())
	}
	inDollars, inRoubles := &batchOf{fakeReader: &fakeReader{latest: latest}}, &batchOf{fakeReader: &fakeReader{latest: latest}}
	_, err := Prefetch(t.Context(), inDollars, ids, "usd", "")
	require.NoError(t, err)
	_, err = Prefetch(t.Context(), inRoubles, ids, "rub", "usd")
	require.NoError(t, err)
	assert.Equal(t, [2]int{2, 2*50 + 2}, [2]int{inDollars.requests, inDollars.lookups})
	assert.Equal(t, [2]int{2, 3*50 + 2 + 4}, [2]int{inRoubles.requests, inRoubles.lookups})
}

// TestResolveCurrencies: a valuation in dollars does not look for the dollar and
// cannot fail with that search; one in another currency can, as it would lose
// holdings in silence.
func TestResolveCurrencies(t *testing.T) {
	forex := apiv1.AssetType_ASSET_TYPE_FOREX
	dollar := &apiv1.Asset{Id: "usd-id", Symbol: new("USD"), Type: forex}
	rouble := &apiv1.Asset{Id: "rub-id", Symbol: new("RUB"), Type: forex}
	token := &apiv1.Asset{Id: "fake-id", Symbol: new("USD"), Type: apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY}
	full := fakeAssets{"USD": dollar, "usd-id": dollar, "rub-id": rouble, "fake-id": token}
	for name, tt := range map[string]struct {
		r    AssetResolver
		ask  string
		want Currencies
		code connect.Code
	}{
		"another currency":             {full, "rub-id", Currencies{Quote: "rub-id", Dollar: "usd-id"}, 0},
		"dollars, catalogue then down": {&failingAfter{fakeAssets: full, left: 1}, "usd-id", Currencies{Quote: "usd-id"}, 0},
		"by the ticker":                {&failingAfter{fakeAssets: full, left: 1}, "USD", Currencies{Quote: "usd-id"}, 0},
		"roubles, catalogue then down": {&failingAfter{fakeAssets: full, left: 1}, "rub-id", Currencies{}, connect.CodeUnavailable},
		"a token called USD is not it": {full, "fake-id", Currencies{Quote: "fake-id", Dollar: "usd-id"}, 0},
		"catalogue without dollars":    {fakeAssets{"rub-id": rouble}, "rub-id", Currencies{Quote: "rub-id"}, 0},
		"unknown currency":             {full, "XYZ", Currencies{}, connect.CodeNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ResolveCurrencies(t.Context(), tt.r, tt.ask)
			if tt.code != 0 {
				assert.Equal(t, tt.code, connect.CodeOf(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// failingAfter answers so many reads and is unavailable for the rest.
type failingAfter struct {
	fakeAssets
	left int
}

func (f *failingAfter) GetAsset(ctx context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	if f.left == 0 {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("catalogue is down"))
	}
	f.left--
	return f.fakeAssets.GetAsset(ctx, req)
}

// TestCandidates_DollarPriceKeepsItsPair: the price in dollars stands in for a
// last price nothing converts. Its volume is in dollars, so the depth gate needs
// the dollar's rate to answer in roubles what it answers in dollars; and its value
// before conversion stays in dollars, since a change is measured in that pair.
func TestCandidates_DollarPriceKeepsItsPair(t *testing.T) {
	at := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	inDollars := price("coin", "usd", "50", 0, at.Add(-time.Hour))
	inDollars.Volume = new("100000")
	r := &fakeReader{latest: map[string]*apiv1.Price{
		"coin|": price("coin", "other", "100", 0, at), "coin|usd": inDollars, "rub|usd": price("rub", "usd", "125", 4, at),
	}}
	for display, want := range map[Currencies]struct{ unit, rate string }{
		{Quote: "usd"}:                {"50", "1"},
		{Quote: "rub", Dollar: "usd"}: {"4000", "80"},
	} {
		t.Run(display.Quote, func(t *testing.T) {
			got, _, err := Candidates(t.Context(), r, testLogger(), "coin", display.Quote, display.Dollar)
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, want.unit, got[0].Unit.String())
			assert.Equal(t, want.rate, got[0].Rate.String())
			assert.Equal(t, "50", got[0].ValueBase.String())
			assert.Equal(t, "usd", got[0].BaseID)

			_, thin := AnyThin(got, decimal.NewFromInt(20))
			assert.False(t, thin, "1000 dollars against 100000 a day")
			_, thin = AnyThin(got, decimal.NewFromInt(120))
			assert.True(t, thin, "6000 dollars against 100000 a day")
		})
	}
}
