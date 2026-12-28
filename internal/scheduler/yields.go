package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/foxcool/greedy-eye/internal/spend"
)

const (
	// yieldRetries is how often a run that failed is repeated before the next planned
	// one, and yieldRetryPause the time before each: a day not recorded is lost.
	yieldRetries    = 3
	yieldRetryPause = 15 * time.Minute
)

// snapshotYields writes the day's record of DeFi pools. The first run of a UTC
// day writes it; the later ones only repair a run that failed.
func (s *Scheduler) snapshotYields() {
	for left := yieldRetries; !s.recordYields() && left > 0 && s.stopping.Err() == nil; left-- {
		s.log.Info("scheduler: the yield snapshot will be repeated", slog.Duration("in", yieldRetryPause), slog.Int("retries_left", left))
		select {
		case <-s.stopping.Done():
			return
		case <-time.After(yieldRetryPause):
		}
	}
}

// recordYields makes one attempt and reports whether the record has every kind. A
// shutdown ends it: with a source that hangs it would take all the time there is.
func (s *Scheduler) recordYields() (complete bool) {
	ctx, cancel := context.WithTimeout(spend.WithCaller(
		spend.WithClass(s.stopping, spend.ClassBackground), "job:yields"), jobTimeout)
	defer cancel()

	start := time.Now()
	report, err := s.yields.SnapshotYields(ctx)
	if err != nil && s.stopping.Err() != nil {
		s.log.Info("scheduler: yield snapshot stopped, the next planned run makes it", slog.Any("error", err))
		return false
	}
	if err != nil {
		s.log.Error("scheduler: yield snapshot failed", slog.Any("error", err))
		return false
	}
	if report.PriceError != "" {
		s.log.Warn("scheduler: staked coin prices not read", slog.String("error", report.PriceError))
	}
	if report.LoansError != "" {
		s.log.Warn("scheduler: deposits of lending markets not read, their outflow is not judged today",
			slog.String("error", report.LoansError))
	}
	if len(report.Unclassified) > 0 {
		s.log.Warn("scheduler: large pools of a protocol the source does not describe, not recorded",
			slog.Any("pools", report.Unclassified))
	}
	s.log.Info("scheduler: yields recorded",
		slog.Int("pools", report.Pools),
		slog.Int("written", report.Written),
		slog.Int("unpriced", report.Unpriced),
		slog.Int("lending", report.Lending),
		slog.Int("alerts_raised", report.Raised),
		slog.Int("alerts_ended", report.Ended),
		slog.Bool("staking_unread", report.StakingUnread),
		slog.Duration("duration", time.Since(start)))
	return !report.StakingUnread
}

// readYieldHistory reads the past rates of pools that have none yet. A first run
// takes about 12 minutes for 144 pools, so it has no time limit but the shutdown:
// each request has its own.
func (s *Scheduler) readYieldHistory() {
	ctx := spend.WithCaller(spend.WithClass(s.stopping, spend.ClassBackground), "job:yield_history")
	report, err := s.yields.ReadRateHistory(ctx)
	if len(report.Unknown) > 0 {
		s.log.Warn("scheduler: the source has no past yields of some pools, each is asked about three times",
			slog.Any("pools", report.Unknown))
	}
	switch {
	case ctx.Err() != nil:
		s.log.Info("scheduler: reading past yields stopped, it goes on after the start",
			slog.Int("read", report.Read), slog.Int("left", report.Left))
	case err != nil:
		s.log.Warn("scheduler: reading past yields paused", slog.Any("error", err),
			slog.Int("read", report.Read), slog.Int("left", report.Left), slog.Time("resume_at", report.ResumeAt))
	case report.Read > 0:
		s.log.Info("scheduler: past yields read", slog.Int("pools", report.Read))
	}
}
