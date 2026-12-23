package tinvest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// brokerStub serves a universe and a portfolio, stalling on the paths named,
// and counts what was asked.
type brokerStub struct {
	bodies map[string]string
	stalls map[string]bool
	absent map[string]bool
	calls  map[string]int
}

func newBrokerStub(t *testing.T, portfolio string) (*brokerStub, *BrokerSyncer) {
	t.Helper()
	s := &brokerStub{bodies: map[string]string{pathPortfolio: portfolio}, stalls: map[string]bool{}, absent: map[string]bool{}, calls: map[string]int{}}
	for path, body := range brokerUniverse {
		s.bodies[path] = body
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls[r.URL.Path]++
		if s.stalls[r.URL.Path] {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		if s.absent[r.URL.Path] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body := s.bodies[r.URL.Path]
		if body == "" {
			body = `{}`
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{Token: "t", BaseURL: srv.URL, Transport: srv.Client().Transport})
	require.NoError(t, err)
	return s, NewBrokerSyncer(c, "acc-1")
}

func position(figi, ticker, classCode string) string {
	return `{"figi":"` + figi + `","ticker":"` + ticker + `","classCode":"` + classCode + `","instrumentType":"share",` +
		`"quantity":{"units":"10","nano":0},"currentPrice":{"currency":"rub","units":"1","nano":0}}`
}

// TestCatalog_KeepsWhatWasReadBeforeAStall: the next sync asks only for the
// list that failed, and until it has it there is no universe to sync against.
func TestCatalog_KeepsWhatWasReadBeforeAStall(t *testing.T) {
	stub, syncer := newBrokerStub(t, `{"positions":[`+position("BBG004730N88", "GAZP", "TQBR")+`]}`)
	stub.stalls[pathBonds] = true
	_, _, err := syncer.SyncBroker(t.Context())
	require.ErrorContains(t, err, "504")

	stub.stalls[pathBonds] = false
	got, _, err := syncer.SyncBroker(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "Gazprom", got[0].Name)
	assert.Equal(t, map[string]int{pathPortfolio: 2, pathShares: 1, pathEtfs: 1, pathBonds: 2}, stub.calls)
}

// TestCatalog_AListPastItsAgeIsNotServed: kept lists age one by one.
func TestCatalog_AListPastItsAgeIsNotServed(t *testing.T) {
	stub, syncer := newBrokerStub(t, `{"positions":[]}`)
	require.NoError(t, syncer.catalog.warm(t.Context()))

	syncer.catalog.parts[1].loadedAt = time.Now().Add(-catalogTTL - time.Second)
	stub.stalls[pathEtfs] = true
	require.Error(t, syncer.catalog.warm(t.Context()), "an expired list does not stand in for a fresh one")
	assert.Equal(t, 1, stub.calls[pathShares], "the lists still within their age are not asked for again")
}

// TestCatalog_LooksAgainForAnUnseenInstrument: paper listed after the list was
// read is found by reading that list again, once; paper the broker does not
// list is remembered as such.
func TestCatalog_LooksAgainForAnUnseenInstrument(t *testing.T) {
	stub, syncer := newBrokerStub(t, `{"positions":[]}`)
	_, _, err := syncer.SyncBroker(t.Context())
	require.NoError(t, err)

	stub.bodies[pathPortfolio] = `{"positions":[` + position("BBG00NEWPAPR", "NEWP", "") + `]}`
	stub.bodies[pathShares] = `{"instruments":[{"figi":"BBG00NEWPAPR","ticker":"NEWP","name":"New Paper","currency":"rub","lot":1,
		"realExchange":"REAL_EXCHANGE_RTS","apiTradeAvailableFlag":true}]}`
	got, skips, err := syncer.SyncBroker(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, MarketSPBEX, got[0].Market, "the venue comes from the list, not from a guess by currency")
	assert.Zero(t, skips.DefaultedMarket)
	assert.Equal(t, 2, stub.calls[pathShares])
	assert.Equal(t, 1, stub.calls[pathBonds], "only the list that would carry it")

	stub.bodies[pathPortfolio] = `{"positions":[` + position("BBG00BLOCKED", "US0000000000", "") + `]}`
	for range 3 {
		_, skips, err = syncer.SyncBroker(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, skips.DefaultedMarket, "still counted, never silent")
	}
	assert.Equal(t, 3, stub.calls[pathShares], "looked for once")
}

// TestCatalog_ASecondLookThatFailedProvesNothing: the list in hand is still
// good for everything else, so the sync goes on, and the instrument is not
// remembered as absent: the next sync looks again and finds it.
func TestCatalog_ASecondLookThatFailedProvesNothing(t *testing.T) {
	newPaper := `{"instruments":[
		{"figi":"BBG004730N88","ticker":"GAZP","name":"Gazprom","currency":"rub","lot":10,"realExchange":"REAL_EXCHANGE_MOEX","apiTradeAvailableFlag":true},
		{"figi":"BBG00NEWPAPR","ticker":"NEWP","name":"New Paper","currency":"rub","lot":1,
		"realExchange":"REAL_EXCHANGE_RTS","apiTradeAvailableFlag":true}]}`
	for name, tc := range map[string]struct {
		left   time.Duration
		breakf func(*brokerStub)
		asked  int
	}{
		"stalled":      {time.Hour, func(s *brokerStub) { s.stalls[pathShares] = true }, 1},
		"empty answer": {time.Hour, func(s *brokerStub) { s.bodies[pathShares] = `{"instruments":[]}` }, 1},
		"no time left": {optionalRoom - time.Second, func(*brokerStub) {}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			stub, syncer := newBrokerStub(t, `{"positions":[]}`)
			require.NoError(t, syncer.catalog.warm(t.Context()))
			stub.bodies[pathPortfolio] = `{"positions":[` + position("BBG004730N88", "GAZP", "TQBR") + `,` + position("BBG00NEWPAPR", "NEWP", "") + `]}`
			before := stub.calls[pathShares]

			tc.breakf(stub)
			ctx, cancel := context.WithTimeout(t.Context(), tc.left)
			got, skips, err := syncer.SyncBroker(ctx)
			cancel()
			require.NoError(t, err)
			assert.Len(t, got, 2, "both positions are reported")
			assert.Equal(t, "Gazprom", got[0].Name, "the list in hand still serves")
			assert.Equal(t, 1, skips.DefaultedMarket, "the guess is counted")
			assert.Equal(t, tc.asked, stub.calls[pathShares]-before)

			stub.stalls[pathShares] = false
			stub.bodies[pathShares] = newPaper
			got, skips, err = syncer.SyncBroker(t.Context())
			require.NoError(t, err)
			assert.Zero(t, skips.DefaultedMarket)
			assert.Equal(t, MarketSPBEX, got[1].Market)
		})
	}
}

// TestCatalog_AnUnknownNameIsAskedOnce: the broker holds paper its own lookup
// does not know. That is an answer, kept as long as an absence from the lists,
// and it must not read as a failing gateway sync after sync.
func TestCatalog_AnUnknownNameIsAskedOnce(t *testing.T) {
	stub, syncer := newBrokerStub(t, `{"positions":[`+position("BBG00BLOCKED", "US0000000000", "")+`]}`)
	stub.absent[pathInstrumentBy] = true
	sync := func() {
		got, _, err := syncer.SyncBroker(t.Context())
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "US0000000000", got[0].Name, "the ticker stands in")
	}
	for range 3 {
		sync()
	}
	assert.Equal(t, 1, stub.calls[pathInstrumentBy])
	trouble, failing := syncer.Trouble()
	assert.False(t, failing)
	assert.Zero(t, trouble.Failed)

	cached := syncer.catalog.offUniverse["BBG00BLOCKED"]
	cached.at = time.Now().Add(-catalogTTL - time.Second)
	syncer.catalog.offUniverse["BBG00BLOCKED"] = cached
	sync()
	assert.Equal(t, 2, stub.calls[pathInstrumentBy], "asked again once the age runs out")

	stub.absent[pathInstrumentBy], stub.stalls[pathInstrumentBy] = false, true
	syncer.catalog.offUniverse = map[string]offName{}
	sync()
	sync()
	assert.Equal(t, 4, stub.calls[pathInstrumentBy], "a failed lookup proves nothing and is not kept")
}
