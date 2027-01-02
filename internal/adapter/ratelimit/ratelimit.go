// Package ratelimit shares one request budget between every client built on
// the same provider credential.
//
// Adapter clients are not long-lived: the credentials resolver constructs a
// fresh one per account, per sync, from whichever source won (user → system →
// env). A limiter living inside a client therefore paces one account and is
// blind to the rest — three Substrate accounts in one sweep produce three
// independent budgets and the provider sees their sum. The budget has to be
// keyed by the credential, held for the lifetime of the process, and handed to
// clients rather than owned by them.
//
// The budget has two dimensions. Rate (RPS/burst) is what a provider meters per
// second; volume (Quota per Period) is what a plan allows per month or day.
// Rate alone is not enough: CoinGecko's free plan was exhausted in eight days
// by a sweep that never exceeded its per-second ceiling.
package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/foxcool/greedy-eye/internal/spend"
)

// ErrQuotaExhausted is spend.ErrQuotaExhausted, where service code, which
// imports no adapter, can match it.
var ErrQuotaExhausted = spend.ErrQuotaExhausted

// QuotaPeriod is the window a plan's volume allowance resets on.
type QuotaPeriod string

const (
	// QuotaNone marks a plan that meters only rate, not volume.
	QuotaNone QuotaPeriod = ""
	// QuotaDay resets at midnight UTC.
	QuotaDay QuotaPeriod = "day"
	// QuotaMonth resets on the first of the month, UTC. Providers bill and
	// meter in calendar months, so the reset must match theirs, not a rolling
	// 30 days.
	QuotaMonth QuotaPeriod = "month"
)

// backgroundReserve is the share of a period's quota that unattended work may
// spend. The rest is held for requests a person is waiting on: a sweep that
// empties the allowance on the 20th must not also take the Sync button with it.
const backgroundReserve = 0.8

// Limit is the sustained request rate and plan volume allowed on one credential.
type Limit struct {
	// RPS is the steady-state rate. Fractional values are meaningful: 0.5
	// is one request every two seconds.
	RPS float64
	// Burst is how many requests may go out back-to-back before pacing
	// applies. Keep it at 1 for providers that measure per-second rates —
	// a larger burst is exactly what trips them.
	Burst int
	// Quota is how many requests the plan allows per Period. Zero means the
	// provider meters only rate, which is the usual case for keyless tiers
	// and public infrastructure.
	Quota int
	// Period is the window Quota resets on. Ignored when Quota is zero.
	Period QuotaPeriod
	// Backoff is the first pause after a refusal that names none or names
	// zero (Retry-After: 0, a past date); refusals
	// in a row double it (escalate). Zero means defaultBackoff. A provider
	// whose refusal means "this second is full" wants seconds, not minutes.
	Backoff time.Duration
}

// keylessTier is the tier assumed when a credential carries no API key.
// Keyless quotas are per IP and are usually far tighter than keyed ones.
const keylessTier = "keyless"

// Credential identifies whose budget a client draws on.
type Credential struct {
	// Provider is the adapter slug: "coingecko", "subscan", ...
	Provider string
	// APIKey is the secret itself; only its fingerprint is ever retained.
	APIKey string
	// Tier names the plan, matching the suffix in defaultLimits ("demo",
	// "pro"). Empty means the provider's free keyed plan. Accounts carry it in
	// data["tier"], so a plan change is a settings edit rather than a release.
	// Ignored without a key, like Limit: see limitFor.
	Tier string
	// Limit overrides the plan the tier resolves to, field by field; a zero
	// field means "leave the plan's value alone".
	//
	// It belongs to the credential because a plan does: the allowance is that
	// key's, and the operator who owns the key is the one who knows how much of
	// it this deployment may spend. Two deployments sharing one key cannot see
	// each other's spend, so each is told its share here rather than each
	// assuming it owns the whole plan — which is how CoinGecko's month ran out
	// on 2026-08-11 with both instances still reporting room.
	Limit Limit
	// Account names who presented Tier and Limit, so each account sharing a key
	// keeps its own entry on the bucket (see Registry.bucket). Empty for
	// credentials the deployment builds itself.
	Account string
}

// tier resolves the plan name used to look up a limit.
func (c Credential) tier() string {
	if c.APIKey == "" {
		return keylessTier
	}
	return c.Tier
}

