package marketdata

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBonds is a price provider that states bond yields.
type fakeBonds struct {
	PriceProvider
	bonds []entity.BondYield
	err   error
	calls int
}

func (f *fakeBonds) BondYields(context.Context) ([]entity.BondYield, error) {
	f.calls++
	return f.bonds, f.err
}

// fakeExchange also states what yields are calculated to.
type fakeExchange struct {
	fakeBonds
	terms    map[string]entity.BondTerms
	termsErr error
	asked    []string
	// termCalls counts the reads of terms, calls those of yields.
	termCalls int
}

func (f *fakeExchange) BondTerms(_ context.Context, tickers []string) (map[string]entity.BondTerms, error) {
	f.asked = tickers
	f.termCalls++
	return f.terms, f.termsErr
}

// fakePublishers resolves providers by user; "" is unattended work.
type fakePublishers map[string]map[string][]PriceProvider

func (f fakePublishers) PriceProvidersFor(_ context.Context, userID string) (map[string][]PriceProvider, error) {
	return f[userID], nil
}

type seriesReader map[string]entity.MacroObservation

func (r seriesReader) Latest(_ context.Context, series string) (entity.MacroObservation, error) {
	if obs, ok := r[series]; ok {
		return obs, nil
	}
	return entity.MacroObservation{}, errors.New("no such series")
}

func onDay(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return d
}

// ofz and corp build rouble bonds; yieldNow is 2026-12-22.
func ofz(id, maturity, yield string) entity.BondYield {
	return entity.BondYield{ID: id, Kind: entity.YieldKindOFZ, Name: id, Currency: "RUB", Yield: decPtr(yield),
		Maturity: onDay(maturity), YieldTo: onDay(maturity), ObservedAt: yieldNow}
}

func corp(id, maturity, yield string) entity.BondYield {
	b := ofz(id, maturity, yield)
	b.Kind = entity.YieldKindCorporate
	return b
}

var allSeries = fakeMacroSource{
	"fred": seriesReader{
		"DGS3MO": obsOn("2026-12-18", "4.42"), "DGS1": obsOn("2026-12-18", "4.3"), "DGS2": obsOn("2026-12-18", "4.4"),
		"DGS5": obsOn("2026-12-18", "4.6"), "DGS10": obsOn("2026-12-18", "4.9"), "DGS30": obsOn("2026-12-18", "5.37"),
	},
	"cbr": seriesReader{"key_rate": obsOn("2026-12-22", "14"), "ruonia": obsOn("2026-12-21", "13.8")},
}

// curve is two OFZ, 100 and 300 days from yieldNow.
var curve = []entity.BondYield{ofz("SU26001", "2027-04-01", "14"), ofz("SU26002", "2027-10-18", "15")}

func bondHandler(macro MacroSource, publishers map[string][]PriceProvider) *Handler {
	return yieldHandler(&fakeYieldSource{pools: []entity.YieldPool{stablePool("usd", "100", "6.42")}}, &fakeYieldStore{}).
		WithMacroSource(macro).WithProviderSource(fakePublishers{"": publishers})
}

func broker(bonds ...entity.BondYield) *fakeBonds { return &fakeBonds{bonds: append(bonds, curve...)} }

func withTerms(terms map[string]entity.BondTerms) *fakeExchange { return &fakeExchange{terms: terms} }

// settling is an exchange that confirms each bond as plain and running to its
// maturity.
func settling(bonds ...entity.BondYield) *fakeExchange {
	terms := map[string]entity.BondTerms{}
	for _, b := range bonds {
		terms[b.ID] = entity.BondTerms{YieldTo: b.Maturity}
	}
	return withTerms(terms)
}

func sourceOf(t *testing.T, resp *apiv1.GetYieldRatesResponse, name string) *apiv1.YieldSource {
	t.Helper()
	for _, s := range resp.Sources {
		if s.Source == name {
			return s
		}
	}
	require.Failf(t, "source not listed", "%s", name)
	return nil
}

func kindsReq(kinds ...apiv1.YieldKind) *apiv1.GetYieldRatesRequest {
	return &apiv1.GetYieldRatesRequest{Kinds: kinds}
}

const (
	kindCorporate = apiv1.YieldKind_YIELD_KIND_CORPORATE_BOND
	kindOFZ       = apiv1.YieldKind_YIELD_KIND_OFZ
	basisOFZ      = apiv1.RiskFreeBasis_RISK_FREE_BASIS_OFZ_SAME_TERM
	basisKeyRate  = apiv1.RiskFreeBasis_RISK_FREE_BASIS_CBR_KEY_RATE
	basisTreasury = apiv1.RiskFreeBasis_RISK_FREE_BASIS_US_TREASURY_3M
)

func assertPremium(t *testing.T, p *apiv1.Premium, basis apiv1.RiskFreeBasis, riskFree, points string) {
	t.Helper()
	require.NotNil(t, p)
	assert.Equal(t, basis, p.Basis)
	assert.Equal(t, riskFree, p.RiskFreeRate)
	assert.Equal(t, points, p.Points)
}

func TestGetYieldRates_EveryKind(t *testing.T) {
	c1 := corp("C1", "2027-07-10", "16")
	h := bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {broker(c1)}, "moex": {settling(c1)}})
	resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, []string{"usd", "DGS3MO", "DGS1", "DGS2", "DGS5", "DGS10", "DGS30", "ruonia", "SU26001", "SU26002", "C1"}, rateIDs(resp))
	for _, s := range resp.Sources {
		assert.True(t, s.Available, s.Source)
		assert.False(t, s.RefreshFailed, s.Source)
	}

	assertPremium(t, rateByID(t, resp, "usd").Premium, basisTreasury, "4.42", "2")
	assertPremium(t, rateByID(t, resp, "DGS3MO").Premium, basisTreasury, "4.42", "0")
	assertPremium(t, rateByID(t, resp, "DGS30").Premium, basisTreasury, "4.42", "0.95")
	assertPremium(t, rateByID(t, resp, "ruonia").Premium, basisKeyRate, "14", "-0.2")
	assertPremium(t, rateByID(t, resp, "SU26002").Premium, basisOFZ, "15", "0")
	assertPremium(t, rateByID(t, resp, "C1").Premium, basisOFZ, "14.5", "1.5")

	assert.Equal(t, "2026-12-21", rateByID(t, resp, "ruonia").GetObservationDate(), "the publisher's day, not today")
	assert.EqualValues(t, 91, rateByID(t, resp, "DGS3MO").GetBond().GetTermDays())
	assert.EqualValues(t, 200, rateByID(t, resp, "C1").GetBond().GetTermDays())
	assert.Len(t, resp.Groups, 2, "medians are for pools")
}

