package marketdata

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	kindTreasury = apiv1.YieldKind_YIELD_KIND_US_TREASURY
	kindMoney    = apiv1.YieldKind_YIELD_KIND_MONEY_MARKET
)

// slowPublishers stands for the broker, the exchange, FRED and the Bank of Russia.
// Each read is named "source" or "source/what" and lasts as long as takes says of
// either; one that is cut short fails with the error of its context.
type slowPublishers struct {
	mu    sync.Mutex
	takes map[string]time.Duration
	errs  map[string]error
	asked map[string]int
	// more are bonds the broker states besides its usual ones.
	more []entity.BondYield
}

func (s *slowPublishers) read(ctx context.Context, source, what string) error {
	name := source + "/" + what
	s.mu.Lock()
	s.asked[name]++
	wait, err := max(s.takes[source], s.takes[name]), s.errs[source]
	s.mu.Unlock()
	select {
	case <-time.After(wait):
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *slowPublishers) requests() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.asked)
}

type slowSeries struct {
	*slowPublishers
	source string
}

func (s slowSeries) Latest(ctx context.Context, series string) (entity.MacroObservation, error) {
	if err := s.read(ctx, s.source, series); err != nil {
		return entity.MacroObservation{}, err
	}
	return allSeries[s.source].Latest(ctx, series)
}

type slowBroker struct {
	PriceProvider
	*slowPublishers
}

func (s slowBroker) BondYields(ctx context.Context) ([]entity.BondYield, error) {
	return broker(append(s.more, corp("C1", "2027-07-10", "16"))...).bonds, s.read(ctx, "tinvest", "bonds")
}

type slowExchange struct {
	PriceProvider
	*slowPublishers
}

func (s slowExchange) BondYields(ctx context.Context) ([]entity.BondYield, error) {
	return curve, s.read(ctx, "moex", "bonds")
}

func (s slowExchange) BondTerms(ctx context.Context, _ []string) (map[string]entity.BondTerms, error) {
	return map[string]entity.BondTerms{"C1": {YieldTo: onDay("2027-07-10")}}, s.read(ctx, "moex", "terms")
}

// newSlow is a handler over slowPublishers, for a synctest bubble: its caches are on
// the bubble's clock. What a read costs is set by takes.
func newSlow(t *testing.T, takes map[string]time.Duration) (*Handler, *slowPublishers) {
	t.Helper()
	// The bubble begins in 2000; the bonds of the tests are of 2027.
	time.Sleep(time.Until(yieldNow))
	s := &slowPublishers{takes: takes, errs: map[string]error{}, asked: map[string]int{}}
	h := bondHandler(fakeMacroSource{"fred": slowSeries{s, "fred"}, "cbr": slowSeries{s, "cbr"}},
		map[string][]PriceProvider{"tinvest": {slowBroker{slowPublishers: s}}, "moex": {slowExchange{slowPublishers: s}}}).
		WithRetryPause(time.Minute)
	h.yields.cache.now = time.Now
	return h, s
}

var hangs = 24 * time.Hour

// patienceWith is how long a call lasts when source alone hangs.
func patienceWith(source string) time.Duration {
	if source == "tinvest" {
		return 10 * time.Second
	}
	return 5 * time.Second
}

// everyRate is what the publishers of newSlow state when none of them is slow.
var everyRate = []string{"usd", "DGS3MO", "DGS1", "DGS2", "DGS5", "DGS10", "DGS30", "ruonia", "SU26001", "SU26002", "C1"}

