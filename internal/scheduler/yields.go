package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/foxcool/greedy-eye/internal/spend"
)

// snapshotYields writes the day's record of DeFi pools. The first run of a UTC
// day writes it; the later ones only repair a run that failed.
func (s *Scheduler) snapshotYields() {
	ctx, cancel := context.WithTimeout(spend.WithCaller(
		spend.WithClass(context.Background(), spend.ClassBackground), "job:yields"), jobTimeout)
	defer cancel()

	start := time.Now()
	report, err := s.yields.SnapshotYields(ctx)
	if err != nil {
		s.log.Error("scheduler: yield snapshot failed", slog.Any("error", err))
		return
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
		slog.Duration("duration", time.Since(start)))
}