// defaultLimits are deliberately below each provider's published ceiling.
// Being slow costs a few seconds on a periodic sync; being banned costs the
// portfolio its data until someone notices.
//
// Keys are "<provider>" for a provider's free keyed plan and
// "<provider>:<tier>" for anything else. Volume allowances are the free plan's
// unless the tier says otherwise — an operator on a paid plan names the tier on
// the account rather than editing this table.
//
// Rates that came from an enforcement notice rather than documentation are
// marked, since those are measured facts about what the provider actually
// counts.
var defaultLimits = map[string]Limit{
	// Subscan plan #31202 enforces 2 rps and reported us at 3 — a sweep
	// fires one request per network with nothing between them. 1.8 leaves
	// room for the boundary case where evenly spaced requests still land
	// three to a wall-clock second.
	//
	// Volume is the free plan as of 2026-08-20: 20k a day and 500k a month,
	// and a call the plan refuses still counts. Only the month is tracked —
	// the bucket holds one period, and the month is the tighter of the two on
	// average (500k/31 ≈ 16k a day); the daily cap binds only on a day above
	// 20k, which a sweep reading one endpoint per network cannot produce.
	// Refusals are counted because spend is reserved before a request goes
	// out, whatever comes back.
	"subscan": {RPS: 1.8, Burst: 1, Quota: 500000, Period: QuotaMonth},

	// Blockchair answers 430 ("IP temporarily blacklisted") from the free
	// tier under very little load, so keyless is throttled hard.
	"blockchair":                {RPS: 1, Burst: 1},
	"blockchair:" + keylessTier: {RPS: 0.2, Burst: 1},

	// CoinGecko: ~30 calls/min keyless (shared per IP, in practice less),
	// 30-500/min on demo and paid tiers. Keyless is paced at 24/min, 20% under
	// the ceiling, because that quota is the address's and not ours alone.
	// The demo plan also caps volume at 10k calls a month, which is the limit that actually bit: the sweep
	// stayed under the rate ceiling and still ran the month dry in a week.
	"coingecko":                {RPS: 1.6, Burst: 1, Quota: 10000, Period: QuotaMonth},
	"coingecko:" + keylessTier: {RPS: 0.4, Burst: 1},
	"coingecko:pro":            {RPS: 8, Burst: 2, Quota: 500000, Period: QuotaMonth},

	// Alchemy meters throughput in compute units per second: 300 CU/s on the
	// free tier for the whole ACCOUNT, whichever app or deployment spends it,
	// over a 10 s token bucket. Its requests carry their CU (WithCost), so
	// RPS and Burst here are CU: 140 CU/s and 10 s of it is under half the
	// account, which leaves the other half to a second deployment on the same
	// account. 5 requests a second used to be the cap: 600 CU/s of
	// getAssetTransfers, and every refusal froze the key for a minute.
	// A refusal pauses a second and doubles, as Alchemy advises. Deliberately
	// no Quota: 30M CU a month is a unit the request counters do not hold.
	"alchemy": {RPS: 140, Burst: 1400, Backoff: time.Second},

	// FRED allows 120 requests a minute per key; a widget reads two series a
	// few times a day behind a cache, so this is only politeness.
	"fred": {RPS: 2, Burst: 2},

	// DefiLlama's open service publishes no figure for its free tier. A refresh
	// is three requests a few times a day, so this is only politeness.
	"defillama": {RPS: 1, Burst: 3},

	"moralis": {RPS: 5, Burst: 2},
	"binance": {RPS: 10, Burst: 5},
	// Gate.io allows far more; a balance read is one call per sync.
	"gateio": {RPS: 10, Burst: 5},

	"tonapi":                {RPS: 5, Burst: 2},
	"tonapi:" + keylessTier: {RPS: 1, Burst: 1},

	// Helius free tier; the public RPC it falls back to is far stricter.
	"helius":                {RPS: 5, Burst: 2},
	"helius:" + keylessTier: {RPS: 1, Burst: 1},

	// Keyless public infrastructure run as a courtesy — mempool.space,
	// cosmos LCD endpoints, tzkt.
	"esplora": {RPS: 1, Burst: 1},
	"cosmos":  {RPS: 1, Burst: 1},
	"tzkt":    {RPS: 5, Burst: 2},
}

// fallbackLimit applies to a provider with no entry above. One request per
// second is slow enough to be safe with an unknown quota and fast enough that
// a periodic sync still finishes.
var fallbackLimit = Limit{RPS: 1, Burst: 1}

// Plans returns the built-in plans for a provider, keyed by tier name — "" for
// the free keyed plan, "pro" and "keyless" for what the table names explicitly.
//
// Read by the provider catalogue, so a person choosing a tier in a form is
// choosing from the same table the limiter looks up. Anywhere else the choices
// would be a second copy, and a plan the limiter does not know is a plan that
// silently falls back.
//
// A provider absent from the table has no entry here either: it is metered by
// fallbackLimit, and offering "" as a plan would suggest a published free tier
// that nobody wrote down.
func Plans(provider string) map[string]Limit {
	plans := make(map[string]Limit)
	for key, limit := range defaultLimits {
		switch {
		case key == provider:
			plans[""] = limit
		case strings.HasPrefix(key, provider+":"):
			plans[strings.TrimPrefix(key, provider+":")] = limit
		}
	}
	return plans
}

// Usage is one credential's spend within one period.
type Usage struct {
	Provider string
	// Fingerprint identifies the key without keeping it.
	Fingerprint string
	PeriodStart time.Time
	// Caller is who spent it (see WithCaller). Set on the deltas a flush
	// writes; empty on totals, which is what the quota gate reads.
	Caller   string
	Requests int64
	Backoffs int64
}

// UsageStore persists spend so a restart does not forget the month. A monthly
// allowance tracked only in memory is no allowance at all: a deploy would hand
// the process a fresh one.
type UsageStore interface {
	// LoadUsage returns every credential's total spend within the period,
	// summed over callers.
	LoadUsage(ctx context.Context, periodStart time.Time) ([]Usage, error)
	// AddUsage adds deltas to the stored counters, inserting rows that do not
	// exist yet. A failed call is retried whole, so a store must not apply part
	// of a batch; a call that committed but still reported an error is counted
	// twice, which errs towards stopping early.
	AddUsage(ctx context.Context, deltas []Usage) error
}

// flushInterval is how often unflushed spend reaches the store. Writing per
// request would put a database round trip in front of every provider call;
// losing up to this much spend to a crash is the cheaper error.
const flushInterval = 30 * time.Second

// Registry hands out transports that share a token bucket per credential.
// The zero value is not usable; call NewRegistry.
type Registry struct {
	usage UsageStore
	now   func() time.Time
	log   *slog.Logger
	// flushEvery is flushInterval; tests shorten it to catch a flush in flight.
	flushEvery time.Duration

	mu      sync.Mutex
	buckets map[string]*bucket
	// created is the same buckets in the order of first use; append-only.
	created []*bucket
	// loaded is spend read back from the store at start, applied to buckets
	// as they are created. Buckets are made lazily on first use, so the
	// restored counters cannot be pushed into them up front. Both the day and
	// the month are loaded whatever the plans say: a bucket counts both (see
	// bucket.windows).
	loaded map[string]Usage
	// unflushed is spend a failed write handed back, for the next flush.
	unflushed []Usage
	// held is rows the store keeps refusing, kept apart from the healthy batch
	// (see isolate). Written under mu; a row is only changed inside Flush.
	held map[rowKey]*heldRow
	// flushSeq counts flushes, the clock of held rows' back-off: counted in
	// flushes, not seconds, so tests need no real time.
	flushSeq int
	// heldInflight is the held row whose retry is being written. It stays in
	// held (the loss line names it once) and is only counted as unsure.
	heldInflight *Usage
	// inflight is what the running write took and has not settled. A write
	// can hang past Stop's deadline, and the loss line must still name it.
	inflight []Usage

	// flushing admits one write at a time, so inflight is one write's.
	flushing chan struct{}

	stop       chan struct{}
	done       chan struct{}
	cancelLoop context.CancelFunc
}