// TestPremium_NeverAcrossCurrencies: a rouble paper must not get the dollar
// base, nor the other way round, whatever is missing.
func TestPremium_NeverAcrossCurrencies(t *testing.T) {
	rub, usd, cny := corp("RUB", "2027-07-10", "16"), corp("USD", "2027-07-10", "7.42"), corp("CNY", "2027-07-10", "8")
	eur := corp("EUR", "2027-07-10", "5")
	usd.Currency, cny.Currency, eur.Currency = "USD", "CNY", "EUR"
	providers := func(b *fakeBonds) map[string][]PriceProvider {
		return map[string][]PriceProvider{"tinvest": {b}, "moex": {settling(rub, usd, cny, eur)}}
	}

	resp := getYields(t, bondHandler(allSeries, providers(broker(rub, usd, cny, eur))), kindsReq(kindCorporate))
	assertPremium(t, rateByID(t, resp, "RUB").Premium, basisOFZ, "14.5", "1.5")
	assertPremium(t, rateByID(t, resp, "USD").Premium, basisTreasury, "4.42", "3")
	assert.Nil(t, rateByID(t, resp, "CNY").Premium)
	assert.Nil(t, rateByID(t, resp, "EUR").Premium)
	assert.Nil(t, rateByID(t, resp, "USD").GetBond().HighPremium, "the limit is over OFZ")

	resp = getYields(t, bondHandler(allSeries, providers(&fakeBonds{bonds: []entity.BondYield{rub, usd}})), kindsReq(kindCorporate))
	assert.Nil(t, rateByID(t, resp, "RUB").Premium, "no OFZ to compare with, and nothing stands in")

	resp = getYields(t, bondHandler(fakeMacroSource{"cbr": allSeries["cbr"]}, providers(broker(rub, usd))), &apiv1.GetYieldRatesRequest{})
	assert.Nil(t, rateByID(t, resp, "USD").Premium)
	assert.Nil(t, rateByID(t, resp, "usd").Premium)
	assertPremium(t, rateByID(t, resp, "RUB").Premium, basisOFZ, "14.5", "1.5")
}

func TestPremium_PoolsOfUnknownCurrencyHaveNone(t *testing.T) {
	euro, unknown := stablePool("eur", "100", "3"), stablePool("unknown", "90", "3")
	euro.Currency, unknown.Currency = "EUR", ""
	h := yieldHandler(&fakeYieldSource{pools: []entity.YieldPool{euro, unknown, stakingPool("eth", "80", "3", "")}}, &fakeYieldStore{}).
		WithMacroSource(allSeries)
	for _, r := range getYields(t, h, &apiv1.GetYieldRatesRequest{Kinds: []apiv1.YieldKind{1, 2}}).Rates {
		assert.Nil(t, r.Premium, r.Id)
	}
}

func TestRiskFreeRoubleByTerm(t *testing.T) {
	r := riskFree{keyRate: decPtr("14.5")}
	r.setCurve([]curvePoint{{300, dec("15")}, {100, dec("14")}})
	for days, want := range map[int]string{50: "14.5", 100: "14", 133: "14.165", 200: "14.5", 300: "15", 5000: "15"} {
		rate, basis := r.forTerm("RUB", days)
		require.NotNil(t, rate, days)
		assert.Equal(t, want, rate.String(), days)
		if days < 100 {
			assert.Equal(t, basisKeyRate, basis)
		} else {
			assert.Equal(t, basisOFZ, basis)
		}
	}
}

// TestCorporate_OfferComesFromTheExchange: the yield runs to the offer, and the
// premium is measured at the offer's term, not at the maturity's.
func TestCorporate_OfferComesFromTheExchange(t *testing.T) {
	b := corp("OFFER", "2035-01-14", "17")
	b.YieldTo, b.Call = time.Time{}, onDay("2027-07-05")
	exchange := withTerms(map[string]entity.BondTerms{"OFFER": {YieldTo: onDay("2027-07-10"), Offer: true}})
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {broker(b)}, "moex": {exchange}}), kindsReq(kindCorporate))

	got := rateByID(t, resp, "OFFER")
	assert.Equal(t, "17", got.GetRate())
	assert.Equal(t, "2027-07-10", got.GetBond().GetOfferDate())
	assert.Equal(t, "2027-07-10", got.GetBond().GetYieldToDate())
	assert.Equal(t, "2027-07-05", got.GetBond().GetCallDate())
	assert.Equal(t, "2035-01-14", got.GetBond().GetMaturityDate())
	assertPremium(t, got.Premium, basisOFZ, "14.5", "2.5")
	assert.Equal(t, []string{"OFFER"}, exchange.asked)
	assert.Zero(t, exchange.calls, "the broker had current OFZ")
}

// TestCorporate_ExchangeOverrulesASilentBroker: the broker gave no call date and
// still calculated the yield to an offer.
func TestCorporate_ExchangeOverrulesASilentBroker(t *testing.T) {
	exchange := withTerms(map[string]entity.BondTerms{
		"SILENT": {YieldTo: onDay("2027-07-10"), Offer: true}, "PLAIN": {YieldTo: onDay("2027-10-18")},
	})
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{
		"tinvest": {broker(corp("SILENT", "2030-07-31", "16"), corp("PLAIN", "2027-10-18", "16"))}, "moex": {exchange},
	}), kindsReq(kindCorporate))
	assert.Equal(t, "2027-07-10", rateByID(t, resp, "SILENT").GetBond().GetOfferDate())
	assert.Nil(t, rateByID(t, resp, "PLAIN").GetBond().OfferDate)
}

