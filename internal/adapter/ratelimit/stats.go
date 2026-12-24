package ratelimit

import (
	"net/http"
	"time"

	"github.com/foxcool/greedy-eye/internal/spend"
)

// Outcome is how one request to a provider ended.
type Outcome string

const (
	OutcomeOK Outcome = "ok"
	// OutcomeRefused: the provider asked for fewer requests (backoffStatuses).
	OutcomeRefused Outcome = "refused"
	// OutcomeKeyRejected: the provider refused the key itself (401).
	OutcomeKeyRejected Outcome = "key_rejected"
	// OutcomeError: any other error status.
	OutcomeError Outcome = "error"
	// OutcomeNoAnswer: sent, and no response came back.
	OutcomeNoAnswer Outcome = "no_answer"
	// OutcomeNotSent: given up while waiting for the budget. The period counters
	// include it, since spend is reserved before the wait.
	OutcomeNotSent Outcome = "not_sent"
	// OutcomePlanSpent: refused here because the plan's share is spent. The
	// period counters do not include it.
	OutcomePlanSpent Outcome = "plan_spent"
)

// Outcomes lists every Outcome.
var Outcomes = []Outcome{
	OutcomeOK, OutcomeRefused, OutcomeKeyRejected, OutcomeError,
	OutcomeNoAnswer, OutcomeNotSent, OutcomePlanSpent,
}

// PlanSpend is what a key has spent of one period's allowance: the number the
// quota gate compares, restored from the store at start.
type PlanSpend struct {
	Period          QuotaPeriod
	Requests, Limit int64
}

// KeyStats is one credential's counters at one moment.
type KeyStats struct {
	Provider    string
	Fingerprint string
	// Outcomes counts requests since this process started, under every Outcome.
	Outcomes map[Outcome]int64
	// Plan has an entry per period the key's plan meters, none for a plan that
	// meters only rate.
	Plan []PlanSpend
	// Paused: requests wait out a back-off now. Rejected: the provider refused
	// the key itself, and unattended work passes it over.
	Paused, Rejected bool
}

// Stats reports every credential used since the process started, in the order
// of first use. It reads memory only.
func (r *Registry) Stats() []KeyStats {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	buckets := r.created[:len(r.created):len(r.created)]
	r.mu.Unlock()

	now := r.now()
	out := make([]KeyStats, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, b.stats(now))
	}
	return out
}

func (b *bucket) stats(now time.Time) KeyStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollPeriod(now)

	st := KeyStats{
		Provider:    b.provider,
		Fingerprint: b.fp,
		Outcomes:    make(map[Outcome]int64, len(Outcomes)),
		Paused:      now.Before(b.frozenUntil),
		Rejected:    now.Before(b.rejectedUntil),
	}
	for _, o := range Outcomes {
		st.Outcomes[o] = b.outcomes[o]
	}
	// Refusals are counted already. This window never rolls and is never
	// restored, so it holds exactly this process's.
	st.Outcomes[OutcomeRefused] = b.windows[QuotaNone].backoffs

	for _, p := range []QuotaPeriod{QuotaDay, QuotaMonth} {
		// Every entry is enforced, so the smallest quota is the one that holds.
		var limit int64
		for _, e := range b.entries {
			if e.Quota > 0 && e.Period == p && (limit == 0 || int64(e.Quota) < limit) {
				limit = int64(e.Quota)
			}
		}
		if limit > 0 {
			st.Plan = append(st.Plan, PlanSpend{Period: p, Requests: b.windows[p].requests, Limit: limit})
		}
	}
	return st
}

// noteOutcome counts how a request ended. Refusals are left out: addBackoff
// counts them.
func (b *bucket) noteOutcome(o Outcome) {
	if o == OutcomeRefused {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.outcomes == nil {
		b.outcomes = make(map[Outcome]int64, len(Outcomes))
	}
	b.outcomes[o]++
}

// outcomeOf classifies an answer by its status.
func (t *limitedTransport) outcomeOf(status int) Outcome {
	switch {
	case backoffStatuses[status]:
		return OutcomeRefused
	case t.keyed && spend.RejectsCredential(status):
		return OutcomeKeyRejected
	case status >= http.StatusBadRequest:
		return OutcomeError
	default:
		return OutcomeOK
	}
}
