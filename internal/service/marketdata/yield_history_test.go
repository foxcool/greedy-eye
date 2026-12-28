package marketdata

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/foxcool/greedy-eye/internal/adapter/defillama"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listed is a store whose newest day has the given pools.
func listed(t *testing.T, ids ...string) *memoryYields {
	t.Helper()
	st := &memoryYields{rows: map[string]map[time.Time]entity.YieldSnapshot{}}
	list(t, st, ids...)
	return st
}

func list(t *testing.T, st *memoryYields, ids ...string) {
	t.Helper()
	for _, id := range ids {
		_, err := st.RecordYieldSnapshots(t.Context(), []entity.YieldSnapshot{record(0, stablePool(id, "100", "4"))})
		require.NoError(t, err)
	}
}

func historyHandler(src YieldSource, st YieldStore, change ...func(*YieldConfig)) *Handler {
	cfg := testYieldConfig
	for _, c := range change {
		c(&cfg)
	}
	return NewHandler(nil, slog.New(slog.DiscardHandler)).WithYields(src, st, cfg)
}

// TestReadRateHistory_OneRequestPerPool: on the fake clock of synctest, so the
// pauses are real ones and cost no time.
func TestReadRateHistory_OneRequestPerPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, st := &fakeYieldSource{}, listed(t, "a", "b", "c")
		h := historyHandler(src, st)
		start := time.Now()
		report, err := h.ReadRateHistory(t.Context())
		require.NoError(t, err)
		assert.Equal(t, RateHistoryReport{Read: 3}, report)
		assert.Equal(t, []string{"a", "b", "c"}, src.pastCalls)
		assert.Equal(t, 15*time.Second, time.Since(start), "one request in five seconds, the first included")

		// The pools state no base rate, and are not asked about again even so.
		for _, again := range []*Handler{h, historyHandler(src, st)} {
			report, err = again.ReadRateHistory(t.Context())
			require.NoError(t, err)
			assert.Zero(t, report)
		}
		assert.Len(t, src.pastCalls, 3, "neither the next run nor a restart repeats one")

		list(t, st, "new")
		_, err = h.ReadRateHistory(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"a", "b", "c", "new"}, src.pastCalls)
	})
}

// TestReadRateHistory_RefusalPausesAndResumes: one pool the source always refuses.
func TestReadRateHistory_RefusalPausesAndResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refused := errors.New("status 429")
		src, st := &fakeYieldSource{pastErr: map[string]error{"a": refused}}, listed(t, "a", "b", "c")
		h := historyHandler(src, st)
		report, err := h.ReadRateHistory(t.Context())
		require.ErrorIs(t, err, refused)
		assert.Zero(t, report.Read)
		assert.Equal(t, 3, report.Left)
		assert.Equal(t, time.Now().Add(time.Hour), report.ResumeAt)

		time.Sleep(time.Hour - time.Second)
		_, err = h.ReadRateHistory(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"a"}, src.pastCalls, "nothing is asked during the pause")

		time.Sleep(time.Second)
		report, err = h.ReadRateHistory(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 2, report.Read)
		assert.Equal(t, []string{"a", "b", "c"}, src.pastCalls, "the rest goes on without it")
	})
}

func TestReadRateHistory_PauseGrows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, st := &fakeYieldSource{pastErr: map[string]error{}}, &memoryYields{rows: map[string]map[time.Time]entity.YieldSnapshot{}}
		for _, id := range strings.Split("abcdefg", "") {
			src.pastErr[id] = errors.New("status 503")
			list(t, st, id)
		}
		h := historyHandler(src, st)
		var pauses []time.Duration
		for range 7 {
			report, err := h.ReadRateHistory(t.Context())
			require.Error(t, err)
			pauses = append(pauses, time.Until(report.ResumeAt)/time.Hour)
			time.Sleep(time.Until(report.ResumeAt))
		}
		assert.Equal(t, []time.Duration{1, 2, 4, 8, 16, 24, 24}, pauses)
		clear(src.pastErr)
		_, err := h.ReadRateHistory(t.Context())
		require.NoError(t, err)
		assert.Zero(t, h.yields.past.failures, "an answer ends the run of failures")
	})
}

// TestReadRateHistory_UnknownPool: the source has nothing about the first pool. The
// run goes on at once, and the pool is asked about three times, a day apart, however
// often the instance restarts.
func TestReadRateHistory_UnknownPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, st := &fakeYieldSource{pastErr: map[string]error{"a": entity.ErrNoRateHistory}}, listed(t, "a", "b")
		report, err := historyHandler(src, st).ReadRateHistory(t.Context())
		require.NoError(t, err)
		assert.Equal(t, RateHistoryReport{Read: 1, Unknown: []string{"a"}}, report)

		list(t, st, "new")
		for range 60 * 24 {
			_, err := historyHandler(src, st).ReadRateHistory(t.Context())
			require.NoError(t, err)
			time.Sleep(time.Hour)
		}
		assert.Equal(t, []string{"a", "b", "new", "a", "a"}, src.pastCalls)
	})
}