// TestCorporate_ExchangeDown: a bond that may end early keeps its yield and call
// date, and has no premium and no verdict on it.
func TestCorporate_ExchangeDown(t *testing.T) {
	b := corp("CALL", "2035-01-14", "30")
	b.YieldTo, b.Call = time.Time{}, onDay("2027-07-05")
	exchange := &fakeExchange{termsErr: fmt.Errorf("moex: request: %w",
		&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}})}
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{
		"tinvest": {broker(b)}, "moex": {exchange},
	}), kindsReq(kindCorporate))

	got := rateByID(t, resp, "CALL")
	assert.Equal(t, "30", got.GetRate())
	assert.Equal(t, "2027-07-05", got.GetBond().GetCallDate())
	assert.Nil(t, got.GetBond().YieldToDate)
	assert.Nil(t, got.GetBond().OfferDate)
	assert.Nil(t, got.GetBond().TermDays)
	assert.Nil(t, got.Premium)
	assert.Nil(t, got.GetBond().HighPremium, "not checked, which is not the same as ordinary")

	moex := sourceOf(t, resp, "moex")
	assert.False(t, moex.Available)
	assert.Contains(t, moex.GetUnavailableReason(), "root_ca")
	assert.True(t, sourceOf(t, resp, "tinvest").Available)
}

func TestCorporate_HighPremium(t *testing.T) {
	amortizing := corp("PARTS", "2027-07-10", "40")
	amortizing.Amortizing = true
	bonds := []entity.BondYield{corp("EDGE", "2027-07-10", "19.5"), corp("ABOVE", "2027-07-10", "19.5001"), corp("NONE", "2027-07-10", ""), amortizing}
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{
		"tinvest": {broker(bonds...)}, "moex": {settling(bonds...)},
	}), kindsReq(kindCorporate, kindOFZ))
	flag := func(id string) *bool { return rateByID(t, resp, id).GetBond().HighPremium }

	require.NotNil(t, flag("EDGE"))
	assert.False(t, *flag("EDGE"), "checked, and exactly the limit is not above it")
	require.NotNil(t, flag("ABOVE"))
	assert.True(t, *flag("ABOVE"))
	assert.Nil(t, flag("NONE"))
	assert.Nil(t, rateByID(t, resp, "NONE").Rate, "listed without a rate, not with zero")
	assert.Nil(t, flag("PARTS"))
	assert.Nil(t, rateByID(t, resp, "PARTS").Premium)
	assert.True(t, rateByID(t, resp, "PARTS").GetBond().Amortizing)
	assert.Nil(t, flag("SU26001"), "an OFZ is the base, not a subject")
}

func TestCorporate_InflationLinkedIsLeftOut(t *testing.T) {
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{
		"tinvest": {broker(corp("LINKED", "2030-04-19", "1.37"), corp("PLAIN", "2027-07-10", "16"))},
		"moex":    {withTerms(map[string]entity.BondTerms{"LINKED": {YieldTo: onDay("2030-04-19"), Indexed: true}})},
	}), kindsReq(kindCorporate))
	assert.Equal(t, []string{"PLAIN"}, rateIDs(resp))
}

// TestBonds_NoBrokerAccount: OFZ come from the exchange, corporate bonds are
// unavailable for a named reason, and everything else is there.
func TestBonds_NoBrokerAccount(t *testing.T) {
	exchange := &fakeExchange{fakeBonds: fakeBonds{bonds: curve}}
	h := bondHandler(allSeries, map[string][]PriceProvider{"moex": {exchange}})
	resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, []string{"usd", "DGS3MO", "DGS1", "DGS2", "DGS5", "DGS10", "DGS30", "ruonia", "SU26001", "SU26002"}, rateIDs(resp))
	assert.Equal(t, "moex", rateByID(t, resp, "SU26001").Source)
	broker := sourceOf(t, resp, "tinvest")
	assert.False(t, broker.Available)
	assert.False(t, broker.RefreshFailed)
	assert.Contains(t, broker.GetUnavailableReason(), "no T-Invest account")
	assert.True(t, sourceOf(t, resp, "moex").Available)

	exchange.err = errors.New("down")
	resp = getYields(t, bondHandler(allSeries, map[string][]PriceProvider{"moex": {exchange}}), &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, []string{"usd", "DGS3MO", "DGS1", "DGS2", "DGS5", "DGS10", "DGS30", "ruonia"}, rateIDs(resp))
	assert.Equal(t, unreadable, sourceOf(t, resp, "moex").GetUnavailableReason())
}

func TestBonds_BrokerGoesDown(t *testing.T) {
	b := broker(corp("C1", "2027-07-10", "16"))
	exchange := withTerms(nil)
	exchange.err = errors.New("down")
	h := bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {b}, "moex": {exchange}})
	now := yieldNow
	clock := func() time.Time { return now }
	h.yields.cache.now, h.yields.bonds.now, h.yields.terms.now, h.macro.now = clock, clock, clock, clock

	getYields(t, h, kindsReq(kindOFZ, kindCorporate))
	now = now.Add(yieldTTL + time.Minute)
	b.err = errors.New("status 504")
	resp := getYields(t, h, kindsReq(kindOFZ, kindCorporate))
	assert.Equal(t, []string{"SU26001", "SU26002", "C1"}, rateIDs(resp), "both down: the last known, dated")
	assert.True(t, sourceOf(t, resp, "tinvest").RefreshFailed)
	assert.Equal(t, yieldNow, rateByID(t, resp, "SU26001").ReadAt.AsTime())
	assert.Equal(t, "tinvest", rateByID(t, resp, "SU26001").Source)

	exchange.err, exchange.bonds = nil, []entity.BondYield{ofz("SU26001", "2027-04-01", "14.2")}
	resp = getYields(t, h, kindsReq(kindOFZ, kindCorporate))
	assert.Equal(t, "moex", rateByID(t, resp, "SU26001").Source, "a current answer of the exchange beats an old one")
	assert.Equal(t, "14.2", rateByID(t, resp, "SU26001").GetRate())
	assert.Equal(t, "tinvest", rateByID(t, resp, "C1").Source)
	assert.False(t, sourceOf(t, resp, "moex").RefreshFailed)

	now = now.Add(yieldTTL + time.Minute)
	exchange.err = errors.New("down")
	resp = getYields(t, h, kindsReq(kindOFZ))
	assert.Equal(t, "moex", rateByID(t, resp, "SU26001").Source, "both down: the later of the two last answers")
	assert.True(t, sourceOf(t, resp, "moex").RefreshFailed)
}