// TestGetYieldRates_HangingSource: whichever source hangs on the first call after a
// start, the answer comes in seconds with everything else, the source is named as not
// read yet and not as failed, and the next call does not ask it again.
func TestGetYieldRates_HangingSource(t *testing.T) {
	bonds := everyRate[:8]
	for source, tc := range map[string]struct {
		rates []string
		asked map[string]int
	}{
		"tinvest": {bonds, map[string]int{"tinvest/bonds": 1}},
		"moex":    {everyRate, map[string]int{"moex/terms": 1}},
		"fred": {append([]string{"usd"}, everyRate[7:]...), map[string]int{"fred/DGS3MO": 1, "fred/DGS1": 1, "fred/DGS2": 1,
			"fred/DGS5": 1, "fred/DGS10": 1, "fred/DGS30": 1}},
		"cbr": {append(append([]string{}, everyRate[:7]...), everyRate[8:]...), map[string]int{"cbr/key_rate": 1, "cbr/ruonia": 1}},
	} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, s := newSlow(t, map[string]time.Duration{source: hangs})
				defer stopReads(t, h)
				for range 3 {
					start := time.Now()
					resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
					assert.Equal(t, patienceWith(source), time.Since(start))
					assert.Equal(t, tc.rates, rateIDs(resp))
					for _, src := range resp.Sources {
						assert.Equal(t, src.Source != source, src.Available, src.Source)
						assert.False(t, src.RefreshFailed, src.Source)
						assert.Equal(t, src.Source == source, len(src.UnreadKinds) > 0, src.Source)
					}
					assert.Equal(t, notReadYet, sourceOf(t, resp, source).GetUnavailableReason())
				}
				for name, n := range s.requests() {
					assert.Equal(t, 1, n, name)
					if strings.HasPrefix(name, source) {
						assert.Equal(t, tc.asked[name], n, name)
					}
				}
			})
		})
	}
}

// TestGetYieldRates_SlowReadIsForTheNextCall: a read that outlasts the caller's
// patience is not thrown away, and callers at once share it.
func TestGetYieldRates_SlowReadIsForTheNextCall(t *testing.T) {
	for _, source := range []string{"tinvest", "moex", "fred", "cbr"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, s := newSlow(t, map[string]time.Duration{source: 20 * time.Second})
				defer stopReads(t, h)
				start := time.Now()
				var wg sync.WaitGroup
				for range 5 {
					wg.Go(func() { getYields(t, h, &apiv1.GetYieldRatesRequest{}) })
				}
				wg.Wait()
				assert.Equal(t, patienceWith(source), time.Since(start))

				time.Sleep(20 * time.Second)
				synctest.Wait()
				assert.Equal(t, everyRate, rateIDs(getYields(t, h, &apiv1.GetYieldRatesRequest{})))
				for name, n := range s.requests() {
					assert.Equal(t, 1, n, name)
				}
			})
		})
	}
}

// TestGetYieldRates_HangingRefresh: with an earlier read in memory the source's rates
// are served with the time of that read. They are marked only once a read has failed.
func TestGetYieldRates_HangingRefresh(t *testing.T) {
	for _, source := range []string{"tinvest", "moex", "fred", "cbr"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, s := newSlow(t, map[string]time.Duration{})
				defer stopReads(t, h)
				getYields(t, h, &apiv1.GetYieldRatesRequest{})
				first := time.Now()

				s.takes[source] = hangs
				time.Sleep(yieldTTL + time.Minute)
				start := time.Now()
				resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
				assert.Equal(t, patienceWith(source), time.Since(start))
				assert.Equal(t, everyRate, rateIDs(resp))
				got := sourceOf(t, resp, source)
				assert.True(t, got.Available)
				assert.False(t, got.RefreshFailed, "the read is under way")
				assert.True(t, first.Equal(got.ReadAt.AsTime()))

				time.Sleep(bondReadTimeout)
				synctest.Wait()
				resp = getYields(t, h, &apiv1.GetYieldRatesRequest{})
				assert.Equal(t, everyRate, rateIDs(resp))
				assert.True(t, sourceOf(t, resp, source).RefreshFailed)
			})
		})
	}
}

