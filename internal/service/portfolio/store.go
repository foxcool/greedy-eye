package portfolio

import (
	"context"
	"encoding/json"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
)

// HoldingWriter is the subset of holdings writes a sync or a batch import
// performs. It exists so the whole set can be handed to one transaction: a sync
// rewrites a snapshot, and half a snapshot is not a smaller truth, it is a
// wrong one.
type HoldingWriter interface {
	// LockAccountPortfolio returns the account's portfolio and holds it until
	// the transaction ends. A new holding stamped with an account's portfolio
	// takes the value from here, never from a read made before the
	// transaction: that one can be a move out of date, and the holding would
	// stay behind in the portfolio the account left.
	//
	// The read is FOR NO KEY UPDATE, the lock a move takes (the KEY SHARE of an
	// insert's foreign-key check does not conflict with it). So either this
	// write commits first and the move's holdings UPDATE, a new statement under
	// READ COMMITTED, carries its rows; or it waits for the move and reads the
	// portfolio the move wrote. Two such writes wait for each other as well,
	// which a shared lock would not make them do: what AccountHoldings reads
	// after it stays true until the transaction ends. Call it first in the
	// transaction, before any holding is locked, so none of them can deadlock.
	LockAccountPortfolio(ctx context.Context, accountID string) (string, error)
	// AccountType returns the account's type as the transaction sees it. After
	// LockAccountPortfolio it cannot change until the transaction ends.
	AccountType(ctx context.Context, accountID string) (entity.AccountType, error)
	// AccountHoldings returns every holding of the account as the transaction
	// sees them. After LockAccountPortfolio no sync or import can add to them.
	AccountHoldings(ctx context.Context, accountID string) ([]*entity.Holding, error)
	CreateHolding(ctx context.Context, h *entity.Holding) (*entity.Holding, error)
	UpdateHolding(ctx context.Context, h *entity.Holding, fields []string) (*entity.Holding, error)
	DeleteHolding(ctx context.Context, id string) error
}

