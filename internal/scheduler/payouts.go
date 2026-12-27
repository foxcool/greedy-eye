package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/spend"
)

// PayoutScheduleReader keeps the payout schedules of held papers. Satisfied by
// *marketdata.Handler.
type PayoutScheduleReader interface {
	ReadPayouts(ctx context.Context) (marketdata.PayoutReport, error)
}

// WithPayoutReader enables the payout job. PayoutsCron set without it is refused at
// Start: a schedule with nothing to run is a wiring mistake.
func (s *Scheduler) WithPayoutReader(r PayoutScheduleReader) *Scheduler {
	s.payouts = r
	return s
}

// readPayouts reads the payout schedules that are a day old. At a request a second
// a hundred papers take minutes, so the run has no time limit but the shutdown:
// each request has its own.
func (s *Scheduler) readPayouts() {
	ctx := spend.WithCaller(spend.WithClass(s.stopping, spend.ClassBackground), "job:payouts")
	start := time.Now()
	report, err := s.payouts.ReadPayouts(ctx)
	attrs := []any{
		slog.Int("due", report.Due), slog.Int("read", report.Read), slog.Any("unknown", report.Unknown),
		slog.Duration("duration", time.Since(start)),
	}
	switch {
	case ctx.Err() != nil:
		s.log.Info("scheduler: reading payouts stopped, it goes on after the start", attrs...)
	case err != nil:
		s.log.Warn("scheduler: some payouts not read, their last schedules stay", append(attrs, slog.Any("error", err))...)
	case report.Due > 0:
		s.log.Info("scheduler: payouts read", attrs...)
	}
}