// TestGetYieldRates_OneHangingSeries: the other series of the publisher are read and
// shown, and the answer says that the kind is not complete.
func TestGetYieldRates_OneHangingSeries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"fred/DGS3MO": hangs, "cbr/ruonia": hangs})
		defer stopReads(t, h)
		start := time.Now()
		resp := getYields(t, h, kindsReq(kindTreasury, kindMoney))
		assert.Equal(t, yieldPatience, time.Since(start))
		assert.Equal(t, []string{"DGS1", "DGS2", "DGS5", "DGS10", "DGS30"}, rateIDs(resp))
		for source, kind := range map[string]apiv1.YieldKind{"fred": kindTreasury, "cbr": kindMoney} {
			got := sourceOf(t, resp, source)
			assert.True(t, got.Available)
			assert.False(t, got.RefreshFailed)
			assert.Nil(t, got.UnavailableReason)
			assert.Equal(t, []apiv1.YieldKind{kind}, got.UnreadKinds)
		}
		assert.Equal(t, 1, s.requests()["fred/DGS30"])

		// The key rate is not listed: without it a premium is missing and no rate is.
		s.mu.Lock()
		s.takes = map[string]time.Duration{"cbr/key_rate": hangs}
		s.mu.Unlock()
		time.Sleep(yieldTTL)
		synctest.Wait()
		h.macro.entries = map[string]cachedRead[entity.MacroObservation]{}
		got := getYields(t, h, kindsReq(kindMoney))
		assert.Equal(t, []string{"ruonia"}, rateIDs(got))
		assert.Equal(t, []apiv1.YieldKind{kindMoney}, sourceOf(t, got, "cbr").UnreadKinds)
	})
}

// TestGetYieldRates_BrokerHangsThenFails: while the first read of the broker is under
// way the exchange is not asked in its place. Once that read has failed it is, and it
// stays the source of OFZ while the broker is tried again.
func TestGetYieldRates_BrokerHangsThenFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"tinvest": hangs})
		defer stopReads(t, h)
		assert.Empty(t, rateIDs(getYields(t, h, kindsReq(kindOFZ))))
		assert.Zero(t, s.requests()["moex/bonds"])

		time.Sleep(bondReadTimeout)
		synctest.Wait()
		for _, wait := range []time.Duration{0, 10 * time.Second} { // in the pause, then after it
			start := time.Now()
			resp := getYields(t, h, kindsReq(kindOFZ))
			assert.Equal(t, wait, time.Since(start))
			assert.Equal(t, []string{"SU26001", "SU26002"}, rateIDs(resp))
			assert.Equal(t, "moex", resp.Rates[0].Source)
			time.Sleep(time.Minute)
		}
		assert.Equal(t, map[string]int{"tinvest/bonds": 2, "moex/bonds": 1}, onlyBonds(s.requests()))
	})
}

func onlyBonds(asked map[string]int) map[string]int {
	maps.DeleteFunc(asked, func(name string, _ int) bool { return !strings.HasSuffix(name, "/bonds") })
	return asked
}

// TestGetYieldRates_OrdinaryBrokerRead: four requests to the broker take 6 to 8 seconds,
// and the first call after a start has the bonds.
func TestGetYieldRates_OrdinaryBrokerRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newSlow(t, map[string]time.Duration{"tinvest": 8 * time.Second})
		defer stopReads(t, h)
		start := time.Now()
		resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
		assert.Equal(t, 8*time.Second, time.Since(start))
		assert.Equal(t, everyRate, rateIDs(resp))
		assert.Empty(t, sourceOf(t, resp, "tinvest").UnreadKinds)
	})
}