// Option configures a Registry.
type Option func(*Registry)

// WithUsageStore makes period spend survive a restart. Without it the counters
// are per process, which is right for tests and wrong for a monthly quota.
func WithUsageStore(s UsageStore) Option {
	return func(r *Registry) { r.usage = s }
}

// WithClock replaces the clock, so tests do not have to wait out a period.
func WithClock(now func() time.Time) Option {
	return func(r *Registry) { r.now = now }
}

// NewRegistry creates a registry. A custom budget belongs to the account that
// owns the key, so it travels on the Credential, not on the registry.
func NewRegistry(opts ...Option) *Registry {
	r := &Registry{
		now:        time.Now,
		log:        slog.Default(),
		flushEvery: flushInterval,
		flushing:   make(chan struct{}, 1),
		buckets:    make(map[string]*bucket),
		loaded:     make(map[string]Usage),
		held:       make(map[rowKey]*heldRow),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Start restores this period's spend and begins flushing it back. It is a no-op
// without a usage store. A load failure is returned rather than swallowed: a
// silently empty counter would hand the process a fresh monthly allowance.
func (r *Registry) Start(ctx context.Context) error {
	if r == nil || r.usage == nil {
		return nil
	}

	rows, err := r.usage.LoadUsage(ctx, periodStart(r.now(), QuotaMonth))
	if err != nil {
		return err
	}
	dayStart, err := r.usage.LoadUsage(ctx, periodStart(r.now(), QuotaDay))
	if err != nil {
		return err
	}

	r.mu.Lock()
	for _, u := range append(rows, dayStart...) {
		r.loaded[usageKey(u.Provider, u.Fingerprint, u.PeriodStart)] = u
	}
	r.mu.Unlock()

	r.stop = make(chan struct{})
	r.done = make(chan struct{})
	// ctx is the process lifetime, not the startup load's: the flush loop
	// outlives this call and each flush takes its own timeout from it. Stop
	// cancels it to hold a write in flight to Stop's own deadline.
	loopCtx, cancel := context.WithCancel(ctx)
	r.cancelLoop = cancel
	go r.flushLoop(loopCtx, r.stop)
	return nil
}

// Stop's retry pauses: the first one, doubling up to the second.
const (
	finalFlushBackoff    = 200 * time.Millisecond
	finalFlushBackoffMax = 2 * time.Second
)

// Stop ends the flush loop and writes what is still pending. Nothing ticks
// after the process exits, so a failed final write is retried with backoff, and
// spend reserved while a write was in flight is written after it, until ctx
// ends; spend still unwritten then is logged once with its amount, since that
// line is all that remains of it. A periodic write in flight is held to ctx's
// deadline too. ctx must carry a deadline: without one a store that never
// recovers holds the shutdown forever.
func (r *Registry) Stop(ctx context.Context) error {
	if r == nil || r.stop == nil {
		return nil
	}
	close(r.stop)
	r.stop = nil
	defer r.cancelLoop()
	unbind := context.AfterFunc(ctx, r.cancelLoop)
	defer unbind()
	select {
	case <-r.done:
	case <-ctx.Done():
		// A store that ignores cancellation keeps the write; its spend is
		// in inflight, so the loss line still names it. Cancel first: a tick
		// after the line must not write what it called lost.
		r.cancelLoop()
		r.logLost()
		return ctx.Err()
	}

	wait := finalFlushBackoff
	for {
		err := r.Flush(ctx)
		if err == nil {
			if !r.hasPending() {
				return nil
			}
			// Spend reserved while that write was in flight.
			if ctx.Err() == nil {
				continue
			}
			r.logLost()
			return ctx.Err()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			r.logLost()
			return err
		case <-timer.C:
		}
		wait = min(wait*2, finalFlushBackoffMax)
	}
}

// logLost reports the spend the store never accepted: what failed writes handed
// back, what a write still in flight carries (it may yet land: in_flight says how
// much is unsure), and what was reserved since the last attempt.
func (r *Registry) logLost() {
	r.mu.Lock()
	unwritten := r.unflushed
	for _, b := range r.buckets {
		unwritten = append(unwritten, b.takePending()...)
	}
	r.unflushed = mergeUsage(unwritten)
	// The write in flight still owns its spend (settle files it), so it is
	// reported here but not handed back: a late settle would hold it twice.
	lost := append(append([]Usage(nil), r.unflushed...), r.inflight...)
	for _, h := range r.held {
		lost = append(lost, h.delta)
	}
	lost = mergeUsage(lost)
	var inflight int64
	for _, u := range r.inflight {
		inflight += u.Requests
	}
	if r.heldInflight != nil {
		inflight += r.heldInflight.Requests
	}
	r.mu.Unlock()

	var requests, backoffs int64
	rows := make([]string, 0, len(lost))
	for _, u := range lost {
		requests += u.Requests
		backoffs += u.Backoffs
		rows = append(rows, fmt.Sprintf("%s/%s/%s/%q:+%d", u.Provider, u.Fingerprint,
			u.PeriodStart.UTC().Format(time.RFC3339), u.Caller, u.Requests))
	}
	r.log.Error("Provider usage lost: the store did not accept it before shutdown",
		slog.Int64("requests", requests), slog.Int64("backoffs", backoffs),
		slog.Int64("in_flight", inflight), slog.Any("rows", rows))
}

// hasPending reports spend not yet written: reserved since the last flush, or
// handed back by a failed one.
func (r *Registry) hasPending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.unflushed) > 0 {
		return true
	}
	for _, b := range r.buckets {
		if b.hasPending() {
			return true
		}
	}
	return false
}

