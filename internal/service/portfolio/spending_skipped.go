package portfolio

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// skippedMovements is what the ledger is known to lack over a period: the
// outflows it has no leg for.
//
// They leave their month covered. Anyone can put a worthless token's transfer
// "from" somebody else's address on a chain, so holding the month back would let
// a stranger turn a known burn into an unknown one; an outflow in a token nobody
// prices is named and holds nothing back for the same reason.
type skippedMovements struct {
	// byMonth has those of no known date under the zero time.
	byMonth map[time.Time]int
	total   int
}

// readSkippedMovements counts them over [from, to), by the rules the spending
// of the same accounts is read by.
func (h *Handler) readSkippedMovements(ctx context.Context, in AccountSet, own map[string]bool, from, to time.Time) (skippedMovements, error) {
	byMonth, err := h.store.CountSkippedOutflows(ctx, SkippedOutflowOpts{
		In: in, ExcludeCounterparties: sortedKeys(own), ExecutedFrom: from, ExecutedTo: to,
	})
	if err != nil {
		return skippedMovements{}, toConnectError(err)
	}
	out := skippedMovements{byMonth: byMonth}
	for _, n := range byMonth {
		out.total += n
	}
	return out, nil
}

func (s *skippedMovements) add(o skippedMovements) {
	for month, n := range o.byMonth {
		s.byMonth[month] += n
	}
	s.total += o.total
}

func (s skippedMovements) undated() int { return s.byMonth[time.Time{}] }

// warnings is one line naming the months, with what follows from it, or none.
func (s skippedMovements) warnings(consequence string) []string {
	if s.total == 0 {
		return nil
	}
	var where []string
	for _, month := range slices.SortedFunc(maps.Keys(s.byMonth), time.Time.Compare) {
		if !month.IsZero() {
			where = append(where, fmt.Sprintf("%s: %d", month.Format("2006-01"), s.byMonth[month]))
		}
	}
	if n := s.undated(); n > 0 {
		where = append(where, fmt.Sprintf("date unknown: %d", n))
	}
	return []string{fmt.Sprintf("%d outgoing movement(s) could not be recorded in the ledger (%s); %s",
		s.total, strings.Join(where, ", "), consequence)}
}
