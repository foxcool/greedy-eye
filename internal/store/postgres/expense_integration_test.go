//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// expenseFixture is a user with a hot wallet, a cold wallet, a manual account,
// the system expense categories and one asset, served by real handlers over the
// real store.
type expenseFixture struct {
	ctx     context.Context
	store   *PortfolioStore
	handler *portfolio.Handler
	user    *entity.User
	hot     *entity.Account
	cold    *entity.Account
	manual  *entity.Account
	usdt    *entity.Asset
	food    string
	othercc string // a second system top-level category
}

func newExpenseFixture(t *testing.T) *expenseFixture {
	t.Helper()
	pool := getTestPool(t)
	ctx := context.Background()
	s, assets := NewPortfolioStore(pool), NewMarketDataStore(pool)
	user := createTestUser(t, NewUserStore(pool))
	md := marketdata.NewHandler(assets, slog.New(slog.DiscardHandler))
	f := &expenseFixture{
		ctx:     ctx,
		store:   s,
		handler: portfolio.NewHandler(s, slog.New(slog.DiscardHandler)).WithMarketDataClient(md),
		user:    user,
		usdt:    createTestAsset(t, assets, "Expense USDT"),
	}
	newWallet := func(name, address string) *entity.Account {
		a, err := s.CreateAccount(ctx, &entity.Account{
			UserID: user.ID, Name: name, Type: entity.AccountTypeWallet,
			Data:         map[string]string{"address": address, "chain": "bsc"},
			Capabilities: []entity.AccountCapability{entity.CapabilityPortfolioSync},
		})
		require.NoError(t, err)
		return a
	}
	f.hot, f.cold = newWallet("hot", "0xhot"), newWallet("cold", "0xcold")
	manual, err := s.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: "ledger", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	f.manual = manual

	categories, err := s.ListExpenseCategories(ctx, user.ID)
	require.NoError(t, err)
	for _, c := range categories {
		switch c.Name {
		case "Food":
			f.food = c.ID
		case "Transport":
			f.othercc = c.ID
		}
	}
	require.NotEmpty(t, f.food, "the migration seeds the system top level")
	require.NotEmpty(t, f.othercc, "the migration seeds the system top level")
	return f
}

func (f *expenseFixture) owner() context.Context { return middleware.ContextWithUser(f.ctx, f.user) }

func (f *expenseFixture) countRows(t *testing.T, table string) int {
	t.Helper()
	var n int
	require.NoError(t, testDB.Pool.QueryRow(f.ctx, "SELECT count(*) FROM "+table).Scan(&n))
	return n
}

// outflow writes a candidate outflow on the given wallet to the counterparty.
func (f *expenseFixture) outflow(t *testing.T, accountID, counterparty string, at time.Time) *entity.LedgerEvent {
	t.Helper()
	e := &entity.LedgerEvent{
		AccountID:    accountID,
		Kind:         entity.LedgerKindWithdrawal,
		ExecutedAt:   at.UTC().Truncate(time.Microsecond),
		ExternalRef:  counterparty + ":" + at.UTC().Format(time.RFC3339Nano),
		Source:       entity.LedgerSyncSource("alchemy"),
		Counterparty: counterparty,
		Legs: []entity.LedgerLeg{{
			AssetID: f.usdt.ID, Direction: entity.LedgerOut, Role: entity.LedgerRolePrincipal,
			Amount: decimal.NewFromInt(500), Decimals: 6, Chain: "bsc",
		}},
	}
	created, err := f.store.CreateLedgerEvent(f.ctx, e)
	require.NoError(t, err)
	return created
}

// incomeEvent writes an income event with only an out leg (a tax withheld): a
// candidate by its legs, which the SQL rule must still leave out.
func (f *expenseFixture) incomeEvent(t *testing.T, at time.Time) *entity.LedgerEvent {
	t.Helper()
	e := &entity.LedgerEvent{
		AccountID: f.hot.ID, Kind: entity.LedgerKindIncome, IncomeKind: entity.IncomeTax,
		ExecutedAt: at.UTC().Truncate(time.Microsecond), Source: entity.LedgerSyncSource("alchemy"),
		Legs: []entity.LedgerLeg{{
			AssetID: f.usdt.ID, Direction: entity.LedgerOut, Role: entity.LedgerRoleIncome,
			Amount: decimal.NewFromInt(10), Decimals: 6, Chain: "bsc",
		}},
	}
	created, err := f.store.CreateLedgerEvent(f.ctx, e)
	require.NoError(t, err)
	return created
}