// TestReadRateHistory_RestartsDoNotRepeatAFailure: the largest pool always fails and
// the instance never lives as long as the pause.
func TestReadRateHistory_RestartsDoNotRepeatAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, st := &fakeYieldSource{pastErr: map[string]error{"a": errors.New("status 500")}}, listed(t, "a", "b", "c")
		for range 60 * 24 {
			_, _ = historyHandler(src, st).ReadRateHistory(t.Context())
			time.Sleep(50 * time.Minute)
		}
		assert.Equal(t, []string{"a", "b", "c", "a", "a"}, src.pastCalls)
	})
}

// TestReadRateHistory_UncountedFailurePauses: an attempt the store did not count
// would otherwise be repeated by every run.
func TestReadRateHistory_UncountedFailurePauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := listed(t, "a", "b")
		st.failedErr = errors.New("store down")
		src := &fakeYieldSource{pastErr: map[string]error{"a": entity.ErrNoRateHistory}}
		report, err := historyHandler(src, st).ReadRateHistory(t.Context())
		require.ErrorIs(t, err, st.failedErr)
		assert.False(t, report.ResumeAt.IsZero())
		assert.Equal(t, []string{"a"}, src.pastCalls)
	})
}

// TestReadRateHistory_KeepsWhatACheckReaches: the newest record may be yesterday's,
// whose own check of the day before looks 31 days further back.
func TestReadRateHistory_KeepsWhatACheckReaches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		today := time.Now().UTC().Truncate(24 * time.Hour)
		var rates []entity.DailyRate
		for back := 400; back >= 1; back-- {
			rates = append(rates, entity.DailyRate{Day: today.AddDate(0, 0, -back), BaseRate: dec("4")})
		}
		st := listed(t, "a")
		_, err := historyHandler(&fakeYieldSource{past: map[string][]entity.DailyRate{"a": rates}}, st).ReadRateHistory(t.Context())
		require.NoError(t, err)
		require.Len(t, st.past["a"], 32)
		assert.Equal(t, today.AddDate(0, 0, -32), st.past["a"][0].Day)
	})
}

func TestReadRateHistory_TurnedOff(t *testing.T) {
	for name, off := range map[string]func(*YieldConfig){
		"its own setting":    func(c *YieldConfig) { c.HistoryOff = true },
		"pools":              func(c *YieldConfig) { c.PoolsOff = true },
		"the rule it is for": func(c *YieldConfig) { c.AlertRatePoints = dec("0") },
	} {
		t.Run(name, func(t *testing.T) {
			src := &fakeYieldSource{}
			report, err := historyHandler(src, listed(t, "a"), off).ReadRateHistory(t.Context())
			require.NoError(t, err)
			assert.Zero(t, report)
			assert.Empty(t, src.pastCalls)
		})
	}
}

// TestReadRateHistory_ShutdownIsNoFailure: the next start goes on where this one
// stopped, with no pause.
func TestReadRateHistory_ShutdownIsNoFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, st := &fakeYieldSource{}, listed(t, "a", "b", "c")
		h := historyHandler(src, st)
		ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
		defer cancel()
		report, err := h.ReadRateHistory(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, RateHistoryReport{Read: 1, Left: 2}, report)

		_, err = h.ReadRateHistory(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"a", "b", "c"}, src.pastCalls)
	})

	// Stopped in the middle of a request, which is no attempt either.
	st := listed(t, "a")
	ctx, cancel := context.WithCancel(t.Context())
	synctest.Test(t, func(t *testing.T) {
		_, err := historyHandler(stoppedSource{&fakeYieldSource{}, cancel}, st).ReadRateHistory(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})
	assert.Empty(t, st.failed)
}

// stoppedSource is asked for a history while the instance shuts down.
type stoppedSource struct {
	*fakeYieldSource
	stop context.CancelFunc
}

func (s stoppedSource) RateHistory(ctx context.Context, _ string) ([]entity.DailyRate, error) {
	s.stop()
	return nil, ctx.Err()
}

