package portfolio

import (
	"context"
	"fmt"
	"strings"
	"time"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
)

// addSkippedMovements says on the burn what the ledger is known to lack: the
// outflows of [from, to) no leg could be written for.
//
// They leave their month covered. Anyone can put a worthless token's transfer
// "from" somebody else's address on a chain, so holding the month back would let
// a stranger turn a known burn into an unknown one; an outflow in a token nobody
// prices is named and holds nothing back for the same reason.
func (h *Handler) addSkippedMovements(ctx context.Context, burn *apiv1.GetBurnResponse, scope spendingScope, own map[string]bool, from, to time.Time) error {
	byMonth, err := h.store.CountSkippedOutflows(ctx, SkippedOutflowOpts{
		UserID: scope.userID, OmitExcludedFromTotals: !scope.includeExcluded,
		ExcludeCounterparties: sortedKeys(own), ExecutedFrom: from, ExecutedTo: to,
	})
	if err != nil {
		return toConnectError(err)
	}
	total, undated := 0, byMonth[time.Time{}]
	for _, n := range byMonth {
		total += n
	}
	if total == 0 {
		return nil
	}
	var where []string
	for _, m := range burn.Months {
		n := byMonth[m.Month.AsTime()]
		if n == 0 {
			continue
		}
		m.SkippedMovements = intToI32(n)
		where = append(where, fmt.Sprintf("%s: %d", m.Month.AsTime().Format("2006-01"), n))
	}
	if undated > 0 {
		where = append(where, fmt.Sprintf("date unknown: %d", undated))
	}
	burn.SkippedMovements, burn.UndatedSkippedMovements = intToI32(total), intToI32(undated)
	burn.Warnings = append(burn.Warnings, fmt.Sprintf(
		"%d outgoing movement(s) could not be recorded in the ledger (%s); they do not make a month uncovered, but what was spent, and so the observed burn, may be higher than shown",
		total, strings.Join(where, ", ")))
	return nil
}