func (f *expenseFixture) unclassified(t *testing.T, accountID string, pageSize int32) []*apiv1.Outflow {
	t.Helper()
	size := pageSize
	resp, err := f.handler.ListUnclassifiedOutflows(f.owner(), connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{AccountId: &accountID, PageSize: &size}))
	require.NoError(t, err)
	return resp.Msg.Outflows
}

// classify sends a plan (dryRun true) or a commit (false); nil leaves the field
// out entirely, which exercises the default.
func (f *expenseFixture) classify(t *testing.T, dryRun *bool, items ...*apiv1.OutflowClassification) *apiv1.ClassifyOutflowsResponse {
	t.Helper()
	resp, err := f.handler.ClassifyOutflows(f.owner(), connect.NewRequest(&apiv1.ClassifyOutflowsRequest{Classifications: items, DryRun: dryRun}))
	require.NoError(t, err)
	return resp.Msg
}

func boolp(v bool) *bool { return &v }

func spendItem(eventID, categoryID string) *apiv1.OutflowClassification {
	return &apiv1.OutflowClassification{
		EventId:    eventID,
		Kind:       apiv1.ExpenseKind_EXPENSE_KIND_SPEND,
		CategoryId: &categoryID,
	}
}

func (f *expenseFixture) eventExpense(t *testing.T, eventID string) *entity.LedgerEvent {
	t.Helper()
	events, _, err := f.store.ListLedgerEvents(f.ctx, portfolio.ListLedgerOpts{AccountID: f.hot.ID, IDs: []string{eventID}})
	require.NoError(t, err)
	require.Len(t, events, 1)
	return events[0]
}

// An outflow to an address no account of the owner holds is listed as
// unclassified, with its counterparty.
func TestListUnclassifiedOutflows_UnknownAddress(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))

	out := f.unclassified(t, f.hot.ID, 0)
	require.Len(t, out, 1)
	assert.Equal(t, e.ID, out[0].Event.Id)
	require.NotNil(t, out[0].Counterparty)
	assert.Equal(t, "0xotc", out[0].GetCounterparty())
	assert.Equal(t, apiv1.LedgerEventKind_LEDGER_EVENT_KIND_WITHDRAWAL, out[0].Event.Kind)
}

// A swap has an in leg and is not a candidate: it never appears as spending.
func TestListUnclassifiedOutflows_ExcludesAnEventWithAnInLeg(t *testing.T) {
	f := newExpenseFixture(t)
	swap := &entity.LedgerEvent{
		AccountID: f.hot.ID, Kind: entity.LedgerKindTrade,
		ExecutedAt: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC), Source: entity.LedgerSyncSource("alchemy"),
		Legs: []entity.LedgerLeg{
			{AssetID: f.usdt.ID, Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal, Amount: decimal.NewFromInt(500), Decimals: 6, Chain: "bsc"},
			{AssetID: f.usdt.ID, Direction: entity.LedgerOut, Role: entity.LedgerRoleCounter, Amount: decimal.NewFromInt(400), Decimals: 6, Chain: "bsc"},
		},
	}
	_, err := f.store.CreateLedgerEvent(f.ctx, swap)
	require.NoError(t, err)
	assert.Empty(t, f.unclassified(t, f.hot.ID, 0))
}

// An income event with only an out leg is a candidate by its legs (a tax
// withheld), and the kind rule must still leave it out.
func TestListUnclassifiedOutflows_ExcludesIncome(t *testing.T) {
	f := newExpenseFixture(t)
	f.incomeEvent(t, time.Date(2026, 6, 2, 13, 0, 0, 0, time.UTC))
	assert.Empty(t, f.unclassified(t, f.hot.ID, 0), "an income event is not spending")
}

// Own transfers do not spend a row of the page: a page after them still holds
// the real outflow, without the client following an empty page.
func TestListUnclassifiedOutflows_OwnTransfersDoNotFillPage(t *testing.T) {
	f := newExpenseFixture(t)
	base := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	f.outflow(t, f.hot.ID, "0xcold", base)
	f.outflow(t, f.hot.ID, "0xcold", base.Add(time.Minute))
	real := f.outflow(t, f.hot.ID, "0xotc", base.Add(2*time.Minute))

	out := f.unclassified(t, f.hot.ID, 2)
	require.Len(t, out, 1, "the two own transfers do not occupy the page")
	assert.Equal(t, real.ID, out[0].Event.Id)
}

