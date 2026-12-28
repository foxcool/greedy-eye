package marketdata

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unclassified is a pool as the source states it without its list of protocols.
func unclassified(p entity.YieldPool) entity.YieldPool {
	p.Kind = entity.YieldKindUnknown
	return p
}

// TestStakingUnread: without the list of protocols stablecoins are listed and
// recorded, and of staking the pools already on record. The answer says so.
func TestStakingUnread(t *testing.T) {
	src := &fakeYieldSource{
		pools: []entity.YieldPool{stablePool("stable", "100", "4"), unclassified(stakingPool("known", "90", "3", "eth")), unclassified(stakingPool("new", "80", "3", "eth"))},
		lacks: entity.YieldAnswer{StakingUnread: true, ProtocolsError: "timeout"},
	}
	st := &fakeYieldStore{latest: []entity.YieldSnapshot{recordedOn("2026-12-21", stakingPool("known", "70", "2", "eth"))}}
	now := yieldNow
	h := yieldHandler(src, st)
	h.yields.cache.now = func() time.Time { return now }

	report, err := h.SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.True(t, report.StakingUnread)
	assert.Equal(t, 2, report.Written)
	assert.Empty(t, report.Unclassified, "every lending market would be in it")

	resp := getYields(t, h, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, []string{"stable", "known"}, rateIDs(resp))
	assert.Equal(t, "3", rateByID(t, resp, "known").GetRate(), "the value read now")
	assert.False(t, rateByID(t, resp, "known").NotFound)
	assert.Equal(t, []apiv1.YieldKind{apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING}, resp.Sources[0].UnreadKinds)
	assert.False(t, resp.Sources[0].RefreshFailed, "the rates shown are current")
	stables := getYields(t, h, kindsReq(apiv1.YieldKind_YIELD_KIND_STABLECOIN)).Sources[0]
	assert.False(t, stables.RefreshFailed)
	assert.Empty(t, stables.UnreadKinds, "nothing asked for is missing")

	now = now.Add(14 * time.Minute)
	getYields(t, h, &apiv1.GetYieldRatesRequest{})
	require.Equal(t, 1, src.calls)
	src.pools[2], src.lacks = stakingPool("new", "80", "3", "eth"), entity.YieldAnswer{}
	now = now.Add(time.Minute)
	resp = getYields(t, h, &apiv1.GetYieldRatesRequest{})
	assert.Equal(t, 2, src.calls, "read again long before a full answer would be")
	assert.Equal(t, []string{"stable", "known", "new"}, rateIDs(resp))
	assert.Empty(t, resp.Sources[0].UnreadKinds)
	assert.False(t, resp.Sources[0].RefreshFailed)
}

// TestStakingUnread_ThenTheSourceIsDown: old rates are marked as old, whatever else
// their read lacked.
func TestStakingUnread_ThenTheSourceIsDown(t *testing.T) {
	src := &fakeYieldSource{pools: []entity.YieldPool{stablePool("stable", "100", "4")}, lacks: entity.YieldAnswer{StakingUnread: true}}
	now := yieldNow
	h := yieldHandler(src, &fakeYieldStore{})
	h.yields.cache.now = func() time.Time { return now }
	fresh := getYields(t, h, &apiv1.GetYieldRatesRequest{}).Sources[0]
	assert.False(t, fresh.RefreshFailed)
	assert.Len(t, fresh.UnreadKinds, 1)

	src.err = errors.New("down")
	now = now.Add(10 * time.Hour)
	old := getYields(t, h, &apiv1.GetYieldRatesRequest{}).Sources[0]
	assert.True(t, old.RefreshFailed)
	assert.Len(t, old.UnreadKinds, 1)
	assert.Equal(t, yieldNow, old.ReadAt.AsTime())
}

// TestLatePartialRead: a read that began first and ends last without staking does not
// replace the full one the job made meanwhile.
func TestLatePartialRead(t *testing.T) {
	full := entity.YieldAnswer{Pools: []entity.YieldPool{stakingPool("staked", "90", "3", "eth")}}
	partial := entity.YieldAnswer{StakingUnread: true}
	at := func(h time.Duration, a entity.YieldAnswer) cachedRead[entity.YieldAnswer] {
		return cachedRead[entity.YieldAnswer]{value: a, readAt: yieldNow.Add(h)}
	}
	h := yieldHandler(&fakeYieldSource{}, &fakeYieldStore{})
	cache := h.yields.cache
	late, err := cache.read(t.Context(), "k", "", func(context.Context) (entity.YieldAnswer, error) {
		cache.put("k", at(0, full))
		return partial, nil
	})
	require.NoError(t, err)
	assert.Equal(t, full, late.value, "its own caller gets the better one as well")
	held, _, fresh := cache.get("k")
	assert.True(t, fresh)
	assert.Equal(t, full, held.value)

	cache.put("k", at(0, partial))
	held, _, _ = cache.get("k")
	assert.Equal(t, full, held.value, "nor does a late read of the job")

	cache.put("old", at(-yieldTTL, full))
	cache.put("old", at(0, partial))
	held, _, _ = cache.get("old")
	assert.Equal(t, partial, held.value, "one past its time gives way")
	cache.put("old", at(0, full))
	held, _, _ = cache.get("old")
	assert.Equal(t, full, held.value)
}

