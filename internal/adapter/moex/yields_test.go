package moex

import (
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

// serveBonds answers every request with a file of testdata, recorded on
// 2026-12-22, and returns the requests it saw.
func serveBonds(t *testing.T, file string) (*Provider, *[]*http.Request) {
	t.Helper()
	body, err := os.ReadFile("testdata/" + file)
	require.NoError(t, err)
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return NewProvider(NewClient(Config{BaseURL: srv.URL})), &seen
}

func TestBondYields_FixedCouponOFZOnly(t *testing.T) {
	p, seen := serveBonds(t, "ofz_yields.json")
	bonds, err := p.BondYields(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "/iss/engines/stock/markets/bonds/boards/TQOB/securities.json", (*seen)[0].URL.Path)

	require.Len(t, bonds, 3, "no floating, inflation-linked or yuan OFZ")
	got := map[string]entity.BondYield{}
	for _, b := range bonds {
		got[b.ID] = b
		assert.Equal(t, entity.YieldKindOFZ, b.Kind)
		assert.Equal(t, "RUB", b.Currency)
		assert.Equal(t, b.Maturity, b.YieldTo)
	}

	today := got["SU26207RMFS9"]
	assert.Equal(t, "13.9205", today.Yield.String())
	assert.Equal(t, "2027-02-03", today.YieldTo.Format(time.DateOnly))
	assert.Equal(t, "2026-12-22", today.ObservedAt.Format(time.DateOnly))
	assert.Equal(t, "RU000A0JS3W6", today.ISIN)

	before := got["SU26238RMFS4"]
	assert.Equal(t, "17.3", before.Yield.String(), "not traded today: the previous session's")
	assert.Equal(t, "2026-12-21", before.ObservedAt.Format(time.DateOnly))

	assert.Nil(t, got["SU26231RMFS9"].Yield, "the exchange's zero is no yield")
}

func TestBondTerms(t *testing.T) {
	p, seen := serveBonds(t, "bond_terms.json")
	terms, err := p.BondTerms(t.Context(), []string{"RU000A10B115", "RU000A10B7W1"})
	require.NoError(t, err)
	assert.Equal(t, "RU000A10B115,RU000A10B7W1", (*seen)[0].URL.Query().Get("securities"))

	assert.Equal(t, entity.BondTerms{YieldTo: day("2030-05-15"), Offer: true}, terms["RU000A10B115"])
	assert.Equal(t, entity.BondTerms{YieldTo: day("2028-03-18")}, terms["RU000A10B7W1"], "a maturity is not an offer")
	assert.Equal(t, entity.BondTerms{YieldTo: day("2030-04-19"), Indexed: true}, terms["RU000A10GEW1"])
	assert.Equal(t, entity.BondTerms{YieldTo: day("2027-05-26"), Amortizing: true}, terms["RU000A1043K9"])
	assert.NotContains(t, terms, "RU000A102QJ7", "a perpetual bond has no yield date")
}

// TestBondTerms_PartialRows: what the exchange leaves out is not taken for a
// plain bond, and what it does say of the type is kept.
func TestBondTerms_PartialRows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"securities": {"columns": ["SECID", "BONDTYPE"], "data": [
				["PARTS", "Амортизируемая облигация"], ["UNTYPED", null]]},
			"marketdata_yields": {"columns": ["SECID", "YIELDDATE", "YIELDDATETYPE"], "data": [
				["PARTS", null, null], ["UNTYPED", "2028-03-18", "MATDATE"], ["UNLISTED", "2028-03-18", "MATDATE"]]}}`))
	}))
	t.Cleanup(srv.Close)
	terms, err := NewProvider(NewClient(Config{BaseURL: srv.URL})).BondTerms(t.Context(), []string{"PARTS", "UNTYPED", "UNLISTED"})
	require.NoError(t, err)
	assert.Equal(t, map[string]entity.BondTerms{"PARTS": {Amortizing: true}}, terms)
}

func TestBondTerms_AsksInBatches(t *testing.T) {
	p, seen := serveBonds(t, "bond_terms.json")
	_, err := p.BondTerms(t.Context(), make([]string, batchSize+1))
	require.NoError(t, err)
	require.Len(t, *seen, 2)
	assert.Equal(t, batchSize-1, strings.Count((*seen)[0].URL.Query().Get("securities"), ","))
}

func TestBondYields_AnswerWithoutOFZIsAnError(t *testing.T) {
	p, _ := serveBonds(t, "bond_terms.json")
	_, err := p.BondYields(t.Context())
	assert.ErrorContains(t, err, "no fixed-coupon OFZ")
}