// Another user naming the owner's account gets what ListHoldings gives them for
// a foreign account: an empty page, not an error that confirms it exists.
func TestListUnclassifiedOutflows_ForeignAccount(t *testing.T) {
	f := newExpenseFixture(t)
	f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC))

	stranger := middleware.ContextWithUser(f.ctx, createTestUser(t, NewUserStore(testDB.Pool)))
	outflows, outflowsErr := f.handler.ListUnclassifiedOutflows(stranger, connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{AccountId: &f.hot.ID}))
	holdings, holdingsErr := f.handler.ListHoldings(stranger, connect.NewRequest(&apiv1.ListHoldingsRequest{AccountId: &f.hot.ID}))

	assert.Equal(t, connect.CodeOf(holdingsErr), connect.CodeOf(outflowsErr))
	require.NoError(t, outflowsErr)
	assert.Empty(t, holdings.Msg.Holdings)
	assert.Empty(t, outflows.Msg.Outflows)
}

// A transfer to an address of another account of the same owner is a transfer
// to self: it is not listed as unclassified and cannot be classified as
// spending, so it adds nothing to spending.
func TestClassifyOutflows_OwnTransferIsNotSpending(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xcold", time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC))

	assert.Empty(t, f.unclassified(t, f.hot.ID, 0), "a transfer to the owner's own address is not unclassified")

	plan := f.classify(t, boolp(true), spendItem(e.ID, f.food))
	require.Len(t, plan.Items, 1)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER, plan.Items[0].Kind)
	assert.Equal(t, int32(0), plan.SpendEvents, "a transfer to self is 0 spending")

	committed := f.classify(t, boolp(false), spendItem(e.ID, f.food))
	assert.Equal(t, int32(1), committed.Changed)
	assert.Equal(t, int32(0), committed.SpendEvents)

	ev := f.eventExpense(t, e.ID)
	assert.Equal(t, entity.ExpenseOwnTransfer, ev.ExpenseKind)
	assert.Empty(t, ev.CategoryID)
}

// Committing a classification plan and committing it again changes nothing:
// a second run reports every item unchanged.
func TestClassifyOutflows_RepeatedCommitChangesNothing(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC))

	plan := f.classify(t, boolp(true), spendItem(e.ID, f.food))
	require.Len(t, plan.Items, 1)
	assert.True(t, plan.DryRun)
	assert.Equal(t, int32(1), plan.Changed)
	assert.Equal(t, int32(1), plan.SpendEvents)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, plan.Items[0].Kind)

	first := f.classify(t, boolp(false), spendItem(e.ID, f.food))
	assert.Equal(t, int32(1), first.Changed)
	assert.Equal(t, int32(0), first.UnchangedCount)

	again := f.classify(t, boolp(false), spendItem(e.ID, f.food))
	assert.Equal(t, int32(0), again.Changed)
	assert.Equal(t, int32(1), again.UnchangedCount)
	require.Len(t, again.Items, 1)
	assert.True(t, again.Items[0].Unchanged)

	ev := f.eventExpense(t, e.ID)
	assert.Equal(t, entity.ExpenseSpend, ev.ExpenseKind)
	assert.Equal(t, f.food, ev.CategoryID)
}

// A classification request that leaves the kind out must be refused, not
// written: writing the empty kind would clear the stored classification.
func TestClassifyOutflows_UnspecifiedKindRefused(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC))
	f.classify(t, boolp(false), spendItem(e.ID, f.food)) // stored spend/Food

	withoutKind := &apiv1.OutflowClassification{EventId: e.ID}
	resp := f.classify(t, boolp(false), withoutKind)
	require.Len(t, resp.Items, 1)
	require.NotNil(t, resp.Items[0].Error)
	assert.Equal(t, int32(1), resp.Failed)
	assert.Equal(t, int32(0), resp.Changed)

	ev := f.eventExpense(t, e.ID)
	assert.Equal(t, entity.ExpenseSpend, ev.ExpenseKind, "the row is unchanged")
	assert.Equal(t, f.food, ev.CategoryID)
}

// Changing only the category of a classified event is a change that is written.
func TestClassifyOutflows_CategoryChangeIsWritten(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 6, 12, 0, 0, 0, time.UTC))
	f.classify(t, boolp(false), spendItem(e.ID, f.food))

	resp := f.classify(t, boolp(false), spendItem(e.ID, f.othercc))
	require.Len(t, resp.Items, 1)
	assert.Equal(t, int32(1), resp.Changed, "same kind, another category, is a change")
	assert.False(t, resp.Items[0].Unchanged)
	assert.Equal(t, f.othercc, f.eventExpense(t, e.ID).CategoryID)
}

