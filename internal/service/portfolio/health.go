package portfolio

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
)

// healthAccountsPageSize bounds one page of the account listing behind a
// health report.
const healthAccountsPageSize = 100

// PriceSourceHealthSource reports the price registry a user's work resolves,
// with what each source can do now and which accounts were passed over.
type PriceSourceHealthSource interface {
	PriceSourceHealth(ctx context.Context, userID string) (*entity.PriceSourceReport, error)
}

// WithPriceSourceHealth returns a new Handler that reports price source health.
// Without it GetAccountHealth answers UNKNOWN for sources rather than OK: the
// rate limiter that knows a source is paused lives in the process that prices,
// and a handler that cannot ask it has nothing to say.
func (h *Handler) WithPriceSourceHealth(src PriceSourceHealthSource) *Handler {
	copied := h.clone()
	copied.sourceHealth = src
	return copied
}

// GetAccountHealth reports per account, and per price source the caller's
// prices depend on, whether it is producing anything — and if not, why.
//
// Upstream error text goes to admins only; everyone else gets the server's
// phrase. A shared source is named by provider slug and never by the account
// that serves it, which the caller may not own.
func (h *Handler) GetAccountHealth(
	ctx context.Context,
	req *connect.Request[apiv1.GetAccountHealthRequest],
) (*connect.Response[apiv1.GetAccountHealthResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	ownerID := user.ID
	var accounts []*entity.Account
	var unreadable []*entity.UnreadableAccount
	if id := req.Msg.GetAccountId(); id != "" {
		a, err := h.ownedAccount(ctx, id)
		// ownedAccount has already found the row and checked its owner, who
		// may not be the caller: an admin may name anyone's account.
		var ue *unreadableAccountError
		switch {
		case errors.As(err, &ue):
			ownerID = ue.account.UserID
			unreadable = []*entity.UnreadableAccount{ue.account}
		case err != nil:
			return nil, err
		default:
			ownerID = a.UserID
			accounts = []*entity.Account{a}
		}
	} else {
		var err error
		if accounts, err = h.allAccountsOf(ctx, ownerID); err != nil {
			return nil, toConnectError(err)
		}
		if unreadable, err = h.store.ListUnreadableAccounts(ctx, ownerID); err != nil {
			return nil, toConnectError(err)
		}
	}

	deferrals, err := h.store.ListSyncDeferrals(ctx, ownerID, req.Msg.GetAccountId())
	if err != nil {
		return nil, toConnectError(err)
	}
	deferred := make(map[string]*entity.SyncDeferral, len(deferrals))
	attempted := make(map[string]time.Time, len(deferrals))
	for _, d := range deferrals {
		deferred[d.AccountID] = d
		attempted[d.AccountID] = d.AttemptedAt
	}

	var report *entity.PriceSourceReport
	if h.sourceHealth != nil {
		if report, err = h.sourceHealth.PriceSourceHealth(ctx, ownerID); err != nil {
			return nil, toConnectError(err)
		}
	}

	positions, err := h.positionReasons(ctx, ownerID, accounts, attempted)
	if err != nil {
		return nil, err
	}

	admin := user.IsAdmin()
	now := time.Now()
	resp := &apiv1.GetAccountHealthResponse{SourcesState: apiv1.HealthState_HEALTH_STATE_UNKNOWN}
	for _, a := range accounts {
		ah, err := h.accountHealth(ctx, a, report, deferred[a.ID], positions[a.ID], admin, now)
		if err != nil {
			return nil, toConnectError(err)
		}
		resp.Accounts = append(resp.Accounts, ah)
	}
	for _, u := range unreadable {
		resp.Accounts = append(resp.Accounts, unreadableHealth(u))
	}

	if report != nil {
		resp.Sources = sourceHealth(report, admin)
		resp.SourcesState = sourcesState(resp.Sources)
	}
	return connect.NewResponse(resp), nil
}

// positionReasons is, by account, what is wrong with the positions it holds. The
// verdicts and the portfolios that count are read once for all accounts, not
// once per account.
//
// Only an account something syncs can have unconfirmed positions. Doubled ones
// stay in the sums when it is turned back to manual or disabled, so every
// account is looked at for those.
func (h *Handler) positionReasons(ctx context.Context, ownerID string, accounts []*entity.Account, attempted map[string]time.Time) (map[string][]*apiv1.HealthReason, error) {
	held := make(map[string][]*entity.Holding, len(accounts))
	isSynced := func(a *entity.Account) bool { return !a.Disabled() && a.Type != entity.AccountTypeManual }
	var judged []*entity.Holding
	doubt := false
	for _, a := range accounts {
		rows, err := h.allHoldings(ctx, ListHoldingsOpts{AccountID: a.ID})
		if err != nil {
			return nil, toConnectError(err)
		}
		held[a.ID] = rows
		inDoubt := maybeDoubled(a, rows)
		doubt = doubt || len(inDoubt) > 0
		if isSynced(a) {
			judged = append(judged, rows...)
		} else {
			judged = append(judged, inDoubt...)
		}
	}
	assets, err := h.currentAssets(ctx, judged)
	if err != nil {
		return nil, err
	}
	sums := inSums{excluded: assets.excluded}
	if doubt {
		if sums.uncounted, err = h.store.UncountedPortfolios(ctx, ownerID); err != nil {
			return nil, toConnectError(err)
		}
	}

	out := make(map[string][]*apiv1.HealthReason, len(accounts))
	for _, a := range accounts {
		if isSynced(a) {
			if r := unconfirmedReason(held[a.ID], assets.excluded, attempted[a.ID]); r != nil {
				out[a.ID] = append(out[a.ID], r)
			}
		}
		if r := doubledReason(doubledPositions(a, held[a.ID], sums, assets.symbols)); r != nil {
			out[a.ID] = append(out[a.ID], r)
		}
	}
	return out, nil
}

// accountHealth gathers one account's reasons: its price role as the registry
// sees it, then what its syncs have left behind. positions is the reasons its
// holdings give. report and deferral may be nil.
func (h *Handler) accountHealth(
	ctx context.Context,
	a *entity.Account,
	report *entity.PriceSourceReport,
	deferral *entity.SyncDeferral,
	positions []*apiv1.HealthReason,
	admin bool,
	now time.Time,
) (*apiv1.AccountHealth, error) {
	if a.Disabled() {
		// Diagnosing an account nobody is asking would report the absence of
		// work its owner chose, as faults. What is wrong with its positions is
		// no such absence: they are still in the sums.
		return &apiv1.AccountHealth{
			AccountId:   a.ID,
			AccountName: a.Name,
			State:       apiv1.HealthState_HEALTH_STATE_DISABLED,
			Reasons: append([]*apiv1.HealthReason{{
				Kind:    apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED,
				Message: "disabled by its owner: nothing syncs this account or takes it as a provider until it is enabled",
				Since:   timestamppb.New(*a.DisabledAt),
			}}, positions...),
		}, nil
	}

	var reasons []*apiv1.HealthReason
	state := apiv1.HealthState_HEALTH_STATE_OK
	if report != nil {
		priced := resolverReasons(report, a.ID, admin)
		reasons = append(reasons, priced...)
		state = priceRoleState(a, worstState(priced))
	}

	var sync []*apiv1.HealthReason
	if a.Type == entity.AccountTypeWallet {
		runs, err := h.store.ListChainFailures(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, f := range runs {
			sync = append(sync, chainReason(f, admin))
		}
	}
	if a.Type == entity.AccountTypeBroker {
		if r := h.brokerTrouble(a, admin); r != nil {
			sync = append(sync, r)
		}
		cursors, err := h.store.ListLedgerCursors(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, c := range cursors {
			// shortcut: only a broker's chain-less income history is reported, not a
			// wallet's failing transfer chains; add them once a chain the source
			// always refuses need not mark the wallet degraded (personal-7p4q).
			if c.Chain == "" && c.LastError != "" {
				sync = append(sync, ledgerReason(c, admin))
			}
		}
	}
	if deferral != nil {
		sync = append(sync, deferralReason(deferral, now))
	}
	sync = append(sync, positions...)

	return &apiv1.AccountHealth{
		AccountId:   a.ID,
		AccountName: a.Name,
		State:       worse(state, worstState(sync)),
		Reasons:     append(reasons, sync...),
	}, nil
}

// unreadableHealth reports an account every list leaves out: without it the
// owner's account would just be missing, with nothing to say why. Nothing else
// is diagnosed, since nothing runs on it.
func unreadableHealth(u *entity.UnreadableAccount) *apiv1.AccountHealth {
	return &apiv1.AccountHealth{
		AccountId:   u.ID,
		AccountName: u.Name,
		State:       apiv1.HealthState_HEALTH_STATE_UNUSABLE,
		Reasons: []*apiv1.HealthReason{{
			Kind: apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNREADABLE,
			Message: fmt.Sprintf("its stored settings cannot be read (%s): nothing syncs this account or takes it as a provider "+
				"until an operator restores the key it was sealed with or repairs the stored row", u.Failure),
		}},
	}
}

// callersUnreadable finds an unreadable account among the caller's own: its
// data cannot be read, so ownership is read off the owner's list instead.
// Anyone else's is NotFound, as a readable one is through EnsureOwner: the read
// error would confirm the id exists, and its text may quote decrypted bytes.
func (h *Handler) callersUnreadable(ctx context.Context, userID, id string) (*entity.UnreadableAccount, error) {
	all, err := h.store.ListUnreadableAccounts(ctx, userID)
	if err != nil {
		return nil, toConnectError(err)
	}
	for _, u := range all {
		if u.ID == id {
			return u, nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, errors.New("account not found"))
}

// allAccountsOf reads every account the user owns, across pages.
func (h *Handler) allAccountsOf(ctx context.Context, userID string) ([]*entity.Account, error) {
	opts := ListAccountsOpts{UserID: userID, PageSize: healthAccountsPageSize}
	var out []*entity.Account
	for {
		page, next, err := h.store.ListAccounts(ctx, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		// A store that keeps handing back the same cursor would spin here.
		if next == "" || len(page) == 0 || next == opts.PageToken {
			return out, nil
		}
		opts.PageToken = next
	}
}

// resolverReasons names what the price registry decided about this account:
// passed over, or serving a source that cannot be asked now.
func resolverReasons(report *entity.PriceSourceReport, accountID string, admin bool) []*apiv1.HealthReason {
	var out []*apiv1.HealthReason
	for _, s := range report.Skipped {
		if s.AccountID == accountID {
			out = append(out, skipReason(s, admin))
		}
	}
	for _, s := range report.Sources {
		if s.AccountID == accountID && (s.Unusable || s.Held) {
			out = append(out, pausedReason(s))
		}
	}
	return out
}

// priceRoleState is what a problem with the account's price role does to the
// whole account. An account that also syncs balances keeps doing that, so the
// worst it can be is DEGRADED: calling a working exchange account dead because
// its market-data capability prices nothing would be the same kind of lie this
// surface exists to end.
func priceRoleState(a *entity.Account, state apiv1.HealthState) apiv1.HealthState {
	for _, c := range a.Capabilities {
		if c != entity.CapabilityMarketData && state == apiv1.HealthState_HEALTH_STATE_UNUSABLE {
			return apiv1.HealthState_HEALTH_STATE_DEGRADED
		}
	}
	return state
}

func skipReason(s entity.SkippedAccount, admin bool) *apiv1.HealthReason {
	r := &apiv1.HealthReason{}
	switch s.Kind {
	case entity.SkipNoAdapter:
		r.Kind = apiv1.HealthReasonKind_HEALTH_REASON_KIND_NO_ADAPTER
		r.Message = fmt.Sprintf("declares market data, but this build has no price adapter for %q; the capability prices nothing", s.Provider)
	case entity.SkipDisabled:
		r.Kind = apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED
		r.Message = fmt.Sprintf("a %s account that could serve prices is disabled by its owner", s.Provider)
		return r // nothing upstream to detail
	case entity.SkipNotUnattended:
		r.Kind = apiv1.HealthReasonKind_HEALTH_REASON_KIND_NOT_UNATTENDED
		r.Message = fmt.Sprintf("scheduled price updates do not use this %s account unless an administrator chooses it", s.Provider)
		return r // nothing upstream to detail
	default:
		r.Kind = apiv1.HealthReasonKind_HEALTH_REASON_KIND_CANNOT_BUILD
		r.Message = fmt.Sprintf("a %s price client cannot be built from this account's settings", s.Provider)
	}
	if admin {
		r.Detail = &s.Reason
	}
	return r
}

func pausedReason(s entity.PriceSourceState) *apiv1.HealthReason {
	r := &apiv1.HealthReason{
		Kind:    apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_PAUSED,
		Message: fmt.Sprintf("%s is not asked by unattended work: %s", s.Provider, s.Reason),
	}
	if s.Held {
		r.Message = fmt.Sprintf("requests to %s are held back: %s", s.Provider, s.Reason)
	}
	if !s.Until.IsZero() {
		r.Until = timestamppb.New(s.Until)
	}
	return r
}

// troubleReason says a provider's recent requests keep failing. The sweep still
// asks it, so what depends on it is late rather than stopped.
func troubleReason(provider string, t entity.ProviderTrouble, admin bool) *apiv1.HealthReason {
	r := &apiv1.HealthReason{
		Kind:     apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_FAILING,
		Message:  fmt.Sprintf("%d of the last %d requests to %s failed; what it supplies may be out of date", t.Failed, t.Total, provider),
		Failures: intToU32(t.Failed),
		Since:    timestamppb.New(t.Since),
	}
	if t.Hint != "" {
		r.Message += "; " + t.Hint
	}
	if admin && t.LastError != "" {
		r.Detail = &t.LastError
	}
	return r
}

// brokerTrouble asks a broker account's own client how its requests have been
// going. A client that cannot be built says nothing here: the sync reports it.
func (h *Handler) brokerTrouble(a *entity.Account, admin bool) *apiv1.HealthReason {
	if h.brokerSource == nil {
		return nil
	}
	syncer, err := h.brokerSource.BrokerSyncerForAccount(a)
	if err != nil {
		return nil
	}
	tr, ok := syncer.(entity.TroubleReporter)
	if !ok {
		return nil
	}
	trouble, failing := tr.Trouble()
	if !failing {
		return nil
	}
	return troubleReason(a.Data[providerDataKey], trouble, admin)
}

func chainReason(f *entity.ChainFailure, admin bool) *apiv1.HealthReason {
	chain := f.Chain
	r := &apiv1.HealthReason{
		Kind:     apiv1.HealthReasonKind_HEALTH_REASON_KIND_CHAIN_FAILING,
		Message:  fmt.Sprintf("%s has failed %d sync(s) in a row; its balances are not refreshed", f.Chain, f.Failures),
		Chain:    &chain,
		Failures: intToU32(f.Failures),
		Since:    timestamppb.New(f.FailingSince),
	}
	if admin && f.LastError != "" {
		detail := f.LastError
		r.Detail = &detail
	}
	return r
}

// ledgerReason says an account's history at a source was not read on the
// latest sync. The balances are unaffected; the ledger may lack what happened
// since the last full read.
func ledgerReason(c *entity.LedgerCursor, admin bool) *apiv1.HealthReason {
	source := strings.TrimPrefix(c.Source, "sync:")
	r := &apiv1.HealthReason{
		Kind:    apiv1.HealthReasonKind_HEALTH_REASON_KIND_LEDGER_FAILING,
		Message: fmt.Sprintf("its history from %s was not read on the latest sync; the ledger may lack what was paid since", source),
	}
	if !c.AdvancedAt.IsZero() {
		r.Since = timestamppb.New(c.AdvancedAt)
	}
	if admin {
		detail := c.LastError
		r.Detail = &detail
	}
	return r
}

// unconfirmedReason names the positions the latest snapshot of an account did
// not speak for and did not remove: a sync withholds removal for what it could
// not read, and a row it withholds keeps its last amount with nothing but its
// age to show for it. An account that silently never sheds a sold position is
// the defect this makes visible. A position out of the sums, by excluded, is
// not one of them.
//
// The latest sync is the newest row stamp or attempted, the sweep's last sync
// that wrote nothing, whichever is later.
//
// shortcut: a sync run by hand that wrote nothing records no attempt, so it
// stays hidden until the sweep meets the same answer; record it when that gap
// shows (personal-asem).
func unconfirmedReason(rows []*entity.Holding, excluded func(*entity.Holding) bool, attempted time.Time) *apiv1.HealthReason {
	var latest time.Time
	for _, r := range rows {
		if r.SyncedAt != nil && r.SyncedAt.After(latest) {
			latest = *r.SyncedAt
		}
	}
	if latest.IsZero() {
		return nil // never synced: nothing to compare against
	}
	if attempted.After(latest) {
		latest = attempted
	}
	var (
		count  int
		oldest time.Time
	)
	for _, r := range rows {
		if !r.Swept() || r.Amount.IsZero() || excluded(r) {
			continue
		}
		confirmed := r.UpdatedAt
		if r.SyncedAt != nil {
			confirmed = *r.SyncedAt
		}
		if !confirmed.Before(latest) {
			continue
		}
		count++
		if oldest.IsZero() || confirmed.Before(oldest) {
			oldest = confirmed
		}
	}
	if count == 0 {
		return nil
	}
	return &apiv1.HealthReason{
		Kind:     apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNCONFIRMED_POSITIONS,
		Message:  fmt.Sprintf("%d position(s) were not confirmed by the latest sync and keep their last amount", count),
		Failures: intToU32(count),
		Since:    timestamppb.New(oldest),
	}
}

func deferralReason(d *entity.SyncDeferral, now time.Time) *apiv1.HealthReason {
	r := &apiv1.HealthReason{
		Kind:     apiv1.HealthReasonKind_HEALTH_REASON_KIND_SWEEP_DEFERRED,
		Failures: intToU32(d.Misses),
		Until:    timestamppb.New(d.NextAttemptAt),
	}
	if d.NextAttemptAt.After(now) {
		r.Message = fmt.Sprintf("the balance sweep holds this account back after %d sync(s) that left it no fresher", d.Misses)
	} else {
		r.Message = fmt.Sprintf("%d sync(s) left this account no fresher; the sweep may try it again", d.Misses)
	}
	return r
}

// sourceHealth reports every source the registry reached, and every provider
// it only passed over. Named by slug alone: the account behind a shared source
// is not the caller's to know.
//
// A source is one entry however many keys serve it; speakingKey says which of
// them it is judged by.
func sourceHealth(report *entity.PriceSourceReport, admin bool) []*apiv1.SourceHealth {
	var out []*apiv1.SourceHealth
	keys := make(map[string][]entity.PriceSourceState, len(report.Sources))
	var order []string
	for _, s := range report.Sources {
		if _, seen := keys[s.Provider]; !seen {
			order = append(order, s.Provider)
		}
		keys[s.Provider] = append(keys[s.Provider], s)
	}
	for _, provider := range order {
		sh := &apiv1.SourceHealth{Provider: provider, State: apiv1.HealthState_HEALTH_STATE_OK}
		if r := keyReason(speakingKey(keys[provider]), admin); r != nil {
			sh.State, sh.Reasons = stateOf(r), []*apiv1.HealthReason{r}
		}
		out = append(out, sh)
	}

	// A price provider every account of which failed to build, or was
	// disabled, is a source the caller's prices lack entirely. A slug with no
	// price adapter is not a price source at all. Disabled and broken together
	// read as broken: the owner's choice must not hide an account that would
	// fail if enabled.
	unreached := map[string]*apiv1.SourceHealth{}
	for _, s := range report.Skipped {
		if _, reached := keys[s.Provider]; s.Provider == "" || reached {
			continue
		}
		if s.Kind != entity.SkipCannotBuild && s.Kind != entity.SkipDisabled {
			continue
		}
		sh, ok := unreached[s.Provider]
		if !ok {
			sh = &apiv1.SourceHealth{Provider: s.Provider, State: apiv1.HealthState_HEALTH_STATE_DISABLED}
			unreached[s.Provider] = sh
			out = append(out, sh)
		}
		r := skipReason(entity.SkippedAccount{Provider: s.Provider, Kind: s.Kind, Reason: s.Reason}, admin)
		sh.State = worse(sh.State, stateOf(r))
		// The disabled phrase is about the provider, not the account: once.
		if r.Kind == apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED &&
			slices.ContainsFunc(sh.Reasons, func(have *apiv1.HealthReason) bool { return have.Kind == r.Kind }) {
			continue
		}
		sh.Reasons = append(sh.Reasons, r)
	}
	return out
}

// speakingKey is the key a source is judged by: the first usable one that was
// asked lately. Keys are tried in order and a failing one does not hand over, so a
// healthy spare behind it changes nothing; but one nobody asks, a user's own key
// before the shared one scheduled prices go by, knows nothing of the source. With
// every key unusable it is the one back soonest.
func speakingKey(keys []entity.PriceSourceState) entity.PriceSourceState {
	var unasked, soonest *entity.PriceSourceState
	for i := range keys {
		s := &keys[i]
		switch {
		case s.Unusable:
			// A key with no deadline says nothing about when the source is back.
			if soonest == nil || (!s.Until.IsZero() && (soonest.Until.IsZero() || s.Until.Before(soonest.Until))) {
				soonest = s
			}
		case !s.Unasked:
			return *s
		case unasked == nil:
			unasked = s
		}
	}
	if unasked != nil {
		return *unasked
	}
	return *soonest
}

// keyReason is what is wrong with a key, nil when it is known to work.
func keyReason(s entity.PriceSourceState, admin bool) *apiv1.HealthReason {
	switch {
	case s.Unusable, s.Held:
		return pausedReason(s)
	case s.Trouble != nil:
		return troubleReason(s.Provider, *s.Trouble, admin)
	case s.Unasked:
		return &apiv1.HealthReason{
			Kind:    apiv1.HealthReasonKind_HEALTH_REASON_KIND_NOT_ASKED,
			Message: fmt.Sprintf("nothing has been asked of %s in the last day or since this instance started", s.Provider),
		}
	case s.Unanswered:
		return &apiv1.HealthReason{
			Kind:    apiv1.HealthReasonKind_HEALTH_REASON_KIND_NO_RECENT_ANSWER,
			Message: fmt.Sprintf("%s was asked and has answered nothing in the last day or since this instance started, so whether it works is not known", s.Provider),
		}
	}
	return nil
}

// sourcesState is the worst state among sources. One nobody asks is left out: an
// instance with no Russian assets never asks the Moscow exchange, and that says
// nothing about the sources it uses. When nobody asked any, nothing is known.
func sourcesState(sources []*apiv1.SourceHealth) apiv1.HealthState {
	state, heard := apiv1.HealthState_HEALTH_STATE_OK, len(sources) == 0
	for _, s := range sources {
		if slices.ContainsFunc(s.Reasons, func(r *apiv1.HealthReason) bool {
			return r.Kind == apiv1.HealthReasonKind_HEALTH_REASON_KIND_NOT_ASKED
		}) {
			continue
		}
		heard = true
		// The one place DISABLED does not rank below OK: a source whose every
		// account was disabled is nobody's fault, but what only it priced goes
		// unpriced all the same.
		if s.State == apiv1.HealthState_HEALTH_STATE_DISABLED {
			state = worse(state, apiv1.HealthState_HEALTH_STATE_DEGRADED)
			continue
		}
		state = worse(state, s.State)
	}
	if !heard {
		return apiv1.HealthState_HEALTH_STATE_UNKNOWN
	}
	return state
}

// stateOf is the state one reason puts its owner in.
func stateOf(r *apiv1.HealthReason) apiv1.HealthState {
	switch r.Kind {
	case apiv1.HealthReasonKind_HEALTH_REASON_KIND_CHAIN_FAILING,
		apiv1.HealthReasonKind_HEALTH_REASON_KIND_SWEEP_DEFERRED,
		apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNCONFIRMED_POSITIONS,
		apiv1.HealthReasonKind_HEALTH_REASON_KIND_DOUBLED_POSITIONS,
		apiv1.HealthReasonKind_HEALTH_REASON_KIND_LEDGER_FAILING,
		apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_FAILING:
		return apiv1.HealthState_HEALTH_STATE_DEGRADED
	case apiv1.HealthReasonKind_HEALTH_REASON_KIND_NOT_UNATTENDED:
		// Whose keys scheduled prices spend is a choice, not a fault of the
		// accounts left out: balances and the owner's own requests use them.
		return apiv1.HealthState_HEALTH_STATE_OK
	case apiv1.HealthReasonKind_HEALTH_REASON_KIND_NO_RECENT_ANSWER,
		apiv1.HealthReasonKind_HEALTH_REASON_KIND_NOT_ASKED:
		return apiv1.HealthState_HEALTH_STATE_UNKNOWN
	case apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED:
		return apiv1.HealthState_HEALTH_STATE_DISABLED
	default:
		return apiv1.HealthState_HEALTH_STATE_UNUSABLE
	}
}

func worstState(reasons []*apiv1.HealthReason) apiv1.HealthState {
	state := apiv1.HealthState_HEALTH_STATE_OK
	for _, r := range reasons {
		state = worse(state, stateOf(r))
	}
	return state
}

// severity orders states for worse. UNKNOWN outranks OK because "cannot tell"
// must not read as fine, and a known fault outranks UNKNOWN: a source that has not
// answered yet must not hide one that fails. DISABLED ranks below OK: what its owner
// turned off is not a fault, and must not colour the state it is combined into.
var severity = map[apiv1.HealthState]int{
	apiv1.HealthState_HEALTH_STATE_DISABLED: 0,
	apiv1.HealthState_HEALTH_STATE_OK:       1,
	apiv1.HealthState_HEALTH_STATE_UNKNOWN:  2,
	apiv1.HealthState_HEALTH_STATE_DEGRADED: 3,
	apiv1.HealthState_HEALTH_STATE_UNUSABLE: 4,
}

func worse(a, b apiv1.HealthState) apiv1.HealthState {
	if severity[b] > severity[a] {
		return b
	}
	return a
}