// TestBonds_AnOlderExchangeAnswerDoesNotReplaceTheBrokers: the exchange was read
// first, then the broker, then both went down.
func TestBonds_AnOlderExchangeAnswerDoesNotReplaceTheBrokers(t *testing.T) {
	b, exchange := broker(), &fakeExchange{fakeBonds: fakeBonds{bonds: []entity.BondYield{ofz("SU26001", "2027-04-01", "9")}}}
	h := bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {b}, "moex": {exchange}})
	h.yields.bonds.put("moex", cachedRead[[]entity.BondYield]{value: exchange.bonds, readAt: yieldNow.Add(-9 * time.Hour)})
	h.yields.bonds.put("tinvest", cachedRead[[]entity.BondYield]{value: b.bonds, readAt: yieldNow.Add(-6 * time.Hour)})
	h.yields.bonds.now = func() time.Time { return yieldNow }
	b.err, exchange.err = errors.New("down"), errors.New("down")
	resp := getYields(t, h, kindsReq(kindOFZ))
	assert.Equal(t, "14", rateByID(t, resp, "SU26001").GetRate())
	assert.Equal(t, "tinvest", rateByID(t, resp, "SU26001").Source)
}

// macroByUser resolves macro readers by user; "" is unattended work.
type macroByUser map[string]map[string]MacroReader

func (m macroByUser) MacroReadersFor(_ context.Context, userID string) (map[string]MacroReader, error) {
	return m[userID], nil
}

func TestYieldPublishers_InstanceKeyBeforeTheCallers(t *testing.T) {
	own := map[string]MacroReader{"fred": seriesReader{"DGS3MO": obsOn("2026-12-18", "1")}}
	req := kindsReq(apiv1.YieldKind_YIELD_KIND_US_TREASURY)
	resp := getYields(t, bondHandler(macroByUser{"": allSeries, "u": own}, nil), req)
	assert.Equal(t, "4.42", rateByID(t, resp, "DGS3MO").GetRate())
	resp = getYields(t, bondHandler(macroByUser{"u": own}, nil), req)
	assert.Equal(t, "1", rateByID(t, resp, "DGS3MO").GetRate())
}

func TestSeries_PartOfAPublisherFails(t *testing.T) {
	h := bondHandler(fakeMacroSource{"fred": seriesReader{
		"DGS3MO": obsOn("2026-12-18", "4.42"), "DGS30": obsOn("2026-12-18", "5.37"),
	}}, nil)
	resp := getYields(t, h, kindsReq(apiv1.YieldKind_YIELD_KIND_US_TREASURY))
	assert.Equal(t, []string{"DGS3MO", "DGS30"}, rateIDs(resp))
	fred := sourceOf(t, resp, "fred")
	assert.True(t, fred.Available)
	assert.True(t, fred.RefreshFailed, "some series are missing, and the source says so")
	assert.Nil(t, fred.UnavailableReason)

	resp = getYields(t, bondHandler(fakeMacroSource{}, nil), kindsReq(apiv1.YieldKind_YIELD_KIND_US_TREASURY))
	assert.Empty(t, resp.Rates)
	assert.Contains(t, sourceOf(t, resp, "fred").GetUnavailableReason(), "no FRED API key")
	assert.False(t, sourceOf(t, resp, "fred").RefreshFailed)
}

// TestGetYieldRates_AsksOnlyWhatIsNeeded: a page of pools must not spend the
// broker's token, and a chain names no bond.
func TestGetYieldRates_AsksOnlyWhatIsNeeded(t *testing.T) {
	b := broker()
	h := bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {b}, "moex": {withTerms(nil)}})
	for _, req := range []*apiv1.GetYieldRatesRequest{
		kindsReq(apiv1.YieldKind_YIELD_KIND_STABLECOIN), {Chains: []string{"Ethereum"}}, {Protocols: []string{"aave-v3"}},
	} {
		resp := getYields(t, h, req)
		assert.Equal(t, []string{"usd"}, rateIDs(resp))
		assert.Len(t, resp.Sources, 2, "the pools and the base of their premium")
	}
	assert.Zero(t, b.calls)

	resp := getYields(t, h, kindsReq(kindOFZ))
	assert.Equal(t, []string{"SU26001", "SU26002"}, rateIDs(resp))
	assert.Empty(t, resp.Groups)
	assert.Len(t, resp.Sources, 1)
}

// TestYieldPublishers_InstanceFirstThenTheCaller: every signed-in user sees the
// same rates; a caller's own account only fills what the instance lacks.
func TestYieldPublishers_InstanceFirstThenTheCaller(t *testing.T) {
	instance, own := broker(), &fakeBonds{bonds: []entity.BondYield{ofz("SU26OWN", "2028-01-01", "20")}}
	h := bondHandler(allSeries, nil).WithProviderSource(fakePublishers{
		"": {"tinvest": {instance}}, "u": {"tinvest": {own}},
	})
	assert.Equal(t, []string{"SU26001", "SU26002"}, rateIDs(getYields(t, h, kindsReq(kindOFZ))))
	assert.Zero(t, own.calls)

	h = bondHandler(allSeries, nil).WithProviderSource(fakePublishers{"u": {"tinvest": {own}}})
	assert.Equal(t, []string{"SU26OWN"}, rateIDs(getYields(t, h, kindsReq(kindOFZ))))
}