// An event that is not an outflow candidate fails per item.
func TestClassifyOutflows_NonCandidateRefused(t *testing.T) {
	f := newExpenseFixture(t)
	swap := &entity.LedgerEvent{
		AccountID: f.hot.ID, Kind: entity.LedgerKindTrade,
		ExecutedAt: time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC), Source: entity.LedgerSyncSource("alchemy"),
		Legs: []entity.LedgerLeg{
			{AssetID: f.usdt.ID, Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal, Amount: decimal.NewFromInt(500), Decimals: 6, Chain: "bsc"},
			{AssetID: f.usdt.ID, Direction: entity.LedgerOut, Role: entity.LedgerRoleCounter, Amount: decimal.NewFromInt(400), Decimals: 6, Chain: "bsc"},
		},
	}
	created, err := f.store.CreateLedgerEvent(f.ctx, swap)
	require.NoError(t, err)

	resp := f.classify(t, boolp(true), spendItem(created.ID, f.food))
	require.Len(t, resp.Items, 1)
	require.NotNil(t, resp.Items[0].Error)
	assert.Equal(t, int32(1), resp.Failed)
	assert.Equal(t, int32(0), resp.Changed)
}

// A spend whose category does not exist or belongs to another user fails per
// item.
func TestClassifyOutflows_UnknownCategoryRefused(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC))

	missing := "0192f000-0000-7000-8000-00000000ffff"
	resp := f.classify(t, boolp(true), spendItem(e.ID, missing))
	require.Len(t, resp.Items, 1)
	require.NotNil(t, resp.Items[0].Error)
	assert.Equal(t, int32(1), resp.Failed)
}

// The same event in one request twice is refused per item, so the plan and the
// commit cannot count it twice.
func TestClassifyOutflows_DuplicateEventRefused(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC))

	resp := f.classify(t, boolp(true), spendItem(e.ID, f.food), spendItem(e.ID, f.food))
	require.Len(t, resp.Items, 2)
	require.Nil(t, resp.Items[0].Error)
	require.NotNil(t, resp.Items[1].Error, "the second occurrence is refused")
	assert.Equal(t, int32(1), resp.Changed)
	assert.Equal(t, int32(1), resp.Failed)
}

// One malformed event id is that item's failure, not the batch's.
func TestClassifyOutflows_MalformedIdIsPerItem(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC))

	resp := f.classify(t, boolp(true), spendItem("not-a-uuid", f.food), spendItem(e.ID, f.food))
	require.Len(t, resp.Items, 2)
	require.NotNil(t, resp.Items[0].Error, "the malformed id is the item's failure")
	require.Nil(t, resp.Items[1].Error)
	assert.Equal(t, int32(1), resp.Changed)
	assert.Equal(t, int32(1), resp.Failed)
}

// Omitting dry_run is a plan for ClassifyOutflows: it reports what it would do
// and writes nothing.
func TestClassifyOutflows_DryRunDefault(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 6, 12, 12, 0, 0, 0, time.UTC))

	resp := f.classify(t, nil, spendItem(e.ID, f.food))
	assert.True(t, resp.DryRun, "an omitted dry_run is a plan")
	assert.Equal(t, int32(1), resp.Changed)
	assert.Empty(t, f.eventExpense(t, e.ID).ExpenseKind, "a plan writes nothing")
}

// A manual outflow without a txid is written as a withdrawal, stamped manual,
// already classified as spending under its category.
func TestImportOutflow_WithoutTxidCreatesCategorisedSpend(t *testing.T) {
	f := newExpenseFixture(t)
	resp, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:  f.manual.ID,
		AssetId:    &f.usdt.ID,
		Amount:     "500",
		Decimals:   func() *uint32 { d := uint32(6); return &d }(),
		ExecutedAt: timestamppb.New(time.Date(2026, 6, 13, 12, 0, 0, 0, time.UTC)),
		CategoryId: f.food,
		DryRun:     boolp(false),
	}))
	require.NoError(t, err)
	require.NotNil(t, resp.Msg.EventId, "a commit returns the event it wrote")

	events, _, err := f.store.ListLedgerEvents(f.ctx, portfolio.ListLedgerOpts{AccountID: f.manual.ID, IDs: []string{resp.Msg.GetEventId()}})
	require.NoError(t, err)
	require.Len(t, events, 1)
	e := events[0]
	assert.Equal(t, string(entity.SourceManual), e.Source)
	assert.Equal(t, entity.LedgerKindWithdrawal, e.Kind)
	assert.Equal(t, entity.ExpenseSpend, e.ExpenseKind)
	assert.Equal(t, f.food, e.CategoryID)
	require.Len(t, e.Legs, 1)
	assert.Equal(t, entity.LedgerOut, e.Legs[0].Direction)
	assert.Equal(t, "500000000", e.Legs[0].Amount.String(), "500 at 6 decimals")
}

