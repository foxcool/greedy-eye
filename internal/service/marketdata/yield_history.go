package marketdata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
)

const (
	// historySource names where past rates come from, in every row kept.
	historySource = "yields.llama.fi/chart"
	// historyInterval is the pause before each request. The publisher refused a
	// burst of 30 in 10 seconds and served one every 5.
	historyInterval = 5 * time.Second
	// historyPause is how long reading stops after a failure. It doubles with each
	// failure in a row, up to historyMaxPause.
	historyPause    = time.Hour
	historyMaxPause = 24 * time.Hour
	// historyAttempts is how many times a pool is asked about before it is given up,
	// and historyRetry the least time between two of them. A pool that is new at the
	// publisher has a history within a day.
	historyAttempts = 3
	historyRetry    = 24 * time.Hour
)

// pastRates is the pause of the reading of past rates. What is done and what failed
// is in the store; a restart forgets this alone.
type pastRates struct {
	// failures counts those in a row; nothing is asked before resumeAt.
	failures int
	resumeAt time.Time
}

// RateHistoryReport is what one run of ReadRateHistory did.
type RateHistoryReport struct {
	// Read is how many pools were read, Left how many the run did not get to.
	Read, Left int
	// Unknown are the pools the publisher has nothing about.
	Unknown []string
	// ResumeAt is when reading goes on after a failure; zero without one.
	ResumeAt time.Time
}

// ReadRateHistory reads the past base rates of every listed pool not read yet, one
// request a pool and no faster than one in historyInterval. A new database can then
// judge rates on its second day instead of after 25.
//
// A pool the publisher does not know is passed over. At any other failure the run
// stops, and nothing is asked until the pause is over. Both count as an attempt at
// that pool. Meant for one background job: two calls at a time are not supported.
func (h *Handler) ReadRateHistory(ctx context.Context) (RateHistoryReport, error) {
	var report RateHistoryReport
	y := h.yields
	if y == nil || !y.cfg.readsHistory() || y.cache.now().Before(y.past.resumeAt) {
		return report, nil
	}
	pools, err := y.store.PoolsWithoutRateHistory(ctx, y.cache.now().Add(-historyRetry), historyAttempts)
	if err != nil {
		return report, fmt.Errorf("list pools without past rates: %w", err)
	}
	report.Left = len(pools)
	for _, id := range pools {
		select {
		case <-ctx.Done():
			return report, ctx.Err()
		case <-time.After(historyInterval):
		}
		err := y.readPastRates(ctx, id)
		if err != nil && ctx.Err() != nil {
			// Stopped by us: no attempt that says anything about the pool.
			return report, ctx.Err()
		}
		now := y.cache.now()
		unknown := errors.Is(err, entity.ErrNoRateHistory)
		if err != nil {
			if noted := y.store.RateHistoryFailed(ctx, id, now); noted != nil {
				// Not counted, it would be asked about again and again.
				err, unknown = errors.Join(err, noted), false
			}
		}
		if err != nil && !unknown {
			report.ResumeAt = y.past.failed(now)
			return report, fmt.Errorf("read past rates of pool %s: %w", id, err)
		}
		y.past.failures = 0
		report.Left--
		if unknown {
			report.Unknown = append(report.Unknown, id)
		} else {
			report.Read++
		}
	}
	return report, nil
}

// readsHistory reports whether past rates are of any use and may be asked for.
func (c YieldConfig) readsHistory() bool {
	return !c.HistoryOff && !c.PoolsOff && isOn(c.AlertRatePoints)
}

// readPastRates reads one pool and keeps the days a check can look back to. Our own
// record covers those after today.
func (y *yieldService) readPastRates(ctx context.Context, poolID string) error {
	rates, err := y.source.RateHistory(ctx, poolID)
	if err != nil {
		return err
	}
	now := y.cache.now().UTC()
	// One day more than a check needs: the newest record may be yesterday's.
	since := now.Truncate(24*time.Hour).AddDate(0, 0, -alertHistoryDays-1)
	rates = slices.DeleteFunc(rates, func(r entity.DailyRate) bool { return r.Day.Before(since) })
	return y.store.SaveRateHistory(ctx, poolID, historySource, now, rates)
}

// failed notes a failure and returns when to go on.
func (p *pastRates) failed(now time.Time) time.Time {
	pause := historyPause
	for range p.failures {
		pause = min(2*pause, historyMaxPause)
	}
	p.failures++
	p.resumeAt = now.Add(pause)
	return p.resumeAt
}