// TestGetYieldRates_EverySourceHangs: the longest call, with both reads of the exchange
// needed. It is as long for one kind of bond as for all kinds of rates.
func TestGetYieldRates_EverySourceHangs(t *testing.T) {
	for name, kinds := range map[string][]apiv1.YieldKind{
		"OFZ": {kindOFZ}, "corporate": {kindCorporate}, "both": {kindOFZ, kindCorporate}, "every kind": nil,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, s := newSlow(t, map[string]time.Duration{})
				defer stopReads(t, h)
				s.more = []entity.BondYield{ofz("SU26003", "2028-01-01", "")} // the exchange is asked for its yield
				before := rateIDs(getYields(t, h, kindsReq(kinds...)))

				s.takes = map[string]time.Duration{"tinvest": hangs, "moex": hangs, "fred": hangs, "cbr": hangs}
				h.yields.source.(*fakeYieldSource).takes = hangs
				time.Sleep(yieldTTL + time.Minute)
				start := time.Now()
				resp := getYields(t, h, kindsReq(kinds...))
				assert.Equal(t, 15*time.Second, time.Since(start))
				assert.Equal(t, before, rateIDs(resp))
			})
		})
	}
}

// TestGetYieldRates_BrokerAndExchangeHang: each source has its own patience, and the
// exchange one for both of its reads.
func TestGetYieldRates_BrokerAndExchangeHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"tinvest": 9 * time.Second, "moex": hangs})
		defer stopReads(t, h)
		s.more = []entity.BondYield{ofz("SU26003", "2028-01-01", "")} // the exchange is asked for its yield
		start := time.Now()
		resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
		assert.Equal(t, 14*time.Second, time.Since(start))
		assert.Equal(t, notReadYet, sourceOf(t, resp, "moex").GetUnavailableReason())
		assert.True(t, rateByID(t, resp, "C1").GetBond().GetTermsUnconfirmed())
		synctest.Wait()
		assert.Equal(t, 1, s.requests()["moex/terms"], "begun for the next call")
	})
}

// TestGetYieldRates_ExchangeReadInPart: it has stated yields and not yet the terms.
func TestGetYieldRates_ExchangeReadInPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"moex/terms": hangs})
		defer stopReads(t, h)
		s.more = []entity.BondYield{ofz("SU26003", "2028-01-01", "")} // the exchange is asked for its yield
		got := sourceOf(t, getYields(t, h, kindsReq(kindOFZ, kindCorporate)), "moex")
		assert.True(t, got.Available)
		assert.False(t, got.RefreshFailed)
		assert.Equal(t, []apiv1.YieldKind{kindCorporate}, got.UnreadKinds)
	})
}

// TestGetYieldRates_OldTermsWhileTheExchangeHangs: terms past their time confirm
// nothing, so the corporate bonds lose their dates, and the exchange must say why: to
// the caller who began the read, to one who came while it goes on, and on a retry.
func TestGetYieldRates_OldTermsWhileTheExchangeHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{})
		defer stopReads(t, h)
		req := kindsReq(kindOFZ, kindCorporate)
		require.False(t, rateByID(t, getYields(t, h, req), "C1").GetBond().GetTermsUnconfirmed())
		s.takes["moex"] = hangs
		time.Sleep(yieldTTL + time.Minute)
		check := func(caller string, failed bool) {
			t.Helper()
			resp := getYields(t, h, req)
			assert.True(t, rateByID(t, resp, "C1").GetBond().GetTermsUnconfirmed(), caller)
			got := sourceOf(t, resp, "moex")
			assert.Equal(t, []apiv1.YieldKind{kindCorporate}, got.UnreadKinds, caller)
			assert.Equal(t, failed, got.RefreshFailed, caller)
		}
		check("first", false)
		check("second", false)
		time.Sleep(bondReadTimeout + time.Minute)
		synctest.Wait()
		check("first of the retry", true)
		check("second of the retry", true)
	})
}

// TestGetYieldRates_NewBondWhileTheExchangeHangs: the terms in memory are current, but
// were never asked for about this bond.
func TestGetYieldRates_NewBondWhileTheExchangeHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"moex": hangs})
		defer stopReads(t, h)
		h.yields.terms.put(bondExchange, cachedRead[exchangeTerms]{readAt: time.Now(), value: exchangeTerms{asked: map[string]bool{"C1": true},
			terms: map[string]entity.BondTerms{"C1": {YieldTo: onDay("2027-07-10")}}}})
		s.more = []entity.BondYield{corp("C2", "2027-07-10", "16")}
		for range 2 {
			resp := getYields(t, h, kindsReq(kindCorporate))
			assert.False(t, rateByID(t, resp, "C1").GetBond().GetTermsUnconfirmed())
			assert.True(t, rateByID(t, resp, "C2").GetBond().GetTermsUnconfirmed())
			assert.Equal(t, []apiv1.YieldKind{kindCorporate}, sourceOf(t, resp, "moex").UnreadKinds)
		}
	})
}