// TestReadHasNinetySeconds: enough for a slow list and slow pools, and an end to a
// source that never answers.
func TestReadHasNinetySeconds(t *testing.T) {
	for takes, want := range map[time.Duration]time.Duration{80 * time.Second: 80 * time.Second, time.Hour: 90 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			h := yieldHandler(&fakeYieldSource{pools: []entity.YieldPool{stablePool("a", "100", "4")}, takes: takes}, &fakeYieldStore{})
			start := time.Now()
			resp := getYields(t, h, kindsReq(apiv1.YieldKind_YIELD_KIND_STABLECOIN))
			assert.Equal(t, want, time.Since(start))
			assert.Equal(t, takes == want, resp.Sources[0].Available)
		})
	}
}

// TestSkippedRowIsNotAPoolGone: the source still lists a pool whose row was malformed.
func TestSkippedRowIsNotAPoolGone(t *testing.T) {
	src := &fakeYieldSource{pools: []entity.YieldPool{stablePool("a", "100", "4")}, lacks: entity.YieldAnswer{Unreadable: []string{"skipped"}}}
	st := &fakeYieldStore{latest: []entity.YieldSnapshot{
		recordedOn("2026-12-21", stablePool("skipped", "90", "4")), recordedOn("2026-12-21", stablePool("gone", "80", "4")),
	}}
	resp := getYields(t, yieldHandler(src, st), &apiv1.GetYieldRatesRequest{})
	assert.False(t, rateByID(t, resp, "skipped").NotFound)
	assert.Equal(t, "2026-12-21", rateByID(t, resp, "skipped").ReadAt.AsTime().Format(time.DateOnly), "dated by its own reading")
	assert.True(t, rateByID(t, resp, "gone").NotFound)
}

// TestTokensWithoutPool_AlwaysWarned: a stranger's skipped row does not silence the
// warning, and the warning says how many there were.
func TestTokensWithoutPool_AlwaysWarned(t *testing.T) {
	for skipped, want := range map[int]string{0: "", 2: "rows_without_size_or_malformed=2"} {
		var logged strings.Builder
		src := &fakeYieldSource{pools: []entity.YieldPool{stablePool("a", "100", "4")}, lacks: entity.YieldAnswer{Unreadable: slices.Repeat([]string{"x"}, skipped)}}
		h := NewHandler(nil, slog.New(slog.NewTextHandler(&logged, nil))).WithYields(src, &fakeYieldStore{}, testYieldConfig)
		_, err := h.SnapshotYields(t.Context())
		require.NoError(t, err)
		var line string
		for l := range strings.Lines(logged.String()) {
			if strings.Contains(l, "names no pool of some yield-bearing tokens") {
				line = l
			}
		}
		assert.Contains(t, line, "staked-ether", skipped)
		assert.Contains(t, line, want)
		assert.Equal(t, skipped > 0, strings.Contains(line, "rows_without_size"))
	}
}

