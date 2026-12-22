package tinvest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveBonds answers the two calls BondYields makes. asked receives the
// instruments named in each request for yields.
func serveBonds(t *testing.T, universe, values []byte, asked *[][]string) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Bonds") {
			_, _ = w.Write(universe)
			return
		}
		var req struct {
			InstrumentID []string `json:"instrumentId"`
			Values       []string `json:"values"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, []string{"INSTRUMENT_VALUE_YIELD"}, req.Values)
		*asked = append(*asked, req.InstrumentID)
		if values == nil {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		_, _ = w.Write(values)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{Token: "secret-token", BaseURL: srv.URL, Transport: http.DefaultTransport})
	require.NoError(t, err)
	return NewProvider(c)
}

func liveFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return b
}

// TestBondYields_LiveAnswer: both answers were captured from the broker on
// 2026-12-22 and cut to a few bonds of every sort; the public fields read here
// are unchanged.
func TestBondYields_LiveAnswer(t *testing.T) {
	var asked [][]string
	p := serveBonds(t, liveFile(t, "bonds_live.json"), liveFile(t, "market_values_live.json"), &asked)
	bonds, err := p.BondYields(t.Context())
	require.NoError(t, err)

	got := map[string]entity.BondYield{}
	var ofz, corporate []string
	for _, b := range bonds {
		got[b.ID] = b
		if b.Kind == entity.YieldKindOFZ {
			ofz = append(ofz, b.Name)
		} else {
			corporate = append(corporate, b.Name)
		}
	}
	assert.ElementsMatch(t, []string{"ОФЗ 26207", "ОФЗ 26238", "ОФЗ 26245"}, ofz)
	// Out: a floating coupon, a perpetual one, a municipal one, and a bond of
	// the same issuer as two listed ones that the broker rates high risk.
	assert.ElementsMatch(t, []string{
		"Атомэнергопром 001Р-06", "ФосАгро БО-02-05", "СФО Сплит Финанс 1 01", "ИКС 5 Финанс 003P-10",
		"Р-Вижн 001Р-02", "РЖД БО 001P-40R", "Сбербанк 001P-SBER56", "Легенда БО 002Р-04",
		"Банк ГПБ БО 001Р-17Р", "РЖД БО 001Р-25R", "Россети БО 001P-24R",
	}, corporate)
	require.Len(t, asked, 1)
	assert.Len(t, asked[0], 14)

	ofz26238 := got["SU26238RMFS4"]
	assert.Equal(t, "2041-05-15", ofz26238.YieldTo.Format(time.DateOnly))
	assert.Equal(t, "2026-12-22", ofz26238.ObservedAt.Format(time.DateOnly))
	require.NotNil(t, ofz26238.Yield)

	offer := got["RU000A10B115"]
	assert.Equal(t, "17.69", offer.Yield.String())
	assert.True(t, offer.YieldTo.IsZero(), "the broker does not say what the yield runs to")
	assert.Equal(t, "2030-05-10", offer.Call.Format(time.DateOnly))
	assert.Equal(t, "2035-01-14", offer.Maturity.Format(time.DateOnly))

	assert.Nil(t, got["RU000A104SY8"].Yield, "no yield stated is not a yield of zero")
	assert.Equal(t, "USD", got["RU000A10C3M0"].Currency, "of the nominal, though it settles in roubles")
	assert.True(t, got["RU000A10AAQ4"].Amortizing)
}

// TestBondKind changes one fact at a time in a bond that is listed.
func TestBondKind(t *testing.T) {
	listed := bondFacts{Instrument: Instrument{Ticker: "RU1", RealExchange: RealExchangeMOEX},
		Sector: "energy", RiskLevel: riskLevelLow, LiquidityFlag: true}
	kind, ok := listed.kind()
	assert.True(t, ok)
	assert.Equal(t, entity.YieldKindCorporate, kind)

	for name, change := range map[string]func(*bondFacts){
		"moderate risk":   func(b *bondFacts) { b.RiskLevel = "RISK_LEVEL_MODERATE" },
		"no rating":       func(b *bondFacts) { b.RiskLevel = "RISK_LEVEL_UNSPECIFIED" },
		"illiquid":        func(b *bondFacts) { b.LiquidityFlag = false },
		"floating coupon": func(b *bondFacts) { b.FloatingCouponFlag = true },
		"perpetual":       func(b *bondFacts) { b.PerpetualFlag = true },
		"municipal":       func(b *bondFacts) { b.Sector = "municipal" },
		"state eurobond":  func(b *bondFacts) { b.Sector = "government" },
		"unknown sector":  func(b *bondFacts) { b.Sector = "" },
		"other exchange":  func(b *bondFacts) { b.RealExchange = RealExchangeRTS },
		"blocked":         func(b *bondFacts) { b.BlockedTCAFlag = true },
	} {
		b := listed
		change(&b)
		_, ok := b.kind()
		assert.False(t, ok, name)
	}
}

func TestBondYields_OneRowPerTicker(t *testing.T) {
	row := func(uid string) string {
		return `{"uid":"` + uid + `","ticker":"SU26238RMFS4","realExchange":"REAL_EXCHANGE_MOEX","maturityDate":"2041-05-15T00:00:00Z"}`
	}
	var asked [][]string
	p := serveBonds(t, []byte(`{"instruments":[`+row("first")+`,`+row("second")+`]}`), []byte(`{}`), &asked)
	bonds, err := p.BondYields(t.Context())
	require.NoError(t, err)
	assert.Len(t, bonds, 1)
	assert.Equal(t, [][]string{{"first"}}, asked)
}

func TestBondYields_Failures(t *testing.T) {
	var asked [][]string
	_, err := serveBonds(t, liveFile(t, "bonds_live.json"), nil, &asked).BondYields(t.Context())
	require.ErrorContains(t, err, "504", "a universe without yields is not an answer")
	assert.NotContains(t, err.Error(), "secret-token")

	_, err = serveBonds(t, []byte(`{"instruments":[]}`), []byte(`{}`), &asked).BondYields(t.Context())
	assert.ErrorContains(t, err, "no bond in scope")
}