// TestGetYieldRates_ExchangeYieldsHang: the terms are read, and the yield of an OFZ the
// broker states none for is not.
func TestGetYieldRates_ExchangeYieldsHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"moex/bonds": hangs})
		defer stopReads(t, h)
		s.more = []entity.BondYield{ofz("SU26003", "2028-01-01", "")}
		for range 2 {
			resp := getYields(t, h, kindsReq(kindOFZ, kindCorporate))
			synctest.Wait()
			assert.Nil(t, rateByID(t, resp, "SU26003").Rate)
			assert.Contains(t, sourceOf(t, resp, "moex").UnreadKinds, kindOFZ)
		}
		assert.True(t, sourceOf(t, getYields(t, h, kindsReq(kindOFZ, kindCorporate)), "moex").Available)
	})
}

// TestGetYieldRates_ExchangeBesideAKnownBroker: the broker's old bonds are at hand, so
// its re-read is no reason not to ask the exchange for the yield they lack.
func TestGetYieldRates_ExchangeBesideAKnownBroker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"tinvest": hangs})
		defer stopReads(t, h)
		h.yields.bonds.put(bondBroker, cachedRead[[]entity.BondYield]{value: []entity.BondYield{ofz("SU26001", "2027-04-01", "")}, readAt: time.Now().Add(-yieldTTL)})
		resp := getYields(t, h, kindsReq(kindOFZ))
		assert.Equal(t, "14", rateByID(t, resp, "SU26001").GetRate())
		assert.Equal(t, 1, s.requests()["moex/bonds"])
	})
}

// TestGetYieldRates_ExchangeAfterAFailedBroker: nobody called in the pause after the
// broker failed, so the exchange is first asked while the broker is tried again.
func TestGetYieldRates_ExchangeAfterAFailedBroker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"tinvest": hangs})
		defer stopReads(t, h)
		getYields(t, h, kindsReq(kindOFZ))
		time.Sleep(bondReadTimeout + time.Minute)
		synctest.Wait()
		resp := getYields(t, h, kindsReq(kindOFZ))
		assert.Equal(t, []string{"SU26001", "SU26002"}, rateIDs(resp))
		assert.Equal(t, map[string]int{"tinvest/bonds": 2, "moex/bonds": 1}, onlyBonds(s.requests()))
	})
}

// TestGetYieldRates_AskAgain is what a client rests on: unread_kinds of a source other
// than the one of pools means that the read goes on, whatever was asked for and whether
// or not the source has anything to show; a source that failed has none.
func TestGetYieldRates_AskAgain(t *testing.T) {
	stable := apiv1.YieldKind_YIELD_KIND_STABLECOIN
	for name, tc := range map[string]struct {
		source string
		kinds  []apiv1.YieldKind
		unread []apiv1.YieldKind
	}{
		"treasuries":                      {"fred", []apiv1.YieldKind{kindTreasury}, []apiv1.YieldKind{kindTreasury}},
		"the base of pools":               {"fred", []apiv1.YieldKind{stable}, []apiv1.YieldKind{kindTreasury}},
		"the money market":                {"cbr", []apiv1.YieldKind{kindMoney}, []apiv1.YieldKind{kindMoney}},
		"the key rate of corporate bonds": {"cbr", []apiv1.YieldKind{kindCorporate}, []apiv1.YieldKind{kindMoney}},
		"OFZ":                             {"tinvest", []apiv1.YieldKind{kindOFZ}, []apiv1.YieldKind{kindOFZ}},
		"corporate bonds":                 {"tinvest", []apiv1.YieldKind{kindCorporate}, []apiv1.YieldKind{kindOFZ, kindCorporate}},
		"terms":                           {"moex", []apiv1.YieldKind{kindCorporate}, []apiv1.YieldKind{kindCorporate}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _ := newSlow(t, map[string]time.Duration{tc.source: hangs})
				defer stopReads(t, h)
				got := sourceOf(t, getYields(t, h, kindsReq(tc.kinds...)), tc.source)
				assert.False(t, got.Available)
				assert.Equal(t, notReadYet, got.GetUnavailableReason())
				assert.Equal(t, tc.unread, got.UnreadKinds)
			})
			synctest.Test(t, func(t *testing.T) {
				h, s := newSlow(t, map[string]time.Duration{})
				defer stopReads(t, h)
				s.errs[tc.source] = errors.New("down")
				got := sourceOf(t, getYields(t, h, kindsReq(tc.kinds...)), tc.source)
				assert.False(t, got.Available)
				assert.Empty(t, got.UnreadKinds)
			})
		})
	}
}