// TestCheckRate_PastRatesFillTheMeanOnly: our own record is used where there is
// one, and only it can be the day that is judged.
func TestCheckRate_PastRatesFillTheMeanOnly(t *testing.T) {
	past := dailyRates{}
	for back := range 33 {
		past[checkDay.AddDate(0, 0, -back)] = dec("4")
	}
	got := rates("9", "9").checkRate(checkDay, past, dec("1.5"))
	assert.Equal(t, verdictOver, got.verdict, "judged on the second day of the record")
	assert.Equal(t, "4.1667", got.alert.MeanRate.String(), "yesterday is 9, as recorded, and not 4")

	gap := edit(rates("4", "9", "9"), 2, func(s *entity.YieldSnapshot) { s.BaseRate = nil })
	past[checkDay.AddDate(0, 0, -2)] = dec("100")
	assert.Equal(t, "4.1724", gap.checkRate(checkDay, past, dec("1.5")).alert.MeanRate.String(),
		"a day we recorded without a rate stays without one")
	delete(past, checkDay.AddDate(0, 0, -2))

	got = rates("9").checkRate(checkDay, past, dec("1.5"))
	assert.Equal(t, verdictUnknown, got.verdict, "yesterday is not on our record")
	got = rates("9", "-").checkRate(checkDay, past, dec("1.5"))
	assert.Equal(t, verdictUnknown, got.verdict, "nor is today")
}

// TestCheckRate_TwoDaysAreADayApart: a pool's first row was written at 19:10 and the
// next at 01:10, so its two days are one evening.
func TestCheckRate_TwoDaysAreADayApart(t *testing.T) {
	past := dailyRates{}
	for back := 1; back <= 31; back++ {
		past[checkDay.AddDate(0, 0, -back)] = dec("4")
	}
	first := func(hour int, values ...string) alertCheck {
		return edit(rates(values...), 1, func(s *entity.YieldSnapshot) {
			s.RecordedAt = s.Day.Add(time.Duration(hour)*time.Hour + 10*time.Minute)
		}).checkRate(checkDay, past, dec("1.5"))
	}
	got := first(19, "6", "6")
	assert.Equal(t, verdictUnknown, got.verdict)
	assert.Contains(t, got.reason, "less than 18 hours")
	assert.Equal(t, verdictHold, first(19, "4", "4").verdict, "nor do they end an event")
	assert.Equal(t, verdictOver, first(7, "6", "6").verdict, "18 hours are enough")
	assert.Equal(t, verdictUnknown, first(8, "6", "6").verdict)
}

// replayed answers each path with a file of the adapter's testdata.
type replayed map[string]string

func (r replayed) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := os.ReadFile("../../adapter/defillama/testdata/" + r[req.URL.Path])
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body))), Request: req}, nil
}

// TestReadRateHistory_RecordedPools: two pools of 2026-12-23 with two days on our
// record. Rewards of about 4 points at the first had ended two days before while
// its base rate stood still, and the rate of the second had really fallen.
func TestReadRateHistory_RecordedPools(t *testing.T) {
	const gpyusdse, stusds = "7fd83ff8-a794-53fc-8652-7453a856c2b9", "9f71f0fd-cfac-54b1-865e-37338f481708"
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2026, 12, 23, 1, 10, 0, 0, time.UTC)))
		today := time.Now().UTC().Truncate(24 * time.Hour)
		client := defillama.NewClient(defillama.Config{Transport: replayed{
			"/chart/" + gpyusdse: "chart_gpyusdse.json", "/chart/" + stusds: "chart_stusds.json",
		}})
		st := listed(t)
		day := func(back int, id, rate string) entity.YieldSnapshot {
			at := today.AddDate(0, 0, -back)
			return entity.YieldSnapshot{YieldPool: stablePool(id, "100", rate), Day: at, RecordedAt: at.Add(70 * time.Minute)}
		}
		_, err := st.RecordYieldSnapshots(t.Context(), []entity.YieldSnapshot{
			day(1, gpyusdse, "3.18818"), day(0, gpyusdse, "3.18776"), day(1, stusds, "26.32"), day(0, stusds, "31.32"),
		})
		require.NoError(t, err)

		h := historyHandler(client, st)
		raised, _, err := h.yields.updateAlerts(t.Context(), today, time.Now(), entity.YieldAnswer{})
		require.NoError(t, err)
		assert.Zero(t, raised, "two days alone judge nothing")

		report, err := h.ReadRateHistory(t.Context())
		require.NoError(t, err)
		assert.Equal(t, RateHistoryReport{Read: 2}, report)

		raised, _, err = h.yields.updateAlerts(t.Context(), today, time.Now(), entity.YieldAnswer{})
		require.NoError(t, err)
		assert.Equal(t, 1, raised)
		require.Len(t, st.alerts, 1)
		assert.Equal(t, stusds, st.alerts[0].PoolID)
		assert.Equal(t, "35.4893", st.alerts[0].MeanRate.String())

		checked, ok, err := h.yields.checkNewestDay(t.Context())
		require.NoError(t, err)
		require.True(t, ok)
		calm := checked.checks[gpyusdse][0]
		assert.Equal(t, verdictClear, calm.verdict)
		assert.Equal(t, "2.8164", calm.alert.MeanRate.String())
	})
}