// TestGetYieldRates_SlowSource: a person waits seconds when earlier rates are known,
// from memory or from the record, and to the end when none are.
func TestGetYieldRates_SlowSource(t *testing.T) {
	recorded := []entity.YieldSnapshot{recordedOn("2026-12-21", stablePool("a", "90", "3"))}
	for name, tc := range map[string]struct {
		memory   bool
		recorded []entity.YieldSnapshot
		err      error
		wait     time.Duration
		rate     string
		marked   bool // before the read has ended
	}{
		"from memory":              {true, recorded, nil, yieldPatience, "3", false},
		"from the record":          {false, recorded, nil, yieldPatience, "3", true},
		"nothing known":            {false, nil, nil, time.Minute, "4", false},
		"from memory, it fails":    {true, recorded, errors.New("down"), yieldPatience, "3", false},
		"the last read had failed": {true, recorded, errors.New("down"), yieldPatience, "3", true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := &fakeYieldSource{pools: []entity.YieldPool{stablePool("a", "100", "4")}, takes: time.Minute, err: tc.err}
				h := yieldHandler(src, &fakeYieldStore{latest: tc.recorded}).WithRetryPause(time.Minute)
				h.yields.cache.now = time.Now
				old := time.Now().Add(-yieldTTL)
				if tc.memory {
					h.yields.cache.put(yieldSourceName, cachedRead[entity.YieldAnswer]{value: entity.YieldAnswer{Pools: []entity.YieldPool{stablePool("a", "90", "3")}}, readAt: old})
				}
				if name == "the last read had failed" {
					getYields(t, h, &apiv1.GetYieldRatesRequest{})
					time.Sleep(3 * time.Minute)
					synctest.Wait()
				}
				calls := src.calls
				req := kindsReq(apiv1.YieldKind_YIELD_KIND_STABLECOIN)
				start := time.Now()
				resp := getYields(t, h, req)
				assert.Equal(t, tc.wait, time.Since(start))
				assert.Equal(t, tc.rate, resp.Rates[0].GetRate())
				assert.Equal(t, tc.marked, resp.Sources[0].RefreshFailed)
				if tc.memory {
					assert.True(t, old.Equal(resp.Sources[0].ReadAt.AsTime()), "dated by the read it is from")
				}

				time.Sleep(time.Minute)
				synctest.Wait()
				resp = getYields(t, h, req)
				assert.Equal(t, calls+1, src.calls, "the read went on without the caller")
				assert.Equal(t, tc.err != nil, resp.Sources[0].RefreshFailed)
				if tc.err == nil {
					assert.Equal(t, "4", resp.Rates[0].GetRate())
				}
			})
		})
	}
}

// TestAlerts_IncompleteReads: pools that could not be read for a day, or for longer
// than the memory of the record, neither left nor came back.
func TestAlerts_IncompleteReads(t *testing.T) {
	stake := func(size, rate string) entity.YieldPool {
		p := stakingPool("stake", size, rate, "eth")
		p.BaseRate = p.Rate
		return p
	}
	s := newSimulation(t)
	size := 100
	next := func() (entity.YieldPool, entity.YieldPool) {
		size++ // an unchanged size is not judged
		n := strconv.Itoa(size)
		return stake(n, "3"), stablePool("skipped", n, "4")
	}
	s.src.prices = map[string]decimal.Decimal{"eth": dec("1000")}
	for range 30 {
		a, b := next()
		assert.Zero(t, s.day(stablePool("p", "100", "4"), a, b).Raised)
	}

	raised := 0
	// No list of protocols: the staking pool is known by the record, and measured.
	s.src.lacks = entity.YieldAnswer{StakingUnread: true}
	for range 10 {
		a, b := next()
		raised += s.day(stablePool("p", "100", "4"), unclassified(a), b).Raised
	}
	assert.Zero(t, raised)
	assert.Len(t, s.st.rows["stake"], 40, "no day is lost")
	s.src.lacks = entity.YieldAnswer{}

	// Skipped for one day, then for ten.
	for _, days := range []int{1, 10} {
		s.src.lacks = entity.YieldAnswer{Unreadable: []string{"skipped", "stake"}}
		for range days {
			raised += s.day(stablePool("p", "100", "4")).Raised
		}
		s.src.lacks = entity.YieldAnswer{}
		for range 8 {
			a, b := next()
			raised += s.day(stablePool("p", "100", "4"), a, b).Raised
		}
	}
	assert.Zero(t, raised)
	assert.Empty(t, s.st.alerts)

	// A real fall is still seen while the list of protocols is missing.
	s.src.lacks = entity.YieldAnswer{StakingUnread: true}
	_, b := next()
	assert.Equal(t, 1, s.day(stablePool("p", "100", "4"), unclassified(stake("50", "3")), b).Raised)

	// Its event does not end as a pool gone while its row cannot be read.
	s.src.lacks = entity.YieldAnswer{Unreadable: []string{"stake"}}
	for range 10 {
		_, b := next()
		assert.Zero(t, s.day(stablePool("p", "100", "4"), b).Ended)
	}
	assert.Equal(t, 1, s.open())
	s.src.lacks = entity.YieldAnswer{}
	_, b = next()
	assert.Equal(t, 1, s.day(stablePool("p", "100", "4"), b).Ended)
	assert.Equal(t, entity.YieldAlertEndPoolGone, s.st.alerts[0].EndedBecause)
}