func TestBonds_SecondKeyIsTried(t *testing.T) {
	refused := &fakeBonds{err: errors.New("401")}
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {refused, broker()}}), kindsReq(kindOFZ))
	assert.Equal(t, []string{"SU26001", "SU26002"}, rateIDs(resp))
	assert.Equal(t, 1, refused.calls)
}

func TestBonds_PastTheirDayAreNotListed(t *testing.T) {
	b := &fakeBonds{bonds: append([]entity.BondYield{ofz("TODAY", "2026-12-22", "90"), ofz("PAST", "2026-12-01", "90")}, curve...)}
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {b}}), kindsReq(kindOFZ))
	assert.Equal(t, []string{"SU26001", "SU26002"}, rateIDs(resp))
}

func TestGetYieldRates_CallerGaveUp(t *testing.T) {
	ctx, cancel := context.WithCancel(yieldUser(t))
	cancel()
	_, err := bondHandler(allSeries, nil).GetYieldRates(ctx, connect.NewRequest(&apiv1.GetYieldRatesRequest{}))
	assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err))
}

// TestCorporate_NewBondIsLookedUp: a bond that appeared after the exchange was
// last read must not keep the broker's date while that read is still fresh.
func TestCorporate_NewBondIsLookedUp(t *testing.T) {
	b := broker(corp("OLD", "2027-07-10", "16"))
	exchange := withTerms(map[string]entity.BondTerms{"OLD": {YieldTo: onDay("2027-07-10")}})
	h := bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {b}, "moex": {exchange}})
	now := yieldNow
	clock := func() time.Time { return now }
	h.yields.cache.now, h.yields.bonds.now, h.macro.now = clock, clock, clock
	h.yields.terms.now = func() time.Time { return yieldNow } // read later than the bonds, so still fresh
	getYields(t, h, kindsReq(kindCorporate))

	now = now.Add(yieldTTL + time.Minute)
	b.bonds = append(b.bonds, corp("NEW", "2030-07-31", "16"))
	exchange.terms = map[string]entity.BondTerms{"OLD": {YieldTo: onDay("2027-07-10")}, "NEW": {YieldTo: onDay("2027-10-18"), Offer: true}}
	resp := getYields(t, h, kindsReq(kindCorporate))
	assert.Equal(t, "2027-10-18", rateByID(t, resp, "NEW").GetBond().GetOfferDate())
	assert.ElementsMatch(t, []string{"OLD", "NEW"}, exchange.asked)

	exchange.asked = nil
	getYields(t, h, kindsReq(kindCorporate))
	assert.Nil(t, exchange.asked, "the same bonds are not asked about again")

	// One more bond with the exchange down: what is known stays, marked.
	now = now.Add(yieldTTL + time.Minute)
	b.bonds = append(b.bonds, corp("NEWER", "2030-07-31", "16"))
	exchange.termsErr = errors.New("down")
	resp = getYields(t, h, kindsReq(kindCorporate))
	assert.Equal(t, "2027-10-18", rateByID(t, resp, "NEW").GetBond().GetOfferDate())
	assert.True(t, sourceOf(t, resp, "moex").Available)
	assert.True(t, sourceOf(t, resp, "moex").RefreshFailed)
}

// TestBonds_CallersExchangeAccount: the instance has only the keyless exchange,
// which fails for want of the root; the caller's account carries it.
func TestBonds_CallersExchangeAccount(t *testing.T) {
	keyless := &fakeExchange{fakeBonds: fakeBonds{err: errors.New("x509")}, termsErr: errors.New("x509")}
	own := &fakeExchange{fakeBonds: fakeBonds{bonds: curve}, terms: map[string]entity.BondTerms{"C1": {YieldTo: onDay("2027-07-10"), Offer: true}}}
	h := bondHandler(allSeries, nil).WithProviderSource(fakePublishers{"": {"moex": {keyless}}, "u": {"moex": {own}}})
	assert.Equal(t, []string{"SU26001", "SU26002"}, rateIDs(getYields(t, h, kindsReq(kindOFZ))))

	h = bondHandler(allSeries, nil).WithProviderSource(fakePublishers{
		"":  {"moex": {keyless}, "tinvest": {broker(corp("C1", "2030-01-01", "16"))}},
		"u": {"moex": {own}},
	})
	resp := getYields(t, h, kindsReq(kindCorporate))
	assert.Equal(t, "2027-07-10", rateByID(t, resp, "C1").GetBond().GetOfferDate())
	assert.True(t, sourceOf(t, resp, "moex").Available)
}

// TestBonds_OneAccountIsAskedOnce: for the operator the instance's account and
// the caller's are the same one, and a hanging broker must not be waited out
// twice.
func TestBonds_OneAccountIsAskedOnce(t *testing.T) {
	b := &fakeBonds{err: errors.New("status 504")}
	providers := map[string][]PriceProvider{"tinvest": {b}}
	h := bondHandler(allSeries, nil).WithProviderSource(fakePublishers{"": providers, "u": providers})
	getYields(t, h, kindsReq(kindOFZ))
	assert.Equal(t, 1, b.calls)
}

// TestOFZ_MissingYieldIsFilledFromTheExchange: only the row without one, and it
// names where its yield came from.
func TestOFZ_MissingYieldIsFilledFromTheExchange(t *testing.T) {
	b := &fakeBonds{bonds: []entity.BondYield{ofz("SU26001", "2027-04-01", ""), ofz("SU26002", "2027-10-18", "15"), ofz("SU26003", "2028-10-18", "")}}
	exchange := &fakeExchange{fakeBonds: fakeBonds{bonds: []entity.BondYield{
		ofz("SU26001", "2027-04-01", "14"), ofz("SU26002", "2027-10-18", "99"), ofz("SU26003", "2028-10-18", ""),
	}}}
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {b}, "moex": {exchange}}), kindsReq(kindOFZ))
	filled, kept, unknown := rateByID(t, resp, "SU26001"), rateByID(t, resp, "SU26002"), rateByID(t, resp, "SU26003")
	assert.Equal(t, "14", filled.GetRate())
	assert.Equal(t, "moex", filled.Source)
	assert.Equal(t, "15", kept.GetRate())
	assert.Equal(t, "tinvest", kept.Source)
	assert.Nil(t, unknown.Rate)
	assert.Equal(t, "tinvest", unknown.Source)
	assert.Len(t, resp.Rates, 3)
}