// A manual import repeated with the same txid writes nothing the second time.
func TestImportOutflow_TxidIsTheDedupKey(t *testing.T) {
	f := newExpenseFixture(t)
	txid := "0xdeadbeef"
	req := func() *apiv1.ImportOutflowRequest {
		return &apiv1.ImportOutflowRequest{
			AccountId:  f.manual.ID,
			AssetId:    &f.usdt.ID,
			Amount:     "500",
			ExecutedAt: timestamppb.New(time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)),
			CategoryId: f.food,
			Txid:       &txid,
			DryRun:     boolp(false),
		}
	}
	first, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(req()))
	require.NoError(t, err)
	require.NotNil(t, first.Msg.EventId)
	assert.False(t, first.Msg.Skipped)

	second, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(req()))
	require.NoError(t, err)
	assert.True(t, second.Msg.Skipped)
	assert.Nil(t, second.Msg.EventId)
	assert.Equal(t, 1, f.countRows(t, "ledger_events"))
}

// ImportOutflow writes a manual account only: a synced account's ledger is its
// sync's.
func TestImportOutflow_ManualAccountsOnly(t *testing.T) {
	f := newExpenseFixture(t)
	req := func(accountID string) *apiv1.ImportOutflowRequest {
		return &apiv1.ImportOutflowRequest{
			AccountId:  accountID,
			AssetId:    &f.usdt.ID,
			Amount:     "500",
			ExecutedAt: timestamppb.New(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)),
			CategoryId: f.food,
			DryRun:     boolp(false),
		}
	}
	_, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(req(f.hot.ID)))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "a wallet's ledger is its sync's")

	ok, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(req(f.manual.ID)))
	require.NoError(t, err)
	require.NotNil(t, ok.Msg.EventId)
}

// A manual row whose counterparty is another account of the owner is recorded
// as a transfer to self, with no category, exactly as ClassifyOutflows does.
func TestImportOutflow_OwnAddressIsTransfer(t *testing.T) {
	f := newExpenseFixture(t)
	counterparty := "0xcold"
	resp, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:    f.manual.ID,
		AssetId:      &f.usdt.ID,
		Amount:       "500",
		ExecutedAt:   timestamppb.New(time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)),
		CategoryId:   f.food, // ignored: the counterparty is the owner's
		Counterparty: &counterparty,
		DryRun:       boolp(false),
	}))
	require.NoError(t, err)
	require.NotNil(t, resp.Msg.EventId)

	events, _, err := f.store.ListLedgerEvents(f.ctx, portfolio.ListLedgerOpts{AccountID: f.manual.ID, IDs: []string{resp.Msg.GetEventId()}})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, entity.ExpenseOwnTransfer, events[0].ExpenseKind)
	assert.Empty(t, events[0].CategoryID)
}

// Omitting dry_run is a plan for ImportOutflow: it writes nothing, and only an
// explicit false writes.
func TestImportOutflow_DryRunDefault(t *testing.T) {
	f := newExpenseFixture(t)
	req := &apiv1.ImportOutflowRequest{
		AccountId:  f.manual.ID,
		AssetId:    &f.usdt.ID,
		Amount:     "500",
		ExecutedAt: timestamppb.New(time.Date(2026, 6, 17, 12, 0, 0, 0, time.UTC)),
		CategoryId: f.food,
	}
	resp, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(req))
	require.NoError(t, err)
	assert.True(t, resp.Msg.DryRun, "an omitted dry_run is a plan")
	assert.Nil(t, resp.Msg.EventId)
	assert.Equal(t, 0, f.countRows(t, "ledger_events"), "a plan writes nothing")
}

// decimals is bounded at the RPC boundary: a wildly scaled amount is cheap to
// shift but materialises a gigabyte integer in the numeric codec.
func TestImportOutflow_DecimalsCapped(t *testing.T) {
	f := newExpenseFixture(t)
	tooMany := uint32(200)
	_, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:  f.manual.ID,
		AssetId:    &f.usdt.ID,
		Amount:     "500",
		Decimals:   &tooMany,
		ExecutedAt: timestamppb.New(time.Date(2026, 6, 18, 12, 0, 0, 0, time.UTC)),
		CategoryId: f.food,
		DryRun:     boolp(true),
	}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// Creating a category is two-level and owner-scoped: a user adds a subcategory
