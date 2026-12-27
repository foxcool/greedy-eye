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

type fakePayouts struct {
	err     error
	callers []string
}

func (f *fakePayouts) ReadPayouts(ctx context.Context) (marketdata.PayoutReport, error) {
	f.callers = append(f.callers, spend.CallerFromContext(ctx))
	return marketdata.PayoutReport{Due: 1}, f.err
}

func TestPayoutsJob(t *testing.T) {
	cfg := Config{PayoutsCron: "25 2 * * *"}
	s := newTestScheduler(t, cfg, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{})
	require.ErrorContains(t, s.Start(), "no reader")
	_, err := New(Config{PayoutsCron: "not a cron"}, &mockRuleStore{}, &fakeExecutor{}, &fakeFetcher{}, nil, testLogger())
	require.ErrorContains(t, err, "payoutsCron")

	for name, tc := range map[string]struct {
		cfg   Config
		reads int
	}{"on": {cfg, 1}, "off": {Config{}, 0}} {
		t.Run(name, func(t *testing.T) {
			store, p := &mockRuleStore{}, &fakePayouts{err: errors.New("refused")}
			expectRulesPage(store, "", nil, "")
			expectRulesPage(store, "", nil, "")
			s := newTestScheduler(t, tc.cfg, store, &fakeExecutor{}, &fakeFetcher{}).WithPayoutReader(p)
			require.NoError(t, s.Start())
			defer s.Stop(t.Context())
			for _, e := range s.cron.Entries() {
				e.Job.Run()
			}
			require.Len(t, p.callers, tc.reads)
			for _, c := range p.callers {
				assert.Equal(t, "job:payouts", c)
			}
		})
	}
}