func TestCorporate_SecondExchangeAccountIsTried(t *testing.T) {
	refused := &fakeExchange{termsErr: errors.New("x509")}
	good := withTerms(map[string]entity.BondTerms{"C1": {YieldTo: onDay("2027-07-10"), Offer: true}})
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{
		"tinvest": {broker(corp("C1", "2030-01-01", "16"))}, "moex": {refused, good},
	}), kindsReq(kindCorporate))
	assert.Equal(t, "2027-07-10", rateByID(t, resp, "C1").GetBond().GetOfferDate())
}

// assertUnconfirmed: listed with its yield, and with nothing that rests on terms
// the exchange did not confirm.
func assertUnconfirmed(t *testing.T, resp *apiv1.GetYieldRatesResponse, id string) {
	t.Helper()
	got := rateByID(t, resp, id)
	assert.NotNil(t, got.Rate, id)
	assert.NotNil(t, got.GetBond().MaturityDate, id)
	assert.True(t, got.GetBond().TermsUnconfirmed, id)
	assert.Nil(t, got.Premium, id)
	assert.Nil(t, got.GetBond().HighPremium, id)
	assert.Nil(t, got.GetBond().YieldToDate, "%s: an assumed date must not look confirmed", id)
	assert.Nil(t, got.GetBond().OfferDate, id)
	assert.Nil(t, got.GetBond().TermDays, id)
}

// TestCorporate_TermsNotConfirmed: to the broker an indexed bond and one with an
// offer it does not mention look like a plain one, so without the exchange none
// of the three is compared.
func TestCorporate_TermsNotConfirmed(t *testing.T) {
	bonds := broker(corp("LINKED", "2030-04-19", "1.37"), corp("OFFER", "2030-07-31", "16"), corp("PLAIN", "2027-07-10", "30"))
	for name, exchange := range map[string][]PriceProvider{
		"no exchange":            nil,
		"unreadable":             {&fakeExchange{termsErr: errors.New("down")}},
		"answers, lists none":    {withTerms(nil)},
		"answers without a date": {withTerms(map[string]entity.BondTerms{"LINKED": {}, "OFFER": {}, "PLAIN": {}})},
	} {
		t.Run(name, func(t *testing.T) {
			resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {bonds}, "moex": exchange}), kindsReq(kindCorporate, kindOFZ))
			for _, id := range []string{"LINKED", "OFFER", "PLAIN"} {
				assertUnconfirmed(t, resp, id)
			}
			ofz := rateByID(t, resp, "SU26002")
			assert.False(t, ofz.GetBond().TermsUnconfirmed, "the series of an OFZ settles its terms")
			assertPremium(t, ofz.Premium, basisOFZ, "15", "0")
		})
	}
}

// TestCorporate_OtherReasonsAreNotUnconfirmedTerms: a client can tell why there
// is no premium.
func TestCorporate_OtherReasonsAreNotUnconfirmedTerms(t *testing.T) {
	parts, yuan, silent, plain := corp("PARTS", "2027-07-10", "16"), corp("YUAN", "2027-07-10", "8"), corp("SILENT", "2027-07-10", ""), corp("PLAIN", "2027-07-10", "16")
	parts.Amortizing, yuan.Currency = true, "CNY"
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{
		"tinvest": {broker(parts, yuan, silent, plain)}, "moex": {settling(parts, yuan, silent, plain)},
	}), kindsReq(kindCorporate))
	for _, id := range []string{"PARTS", "YUAN", "SILENT"} {
		assert.Nil(t, rateByID(t, resp, id).Premium, id)
		assert.False(t, rateByID(t, resp, id).GetBond().TermsUnconfirmed, id)
	}
	got := rateByID(t, resp, "PLAIN")
	assertPremium(t, got.Premium, basisOFZ, "14.5", "1.5")
	assert.False(t, got.GetBond().TermsUnconfirmed)
	require.NotNil(t, got.GetBond().HighPremium)
}

// TestCorporate_TermsHoldForTheirTTL: the exchange fails after a good read. The
// broker keeps answering, so only the age of the terms changes.
func TestCorporate_TermsHoldForTheirTTL(t *testing.T) {
	plain, parts, linked := corp("PLAIN", "2027-07-10", "16"), corp("PARTS", "2027-07-10", "16"), corp("LINKED", "2030-04-19", "1.37")
	b := broker(plain, parts, linked)
	exchange := withTerms(map[string]entity.BondTerms{
		"PLAIN": {YieldTo: plain.Maturity}, "PARTS": {YieldTo: parts.Maturity, Amortizing: true}, "LINKED": {Indexed: true},
	})
	h := bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {b}, "moex": {exchange}})
	now := yieldNow
	clock := func() time.Time { return now }
	h.yields.cache.now, h.yields.bonds.now, h.yields.terms.now, h.macro.now = clock, clock, clock, clock
	getYields(t, h, kindsReq(kindCorporate))
	exchange.termsErr = errors.New("down")

	// A new bond asks the exchange early. That read fails, and the answers about
	// the others are no older for it.
	now = yieldNow.Add(yieldTTL - time.Minute)
	b.bonds = append(b.bonds, corp("NEW", "2027-07-10", "16"))
	h.yields.bonds.expire(bondBroker)
	resp := getYields(t, h, kindsReq(kindCorporate))
	assertPremium(t, rateByID(t, resp, "PLAIN").Premium, basisOFZ, "14.5", "1.5")
	assert.False(t, rateByID(t, resp, "PLAIN").GetBond().TermsUnconfirmed)
	assertUnconfirmed(t, resp, "NEW")

	now = yieldNow.Add(yieldTTL)
	resp = getYields(t, h, kindsReq(kindCorporate))
	assertUnconfirmed(t, resp, "PLAIN")
	assertUnconfirmed(t, resp, "PARTS")
	assert.True(t, rateByID(t, resp, "PARTS").GetBond().Amortizing, "the type of a bond does not go stale")
	assert.NotContains(t, rateIDs(resp), "LINKED")
	assert.True(t, sourceOf(t, resp, "moex").RefreshFailed)
}