// under a system top level, and another user's category is refused.
func TestCreateExpenseCategory_TwoLevels(t *testing.T) {
	f := newExpenseFixture(t)
	created, err := f.handler.CreateExpenseCategory(f.owner(), connect.NewRequest(&apiv1.CreateExpenseCategoryRequest{
		Name: "Coffee", ParentId: &f.food,
	}))
	require.NoError(t, err)
	require.NotNil(t, created.Msg.Category.ParentId)
	assert.Equal(t, f.food, created.Msg.Category.GetParentId())
	assert.False(t, created.Msg.Category.System)

	// A subcategory cannot be a parent: only two levels exist.
	_, err = f.handler.CreateExpenseCategory(f.owner(), connect.NewRequest(&apiv1.CreateExpenseCategoryRequest{
		Name: "Espresso", ParentId: &created.Msg.Category.Id,
	}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	// Another user cannot hang a subcategory under it.
	stranger := middleware.ContextWithUser(f.ctx, createTestUser(t, NewUserStore(testDB.Pool)))
	_, err = f.handler.CreateExpenseCategory(stranger, connect.NewRequest(&apiv1.CreateExpenseCategoryRequest{
		Name: "Stolen", ParentId: &created.Msg.Category.Id,
	}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a foreign category reads as not found")
}

// Categories are personal: an administrator gets no exception, so another
// user's category reads as not found and its owner can still delete it.
func TestCreateExpenseCategory_AdminCannotUseForeignParent(t *testing.T) {
	f := newExpenseFixture(t)
	otherUser := createTestUser(t, NewUserStore(testDB.Pool))
	other, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: otherUser.ID, Name: "Their top"})
	require.NoError(t, err)

	adminUser := createTestUser(t, NewUserStore(testDB.Pool))
	adminUser.Roles = []string{"admin"}
	admin := middleware.ContextWithUser(f.ctx, adminUser)
	_, err = f.handler.CreateExpenseCategory(admin, connect.NewRequest(&apiv1.CreateExpenseCategoryRequest{
		Name: "Under theirs", ParentId: &other.ID,
	}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "an admin is not the owner of a personal category")
}

// The eight system categories the test helper seeds must match the migration's
// seed, so a rename in either place breaks a test.
func TestSystemCategorySeedMatchesMigration(t *testing.T) {
	f := newExpenseFixture(t)
	root, err := findProjectRoot()
	require.NoError(t, err)
	files, err := filepath.Glob(filepath.Join(root, migrationsDir, "*_expense_classification.sql"))
	require.NoError(t, err)
	require.Len(t, files, 1)

	body, err := os.ReadFile(files[0])
	require.NoError(t, err)
	re := regexp.MustCompile(`\('([0-9a-f-]{36})', NULL, NULL, '([^']+)'`)
	want := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(string(body), -1) {
		want[m[1]] = m[2]
	}
	require.Len(t, want, 8, "the migration seeds eight top-level categories")

	rows, err := testDB.Pool.Query(f.ctx, "SELECT id, name FROM expense_categories WHERE user_id IS NULL")
	require.NoError(t, err)
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, name string
		require.NoError(t, rows.Scan(&id, &name))
		got[id] = name
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, want, got, "the seeded system categories must match the migration")
}

// An upper-case spelling of a real event id classifies the event: the id is
// canonicalised, where the store's cast and the byID keys would not agree.
func TestClassifyOutflows_UpperCaseIdClassified(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC))
	upper := strings.ToUpper(e.ID)

	resp := f.classify(t, boolp(false), spendItem(upper, f.food))
	require.Len(t, resp.Items, 1)
	require.Nil(t, resp.Items[0].Error)
	assert.Equal(t, int32(1), resp.Changed)
	assert.Equal(t, upper, resp.Items[0].EventId, "reported under the id the caller sent")
	assert.Equal(t, entity.ExpenseSpend, f.eventExpense(t, e.ID).ExpenseKind)
}

// A urn:uuid: spelling parses and is canonicalised, so it does not fail the
// batch and a valid sibling item is still applied.
func TestClassifyOutflows_UrnFormDoesNotFailBatch(t *testing.T) {
	f := newExpenseFixture(t)
	e1 := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC))
	e2 := f.outflow(t, f.hot.ID, "0xotc2", time.Date(2026, 7, 3, 12, 1, 0, 0, time.UTC))

	resp := f.classify(t, boolp(false),
		spendItem("urn:uuid:"+e1.ID, f.food),
		spendItem(e2.ID, f.food))
	require.Len(t, resp.Items, 2)
	require.Nil(t, resp.Items[0].Error, "the urn form does not fail its item")
	require.Nil(t, resp.Items[1].Error, "the sibling still applies")
	assert.Equal(t, int32(2), resp.Changed)
}

