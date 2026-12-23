package scheduler

import (
	"context"
	"errors"
	"testing"

	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeYields struct {
	err     error
	classes []spend.Class
}

func (f *fakeYields) SnapshotYields(ctx context.Context) (marketdata.YieldSnapshotReport, error) {
	f.classes = append(f.classes, spend.ClassFromContext(ctx))
	return marketdata.YieldSnapshotReport{Pools: 1, PriceError: "x", Unclassified: []string{"p"}}, f.err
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
