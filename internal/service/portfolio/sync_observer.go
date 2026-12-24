package portfolio

import (
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// SyncOutcome is how one account sync ended, by the sweep's own rules.
type SyncOutcome string

const (
	SyncOK        SyncOutcome = "ok"
	SyncPartial   SyncOutcome = sweepPartial
	SyncNoFresher SyncOutcome = sweepNoFresher
	SyncFailed    SyncOutcome = sweepFailed
)

// SyncOutcomes lists every SyncOutcome.
var SyncOutcomes = []SyncOutcome{SyncOK, SyncPartial, SyncNoFresher, SyncFailed}

// SyncObserver is told of every sync that ran, swept or asked for by a person.
// It gets the kind of account and never which one.
type SyncObserver func(kind entity.AccountType, outcome SyncOutcome, took time.Duration)

// WithSyncObserver returns a new Handler that reports each sync to o; nil
// reports to nobody.
func (h *Handler) WithSyncObserver(o SyncObserver) *Handler {
	copied := h.clone()
	copied.observeSync = o
	return copied
}

// reportSync is deferred, so it takes pointers to the results: they are set by
// the time it runs. Syncs refused before they started (disabled, already
// running) never reach it.
func (h *Handler) reportSync(kind entity.AccountType, started time.Time, resp **connect.Response[apiv1.SyncAccountResponse], err *error) {
	if h.observeSync == nil {
		return
	}
	outcome := SyncOK
	switch {
	case *err != nil || *resp == nil: // nil: a panic is unwinding
		outcome = SyncFailed
	case leftNoFresher((*resp).Msg):
		outcome = SyncNoFresher
	case len((*resp).Msg.GetErrors()) > 0:
		outcome = SyncPartial
	}
	h.observeSync(kind, outcome, time.Since(started))
}