// The same event in two spellings is one event: the second occurrence is
// refused as a duplicate.
func TestClassifyOutflows_SameIdTwoCasesIsDuplicate(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC))

	resp := f.classify(t, boolp(true), spendItem(e.ID, f.food), spendItem(strings.ToUpper(e.ID), f.food))
	require.Len(t, resp.Items, 2)
	require.Nil(t, resp.Items[0].Error)
	require.NotNil(t, resp.Items[1].Error, "two cases of one id are a duplicate")
	assert.Equal(t, "event classified twice in one request", resp.Items[1].GetError())
	assert.Equal(t, int32(1), resp.Changed)
	assert.Equal(t, int32(1), resp.Failed)
}

// A manual import into another owner's account is validated against that owner,
// not the caller: an administrator's own category is refused, the owner's own
// address is a transfer, and the administrator's address is not.
func TestImportOutflow_AdminUsesAccountOwner(t *testing.T) {
	f := newExpenseFixture(t)
	owner := createTestUser(t, NewUserStore(testDB.Pool))
	_, err := f.store.CreateAccount(f.ctx, &entity.Account{
		UserID: owner.ID, Name: "owner-wallet", Type: entity.AccountTypeWallet,
		Data:         map[string]string{"address": "0xowner", "chain": "bsc"},
		Capabilities: []entity.AccountCapability{entity.CapabilityPortfolioSync},
	})
	require.NoError(t, err)
	ownerManual, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: owner.ID, Name: "owner-ledger", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	ownerCategory, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: owner.ID, Name: "Owner top"})
	require.NoError(t, err)

	admin := createTestUser(t, NewUserStore(testDB.Pool))
	admin.Roles = []string{"admin"}
	_, err = f.store.CreateAccount(f.ctx, &entity.Account{
		UserID: admin.ID, Name: "admin-wallet", Type: entity.AccountTypeWallet,
		Data:         map[string]string{"address": "0xadmin", "chain": "bsc"},
		Capabilities: []entity.AccountCapability{entity.CapabilityPortfolioSync},
	})
	require.NoError(t, err)
	adminCategory, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: admin.ID, Name: "Admin top"})
	require.NoError(t, err)

	adminCtx := middleware.ContextWithUser(f.ctx, admin)
	plan := func(counterparty, categoryID string) (*connect.Response[apiv1.ImportOutflowResponse], error) {
		cp := counterparty
		return f.handler.ImportOutflow(adminCtx, connect.NewRequest(&apiv1.ImportOutflowRequest{
			AccountId:    ownerManual.ID,
			AssetId:      &f.usdt.ID,
			Amount:       "500",
			ExecutedAt:   timestamppb.New(time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)),
			CategoryId:   categoryID,
			Counterparty: &cp,
			DryRun:       boolp(true),
		}))
	}

	// The admin's own category is refused: the account belongs to the owner.
	_, err = plan("0xadmin", adminCategory.ID)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a category is validated against the account owner")

	// A counterparty that is the OWNER's address is a transfer to self.
	own, err := plan("0xowner", ownerCategory.ID)
	require.NoError(t, err)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER, own.Msg.Kind)

	// The administrator's own address is not the owner's: ordinary spending.
	spend, err := plan("0xadmin", ownerCategory.ID)
	require.NoError(t, err)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, spend.Msg.Kind)
}

// A plan reports the forced transfer-to-self too: the kind is OWN_TRANSFER and
// no category, so the caller can see the decision before committing.
func TestImportOutflow_PlanReturnsOwnTransferKind(t *testing.T) {
	f := newExpenseFixture(t)
	counterparty := "0xcold"
	resp, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:    f.manual.ID,
		AssetId:      &f.usdt.ID,
		Amount:       "500",
		ExecutedAt:   timestamppb.New(time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)),
		CategoryId:   f.food,
		Counterparty: &counterparty,
		DryRun:       boolp(true),
	}))
	require.NoError(t, err)
	assert.True(t, resp.Msg.DryRun)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER, resp.Msg.Kind)
	assert.Nil(t, resp.Msg.CategoryId, "a transfer to self has no category")
}

// The storage scale is bounded at 36: the boundary is accepted and one above is
// refused.
func TestImportOutflow_DecimalsBoundary(t *testing.T) {
	f := newExpenseFixture(t)
	request := func(decimals uint32) *apiv1.ImportOutflowRequest {
		return &apiv1.ImportOutflowRequest{
			AccountId:  f.manual.ID,
			AssetId:    &f.usdt.ID,
			Amount:     "1",
			Decimals:   &decimals,
			ExecutedAt: timestamppb.New(time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)),
			CategoryId: f.food,
			DryRun:     boolp(true),
		}
	}
	at36, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(request(36)))
	require.NoError(t, err, "36 is the maximum scale")
	assert.True(t, at36.Msg.DryRun)

	_, err = f.handler.ImportOutflow(f.owner(), connect.NewRequest(request(37)))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "37 is above the maximum")
}

