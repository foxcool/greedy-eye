package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/spend"
)

// syncReference keeps a catalogue row for each of the largest coins. A failed
// run is retried by the next one.
func (s *Scheduler) syncReference() {
	// Sync authority: only a sync or an admin may add a catalogue row, and the
	// job has no user.
	ctx, cancel := context.WithTimeout(spend.WithCaller(
		spend.WithClass(middleware.WithSyncAuthority(context.Background()), spend.ClassBackground), "job:reference"), jobTimeout)
	defer cancel()

	start := time.Now()
	report, err := s.reference.SyncReferenceCatalogue(ctx)
	attrs := []any{
		slog.Int("coins", report.Coins),
		slog.Int("adopted", report.Adopted),
		slog.Int("created", report.Created),
		slog.Int("held", report.Held),
		slog.Int("raced", report.Raced),
		slog.Int("conflicts", len(report.Conflicts)),
		slog.Int("merge_candidates", report.MergeCandidates()),
		slog.Duration("duration", time.Since(start)),
	}
	if err != nil {
		// With the counts: a run can fail after its first writes.
		s.log.Error("scheduler: reference catalogue failed", append(attrs, slog.Any("error", err))...)
		return
	}
	s.log.Info("scheduler: reference catalogue synced", attrs...)
}