// Store defines the data access contract for PortfolioService.
type Store interface {
	AccessStore

	// Portfolios
	CreatePortfolio(ctx context.Context, p *entity.Portfolio) (*entity.Portfolio, error)
	GetPortfolio(ctx context.Context, id string) (*entity.Portfolio, error)
	UpdatePortfolio(ctx context.Context, p *entity.Portfolio, fields []string) (*entity.Portfolio, error)
	DeletePortfolio(ctx context.Context, id string) error
	ListPortfolios(ctx context.Context, opts ListPortfoliosOpts) ([]*entity.Portfolio, string, error)
	// SetPortfolioBudget writes the budget, nil to remove it, and returns when.
	SetPortfolioBudget(ctx context.Context, id string, budget *entity.Budget) (time.Time, error)
	// UncountedPortfolios is the ids of the user's own portfolios that count nowhere
	// for them (marks.Marks.Own), none when their marks cannot be read.
	UncountedPortfolios(ctx context.Context, userID string) ([]string, error)

	// Accounts
	CreateAccount(ctx context.Context, a *entity.Account) (*entity.Account, error)
	GetAccount(ctx context.Context, id string) (*entity.Account, error)
	UpdateAccount(ctx context.Context, a *entity.Account, fields []string) (*entity.Account, error)
	DeleteAccount(ctx context.Context, id string) error
	// DeleteAccountWithHoldings removes the account and its holdings
	// atomically. Ledger history is never removed this way.
	DeleteAccountWithHoldings(ctx context.Context, id string) error
	// ListAccounts and every other account list leave out a row that cannot be
	// read; ListUnreadableAccounts is where the owner finds it.
	ListAccounts(ctx context.Context, opts ListAccountsOpts) ([]*entity.Account, string, error)
	// ListUnreadableAccounts returns the user's accounts whose stored data or
	// capabilities cannot be read by this instance.
	ListUnreadableAccounts(ctx context.Context, userID string) ([]*entity.UnreadableAccount, error)
	// UnattendedOperator returns the user whose own accounts serve work with no
	// user in context, and when they were chosen. Empty when nobody is; the
	// time is zero when no choice was ever made.
	UnattendedOperator(ctx context.Context) (string, time.Time, error)
	// SetUnattendedOperator records that choice; an empty userID chooses nobody.
	SetUnattendedOperator(ctx context.Context, userID string) (time.Time, error)
	// ListStaleSyncTargets returns syncable accounts whose balances were last
	// confirmed before `olderThan`, stalest first, capped at `limit`. Freshness
	// comes from the account's own holdings, so it cannot claim a sync that
	// never landed; an account with no holdings sorts first.
	//
	// Which types are eligible is the store's rule, documented there: not every
	// account SyncAccount accepts is one the sweep may take.
	ListStaleSyncTargets(ctx context.Context, olderThan, now time.Time, limit int) ([]*entity.Account, error)

	// RecordSyncMiss stands an account down until nextAttemptAt after a sync
	// that left it no fresher. Without it the stalest-first ordering hands the
	// same unanswering account every slot, because a sync that writes nothing
	// leaves the account exactly as stale as it found it.
	RecordSyncMiss(ctx context.Context, accountID string, attemptedAt time.Time, base, cap time.Duration) (int, time.Time, error)

	// RecordChainFailures writes one sync's verdict on the chains of a wallet
	// account: every chain in failed extends its run of failures (or starts
	// one), and every chain in answered that did not fail has its run ended.
	// A chain in neither was not asked this time and keeps its run. It returns
	// the runs extended by this write.
	RecordChainFailures(ctx context.Context, accountID string, failed map[string]string, answered []string, at time.Time) ([]*entity.ChainFailure, error)

	// ListChainFailures returns the chains of an account currently on a run of
	// whole-chain failures, oldest run first.
	ListChainFailures(ctx context.Context, accountID string) ([]*entity.ChainFailure, error)

	// RecordSyncAnswer notes that the account's source answered, even with
	// nothing, and forgives what the account owes, from a swept sync or a
	// hand-triggered one alike.
	RecordSyncAnswer(ctx context.Context, accountID string, at time.Time) error

	// CountDueSyncTargets counts what the sweep WOULD take if it had no budget,
	// so a run can report how many are waiting behind the ones it picked. An empty
	// userID counts every owner's accounts.
	CountDueSyncTargets(ctx context.Context, userID string, olderThan, now time.Time) (int, error)

	// ListSyncDeferrals returns the owner's accounts currently standing down.
	// An empty accountID means all of them.
	ListSyncDeferrals(ctx context.Context, userID, accountID string) ([]*entity.SyncDeferral, error)

	// ListSweepDeferrals returns the accounts standing down at `now` across
	// every owner, soonest first, capped at `limit`, together with the exact
	// total the cap hid. The sweep is a system caller and its run line has to
	// account for a queue it is holding back regardless of whose account it is.
	ListSweepDeferrals(ctx context.Context, now time.Time, limit int) ([]*entity.SyncDeferral, int, error)

	// ClearSyncDeferrals withdraws the deferral of the named accounts and
	// reports how many owed anything.
	ClearSyncDeferrals(ctx context.Context, userID string, accountIDs []string) (int, error)

	// ClaimAccountSync takes the account's sync lease for ttl and returns its
	// token, or "" when a live claim is held by someone else.
	ClaimAccountSync(ctx context.Context, accountID string, ttl time.Duration) (string, error)
	// ReleaseAccountSync ends the claim if token still holds it.
	ReleaseAccountSync(ctx context.Context, accountID, token string) error

	// Holdings
	CreateHolding(ctx context.Context, h *entity.Holding) (*entity.Holding, error)
	GetHolding(ctx context.Context, id string) (*entity.Holding, error)
	UpdateHolding(ctx context.Context, h *entity.Holding, fields []string) (*entity.Holding, error)
	DeleteHolding(ctx context.Context, id string) error
	ListHoldings(ctx context.Context, opts ListHoldingsOpts) ([]*entity.Holding, string, error)
	// InHoldingsTx runs fn against a transactional holdings writer: every write
	// inside lands together or none does. Returning an error from fn rolls the
	// whole set back.
	InHoldingsTx(ctx context.Context, fn func(HoldingWriter) error) error

	// Ledger
	// CreateLedgerEvent writes the event, its legs and its SkippedOutflows
	// together or not at all; the last replace what is recorded for its ref.
	// An external_ref the account already has from the same source is
	// store.ErrAlreadyExists.
	CreateLedgerEvent(ctx context.Context, e *entity.LedgerEvent) (*entity.LedgerEvent, error)
	// SaveSkippedOutflows records the movements out of the account of a
	// transaction no event was written for, replacing what is recorded for it.
	// It writes nothing when the ledger has that event, which is
	// store.ErrAlreadyExists: CreateLedgerEvent wrote what the event lacks.
	SaveSkippedOutflows(ctx context.Context, accountID, source, externalRef string, skipped []entity.SkippedOutflow) error
	// AddSkippedOutflows records movements a recorded event turned out to lack,
	// beside those recorded for it already. One recorded before is left as it is.
	AddSkippedOutflows(ctx context.Context, accountID, source, externalRef string, skipped []entity.SkippedOutflow) error
	// LedgerEventRaw returns what the account's event from this source with this
	// ref keeps in raw, or store.ErrNotFound.
	LedgerEventRaw(ctx context.Context, accountID, source, externalRef string) (json.RawMessage, error)
	// LedgerEventLegs returns the legs of the account's event from this source with
	// this ref, or store.ErrNotFound.
	LedgerEventLegs(ctx context.Context, accountID, source, externalRef string) ([]entity.LedgerLeg, error)
	// CountSkippedOutflows counts them per month (first instant, UTC). Those
	// with no known date are under the zero time, whatever the period.
	CountSkippedOutflows(ctx context.Context, opts SkippedOutflowOpts) (map[time.Time]int, error)
	// ListLedgerEvents pages events with all their legs, oldest executed_at first.
	ListLedgerEvents(ctx context.Context, opts ListLedgerOpts) ([]*entity.LedgerEvent, string, error)
	// SetLedgerEventPayer names the asset that paid an event which names none
	// yet; false when the event already names one (or is gone).
	SetLedgerEventPayer(ctx context.Context, eventID, payerAssetID string) (bool, error)
	// SetLedgerEventCounterparty names the other side of a transfer which names
	// none yet; false when the event already names one (or is gone).
	SetLedgerEventCounterparty(ctx context.Context, eventID, counterparty string) (bool, error)
	// SetLedgerEventExpense writes an outflow's expense classification; false
	// when the event already carried exactly this, so a recommitted plan
	// changes nothing. An own transfer classified as one again keeps its
	// arrival, and stops waiting for one that is gone. With keepArrival an event
	// whose arrival is confirmed is left as it is: store.ErrArrivalConfirmed.
	SetLedgerEventExpense(ctx context.Context, eventID string, kind entity.ExpenseKind, categoryID string, keepArrival bool) (bool, error)
	// ConfirmLedgerArrival classifies an outflow, unclassified or an own transfer
	// already, as an own transfer answered by the arrival, an event of the same
	// owner. An arrival confirmed for another outflow is store.ErrAlreadyExists;
	// false when nothing was written. SetLedgerEventExpense frees the arrival
	// when it changes the classification.
	ConfirmLedgerArrival(ctx context.Context, outflowID, arrivalID string) (bool, error)
	// LedgerEventExpense returns the expense classification of the account's
	// event from this source with this ref: its kind and category, and whether
	// such an event exists. It is what a repeated manual import reports on a
	// skipped row.
	LedgerEventExpense(ctx context.Context, accountID, source, externalRef string) (entity.ExpenseKind, string, bool, error)

	// Expense categories
	// CreateExpenseCategory writes a top-level category or a subcategory of one.
	CreateExpenseCategory(ctx context.Context, c *entity.ExpenseCategory) (*entity.ExpenseCategory, error)
	// GetExpenseCategory reads one category by id.
	GetExpenseCategory(ctx context.Context, id string) (*entity.ExpenseCategory, error)
	// ListExpenseCategories returns the system categories and the user's own.
	ListExpenseCategories(ctx context.Context, userID string) ([]*entity.ExpenseCategory, error)

	// Planned expenses
	// Every method is scoped by the owner: another user's plan is
	// store.ErrNotFound, as a missing one is.
	CreatePlannedExpense(ctx context.Context, p *entity.PlannedExpense) (*entity.PlannedExpense, error)
	GetPlannedExpense(ctx context.Context, userID, id string) (*entity.PlannedExpense, error)
	// UpdatePlannedExpense writes the named fields of the plan p.ID of p.UserID.
	UpdatePlannedExpense(ctx context.Context, p *entity.PlannedExpense, fields []string) (*entity.PlannedExpense, error)
	DeletePlannedExpense(ctx context.Context, userID, id string) error
	// ListPlannedExpenses returns every plan of the user, by date.
	ListPlannedExpenses(ctx context.Context, userID string) ([]*entity.PlannedExpense, error)

	// ListLedgerCursors returns how far each chain's transfer history of the
	// account has been read.
	ListLedgerCursors(ctx context.Context, accountID string) ([]*entity.LedgerCursor, error)
	// SaveLedgerCursor writes one (account, chain) cursor, replacing it.
	SaveLedgerCursor(ctx context.Context, c *entity.LedgerCursor) error

	// UnsolicitedAssets maps each asset with a non-zero position to whether
	// every such position came from sync and no ledger leg outside a sync
	// names it. An
	// asset nobody holds is absent.
	UnsolicitedAssets(ctx context.Context, assetIDs []string) (map[string]bool, error)
}