// TestGetYieldRates_ExchangeInMemoryStandsInForASlowBroker: bonds already read, as for
// a user whose broker account was refused, are not held back.
func TestGetYieldRates_ExchangeInMemoryStandsInForASlowBroker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"tinvest": hangs})
		defer stopReads(t, h)
		h.yields.bonds.put(bondExchange, cachedRead[[]entity.BondYield]{value: curve, readAt: time.Now()})
		resp := getYields(t, h, kindsReq(kindOFZ))
		assert.Equal(t, []string{"SU26001", "SU26002"}, rateIDs(resp))
		assert.Equal(t, notReadYet, sourceOf(t, resp, "tinvest").GetUnavailableReason())
		assert.Zero(t, s.requests()["moex/bonds"])
	})
}

// TestGetYieldRates_LateFailureIsLogged: by then nobody may be waiting to log it.
func TestGetYieldRates_LateFailureIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"tinvest": 20 * time.Second})
		defer stopReads(t, h)
		var logged strings.Builder
		h.log = slog.New(slog.NewTextHandler(&logged, nil))
		s.errs["tinvest"] = errors.New("status 504")
		getYields(t, h, kindsReq(kindOFZ))
		time.Sleep(20 * time.Second)
		synctest.Wait()
		assert.Equal(t, 1, strings.Count(logged.String(), "status 504"))
	})
}

func stopReads(t *testing.T, h *Handler) {
	t.Helper()
	require.NoError(t, h.StopReads(t.Context()))
}

// TestStopReads: a shutdown ends the reads under way and lets no new one begin. The
// bubble itself fails the test when a read is left running.
func TestStopReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, s := newSlow(t, map[string]time.Duration{"tinvest": hangs, "fred": hangs, "cbr": hangs})
		var logged strings.Builder
		h.log = slog.New(slog.NewTextHandler(&logged, nil))
		getYields(t, h, &apiv1.GetYieldRatesRequest{})
		asked, start := s.requests(), time.Now()
		stopReads(t, h)
		assert.Zero(t, time.Since(start))
		assert.Empty(t, logged.String(), "a read cut short is no failure of its source")

		resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
		assert.Zero(t, time.Since(start))
		assert.Equal(t, asked, s.requests())
		assert.Equal(t, []string{"usd"}, rateIDs(resp), "what is in memory is still served")
		stopReads(t, h)
	})
}

// TestStopReads_DoesNotWaitForever: a read that ignores its end holds the shutdown no
// longer than the shutdown allows.
func TestStopReads_DoesNotWaitForever(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHandler(nil, slog.New(slog.DiscardHandler))
		release := make(chan struct{})
		require.True(t, h.reads.start(func(context.Context) { <-release }))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.ErrorIs(t, h.StopReads(ctx), context.DeadlineExceeded)
		close(release)
	})
}