// TestCorporate_AmortizingByEitherSource: the broker misses the flag on some.
func TestCorporate_AmortizingByEitherSource(t *testing.T) {
	byBroker, byExchange := corp("BROKER", "2027-07-10", "16"), corp("EXCHANGE", "2027-07-10", "16")
	byBroker.Amortizing = true
	exchange := settling(byBroker)
	exchange.terms["EXCHANGE"] = entity.BondTerms{YieldTo: byExchange.Maturity, Amortizing: true}
	resp := getYields(t, bondHandler(allSeries, map[string][]PriceProvider{
		"tinvest": {broker(byBroker, byExchange)}, "moex": {exchange},
	}), kindsReq(kindCorporate))
	for _, id := range []string{"BROKER", "EXCHANGE"} {
		got := rateByID(t, resp, id)
		assert.True(t, got.GetBond().Amortizing, id)
		assert.Nil(t, got.Premium, id)
		assert.Nil(t, got.GetBond().HighPremium, id)
		assert.False(t, got.GetBond().TermsUnconfirmed, id)
	}
}

// countedSeries is a publisher of series that counts what it is asked.
type countedSeries struct {
	seriesReader
	calls atomic.Int32
	err   error
}

func (c *countedSeries) Latest(ctx context.Context, series string) (entity.MacroObservation, error) {
	c.calls.Add(1)
	if c.err != nil {
		return entity.MacroObservation{}, c.err
	}
	return c.seriesReader.Latest(ctx, series)
}

// everySource is a handler over one counted double of each source.
type everySource struct {
	h         *Handler
	pools     *fakeYieldSource
	fred, cbr *countedSeries
	broker    *fakeBonds
	exchange  *fakeExchange
}

func newEverySource(change func(*YieldConfig)) everySource {
	e := everySource{
		pools:    &fakeYieldSource{pools: []entity.YieldPool{stablePool("usd", "100", "6.42")}},
		fred:     &countedSeries{seriesReader: allSeries["fred"].(seriesReader)},
		cbr:      &countedSeries{seriesReader: allSeries["cbr"].(seriesReader)},
		broker:   broker(corp("C1", "2027-07-10", "16")),
		exchange: withTerms(map[string]entity.BondTerms{"C1": {YieldTo: onDay("2027-07-10")}}),
	}
	e.exchange.bonds = curve
	cfg := testYieldConfig
	change(&cfg)
	e.h = NewHandler(nil, slog.New(slog.DiscardHandler)).WithYields(e.pools, &fakeYieldStore{}, cfg).
		WithMacroSource(fakeMacroSource{"fred": e.fred, "cbr": e.cbr}).
		WithProviderSource(fakePublishers{"": {"tinvest": {e.broker}, "moex": {e.exchange}}})
	clock := func() time.Time { return yieldNow }
	e.h.yields.cache.now, e.h.yields.bonds.now, e.h.yields.terms.now, e.h.macro.now = clock, clock, clock, clock
	return e
}

// asked is how many reads each source got.
func (e everySource) asked() map[string]int {
	return map[string]int{"defillama": e.pools.calls, "fred": int(e.fred.calls.Load()), "cbr": int(e.cbr.calls.Load()),
		"tinvest": e.broker.calls, "moex": e.exchange.calls + e.exchange.termCalls}
}

// TestSourceSwitches: each source turned off alone is not asked and is named as
// turned off, not as failed; the others are asked and answer as before.
func TestSourceSwitches(t *testing.T) {
	all := newEverySource(func(*YieldConfig) {})
	getYields(t, all.h, &apiv1.GetYieldRatesRequest{})
	for source, n := range all.asked() {
		require.Positive(t, n, source)
	}

	for _, off := range []string{"defillama", "fred", "cbr", "tinvest", "moex"} {
		t.Run(off, func(t *testing.T) {
			e := newEverySource(func(c *YieldConfig) {
				if off == "defillama" {
					c.PoolsOff = true
				} else {
					c.SourcesOff = []string{off}
				}
			})
			var resp *apiv1.GetYieldRatesResponse
			for range 3 {
				resp = getYields(t, e.h, &apiv1.GetYieldRatesRequest{})
			}
			for source, n := range e.asked() {
				if source == off {
					assert.Zero(t, n, source)
				} else {
					assert.Positive(t, n, source)
				}
			}
			for _, s := range resp.Sources {
				assert.Equal(t, s.Source == off, s.TurnedOff, s.Source)
				assert.Equal(t, s.Source != off, s.Available, s.Source)
				assert.False(t, s.RefreshFailed, s.Source)
			}
			assert.Equal(t, turnedOff, sourceOf(t, resp, off).GetUnavailableReason())
			for _, r := range resp.Rates {
				assert.NotEqual(t, off, r.Source, r.Id)
			}
		})
	}
}

// TestSourceSwitches_WhatElseGoes: the premiums measured from a source go with it,
// and OFZ pass to the exchange when the broker is off.
func TestSourceSwitches_WhatElseGoes(t *testing.T) {
	off := func(source string) *apiv1.GetYieldRatesResponse {
		return getYields(t, newEverySource(func(c *YieldConfig) { c.SourcesOff = []string{source} }).h, &apiv1.GetYieldRatesRequest{})
	}
	assert.Nil(t, rateByID(t, off("fred"), "usd").Premium)
	assert.NotNil(t, rateByID(t, off("cbr"), "C1").Premium)
	assert.Nil(t, rateByID(t, off("moex"), "C1").Premium)
	resp := off("tinvest")
	assert.Equal(t, "moex", rateByID(t, resp, "SU26001").Source)
	assert.NotContains(t, rateIDs(resp), "C1")
}