// ListPortfoliosOpts contains options for listing portfolios.
type ListPortfoliosOpts struct {
	UserID string
	// SharedWith selects the portfolios of other people this user has access to,
	// with the level of it.
	SharedWith string
	PageSize   int
	PageToken  string
}

// ListAccountsOpts contains options for listing accounts.
type ListAccountsOpts struct {
	UserID      string
	PortfolioID string
	Type        entity.AccountType
	PageSize    int
	PageToken   string
}

// ListHoldingsOpts contains options for listing holdings.
type ListHoldingsOpts struct {
	// UserID scopes results to holdings whose owning portfolio (own or
	// inherited from the account) belongs to this user. Holdings outside
	// any portfolio are scoped by account owner instead.
	UserID string
	// In keeps the positions in these portfolios, own or inherited from the
	// account, and those in none of an account of the user named.
	In          *AccountSet
	PortfolioID string
	AccountID   string
	AssetID     string
	PageSize    int
	PageToken   string
	// HideExcluded filters out holdings where excluded=true when set to true.
	HideExcluded bool
	// OmitExcludedFromTotals drops holdings whose owning portfolio (own or
	// inherited from the account) is flagged excluded_from_totals. Holdings
	// outside any portfolio are kept.
	OmitExcludedFromTotals bool
	// OmitUncounted drops the holdings of the portfolios of UserID that count
	// nowhere for them (marks.Marks.Own), and drops nothing when their marks cannot
	// be read. Holdings outside any portfolio are kept.
	OmitUncounted bool
	// CanonicalAssetID keeps the holdings of this canonical asset and of every
	// row linked to it (assets.underlying_asset_id): the whole group. Distinct
	// from AssetID, which keeps one exact row.
	CanonicalAssetID string
}