// flushLoop is handed stop rather than reading r.stop: Stop clears r.stop
// while the loop may still be finishing a write.
func (r *Registry) flushLoop(ctx context.Context, stop <-chan struct{}) {
	defer close(r.done)
	ticker := time.NewTicker(r.flushEvery)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			// The lifetime this registry was started for is over. Stop still
			// writes what is pending, under a context of its own.
			return
		case <-ticker.C:
			// select picks at random among ready cases: a tick queued behind a
			// write that outlived Stop must not write what Stop reported lost.
			if ctx.Err() != nil {
				return
			}
			r.flushOnce(ctx)
		}
	}
}

func (r *Registry) flushOnce(ctx context.Context) {
	flushCtx, cancel := context.WithTimeout(ctx, flushInterval)
	defer cancel()
	if err := r.Flush(flushCtx); err != nil && !errors.Is(err, errRowsHeld) {
		r.log.Error("Failed to persist provider usage, will retry", slog.Any("error", err))
	}
}

// Flush writes pending spend to the store. Spend a failed write carried is
// kept for the next flush: dropping it would under-report the period, and a
// restart would restore a counter that lets the plan be spent past its end.
// A write that committed but still reported failure is counted twice, which
// errs towards stopping early.
func (r *Registry) Flush(ctx context.Context) error {
	if r == nil || r.usage == nil {
		return nil
	}

	select {
	case r.flushing <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.flushing }()

	r.mu.Lock()
	r.flushSeq++
	deltas := r.unflushed
	r.unflushed = nil
	for _, b := range r.buckets {
		deltas = append(deltas, b.takePending()...)
	}
	// A retried delta and new spend of the same caller must be one row: an
	// upsert that touches a row twice in one statement is refused.
	deltas = mergeUsage(deltas)
	// New spend on a row the store refuses joins that row instead of the
	// batch, or it would be refused with it and split the batch again.
	batch := deltas[:0:0]
	for _, d := range deltas {
		if h, ok := r.held[keyOf(d)]; ok {
			h.delta.Requests += d.Requests
			h.delta.Backoffs += d.Backoffs
			continue
		}
		batch = append(batch, d)
	}
	var due []rowKey
	for k, h := range r.held {
		if h.retryAt <= r.flushSeq {
			due = append(due, k)
		}
	}
	r.inflight = batch
	r.mu.Unlock()

	var err error
	if len(batch) > 0 {
		err = r.writeBatch(ctx, batch)
	}
	// A failed batch may mean the store is down; a held row's retry would
	// then be blamed on the row for nothing.
	if err == nil {
		err = r.retryHeld(ctx, due)
	}
	if err == nil {
		r.mu.Lock()
		n := len(r.held)
		r.mu.Unlock()
		if n > 0 {
			err = fmt.Errorf("%w: %d rows", errRowsHeld, n)
		}
	}
	return err
}

func (r *Registry) writeBatch(ctx context.Context, deltas []Usage) error {
	err := r.usage.AddUsage(ctx, deltas)
	if err == nil {
		r.settle(nil)
		return nil
	}
	if len(deltas) == 1 || ctx.Err() != nil {
		r.settle(deltas)
		return err
	}
	return r.isolate(ctx, deltas, err)
}

// errRowsHeld is what Flush reports while rows are held and nothing else went
// wrong. The held rows were logged when they were refused, so the periodic
// flush does not repeat it every tick; Stop still sees it.
var errRowsHeld = errors.New("usage rows held back after the store refused them")

// heldRow is a row the store refused while others landed beside it. It is
// retried on its own with back-off instead of being dropped: an under-reported
// period is the failure this package exists to prevent, and what is held is
// bounded by providers x callers x periods. Its amount is in the log line
// that names it, which is where an operator finds it if the row never lands.
type heldRow struct {
	delta    Usage
	failures int
	retryAt  int // flushSeq at which it is next tried
}

// heldRetryMax caps the back-off, in flushes.
const heldRetryMax = 16

// retryHeld writes each due held row on its own. A row that lands leaves
// held; one that is refused again waits twice as long as the last time.
func (r *Registry) retryHeld(ctx context.Context, due []rowKey) error {
	var errs []error
	for _, k := range due {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		r.mu.Lock()
		h := r.held[k]
		d := h.delta
		r.heldInflight = &d
		r.mu.Unlock()

		err := r.usage.AddUsage(ctx, []Usage{d})
		r.mu.Lock()
		r.heldInflight = nil
		switch {
		case err == nil:
			delete(r.held, k)
		case ctx.Err() != nil:
			// Cut off, not refused: the row is not blamed again.
			errs = append(errs, err)
		default:
			h.failures++
			// Cap before shifting: a long-lived poison must not overflow it.
			h.retryAt = r.flushSeq + heldRetryMax
			if h.failures <= 5 {
				h.retryAt = r.flushSeq + min(1<<(h.failures-1), heldRetryMax)
			}
			errs = append(errs, err)
		}
		r.mu.Unlock()
	}
	return errors.Join(errs...)
}

// settle ends the write in flight and hands what it could not write back for
// the next flush, in one step, so a loss line drawn at any moment finds the
// spend in one place or the other, never in both or neither. A write that
// settles after Stop's loss line was drawn is past that line: nothing flushes
// or reports again.
func (r *Registry) settle(kept []Usage) {
	r.mu.Lock()
	r.inflight = nil
	r.unflushed = append(r.unflushed, kept...)
	r.mu.Unlock()
}