// An asset the catalogue does not hold is NotFound, as the proto documents, and
// other lookup failures stay InvalidArgument.
func TestImportOutflow_UnknownAssetIsNotFound(t *testing.T) {
	f := newExpenseFixture(t)
	symbol := "NOPE-NOT-IN-THE-CATALOGUE"
	_, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:  f.manual.ID,
		Symbol:     &symbol,
		Amount:     "1",
		ExecutedAt: timestamppb.New(time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)),
		CategoryId: f.food,
		DryRun:     boolp(true),
	}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// A well-formed asset_id the catalogue does not hold is NotFound too, not only
// the symbol path's miss.
func TestImportOutflow_UnknownAssetIdIsNotFound(t *testing.T) {
	f := newExpenseFixture(t)
	missing := "0192f000-0000-7000-8000-00000000aaaa"
	_, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:  f.manual.ID,
		AssetId:    &missing,
		Amount:     "1",
		ExecutedAt: timestamppb.New(time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)),
		CategoryId: f.food,
		DryRun:     boolp(true),
	}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// A skipped row reports the classification the stored event carries, not the one
// the request asked for, on a commit and with dry_run omitted alike.
func TestImportOutflow_SkippedReportsStoredClassification(t *testing.T) {
	f := newExpenseFixture(t)
	txid := "0xdup0001"
	first, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:  f.manual.ID,
		AssetId:    &f.usdt.ID,
		Amount:     "500",
		ExecutedAt: timestamppb.New(time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)),
		CategoryId: f.food,
		Txid:       &txid,
		DryRun:     boolp(false),
	}))
	require.NoError(t, err)
	require.NotNil(t, first.Msg.EventId)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, first.Msg.Kind)

	// Another category in the request must not change what a skip reports.
	again, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:  f.manual.ID,
		AssetId:    &f.usdt.ID,
		Amount:     "500",
		ExecutedAt: timestamppb.New(time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)),
		CategoryId: f.othercc,
		Txid:       &txid,
		DryRun:     boolp(false),
	}))
	require.NoError(t, err)
	assert.True(t, again.Msg.Skipped)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, again.Msg.Kind)
	require.NotNil(t, again.Msg.CategoryId)
	assert.Equal(t, f.food, again.Msg.GetCategoryId(), "the stored category, not the request's")

	// The same with dry_run omitted: still a skip reporting the stored one.
	omitted, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId:  f.manual.ID,
		AssetId:    &f.usdt.ID,
		Amount:     "500",
		ExecutedAt: timestamppb.New(time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)),
		CategoryId: f.othercc,
		Txid:       &txid,
	}))
	require.NoError(t, err)
	assert.True(t, omitted.Msg.Skipped)
	assert.True(t, omitted.Msg.DryRun)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, omitted.Msg.Kind)
	require.NotNil(t, omitted.Msg.CategoryId)
	assert.Equal(t, f.food, omitted.Msg.GetCategoryId(), "the stored category, not the request's")
}

// listLedger reads the account's ledger the way a client does.
func (f *expenseFixture) listLedger(t *testing.T, accountID string) *apiv1.ListLedgerResponse {
	t.Helper()
	resp, err := f.handler.ListLedger(f.owner(), connect.NewRequest(&apiv1.ListLedgerRequest{AccountId: accountID}))
	require.NoError(t, err)
	return resp.Msg
}

// ListLedger returns the classification the ledger carries, so a client can read
// back what ClassifyOutflows committed, and the event's counterparty with it.
func TestListLedger_ReturnsExpenseClassification(t *testing.T) {
	f := newExpenseFixture(t)
	e := f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC))
	f.classify(t, boolp(false), spendItem(e.ID, f.food))

	list := f.listLedger(t, f.hot.ID)
	require.Len(t, list.Events, 1)
	got := list.Events[0]
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, got.ExpenseKind)
	require.NotNil(t, got.CategoryId)
	assert.Equal(t, f.food, got.GetCategoryId())
	require.NotNil(t, got.Counterparty)
	assert.Equal(t, "0xotc", got.GetCounterparty())
}

// An unclassified event reads as UNSPECIFIED with no category.
func TestListLedger_UnclassifiedIsUnspecified(t *testing.T) {
	f := newExpenseFixture(t)
	f.outflow(t, f.hot.ID, "0xotc", time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC))

	list := f.listLedger(t, f.hot.ID)
	require.Len(t, list.Events, 1)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_UNSPECIFIED, list.Events[0].ExpenseKind)
	assert.Nil(t, list.Events[0].CategoryId)
}