// SkippedOutflowOpts is whose skipped outflows are counted and over what. The
// fields mean what they do in ListLedgerOpts.
type SkippedOutflowOpts struct {
	In                    AccountSet
	ExcludeCounterparties []string
	ExecutedFrom          time.Time
	ExecutedTo            time.Time
}

// ListLedgerOpts contains options for listing ledger events.
type ListLedgerOpts struct {
	// UserID scopes results to events of accounts owned by this user.
	UserID string
	// SharedWith scopes them to accounts in portfolios of other people this user
	// has access to, at any level.
	SharedWith string
	AccountID  string
	// PortfolioID keeps events of the accounts in this portfolio.
	PortfolioID string
	// Kind keeps events of one kind; empty keeps every kind.
	Kind entity.LedgerEventKind
	// AssetID keeps events with at least one leg in the asset.
	AssetID string
	// PayerAssetID keeps events this asset paid.
	PayerAssetID string
	// PayerMissing keeps events that could name a payer and name none.
	PayerMissing bool
	// CounterpartyMissing keeps one-way transfers that name no counterparty.
	CounterpartyMissing bool
	// Payee keeps events whose payee has this text in it, in any letter case.
	Payee string
	// IDs keeps only the events with these ids.
	IDs []string
	// Outflows keeps candidate outflows, classified or not (see
	// entity.LedgerEvent.IsOutflowCandidate).
	Outflows bool
	// In keeps events of the accounts in this set.
	In *AccountSet
	// UnclassifiedOutflows keeps candidate outflows with no classification:
	// an event with an in leg is a swap or a protocol deposit and is not one,
	// and an income event never is. Its counterparty is loaded for the caller
	// to decide whether it is a transfer to another account of the owner.
	UnclassifiedOutflows bool
	// ExcludeCounterparties drops events whose counterparty is one of these
	// addresses (lower case): a transfer to another account of the owner, which
	// the caller computes from the encrypted accounts.data. Applied in SQL, so
	// an own-transfer does not spend one of the page's rows.
	ExcludeCounterparties []string
	// ExcludeUnclassifiedTo drops those of them nobody classified: transfers to
	// accounts of other people (addresses.others).
	ExcludeUnclassifiedTo []string
	// ExecutedFrom (inclusive) and ExecutedTo (exclusive) bound executed_at; zero is open.
	ExecutedFrom time.Time
	ExecutedTo   time.Time
	PageSize     int
	PageToken    string
}