// isolate retries a failed batch row by row. A row the store rejects for good
// would otherwise sit in every later statement and stop all spend from landing.
// Each row is its own atomic write, so nothing is applied twice.
//
// A row is blamed only when another one landed in the same pass: the store is
// then known to work, and the failure is the row's. When nothing lands the store
// is down, which one error for the batch says better than one per row. Failed
// rows are held apart (see heldRow), so the healthy rows go back to one write.
func (r *Registry) isolate(ctx context.Context, deltas []Usage, batchErr error) error {
	type rejected struct {
		delta Usage
		err   error
	}
	var (
		landed  int
		bad     []rejected
		kept    []Usage
		rowErrs []error
	)
	for i, d := range deltas {
		err := ctx.Err()
		if err == nil {
			if err = r.usage.AddUsage(ctx, []Usage{d}); err == nil {
				landed++
				continue
			}
			if ctx.Err() == nil {
				bad = append(bad, rejected{d, err})
				kept = append(kept, d)
				rowErrs = append(rowErrs, err)
				continue
			}
		}
		// Out of time, which is not the row's fault: it and the rows never
		// tried are kept unblamed, for the next flush or Stop's loss line.
		kept = append(kept, deltas[i:]...)
		rowErrs = append(rowErrs, err)
		break
	}
	if landed == 0 {
		r.settle(kept)
		return batchErr
	}
	// Blamed rows leave the batch for good: the rest go back to one write.
	blamed := make(map[rowKey]bool, len(bad))
	r.mu.Lock()
	for _, b := range bad {
		k := keyOf(b.delta)
		blamed[k] = true
		r.held[k] = &heldRow{delta: b.delta, retryAt: r.flushSeq + 1}
	}
	r.mu.Unlock()
	rest := kept[:0:0]
	for _, d := range kept {
		if !blamed[keyOf(d)] {
			rest = append(rest, d)
		}
	}
	r.settle(rest)
	for _, b := range bad {
		r.log.Error("Provider usage row could not be written, holding it apart and retrying alone",
			slog.String("provider", b.delta.Provider),
			slog.String("key_fingerprint", b.delta.Fingerprint),
			slog.String("period_start", b.delta.PeriodStart.UTC().Format(time.RFC3339)),
			slog.String("caller", b.delta.Caller),
			slog.Int64("requests", b.delta.Requests),
			slog.Int64("backoffs", b.delta.Backoffs),
			slog.Any("error", b.err))
	}
	return errors.Join(rowErrs...)
}

// rowKey names the stored row a delta lands on.
type rowKey struct {
	provider, fp, caller string
	start                int64
}

func keyOf(d Usage) rowKey {
	return rowKey{d.Provider, d.Fingerprint, d.Caller, d.PeriodStart.UnixNano()}
}

// mergeUsage sums deltas that land on the same stored row, keeping first-seen
// order.
func mergeUsage(deltas []Usage) []Usage {
	at := make(map[rowKey]int, len(deltas))
	out := make([]Usage, 0, len(deltas))
	for _, d := range deltas {
		k := keyOf(d)
		if i, ok := at[k]; ok {
			out[i].Requests += d.Requests
			out[i].Backoffs += d.Backoffs
			continue
		}
		at[k] = len(out)
		out = append(out, d)
	}
	return out
}

// Transport returns an http.RoundTripper that paces requests against the
// budget for this credential. Every caller passing the same provider and key
// shares one budget, however many clients they build.
//
// A nil base means http.DefaultTransport. A nil Registry returns base
// unchanged, so tests and callers with no budget wiring keep working.
func (r *Registry) Transport(c Credential, base http.RoundTripper) http.RoundTripper {
	if r == nil {
		return base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &limitedTransport{
		base:   base,
		bucket: r.bucket(c),
		keyed:  c.APIKey != "",
		now:    r.now,
	}
}

// Remaining reports what is left of a credential's period allowance and when
// the period ends. ok is false when the plan meters only rate — there is
// nothing to divide.
//
// It presents c, like every Registry method taking a Credential, so c must be
// the account as it stands now. A client keeps a Budget instead, whose queries
// never present the snapshot it was built from.
func (r *Registry) Remaining(c Credential) (requests int, periodEnd time.Time, ok bool) {
	if r == nil {
		return 0, time.Time{}, false
	}
	b := r.bucket(c)
	return b.remaining(r.now())
}

// pausedReason is the pause after refusals, as health and the log say it.
const pausedReason = "paused after repeated refusals"

// Budget binds one credential to its registry, so a client can size its own
// work without being handed the registry and having to know which credential
// it was built from.
type Budget struct {
	reg    *Registry
	bucket *bucket
}

// Budget returns the handle for a credential. A nil Registry yields a handle
// that reports no allowance, which callers read as "not metered by volume".
//
// Like Transport, the handle binds the credential's bucket once, here, and its
// queries never present the credential again. A client built before an account
// edit can outlive it inside a running sweep; presenting its snapshot would put
// the old limit back on the live bucket.
func (r *Registry) Budget(c Credential) *Budget {
	if r == nil {
		return &Budget{}
	}
	return &Budget{reg: r, bucket: r.bucket(c)}
}

// Remaining reports the background allowance left in the period and when the
// period ends. ok is false when the plan meters only rate.
func (b *Budget) Remaining() (requests int, periodEnd time.Time, ok bool) {
	if b == nil || b.reg == nil {
		return 0, time.Time{}, false
	}
	return b.bucket.remaining(b.reg.now())
}

// Unusable reports why this budget's credential cannot carry background work
// now. It is the question a sweep asks before selecting anything for a
// provider: being refused per asset costs a request each time, and each refusal
// is recorded against the ASSET, so its own back-off grows because of an
// allowance it has nothing to do with.
func (b *Budget) Unusable() (string, bool) {
	return unusablePhrase(b.UnusableUntil())
}

// UnusableUntil reports the same as Unusable with the deadline as a value.
func (b *Budget) UnusableUntil() (string, time.Time, bool) {
	if b == nil || b.reg == nil {
		return "", time.Time{}, false
	}
	return b.bucket.unusableFor(spend.ClassBackground, b.reg.now())
}

// PausedUntil reports the pause after a provider's refusals alone: requests of
// every class wait it out. It leaves out what Unusable adds about the plan and the
// key.
func (b *Budget) PausedUntil() (string, time.Time, bool) {
	if b == nil || b.reg == nil {
		return "", time.Time{}, false
	}
	now := b.reg.now()
	pause := b.bucket.frozenFor(now)
	if pause <= 0 {
		return "", time.Time{}, false
	}
	return pausedReason, now.Add(pause), true
}

// Snapshot reports spend per credential since the period began. This is the
// number an operator divides by the plan's allowance; Stats carries more, for
// metrics.
func (r *Registry) Snapshot() []Usage {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]Usage, 0, len(r.buckets))
	for _, b := range r.buckets {
		out = append(out, b.snapshot())
	}
	return out
}

