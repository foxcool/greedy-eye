package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeYields struct {
	err     error
	classes []spend.Class
	// reading, when set, is closed by a reading of history that then hangs.
	reading chan struct{}
}

func (f *fakeYields) SnapshotYields(ctx context.Context) (marketdata.YieldSnapshotReport, error) {
	f.classes = append(f.classes, spend.ClassFromContext(ctx))
	return marketdata.YieldSnapshotReport{Pools: 1, PriceError: "x", Unclassified: []string{"p"}}, f.err
}

func (f *fakeYields) ReadRateHistory(ctx context.Context) (marketdata.RateHistoryReport, error) {
	f.classes = append(f.classes, spend.ClassFromContext(ctx))
	if f.reading != nil {
		close(f.reading)
		<-ctx.Done()
		return marketdata.RateHistoryReport{}, ctx.Err()
	}
	return marketdata.RateHistoryReport{Read: 1, Unknown: []string{"p"}}, f.err
}

func TestReadYieldHistory(t *testing.T) {
	y := &fakeYields{}
	s := newTestScheduler(t, Config{}, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{}).WithYieldSnapshotter(y)
	s.readYieldHistory()
	y.err = errors.New("refused")
	assert.NotPanics(t, s.readYieldHistory)
	assert.Equal(t, []spend.Class{spend.ClassBackground, spend.ClassBackground}, y.classes)

	// A run lasts minutes, which a shutdown does not wait for.
	y.reading = make(chan struct{})
	done := make(chan struct{})
	go func() { defer close(done); s.readYieldHistory() }()
	<-y.reading
	s.Stop(t.Context())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the run goes on after the stop")
	}
}

func TestStart_YieldHistory(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  Config
		jobs int
	}{
		"on":              {Config{YieldsCron: "10 1 * * *", YieldHistory: true}, 3},
		"off":             {Config{YieldsCron: "10 1 * * *"}, 2},
		"no daily record": {Config{YieldHistory: true}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			store := &mockRuleStore{}
			expectRulesPage(store, "", nil, "")
			s := newTestScheduler(t, tc.cfg, store, &fakeExecutor{}, &fakeFetcher{}).WithYieldSnapshotter(&fakeYields{})
			require.NoError(t, s.Start())
			defer s.Stop(t.Context())
			assert.Len(t, s.cron.Entries(), tc.jobs)
		})
	}
}

func TestSnapshotYields_RunsInBackgroundClass(t *testing.T) {
	y := &fakeYields{}
	s := newTestScheduler(t, Config{}, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{}).WithYieldSnapshotter(y)
	s.snapshotYields()
	y.err = errors.New("source down")
	assert.NotPanics(t, s.snapshotYields)
	assert.Equal(t, []spend.Class{spend.ClassBackground, spend.ClassBackground}, y.classes)
}

func TestStart_YieldsCron(t *testing.T) {
	s := newTestScheduler(t, Config{YieldsCron: "10 1 * * *"}, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{})
	require.ErrorContains(t, s.Start(), "no snapshotter")

	store := &mockRuleStore{}
	expectRulesPage(store, "", nil, "")
	s = newTestScheduler(t, Config{YieldsCron: "10 1 * * *"}, store, &fakeExecutor{}, &fakeFetcher{}).WithYieldSnapshotter(&fakeYields{})
	require.NoError(t, s.Start())
	defer s.Stop(t.Context())
	assert.Len(t, s.cron.Entries(), 2, "rule reload and the record")

	_, err := New(Config{YieldsCron: "not a cron"}, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{}, nil, testLogger())
	assert.ErrorContains(t, err, "yieldsCron")
}

// TestStart_NoCronNeverRecords: an empty schedule registers no job, so nothing
// asks the source of pools on a schedule.
func TestStart_NoCronNeverRecords(t *testing.T) {
	store, y := &mockRuleStore{}, &fakeYields{}
	expectRulesPage(store, "", nil, "")
	expectRulesPage(store, "", nil, "")
	s := newTestScheduler(t, Config{}, store, &fakeExecutor{}, &fakeFetcher{}).WithYieldSnapshotter(y)
	require.NoError(t, s.Start())
	defer s.Stop(t.Context())
	require.Len(t, s.cron.Entries(), 1, "the reload of rules alone")
	for _, e := range s.cron.Entries() {
		e.Job.Run()
	}
	assert.Empty(t, y.classes)
}
