package scheduler

import (
	"context"
	"errors"
	"testing"

	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeReference struct {
	err       error
	class     spend.Class
	caller    string
	authority bool
}

func (f *fakeReference) SyncReferenceCatalogue(ctx context.Context) (marketdata.ReferenceReport, error) {
	f.class = spend.ClassFromContext(ctx)
	f.caller = spend.CallerFromContext(ctx)
	f.authority = middleware.SyncAuthority(ctx)
	return marketdata.ReferenceReport{}, f.err
}

func TestSyncReference_Context(t *testing.T) {
	r := &fakeReference{err: errors.New("provider down")}
	s := newTestScheduler(t, Config{}, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{}).WithReferenceSyncer(r)
	assert.NotPanics(t, s.syncReference)
	assert.Equal(t, spend.ClassBackground, r.class)
	assert.Equal(t, "job:reference", r.caller)
	assert.True(t, r.authority, "without it the job may not add a catalogue row")
}

func TestStart_ReferenceCron(t *testing.T) {
	s := newTestScheduler(t, Config{ReferenceCron: "45 2 * * *"}, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{})
	require.ErrorContains(t, s.Start(), "no reference syncer")

	store := &mockRuleStore{}
	expectRulesPage(store, "", nil, "")
	s = newTestScheduler(t, Config{ReferenceCron: "45 2 * * *"}, store, &fakeExecutor{}, &fakeFetcher{}).WithReferenceSyncer(&fakeReference{})
	require.NoError(t, s.Start())
	defer s.Stop(t.Context())
	assert.Len(t, s.cron.Entries(), 2, "rule reload and the reference job")

	_, err := New(Config{ReferenceCron: "not a cron"}, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{}, nil, testLogger())
	assert.ErrorContains(t, err, "referenceCron")
}