// bucket returns the shared budget for one credential, creating it on first
// use, and records the limit this credential presents on it.
//
// The key is provider and key fingerprint — what the provider meters and what
// provider_usage persists — not the tier: a plan change is a new ceiling on
// the same spend, not a fresh budget. The limit is resolved on every call, so
// an account edited while the process runs reaches the next client built from
// it.
//
// Several accounts may carry one key with different tiers and shares. Each
// keeps its own entry and the bucket enforces all of them at once: the
// slowest rate paces the key, and every quota holds in its own window. So the
// smallest share wins, whichever account is presented and in whatever order.
// Without a key there is one entry, the deployment's (see limitFor).
func (r *Registry) bucket(c Credential) *bucket {
	fp := fingerprint(c.APIKey)
	key := c.Provider + "/" + fp
	who := c.Account
	if c.APIKey == "" {
		who = ""
	}
	limit := r.limitFor(c)

	r.mu.Lock()
	defer r.mu.Unlock()

	b, ok := r.buckets[key]
	if !ok {
		b = newBucket(c.Provider, fp, who, limit, r.now())
		b.restore(func(start time.Time) (Usage, bool) {
			u, ok := r.loaded[usageKey(c.Provider, fp, start)]
			return u, ok
		})
		r.buckets[key] = b
		r.created = append(r.created, b)
		return b
	}
	b.setEntry(who, limit)
	return b
}

// limitFor resolves the limit for a credential: the plan tier decides, and the
// credential's own Limit adjusts it field by field.
//
// Without a key the credential's own Tier and Limit are ignored. Every
// key-less client of a provider shares one per-IP bucket, user accounts
// included, so honouring an account's numbers there would let any user raise
// or lower the budget the whole deployment runs on. Only the built-in table
// decides it.
//
// Field by field, not wholesale: an unset field means "leave the plan's value
// alone". Returning a Limit wholesale once let a surface carrying no quota
// disable volume accounting, the protection this package exists for.
func (r *Registry) limitFor(c Credential) Limit {
	limit := fallbackLimit
	if l, ok := defaultLimits[c.Provider]; ok {
		limit = l
	}
	if tier := c.tier(); tier != "" {
		if l, ok := defaultLimits[c.Provider+":"+tier]; ok {
			limit = l
		}
	}

	if c.APIKey == "" {
		return limit
	}
	// The credential's own Limit wins last: it is the most specific thing
	// anyone said about this key.
	applyOverride(&limit, c.Limit)
	return limit
}

// applyOverride merges the fields a Limit actually sets. A zero field is
// silence, not an instruction (see limitFor).
func applyOverride(limit *Limit, o Limit) {
	if o.RPS > 0 {
		limit.RPS = o.RPS
	}
	if o.Burst > 0 {
		limit.Burst = o.Burst
	}
	if o.Backoff > 0 {
		limit.Backoff = o.Backoff
	}
	// A quota can only be set deliberately, and it comes with its period.
	if o.Quota > 0 && o.Period != QuotaNone {
		limit.Quota = o.Quota
		limit.Period = o.Period
	}
}

// periodStart truncates a moment to the beginning of its quota period, in UTC —
// providers meter on calendar boundaries, not on a rolling window.
func periodStart(now time.Time, p QuotaPeriod) time.Time {
	utc := now.UTC()
	switch p {
	case QuotaDay:
		return time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	case QuotaMonth:
		return time.Date(utc.Year(), utc.Month(), 1, 0, 0, 0, 0, time.UTC)
	default:
		return time.Time{}
	}
}

// periodEnd is when the current allowance resets.
func periodEnd(start time.Time, p QuotaPeriod) time.Time {
	switch p {
	case QuotaDay:
		return start.AddDate(0, 0, 1)
	case QuotaMonth:
		return start.AddDate(0, 1, 0)
	default:
		return time.Time{}
	}
}

func usageKey(provider, fp string, periodStart time.Time) string {
	return provider + "/" + fp + "/" + periodStart.UTC().Format(time.RFC3339)
}

// fingerprint identifies a key without keeping it. The registry outlives every
// request and is reachable from a panic dump, so it holds a digest instead of
// the secret.
func fingerprint(apiKey string) string {
	if apiKey == "" {
		return "keyless"
	}
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:8])
}

