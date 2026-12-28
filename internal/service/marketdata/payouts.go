package marketdata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
	"github.com/foxcool/greedy-eye/internal/spend"
)

const (
	// payoutAge is how old a schedule is read again. Under a day, so that a run of
	// the same hour the next day finds it due and the ones between do not.
	payoutAge = 20 * time.Hour
	// payoutLookBack covers a dividend whose record date has passed and whose money
	// has not come: the source selects dividends by record date.
	payoutLookBack = 90 * 24 * time.Hour
	// payoutAhead is a little more than the furthest a reader may ask for.
	payoutAhead = 370 * 24 * time.Hour
	// payoutFailures in a row stop a run: the source is down, and the next run
	// asks again.
	payoutFailures = 3
)

// PayoutReader is implemented by price providers that also state what a paper will
// pay.
type PayoutReader interface {
	// Payouts returns the schedule of a paper in full or an error.
	// entity.ErrUnknownPaper is an answer about that paper alone.
	Payouts(ctx context.Context, paper entity.PaperRef, from, to time.Time) ([]entity.Payout, error)
}

// PayoutStore keeps the schedules.
type PayoutStore interface {
	// PapersDueForPayouts returns the shares, funds and bonds somebody holds that
	// are bound to source and were last read before the given time, those asked
	// about longest ago first: papers that always fail would else stay ahead of the
	// rest and end every run. One the source did not know is due when it was asked about before then.
	// Assets carrying one of excludeVerdicts are left out.
	PapersDueForPayouts(ctx context.Context, source string, before time.Time, excludeVerdicts []string) ([]entity.PaperRef, error)
	// SavePayouts replaces the schedule of a paper.
	SavePayouts(ctx context.Context, source, ref string, readAt time.Time, payouts []entity.Payout) error
	// PayoutsFailed notes an attempt that gave no schedule. What was read stays.
	PayoutsFailed(ctx context.Context, source string, refs []string, at time.Time, problem entity.PayoutProblem) error
}

// WithPayouts returns a new Handler that keeps the payout schedules of held papers.
func (h *Handler) WithPayouts(store PayoutStore) *Handler {
	copied := h.clone()
	copied.payouts = store
	return copied
}

// PayoutReport is what one run of ReadPayouts did.
type PayoutReport struct {
	// Due is how many papers were to be read, Read how many were.
	Due, Read int
	// Unknown are the papers the source does not know.
	Unknown []string
}

// ReadPayouts reads the schedules that are due with the accounts unattended work
// uses, a paper at a time; the source's request budget sets the pace. A paper that
// fails is passed over and keeps its last schedule.
func (h *Handler) ReadPayouts(ctx context.Context) (PayoutReport, error) {
	var report PayoutReport
	if h.payouts == nil {
		return report, errors.New("payout schedules are not configured")
	}
	now := time.Now().UTC()
	due, err := h.payouts.PapersDueForPayouts(ctx, entity.PayoutSource, now.Add(-payoutAge), scamfilter.QuarantineVerdicts())
	if err != nil {
		return report, fmt.Errorf("list papers due for payouts: %w", err)
	}
	report.Due = len(due)
	if len(due) == 0 {
		return report, nil
	}
	providers, err := h.providerKeysOf(ctx, "")
	if err != nil {
		return report, fmt.Errorf("resolve the source of payouts: %w", err)
	}
	var readers []PayoutReader
	for _, p := range providers[entity.PayoutSource] {
		if r, ok := p.(PayoutReader); ok {
			readers = append(readers, r)
		}
	}
	if len(readers) == 0 {
		return report, errors.Join(errors.New("no usable account at the source of payouts"), h.noPayoutAccount(ctx, due, now))
	}

	var errs []error
	inARow := 0
	for i, paper := range due {
		var payouts []entity.Payout
		payouts, readers, err = readPayouts(ctx, readers, paper, now)
		if ctx.Err() != nil {
			// Stopped by us, which says nothing about the paper.
			return report, ctx.Err()
		}
		if err == nil {
			if err := h.payouts.SavePayouts(ctx, entity.PayoutSource, paper.Ref, now, payouts); err != nil {
				return report, fmt.Errorf("save payouts of %s: %w", paper.Ref, err)
			}
			report.Read++
			inARow = 0
			continue
		}
		if len(readers) == 0 {
			// The source did answer: it refused every key, and would for the rest.
			errs = append(errs, fmt.Errorf("every account at the source of payouts is refused: %w", err), h.noPayoutAccount(ctx, due[i:], now))
			break
		}
		problem := entity.PayoutUnreadable
		if errors.Is(err, entity.ErrUnknownPaper) {
			problem = entity.PayoutUnknownPaper
			report.Unknown = append(report.Unknown, paper.Ref)
			inARow = 0
		} else {
			errs = append(errs, fmt.Errorf("payouts of %s: %w", paper.Ref, err))
			inARow++
		}
		if err := h.payouts.PayoutsFailed(ctx, entity.PayoutSource, []string{paper.Ref}, now, problem); err != nil {
			return report, fmt.Errorf("note a failed read of %s: %w", paper.Ref, err)
		}
		if inARow == payoutFailures {
			break
		}
	}
	return report, errors.Join(errs...)
}

// noPayoutAccount notes that no account can read these papers.
func (h *Handler) noPayoutAccount(ctx context.Context, papers []entity.PaperRef, at time.Time) error {
	refs := make([]string, len(papers))
	for i, paper := range papers {
		refs[i] = paper.Ref
	}
	return h.payouts.PayoutsFailed(ctx, entity.PayoutSource, refs, at, entity.PayoutNoAccount)
}

// readPayouts asks the first reader, and the next one when its key is refused. It
// returns the readers whose keys were not.
func readPayouts(ctx context.Context, readers []PayoutReader, paper entity.PaperRef, now time.Time) (payouts []entity.Payout, left []PayoutReader, err error) {
	for i, r := range readers {
		payouts, err = r.Payouts(ctx, paper, now.Add(-payoutLookBack), now.Add(payoutAhead))
		if !spend.KeyRefused(err) {
			return payouts, slices.Clip(readers[i:]), err
		}
	}
	return nil, nil, err
}