// TestSourceSwitches_LeaveMacroRatesAlone: the two share what is in memory, and
// the switch is about GetYieldRates only, in both directions.
func TestSourceSwitches_LeaveMacroRatesAlone(t *testing.T) {
	e := newEverySource(func(c *YieldConfig) { c.SourcesOff = []string{"cbr"} })
	macro, err := e.h.GetMacroRates(yieldUser(t), connect.NewRequest(&apiv1.GetMacroRatesRequest{Series: []string{"cbr_key_rate"}}))
	require.NoError(t, err)
	assert.True(t, macro.Msg.Series[0].Available)
	require.EqualValues(t, 1, e.cbr.calls.Load())

	resp := getYields(t, e.h, &apiv1.GetYieldRatesRequest{})
	assert.True(t, sourceOf(t, resp, "cbr").TurnedOff, "the key rate is in memory and is still not used")
	assert.False(t, sourceOf(t, resp, "cbr").Available)
	assert.EqualValues(t, 1, e.cbr.calls.Load())
}

// TestRetryPause: every source fails. Opening the page again and again asks each
// of them once a pause, and the last known rates stay, dated and marked.
func TestRetryPause(t *testing.T) {
	e := newEverySource(func(*YieldConfig) {})
	e.h.WithRetryPause(time.Minute)
	now := yieldNow
	clock := func() time.Time { return now }
	e.h.yields.cache.now, e.h.yields.bonds.now, e.h.yields.terms.now, e.h.macro.now = clock, clock, clock, clock
	before := rateIDs(getYields(t, e.h, &apiv1.GetYieldRatesRequest{}))

	now = now.Add(yieldTTL + time.Minute)
	down := errors.New("down")
	e.pools.err, e.fred.err, e.cbr.err, e.broker.err, e.exchange.err, e.exchange.termsErr = down, down, down, down, down, down
	getYields(t, e.h, &apiv1.GetYieldRatesRequest{})
	first := e.asked()
	var resp *apiv1.GetYieldRatesResponse
	for range 10 {
		now = now.Add(5 * time.Second)
		resp = getYields(t, e.h, &apiv1.GetYieldRatesRequest{})
		_, err := e.h.GetMacroRates(yieldUser(t), connect.NewRequest(&apiv1.GetMacroRatesRequest{Series: []string{"cbr_key_rate"}}))
		require.NoError(t, err)
	}
	assert.Equal(t, first, e.asked(), "ten more openings within the pause ask nobody")
	assert.Equal(t, before, rateIDs(resp))
	for _, s := range resp.Sources {
		assert.True(t, s.RefreshFailed, s.Source)
		assert.False(t, s.TurnedOff, s.Source)
		if s.Available {
			assert.Equal(t, yieldNow, s.ReadAt.AsTime(), s.Source)
		}
	}

	now = now.Add(time.Minute)
	e.pools.err, e.fred.err, e.cbr.err, e.broker.err, e.exchange.err, e.exchange.termsErr = nil, nil, nil, nil, nil, nil
	for _, s := range getYields(t, e.h, &apiv1.GetYieldRatesRequest{}).Sources {
		assert.False(t, s.RefreshFailed, "%s is read again after the pause", s.Source)
	}
}

// TestRetryPause_KeepsTheReason: a pause says what is wrong, not that it is one.
func TestRetryPause_KeepsTheReason(t *testing.T) {
	exchange := &fakeExchange{fakeBonds: fakeBonds{err: fmt.Errorf("moex: %w", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}})}}
	h := bondHandler(allSeries, map[string][]PriceProvider{"moex": {exchange}}).WithRetryPause(time.Minute)
	for range 2 {
		resp := getYields(t, h, kindsReq(kindOFZ))
		assert.Contains(t, sourceOf(t, resp, "moex").GetUnavailableReason(), "root_ca")
	}
	assert.Equal(t, 1, exchange.calls)
}

// hangingBonds is a broker that answers when release is closed.
type hangingBonds struct {
	fakeBonds
	begun, release chan struct{}
}

func (f *hangingBonds) BondYields(ctx context.Context) ([]entity.BondYield, error) {
	f.begun <- struct{}{}
	<-f.release
	return f.fakeBonds.BondYields(ctx)
}

// TestGetYieldRates_WhileTheBrokerIsRead: a slow read is no failure. Another
// caller gets the last known bonds unmarked, and the exchange is not asked in the
// broker's place.
func TestGetYieldRates_WhileTheBrokerIsRead(t *testing.T) {
	slow := &hangingBonds{fakeBonds: fakeBonds{bonds: curve}, begun: make(chan struct{}, 1), release: make(chan struct{})}
	exchange := &fakeExchange{fakeBonds: fakeBonds{bonds: curve}}
	h := bondHandler(allSeries, map[string][]PriceProvider{"tinvest": {slow}, "moex": {exchange}}).WithRetryPause(time.Minute)
	old := yieldNow.Add(-6 * time.Hour)
	h.yields.bonds.put("tinvest", cachedRead[[]entity.BondYield]{value: curve, readAt: old})

	first := make(chan struct{})
	go func() {
		defer close(first)
		_, _ = h.yields.bonds.read(context.Background(), "tinvest", "", slow.BondYields)
	}()
	<-slow.begun
	// Lets a caller who waits for the broker go, to fail below instead of hanging.
	release := sync.OnceFunc(func() { close(slow.release) })
	defer time.AfterFunc(5*time.Second, release).Stop()
	resp := getYields(t, h, kindsReq(kindOFZ))
	release()
	<-first

	require.Len(t, resp.Sources, 1)
	assert.Equal(t, "tinvest", resp.Sources[0].Source)
	assert.False(t, resp.Sources[0].RefreshFailed)
	assert.Equal(t, old, resp.Sources[0].ReadAt.AsTime())
	assert.Len(t, resp.Rates, len(curve))
	assert.Zero(t, exchange.calls)
}