// bucket is one credential's budget: a token bucket for rate, counters for
// period volume, plus a freeze deadline set when the provider tells us to back
// off.
type bucket struct {
	limiter  *rate.Limiter
	provider string
	fp       string
	// backoff is the first pause after a refusal that names none: the
	// longest any entry asks for (see Limit.Backoff).
	backoff time.Duration

	mu sync.Mutex
	// entries is the limit each account presented for this key, by account.
	// All of them are enforced at once; see Registry.bucket.
	entries     map[string]Limit
	frozenUntil time.Time
	// windows count the key's spend per calendar period, including spend
	// restored from the store. Every window counts every request, whichever
	// period the current entries name: an entry switching from month to day
	// must find today's spend already counted, not start over from what Start
	// loaded. QuotaNone never rolls; it is what a rate-only key reports.
	windows map[QuotaPeriod]*window
	// pending holds only what the store has not seen yet, per period and
	// caller. The period is the one the spend was reserved in: a rollover or a
	// switch before the next flush must not move it to the new window.
	pending map[pendingKey]*Usage
	// streak is how many refusals have arrived with no success between them.
	// It sizes the escalating pause and is deliberately NOT persisted: the
	// stored counters add rather than set (so a reset cannot be expressed) and
	// count the whole period rather than the current run, so nothing in them
	// distinguishes "the last answer was a refusal" from "the last answer was
	// fine". A restart therefore starts the run over — which costs one
	// provider-sized pause, not a burn, because the quota check reads spend
	// that IS persisted and refuses before any request goes out.
	streak int64
	// rejectedUntil is how long the provider's last refusal of the key itself
	// (rejectedStatus, a 401) keeps it unusable; see rejectedRetry.
	// Not persisted, like streak: a restart asks the key again, which costs
	// one refused request.
	rejectedUntil  time.Time
	rejectedStatus int
	// outcomes counts how requests ended since the process started; see
	// noteOutcome.
	outcomes map[Outcome]int64
}

// window is spend within one calendar period.
type window struct {
	start              time.Time
	requests, backoffs int64
}

type pendingKey struct {
	start  time.Time
	caller string
}

func newBucket(provider, fp, who string, l Limit, now time.Time) *bucket {
	b := &bucket{
		limiter:  rate.NewLimiter(rate.Limit(l.RPS), max(l.Burst, 1)),
		provider: provider,
		fp:       fp,
		backoff:  backoffOf(l),
		entries:  map[string]Limit{who: l},
		windows:  make(map[QuotaPeriod]*window),
	}
	for _, p := range []QuotaPeriod{QuotaNone, QuotaDay, QuotaMonth} {
		b.windows[p] = &window{start: periodStart(now, p)}
	}
	return b
}

// restore seeds the counters with spend already recorded for their periods.
func (b *bucket) restore(loaded func(start time.Time) (Usage, bool)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range []QuotaPeriod{QuotaDay, QuotaMonth} {
		w := b.windows[p]
		if u, ok := loaded(w.start); ok {
			w.requests, w.backoffs = u.Requests, u.Backoffs
		}
	}
}

// setEntry records the limit one account presents and re-paces the key to the
// slowest rate among all entries. Spend is untouched: a new ceiling does not
// change what the key has already used.
func (b *bucket) setEntry(who string, l Limit) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if old, ok := b.entries[who]; ok && old == l {
		return
	}
	b.entries[who] = l

	rps, burst, backoff := l.RPS, l.Burst, backoffOf(l)
	for _, e := range b.entries {
		rps = min(rps, e.RPS)
		burst = min(burst, e.Burst)
		backoff = max(backoff, backoffOf(e))
	}
	b.backoff = backoff
	if b.limiter.Limit() != rate.Limit(rps) {
		b.limiter.SetLimit(rate.Limit(rps))
	}
	if burst = max(burst, 1); b.limiter.Burst() != burst {
		b.limiter.SetBurst(burst)
	}
}

// backoffBase is the first pause after a refusal that names none.
func (b *bucket) backoffBase() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.backoff
}

// backoffOf is the first pause a limit asks for after a refusal.
func backoffOf(l Limit) time.Duration {
	if l.Backoff > 0 {
		return l.Backoff
	}
	return defaultBackoff
}

// storage is the window new spend is persisted under. One window only, so the
// store never counts a request twice: the month when any entry meters the
// month (the day can be read back from it only on the first), else the day,
// else none. Callers must hold b.mu.
func (b *bucket) storage() *window {
	p := QuotaNone
	for _, e := range b.entries {
		switch {
		case e.Quota <= 0:
		case e.Period == QuotaMonth:
			p = QuotaMonth
		case e.Period == QuotaDay && p == QuotaNone:
			p = QuotaDay
		}
	}
	return b.windows[p]
}

// rollPeriod resets each window whose period now lies behind. Callers must
// hold b.mu.
func (b *bucket) rollPeriod(now time.Time) {
	for p, w := range b.windows {
		start := periodStart(now, p)
		if start.Equal(w.start) {
			continue
		}
		*w = window{start: start}
	}
}

// ceiling is how much of an entry's quota a request of this class may reach.
func ceiling(l Limit, class spend.Class) int64 {
	if class == spend.ClassBackground {
		return int64(float64(l.Quota) * backgroundReserve)
	}
	return int64(l.Quota)
}

// reserve accounts for one request, or refuses it when any entry's allowance
// for its class is spent. It is called before the request goes out: a request
// that fails in transit may still have been metered by the provider, so the
// conservative direction is to count it.
func (b *bucket) reserve(class spend.Class, caller string, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollPeriod(now)

	for _, e := range b.entries {
		if e.Quota > 0 && b.windows[e.Period].requests >= ceiling(e, class) {
			return ErrQuotaExhausted
		}
	}

	for _, w := range b.windows {
		w.requests++
	}
	b.pendingFor(caller).Requests++
	return nil
}

// pendingFor returns the unflushed spend of one caller in the current storage
// window. Callers must hold b.mu.
func (b *bucket) pendingFor(caller string) *Usage {
	if b.pending == nil {
		b.pending = make(map[pendingKey]*Usage)
	}
	k := pendingKey{start: b.storage().start, caller: caller}
	u, ok := b.pending[k]
	if !ok {
		u = &Usage{PeriodStart: k.start, Caller: caller}
		b.pending[k] = u
	}
	return u
}

// noteBackoff records that the provider asked us to slow down and returns how
// many refusals have now arrived without a success between them.
func (b *bucket) noteBackoff(caller string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addBackoff(caller)
	b.streak++
	return b.streak
}

// countBackoff records a refusal that is no reason to pause the bucket.
func (b *bucket) countBackoff(caller string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addBackoff(caller)
}

// addBackoff is for a caller that holds mu.
func (b *bucket) addBackoff(caller string) {
	for _, w := range b.windows {
		w.backoffs++
	}
	b.pendingFor(caller).Backoffs++
}

// noteSuccess ends a run of refusals. Any answer that is not a back-off counts,
// including an error status: the provider talked to us, which is the thing a
// back-off said it would not do. An answer that does not refuse the key also
// ends a rejection: the provider took the key this time.
func (b *bucket) noteSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.streak = 0
	b.rejectedUntil = time.Time{}
}

// noteRejected records that the provider refused the key itself. It ends a run
// of back-offs like any answer, and keeps the key unusable until `until`.
func (b *bucket) noteRejected(status int, until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.streak = 0
	b.rejectedUntil = until
	b.rejectedStatus = status
}

func (b *bucket) hasPending() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending) > 0
}

// takePending returns and clears the spend the store has not seen, one delta
// per caller.
func (b *bucket) takePending() []Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Usage, 0, len(b.pending))
	for _, u := range b.pending {
		out = append(out, Usage{
			Provider:    b.provider,
			Fingerprint: b.fp,
			PeriodStart: u.PeriodStart,
			Caller:      u.Caller,
			Requests:    u.Requests,
			Backoffs:    u.Backoffs,
		})
	}
	b.pending = nil
	return out
}

func (b *bucket) snapshot() Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	w := b.storage()
	return Usage{
		Provider:    b.provider,
		Fingerprint: b.fp,
		PeriodStart: w.start,
		Requests:    w.requests,
		Backoffs:    w.backoffs,
	}
}

// remaining reports the background allowance left in the period: background
// work is what sizes itself from this, and it may not spend the interactive
// reserve. With several entries the tightest one answers, with its own period.
//
// Tightest is the least left per unit of time to the period's end, because a
// caller divides the answer over that time. By raw balance, 80 left today would
// beat 800 left this month on the 15th, though the month affords fewer an hour.
func (b *bucket) remaining(now time.Time) (int, time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollPeriod(now)

	left, end, ok := int64(0), time.Time{}, false
	var pace float64
	for _, e := range b.entries {
		if e.Quota <= 0 {
			continue
		}
		w := b.windows[e.Period]
		l := max(ceiling(e, spend.ClassBackground)-w.requests, 0)
		entryEnd := periodEnd(w.start, e.Period)
		// rollPeriod keeps the end ahead of now; the floor only rules out a
		// division by zero.
		entryPace := float64(l) / float64(max(entryEnd.Sub(now), time.Nanosecond))
		// An equal pace goes to the earlier end, so map order never decides.
		if !ok || entryPace < pace || (entryPace == pace && entryEnd.Before(end)) {
			left, end, pace, ok = l, entryEnd, entryPace, true
		}
	}
	return int(left), end, ok
}

// freezeUntil pushes the deadline out, never in: a later 429 while a freeze is
// already running must not shorten it.
func (b *bucket) freezeUntil(t time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t.After(b.frozenUntil) {
		b.frozenUntil = t
	}
}

// unusableFor reports why this credential cannot carry a request of the given
// class right now, and when that ends. ok is false when it can.
//
// The reasons are not the same kind of thing and the caller is told which.
// A spent share ends on a calendar boundary and nothing before it will help; a
// pause ends when it ends, and may end early on the next successful call from
// another caller; a rejected key waits for its owner. Collapsing them into
// "unavailable" would hide the difference between "come back next month",
// "come back after lunch" and "replace the key".
func (b *bucket) unusableFor(class spend.Class, now time.Time) (string, time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollPeriod(now)

	// Spent under several entries, the key is usable again only once every
	// spent window has reset.
	var spentUntil time.Time
	for _, e := range b.entries {
		if w := b.windows[e.Period]; e.Quota > 0 && w.requests >= ceiling(e, class) {
			if end := periodEnd(w.start, e.Period); end.After(spentUntil) {
				spentUntil = end
			}
		}
	}
	// First: of the three, only this one needs the key's owner to act.
	if now.Before(b.rejectedUntil) {
		return fmt.Sprintf("the provider rejected this credential (HTTP %d)", b.rejectedStatus), b.rejectedUntil, true
	}

	if !spentUntil.IsZero() {
		return "this deployment's share of the plan is spent for the period", spentUntil, true
	}

	if now.Before(b.frozenUntil) {
		return pausedReason, b.frozenUntil, true
	}

	return "", time.Time{}, false
}

// Unusable reports why this credential cannot carry background work now, in a
// phrase fit for a log line. False means go ahead.
//
// Asked per credential rather than per provider slug, because that is the unit
// a plan is metered in. A slug can have several credentials, of which one is
// spent and another fine, and scanning them all cannot tell which one the
// caller actually holds — the caller can, because it holds it.
func (r *Registry) Unusable(c Credential) (string, bool) {
	return unusablePhrase(r.UnusableUntil(c))
}

// unusablePhrase folds a reason and its deadline into one log-line phrase.
func unusablePhrase(reason string, until time.Time, unusable bool) (string, bool) {
	if !unusable {
		return "", false
	}
	return fmt.Sprintf("%s; not before %s", reason, until.UTC().Format(time.RFC3339)), true
}

// UnusableUntil is Unusable with the deadline kept apart from the phrase, for a
// reader that shows the two separately instead of printing one log line.
func (r *Registry) UnusableUntil(c Credential) (string, time.Time, bool) {
	if r == nil {
		return "", time.Time{}, false
	}
	return r.bucket(c).unusableFor(spend.ClassBackground, r.now())
}

// frozenFor reports how long the caller must wait before the next request.
func (b *bucket) frozenFor(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Before(b.frozenUntil) {
		return b.frozenUntil.Sub(now)
	}
	return 0
}
