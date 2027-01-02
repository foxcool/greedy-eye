package portfolio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// --- Mock Store ---

func (m *mockStore) UnattendedOperator(ctx context.Context) (string, time.Time, error) {
	args := m.Called(ctx)
	return args.String(0), args.Get(1).(time.Time), args.Error(2)
}

func (m *mockStore) SetUnattendedOperator(ctx context.Context, userID string) (time.Time, error) {
	args := m.Called(ctx, userID)
	return args.Get(0).(time.Time), args.Error(1)
}

type mockStore struct {
	mock.Mock
	// Nil: a test that changes access by accident fails.
	AccessStore

	claimMu  sync.Mutex
	claims   map[string]string
	claimSeq int

	// lockErr, when set, is what LockAccountPortfolio answers.
	lockErr error
}

// Nobody shares anything here; access is tested against the real store.
func (*mockStore) SharedPortfolio(context.Context, string, string) (*entity.Portfolio, error) {
	return nil, store.ErrNotFound
}

func (*mockStore) SharedAccount(context.Context, string, string) (*entity.SharedAccount, error) {
	return nil, nil
}

func (*mockStore) AccountsOpenBothWays(context.Context, string) ([]*entity.Account, bool, error) {
	return nil, false, nil
}

// ClaimAccountSync and ReleaseAccountSync keep a real in-memory lease rather
// than an expectation: a sync test that does not care gets its claim, and one
// that runs two syncs at once sees the second refused, as the store would.
func (m *mockStore) ClaimAccountSync(_ context.Context, accountID string, _ time.Duration) (string, error) {
	m.claimMu.Lock()
	defer m.claimMu.Unlock()
	if _, held := m.claims[accountID]; held {
		return "", nil
	}
	if m.claims == nil {
		m.claims = map[string]string{}
	}
	m.claimSeq++
	token := fmt.Sprintf("claim-%d", m.claimSeq)
	m.claims[accountID] = token
	return token, nil
}

func (m *mockStore) ReleaseAccountSync(_ context.Context, accountID, token string) error {
	m.claimMu.Lock()
	defer m.claimMu.Unlock()
	if m.claims[accountID] == token {
		delete(m.claims, accountID)
	}
	return nil
}

func (m *mockStore) CreatePortfolio(ctx context.Context, p *entity.Portfolio) (*entity.Portfolio, error) {
	args := m.Called(ctx, p)
	if v := args.Get(0); v != nil {
		return v.(*entity.Portfolio), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) GetPortfolio(ctx context.Context, id string) (*entity.Portfolio, error) {
	args := m.Called(ctx, id)
	if v := args.Get(0); v != nil {
		return v.(*entity.Portfolio), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) UpdatePortfolio(ctx context.Context, p *entity.Portfolio, fields []string) (*entity.Portfolio, error) {
	args := m.Called(ctx, p, fields)
	if v := args.Get(0); v != nil {
		return v.(*entity.Portfolio), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) DeletePortfolio(ctx context.Context, id string) error {
	return m.Called(ctx, id).Error(0)
}

func (m *mockStore) ListPortfolios(ctx context.Context, opts ListPortfoliosOpts) ([]*entity.Portfolio, string, error) {
	args := m.Called(ctx, opts)
	if v := args.Get(0); v != nil {
		return v.([]*entity.Portfolio), args.String(1), args.Error(2)
	}
	return nil, args.String(1), args.Error(2)
}

// Nothing is marked in these tests, and no portfolio counts nowhere.
func (m *mockStore) UncountedPortfolios(context.Context, string) ([]string, error) { return nil, nil }

func (m *mockStore) SetPortfolioBudget(ctx context.Context, id string, budget *entity.Budget) (time.Time, error) {
	args := m.Called(ctx, id, budget)
	return args.Get(0).(time.Time), args.Error(1)
}

func (m *mockStore) CreateAccount(ctx context.Context, a *entity.Account) (*entity.Account, error) {
	args := m.Called(ctx, a)
	if v := args.Get(0); v != nil {
		return v.(*entity.Account), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) GetAccount(ctx context.Context, id string) (*entity.Account, error) {
	args := m.Called(ctx, id)
	if v := args.Get(0); v != nil {
		return v.(*entity.Account), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) UpdateAccount(ctx context.Context, a *entity.Account, fields []string) (*entity.Account, error) {
	args := m.Called(ctx, a, fields)
	if v := args.Get(0); v != nil {
		return v.(*entity.Account), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) DeleteAccount(ctx context.Context, id string) error {
	return m.Called(ctx, id).Error(0)
}

func (m *mockStore) DeleteAccountWithHoldings(ctx context.Context, id string) error {
	return m.Called(ctx, id).Error(0)
}

func (m *mockStore) ListAccounts(ctx context.Context, opts ListAccountsOpts) ([]*entity.Account, string, error) {
	args := m.Called(ctx, opts)
	if v := args.Get(0); v != nil {
		return v.([]*entity.Account), args.String(1), args.Error(2)
	}
	return nil, args.String(1), args.Error(2)
}

// RecordSyncMiss and RecordSyncAnswer are lenient by default: nearly every
// sync test would otherwise have to declare an expectation for the sweep's
// bookkeeping, which it neither triggers deliberately nor looks at. A test that
// DOES care declares its own expectation and gets the strict behaviour.
func (m *mockStore) RecordSyncMiss(ctx context.Context, accountID string, attemptedAt time.Time, base, capDur time.Duration) (int, time.Time, error) {
	if !m.expects("RecordSyncMiss") {
		return 1, attemptedAt.Add(base), nil
	}
	args := m.Called(ctx, accountID, attemptedAt, base, capDur)
	return args.Int(0), args.Get(1).(time.Time), args.Error(2)
}

// RecordChainFailures is lenient for the same reason: every wallet sync test
// would otherwise declare bookkeeping it does not look at.
func (m *mockStore) RecordChainFailures(ctx context.Context, accountID string, failed map[string]string, answered []string, at time.Time) ([]*entity.ChainFailure, error) {
	if !m.expects("RecordChainFailures") {
		return nil, nil
	}
	args := m.Called(ctx, accountID, failed, answered, at)
	if v := args.Get(0); v != nil {
		return v.([]*entity.ChainFailure), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) ListChainFailures(ctx context.Context, accountID string) ([]*entity.ChainFailure, error) {
	if !m.expects("ListChainFailures") {
		return nil, nil
	}
	args := m.Called(ctx, accountID)
	if v := args.Get(0); v != nil {
		return v.([]*entity.ChainFailure), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) RecordSyncAnswer(ctx context.Context, accountID string, at time.Time) error {
	if !m.expects("RecordSyncAnswer") {
		return nil
	}
	args := m.Called(ctx, accountID, at)
	return args.Error(0)
}

func (m *mockStore) CountDueSyncTargets(ctx context.Context, userID string, olderThan, now time.Time) (int, error) {
	if !m.expects("CountDueSyncTargets") {
		return 0, nil
	}
	args := m.Called(ctx, userID, olderThan, now)
	return args.Int(0), args.Error(1)
}

// ListUnreadableAccounts is lenient: a store with nothing unreadable is the
// case every test but the one about it describes.
func (m *mockStore) ListUnreadableAccounts(ctx context.Context, userID string) ([]*entity.UnreadableAccount, error) {
	if !m.expects("ListUnreadableAccounts") {
		return nil, nil
	}
	args := m.Called(ctx, userID)
	if v := args.Get(0); v != nil {
		return v.([]*entity.UnreadableAccount), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) ListSyncDeferrals(ctx context.Context, userID, accountID string) ([]*entity.SyncDeferral, error) {
	args := m.Called(ctx, userID, accountID)
	if v := args.Get(0); v != nil {
		return v.([]*entity.SyncDeferral), args.Error(1)
	}
	return nil, args.Error(1)
}

// ListSweepDeferrals is lenient by default for the same reason RecordSyncMiss
// is: every sweep test would otherwise have to declare an expectation for a
// census it does not care about.
func (m *mockStore) ListSweepDeferrals(ctx context.Context, now time.Time, limit int) ([]*entity.SyncDeferral, int, error) {
	if !m.expects("ListSweepDeferrals") {
		return nil, 0, nil
	}
	args := m.Called(ctx, now, limit)
	if v := args.Get(0); v != nil {
		return v.([]*entity.SyncDeferral), args.Int(1), args.Error(2)
	}
	return nil, args.Int(1), args.Error(2)
}

func (m *mockStore) ClearSyncDeferrals(ctx context.Context, userID string, accountIDs []string) (int, error) {
	args := m.Called(ctx, userID, accountIDs)
	return args.Int(0), args.Error(1)
}

// expects reports whether the test declared an expectation for this method.
func (m *mockStore) expects(method string) bool {
	for _, call := range m.ExpectedCalls {
		if call.Method == method {
			return true
		}
	}
	return false
}

func (m *mockStore) ListStaleSyncTargets(ctx context.Context, olderThan, now time.Time, limit int) ([]*entity.Account, error) {
	args := m.Called(ctx, olderThan, now, limit)
	if v := args.Get(0); v != nil {
		return v.([]*entity.Account), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) CreateHolding(ctx context.Context, h *entity.Holding) (*entity.Holding, error) {
	args := m.Called(ctx, h)
	if v := args.Get(0); v != nil {
		return v.(*entity.Holding), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) GetHolding(ctx context.Context, id string) (*entity.Holding, error) {
	args := m.Called(ctx, id)
	if v := args.Get(0); v != nil {
		return v.(*entity.Holding), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) UpdateHolding(ctx context.Context, h *entity.Holding, fields []string) (*entity.Holding, error) {
	args := m.Called(ctx, h, fields)
	if v := args.Get(0); v != nil {
		return v.(*entity.Holding), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) DeleteHolding(ctx context.Context, id string) error {
	return m.Called(ctx, id).Error(0)
}

func (m *mockStore) ListHoldings(ctx context.Context, opts ListHoldingsOpts) ([]*entity.Holding, string, error) {
	args := m.Called(ctx, opts)
	if v := args.Get(0); v != nil {
		return v.([]*entity.Holding), args.String(1), args.Error(2)
	}
	return nil, args.String(1), args.Error(2)
}

// InHoldingsTx runs fn against the mock itself, so a test's CreateHolding and
// UpdateHolding expectations hold whether the write goes through the store
// directly or through the sync's snapshot transaction. Rollback is what the
// integration test covers; here the contract under test is that a failing write
// aborts the set.
func (m *mockStore) InHoldingsTx(_ context.Context, fn func(HoldingWriter) error) error {
	return fn(m)
}

// LockAccountPortfolio answers with the account the test's GetAccount
// expectation returns, without recording a call, so the snapshot stamps the
// portfolio the handler read. An account the test never stubbed (a broker
// sub-account created mid-sync) is in none.
func (m *mockStore) LockAccountPortfolio(ctx context.Context, accountID string) (string, error) {
	if m.lockErr != nil {
		return "", m.lockErr
	}
	for _, c := range m.ExpectedCalls {
		if c.Method != "GetAccount" {
			continue
		}
		if _, diffs := c.Arguments.Diff([]any{ctx, accountID}); diffs != 0 {
			continue
		}
		if a, ok := c.ReturnArguments.Get(0).(*entity.Account); ok && a != nil {
			return a.PortfolioID, nil
		}
		return "", c.ReturnArguments.Error(1)
	}
	return "", nil
}

// AccountType is manual: only an import asks, and the unit tests import into
// manual accounts. The integration tests cover one that changed.
func (m *mockStore) AccountType(context.Context, string) (entity.AccountType, error) {
	return entity.AccountTypeManual, nil
}

// AccountHoldings answers with the test's ListHoldings expectation.
func (m *mockStore) AccountHoldings(ctx context.Context, accountID string) ([]*entity.Holding, error) {
	holdings, _, err := m.ListHoldings(ctx, ListHoldingsOpts{AccountID: accountID})
	return holdings, err
}

func (m *mockStore) CreateLedgerEvent(ctx context.Context, e *entity.LedgerEvent) (*entity.LedgerEvent, error) {
	args := m.Called(ctx, e)
	if v := args.Get(0); v != nil {
		return v.(*entity.LedgerEvent), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) ListLedgerCursors(ctx context.Context, accountID string) ([]*entity.LedgerCursor, error) {
	args := m.Called(ctx, accountID)
	if v := args.Get(0); v != nil {
		return v.([]*entity.LedgerCursor), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) SaveSkippedOutflows(ctx context.Context, accountID, source, externalRef string, skipped []entity.SkippedOutflow) error {
	return m.Called(ctx, accountID, source, externalRef, skipped).Error(0)
}

func (m *mockStore) AddSkippedOutflows(ctx context.Context, accountID, source, externalRef string, skipped []entity.SkippedOutflow) error {
	return m.Called(ctx, accountID, source, externalRef, skipped).Error(0)
}

func (m *mockStore) LedgerEventRaw(ctx context.Context, accountID, source, externalRef string) (json.RawMessage, error) {
	args := m.Called(ctx, accountID, source, externalRef)
	return args.Get(0).(json.RawMessage), args.Error(1)
}

func (m *mockStore) LedgerEventLegs(ctx context.Context, accountID, source, externalRef string) ([]entity.LedgerLeg, error) {
	args := m.Called(ctx, accountID, source, externalRef)
	return args.Get(0).([]entity.LedgerLeg), args.Error(1)
}

func (m *mockStore) CountSkippedOutflows(ctx context.Context, opts SkippedOutflowOpts) (map[time.Time]int, error) {
	args := m.Called(ctx, opts)
	return args.Get(0).(map[time.Time]int), args.Error(1)
}

func (m *mockStore) SaveLedgerCursor(ctx context.Context, c *entity.LedgerCursor) error {
	return m.Called(ctx, c).Error(0)
}

func (m *mockStore) ListLedgerEvents(ctx context.Context, opts ListLedgerOpts) ([]*entity.LedgerEvent, string, error) {
	args := m.Called(ctx, opts)
	if v := args.Get(0); v != nil {
		return v.([]*entity.LedgerEvent), args.String(1), args.Error(2)
	}
	return nil, args.String(1), args.Error(2)
}

func (m *mockStore) SetLedgerEventPayer(ctx context.Context, eventID, payerAssetID string) (bool, error) {
	args := m.Called(ctx, eventID, payerAssetID)
	return args.Bool(0), args.Error(1)
}

func (m *mockStore) SetLedgerEventCounterparty(ctx context.Context, eventID, counterparty string) (bool, error) {
	args := m.Called(ctx, eventID, counterparty)
	return args.Bool(0), args.Error(1)
}

func (m *mockStore) ConfirmLedgerArrival(ctx context.Context, outflowID, arrivalID string) (bool, error) {
	args := m.Called(ctx, outflowID, arrivalID)
	return args.Bool(0), args.Error(1)
}

func (m *mockStore) SetLedgerEventExpense(ctx context.Context, eventID string, kind entity.ExpenseKind, categoryID string, keepArrival bool) (bool, error) {
	args := m.Called(ctx, eventID, kind, categoryID, keepArrival)
	return args.Bool(0), args.Error(1)
}

func (m *mockStore) LedgerEventExpense(ctx context.Context, accountID, source, externalRef string) (entity.ExpenseKind, string, bool, error) {
	args := m.Called(ctx, accountID, source, externalRef)
	return args.Get(0).(entity.ExpenseKind), args.String(1), args.Bool(2), args.Error(3)
}

func (m *mockStore) CreateExpenseCategory(ctx context.Context, c *entity.ExpenseCategory) (*entity.ExpenseCategory, error) {
	args := m.Called(ctx, c)
	if v := args.Get(0); v != nil {
		return v.(*entity.ExpenseCategory), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) GetExpenseCategory(ctx context.Context, id string) (*entity.ExpenseCategory, error) {
	args := m.Called(ctx, id)
	if v := args.Get(0); v != nil {
		return v.(*entity.ExpenseCategory), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) ListExpenseCategories(ctx context.Context, userID string) ([]*entity.ExpenseCategory, error) {
	args := m.Called(ctx, userID)
	if v := args.Get(0); v != nil {
		return v.([]*entity.ExpenseCategory), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) CreatePlannedExpense(ctx context.Context, p *entity.PlannedExpense) (*entity.PlannedExpense, error) {
	args := m.Called(ctx, p)
	if v := args.Get(0); v != nil {
		return v.(*entity.PlannedExpense), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) GetPlannedExpense(ctx context.Context, userID, id string) (*entity.PlannedExpense, error) {
	args := m.Called(ctx, userID, id)
	if v := args.Get(0); v != nil {
		return v.(*entity.PlannedExpense), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) UpdatePlannedExpense(ctx context.Context, p *entity.PlannedExpense, fields []string) (*entity.PlannedExpense, error) {
	args := m.Called(ctx, p, fields)
	if v := args.Get(0); v != nil {
		return v.(*entity.PlannedExpense), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) DeletePlannedExpense(ctx context.Context, userID, id string) error {
	return m.Called(ctx, userID, id).Error(0)
}

func (m *mockStore) ListPlannedExpenses(ctx context.Context, userID string) ([]*entity.PlannedExpense, error) {
	args := m.Called(ctx, userID)
	if v := args.Get(0); v != nil {
		return v.([]*entity.PlannedExpense), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockStore) UnsolicitedAssets(ctx context.Context, assetIDs []string) (map[string]bool, error) {
	args := m.Called(ctx, assetIDs)
	if v := args.Get(0); v != nil {
		return v.(map[string]bool), args.Error(1)
	}
	return nil, args.Error(1)
}

// Fixed UUID v7 constants for use across unit tests.
// Using real UUID format so tests remain valid if UUID validation moves to handler layer.
const (
	testUserID       = "01926d35-6a1e-7001-8001-000000000001"
	testUserID2      = "01926d35-6a1e-7001-8001-000000000002"
	testPortfolioID  = "01926d35-6a1e-7002-8002-000000000001"
	testPortfolioID2 = "01926d35-6a1e-7002-8002-000000000002"
	testAccountID    = "01926d35-6a1e-7003-8003-000000000001"
	testHoldingID    = "01926d35-6a1e-7004-8004-000000000001"
	testHoldingID2   = "01926d35-6a1e-7004-8004-000000000002"
	testAssetID      = "01926d35-6a1e-7005-8005-000000000001"
	testTxID         = "01926d35-6a1e-7006-8006-000000000001"
)

// --- Helpers ---

func newHandler(s Store) *Handler {
	return NewHandler(s, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
}

func ctxWithUser(userID string) context.Context {
	return middleware.ContextWithUser(context.Background(), &entity.User{ID: userID})
}

func ctxWithAdmin(userID string) context.Context {
	return middleware.ContextWithUser(context.Background(), &entity.User{ID: userID, Roles: []string{"admin"}})
}

func testPortfolio(id string) *entity.Portfolio {
	return &entity.Portfolio{
		ID:        id,
		UserID:    testUserID,
		Name:      "My Portfolio",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
}

func testAccount(id string) *entity.Account {
	return &entity.Account{
		ID:        id,
		UserID:    testUserID,
		Name:      "Binance",
		Type:      entity.AccountTypeExchange,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
}

func testHolding(id string) *entity.Holding {
	return &entity.Holding{
		ID:        id,
		Amount:    decimal.NewFromInt(100000),
		Decimals:  8,
		AssetID:   testAssetID,
		AccountID: testAccountID,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
}

// --- Tests: Portfolio ---

func TestCreatePortfolio_MissingPortfolio(t *testing.T) {
	h := newHandler(&mockStore{})
	_, err := h.CreatePortfolio(context.Background(), connect.NewRequest(&apiv1.CreatePortfolioRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestCreatePortfolio_StoreError(t *testing.T) {
	s := &mockStore{}
	s.On("CreatePortfolio", mock.Anything, mock.Anything).Return(nil, errors.New("db error"))
	h := newHandler(s)

	_, err := h.CreatePortfolio(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreatePortfolioRequest{
		Portfolio: &apiv1.Portfolio{Name: "Test", UserId: testUserID},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

func TestCreatePortfolio_OK(t *testing.T) {
	s := &mockStore{}
	s.On("CreatePortfolio", mock.Anything, mock.Anything).Return(testPortfolio(testPortfolioID), nil)
	h := newHandler(s)

	resp, err := h.CreatePortfolio(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreatePortfolioRequest{
		Portfolio: &apiv1.Portfolio{Name: "My Portfolio", UserId: testUserID},
	}))
	require.NoError(t, err)
	assert.Equal(t, testPortfolioID, resp.Msg.Id)
	assert.Equal(t, "My Portfolio", resp.Msg.Name)
}

func TestGetPortfolio_MissingID(t *testing.T) {
	h := newHandler(&mockStore{})
	_, err := h.GetPortfolio(context.Background(), connect.NewRequest(&apiv1.GetPortfolioRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestGetPortfolio_NotFound(t *testing.T) {
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID2).Return(nil, store.ErrNotFound)
	h := newHandler(s)

	_, err := h.GetPortfolio(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetPortfolioRequest{Id: testPortfolioID2}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestGetPortfolio_OK(t *testing.T) {
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	h := newHandler(s)

	resp, err := h.GetPortfolio(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetPortfolioRequest{Id: testPortfolioID}))
	require.NoError(t, err)
	assert.Equal(t, testPortfolioID, resp.Msg.Id)
}

func TestDeletePortfolio_MissingID(t *testing.T) {
	h := newHandler(&mockStore{})
	_, err := h.DeletePortfolio(context.Background(), connect.NewRequest(&apiv1.DeletePortfolioRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestDeletePortfolio_OK(t *testing.T) {
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("DeletePortfolio", mock.Anything, testPortfolioID).Return(nil)
	h := newHandler(s)

	_, err := h.DeletePortfolio(ctxWithUser(testUserID), connect.NewRequest(&apiv1.DeletePortfolioRequest{Id: testPortfolioID}))
	require.NoError(t, err)
}

func TestListPortfolios_WithUserFilter(t *testing.T) {
	s := &mockStore{}
	userID := testUserID
	s.On("ListPortfolios", mock.Anything, ListPortfoliosOpts{UserID: testUserID}).
		Return([]*entity.Portfolio{testPortfolio(testPortfolioID)}, "", nil)
	h := newHandler(s)

	resp, err := h.ListPortfolios(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListPortfoliosRequest{
		UserId: &userID,
	}))
	require.NoError(t, err)
	assert.Len(t, resp.Msg.Portfolios, 1)
}

// --- Tests: Account ---

func TestCreateAccount_MissingAccount(t *testing.T) {
	h := newHandler(&mockStore{})
	_, err := h.CreateAccount(context.Background(), connect.NewRequest(&apiv1.CreateAccountRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestCreateAccount_OK(t *testing.T) {
	s := &mockStore{}
	s.On("CreateAccount", mock.Anything, mock.Anything).Return(testAccount(testAccountID), nil)
	h := newHandler(s)

	resp, err := h.CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
		Account: &apiv1.Account{Name: "Binance", UserId: testUserID},
	}))
	require.NoError(t, err)
	assert.Equal(t, testAccountID, resp.Msg.Id)
}

// TestCreateAccount_ForeignPortfolio: an account may only be born in its
// owner's portfolio. Holdings an import or a paper fill writes are stamped with
// the account's portfolio, so an account in someone else's portfolio would
// land its positions in their totals.
func TestCreateAccount_ForeignPortfolio(t *testing.T) {
	foreign := testPortfolio(testPortfolioID2)
	foreign.UserID = testUserID2
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID2).Return(foreign, nil)
	h := newHandler(s)

	portfolioID := testPortfolioID2
	_, err := h.CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
		Account: &apiv1.Account{Name: "Manual", Type: apiv1.AccountType_ACCOUNT_TYPE_MANUAL, PortfolioId: &portfolioID},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	s.AssertNotCalled(t, "CreateAccount", mock.Anything, mock.Anything)
}

// TestCreateAccount_AdminCannotUseAnotherUsersPortfolio: an admin may see any
// portfolio, but the account it creates is the admin's own, and its holdings are
// stamped with its portfolio: in another user's portfolio they would count in
// that user's totals.
func TestCreateAccount_AdminCannotUseAnotherUsersPortfolio(t *testing.T) {
	foreign := testPortfolio(testPortfolioID2)
	foreign.UserID = testUserID2
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID2).Return(foreign, nil)

	portfolioID := testPortfolioID2
	_, err := newHandler(s).CreateAccount(ctxWithAdmin(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
		Account: &apiv1.Account{Name: "Manual", Type: apiv1.AccountType_ACCOUNT_TYPE_MANUAL, PortfolioId: &portfolioID},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "CreateAccount", mock.Anything, mock.Anything)
}

// TestUpdateAccount_PortfolioMustBelongToTheAccountOwner: an admin may edit
// another user's account, but moving it into a portfolio its owner does not
// own — the admin's included — is refused; into the owner's own it is not.
func TestUpdateAccount_PortfolioMustBelongToTheAccountOwner(t *testing.T) {
	move := func(portfolioID string) *connect.Request[apiv1.UpdateAccountRequest] {
		return connect.NewRequest(&apiv1.UpdateAccountRequest{
			Account:    &apiv1.Account{Id: testAccountID, PortfolioId: &portfolioID},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"portfolio_id"}},
		})
	}
	adminsOwn := testPortfolio(testPortfolioID2)
	adminsOwn.UserID = testUserID2

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("GetPortfolio", mock.Anything, testPortfolioID2).Return(adminsOwn, nil)
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("UpdateAccount", mock.Anything, mock.Anything, []string{"portfolio_id"}).Return(testAccount(testAccountID), nil)
	h := newHandler(s)

	_, err := h.UpdateAccount(ctxWithAdmin(testUserID2), move(testPortfolioID2))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "UpdateAccount", mock.Anything, mock.Anything, mock.Anything)

	_, err = h.UpdateAccount(ctxWithAdmin(testUserID2), move(testPortfolioID))
	require.NoError(t, err, "the owner's own portfolio stays open to an admin")
}

func TestCreateAccount_OwnPortfolio(t *testing.T) {
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("CreateAccount", mock.Anything, mock.MatchedBy(func(a *entity.Account) bool {
		return a.PortfolioID == testPortfolioID
	})).Return(testAccount(testAccountID), nil)
	h := newHandler(s)

	portfolioID := testPortfolioID
	_, err := h.CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
		Account: &apiv1.Account{Name: "Manual", Type: apiv1.AccountType_ACCOUNT_TYPE_MANUAL, PortfolioId: &portfolioID},
	}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

func TestGetAccount_NotFound(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(nil, store.ErrNotFound)
	h := newHandler(s)

	_, err := h.GetAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountRequest{Id: testAccountID}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// TestGetAccount_UnreadableForeignRow: a row whose data cannot be read has no
// owner to check, and its read error can quote decrypted bytes. A caller who
// does not own it gets NotFound, as for a readable foreign row, never the text.
func TestGetAccount_UnreadableForeignRow(t *testing.T) {
	const secret = "decrypted: sk-live-0123456789"
	readErr := fmt.Errorf("failed to get account: %w", errors.Join(store.ErrUnreadable, errors.New(secret)))

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(nil, readErr)
	s.On("ListUnreadableAccounts", mock.Anything, testUserID2).Return([]*entity.UnreadableAccount(nil), nil)
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).Return([]*entity.UnreadableAccount{
		{ID: testAccountID, UserID: testUserID, Failure: entity.ReadFailureUndecryptable},
	}, nil)
	h := newHandler(s)

	_, err := h.GetAccount(ctxWithUser(testUserID2), connect.NewRequest(&apiv1.GetAccountRequest{Id: testAccountID}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.NotContains(t, err.Error(), secret)
	assert.NotErrorIs(t, err, store.ErrUnreadable, "a non-owner must not learn the row exists")

	// The owner still learns the row is unreadable, which GetAccountHealth relies on.
	_, err = h.GetAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountRequest{Id: testAccountID}))
	require.Error(t, err)
	assert.ErrorIs(t, err, store.ErrUnreadable)
}

// namedReadError is a store read error that names its row, as the PostgreSQL
// store's does: its text is the decrypting code's, its row is what may be shown.
type namedReadError struct {
	account entity.UnreadableAccount
	text    string
}

func (e *namedReadError) Error() string { return e.text }
func (e *namedReadError) Unwrap() error { return store.ErrUnreadable }
func (e *namedReadError) UnreadableAccount() *entity.UnreadableAccount {
	a := e.account
	return &a
}

// TestOwnedAccount_UnreadableRowShowsOnlyItsClass: the owner and an admin learn
// that the row cannot be read and why, by class; the store's text, which can
// quote decrypted bytes, never reaches the response.
func TestOwnedAccount_UnreadableRowShowsOnlyItsClass(t *testing.T) {
	const secret = "sk-live-0123456789"
	lost := entity.UnreadableAccount{ID: testAccountID, UserID: testUserID, Failure: entity.ReadFailureCorrupt}
	readErr := fmt.Errorf("failed to get account: %w",
		&namedReadError{account: lost, text: `invalid character 'k' in "` + secret + `"`})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(nil, readErr)
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).
		Return([]*entity.UnreadableAccount{&lost}, nil).Maybe()
	h := newHandler(s)

	for name, ctx := range map[string]context.Context{
		"owner": ctxWithUser(testUserID),
		"admin": ctxWithAdmin(testUserID2),
	} {
		t.Run(name, func(t *testing.T) {
			for rpc, call := range map[string]func() error{
				"GetAccount": func() error {
					_, err := h.GetAccount(ctx, connect.NewRequest(&apiv1.GetAccountRequest{Id: testAccountID}))
					return err
				},
				"DeleteAccount": func() error {
					_, err := h.DeleteAccount(ctx, connect.NewRequest(&apiv1.DeleteAccountRequest{Id: testAccountID}))
					return err
				},
			} {
				err := call()
				require.Error(t, err, rpc)
				assert.Equal(t, connect.CodeInternal, connect.CodeOf(err), rpc)
				assert.ErrorIs(t, err, store.ErrUnreadable, "%s: account health reads the class off this", rpc)
				var ce *connect.Error
				require.True(t, errors.As(err, &ce), rpc)
				assert.NotContains(t, ce.Message(), secret, rpc)
				assert.NotContains(t, ce.Message(), "invalid character", "%s: no store text crosses the wire", rpc)
				assert.Contains(t, ce.Message(), string(entity.ReadFailureCorrupt), rpc)
			}
		})
	}
	s.AssertNotCalled(t, "DeleteAccount", mock.Anything, mock.Anything)
}

func TestDeleteAccount_OK(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("DeleteAccount", mock.Anything, testAccountID).Return(nil)
	h := newHandler(s)

	_, err := h.DeleteAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.DeleteAccountRequest{Id: testAccountID}))
	require.NoError(t, err)
}

// TestDeleteAccount_StillHoldsPositions: holdings reference the account, so the
// database refuses the delete. The message has to name what blocks it —
// "existing dependencies" leaves the user with a button that appears dead.
func TestDeleteAccount_StillHoldsPositions(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("DeleteAccount", mock.Anything, testAccountID).
		Return(fmt.Errorf("%w: cannot delete account due to existing dependencies", store.ErrConstraint))
	s.On("ListHoldings", mock.Anything, mock.Anything).
		Return([]*entity.Holding{{ID: testHoldingID}, {ID: "h2"}}, "", nil)

	_, err := newHandler(s).DeleteAccount(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.DeleteAccountRequest{Id: testAccountID}))

	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "2 position(s)")
}

// TestDeleteAccount_BlockedByLedger: with no holdings left, the blocker is
// ledger history, and the message must say so rather than claim positions
// that are not there.
func TestDeleteAccount_BlockedByLedger(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("DeleteAccount", mock.Anything, testAccountID).
		Return(fmt.Errorf("%w: cannot delete account due to existing dependencies", store.ErrConstraint))
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)

	_, err := newHandler(s).DeleteAccount(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.DeleteAccountRequest{Id: testAccountID}))

	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "ledger history")
}

// TestDeleteAccount_Cascade: with cascade the holdings go with the account, in
// one store call so the two cannot come apart.
func TestDeleteAccount_Cascade(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("DeleteAccountWithHoldings", mock.Anything, testAccountID).Return(nil)

	_, err := newHandler(s).DeleteAccount(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.DeleteAccountRequest{Id: testAccountID, Cascade: true}))

	require.NoError(t, err)
	s.AssertExpectations(t)
	s.AssertNotCalled(t, "DeleteAccount", mock.Anything, mock.Anything)
}

// TestDeleteAccount_CascadeStillRefusesLedger: cascade covers positions, never
// history. Once the holdings are gone a remaining constraint failure can only
// be ledger events, and the message must say so instead of blaming positions
// that no longer exist.
func TestDeleteAccount_CascadeStillRefusesLedger(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("DeleteAccountWithHoldings", mock.Anything, testAccountID).
		Return(fmt.Errorf("%w: cannot delete account due to existing dependencies", store.ErrConstraint))

	_, err := newHandler(s).DeleteAccount(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.DeleteAccountRequest{Id: testAccountID, Cascade: true}))

	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "ledger history")
}

func TestIsSecretKey(t *testing.T) {
	secret := []string{"api_key", "api_secret", "gate_token", "password", "PRIVATE_KEY"}
	for _, k := range secret {
		assert.True(t, isSecretKey(k), k)
	}
	plain := []string{"provider", "address", "chain", "pro", "label"}
	for _, k := range plain {
		assert.False(t, isSecretKey(k), k)
	}
}

func TestMaskSecrets(t *testing.T) {
	assert.Nil(t, maskSecrets(nil))

	data := map[string]string{
		"provider":   "binance",
		"api_key":    "abcdef1a2b",
		"api_secret": "short",
	}
	masked := maskSecrets(data)
	assert.Equal(t, "binance", masked["provider"])
	assert.Equal(t, maskPrefix+"1a2b", masked["api_key"])
	assert.Equal(t, maskPrefix, masked["api_secret"])
	// input map is shared with the credentials resolver and must stay intact
	assert.Equal(t, "abcdef1a2b", data["api_key"])
}

func TestCreateAccount_MasksSecretsInResponse(t *testing.T) {
	created := testAccount(testAccountID)
	created.Data = map[string]string{"provider": "binance", "api_key": "abcdef1a2b"}
	created.Capabilities = []entity.AccountCapability{entity.CapabilityMarketData}

	s := &mockStore{}
	s.On("CreateAccount", mock.Anything, mock.Anything).Return(created, nil)
	h := newHandler(s)

	resp, err := h.CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
		Account: &apiv1.Account{Name: "Binance", Data: map[string]string{"provider": "binance", "api_key": "abcdef1a2b"}},
	}))
	require.NoError(t, err)
	assert.Equal(t, maskPrefix+"1a2b", resp.Msg.Data["api_key"])
	assert.Equal(t, "binance", resp.Msg.Data["provider"])
	assert.Equal(t, []string{"market_data"}, resp.Msg.Capabilities)
}

func TestCreateAccount_RejectsMaskedValue(t *testing.T) {
	h := newHandler(&mockStore{})
	_, err := h.CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
		Account: &apiv1.Account{Name: "Binance", Data: map[string]string{"api_key": maskPrefix + "1a2b"}},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestCreateAccount_SystemScopesRequireAdmin(t *testing.T) {
	account := &apiv1.Account{
		Name:         "Moralis",
		Type:         apiv1.AccountType(entity.AccountTypeService),
		Capabilities: []string{"onchain_lookup"},
		SystemScopes: []string{"onchain_lookup"},
	}

	h := newHandler(&mockStore{})
	_, err := h.CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{Account: account}))
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	s := &mockStore{}
	s.On("CreateAccount", mock.Anything, mock.Anything).Return(testAccount(testAccountID), nil)
	h = newHandler(s)
	_, err = h.CreateAccount(ctxWithAdmin(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{Account: account}))
	require.NoError(t, err)
}

func TestGetAccount_MasksSecrets(t *testing.T) {
	account := testAccount(testAccountID)
	account.Data = map[string]string{"api_secret": "abcdefx9z0"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(account, nil)
	h := newHandler(s)

	resp, err := h.GetAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountRequest{Id: testAccountID}))
	require.NoError(t, err)
	assert.Equal(t, maskPrefix+"x9z0", resp.Msg.Data["api_secret"])
}

func TestUpdateAccount_MaskedSecretPreserved(t *testing.T) {
	existing := testAccount(testAccountID)
	existing.Data = map[string]string{"provider": "binance", "api_key": "abcdef1a2b"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(existing, nil)
	s.On("UpdateAccount", mock.Anything, mock.MatchedBy(func(a *entity.Account) bool {
		return a.Data["api_key"] == "abcdef1a2b" && a.Data["provider"] == "kraken"
	}), mock.Anything).Return(existing, nil)
	h := newHandler(s)

	_, err := h.UpdateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateAccountRequest{
		Account: &apiv1.Account{
			Id:   testAccountID,
			Data: map[string]string{"provider": "kraken", "api_key": maskPrefix + "1a2b"},
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data"}},
	}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

func TestUpdateAccount_MaskedValueWithoutStoredSecret(t *testing.T) {
	existing := testAccount(testAccountID)
	existing.Data = map[string]string{"provider": "binance"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(existing, nil)
	h := newHandler(s)

	_, err := h.UpdateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateAccountRequest{
		Account:    &apiv1.Account{Id: testAccountID, Data: map[string]string{"api_key": maskPrefix + "1a2b"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data"}},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestUpdateAccount_SystemScopesNeedExplicitMask(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("UpdateAccount", mock.Anything, mock.Anything, mock.MatchedBy(func(fields []string) bool {
		return !slices.Contains(fields, "system_scopes") && slices.Contains(fields, "capabilities")
	})).Return(testAccount(testAccountID), nil)
	h := newHandler(s)

	// No admin role needed: a payload carrying system_scopes leaves the stored
	// value alone as long as the mask does not name it.
	_, err := h.UpdateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateAccountRequest{
		Account:    &apiv1.Account{Id: testAccountID, Name: "Renamed", SystemScopes: []string{"market_data"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name", "capabilities"}},
	}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

func TestUpdateAccount_SystemScopesRequireAdmin(t *testing.T) {
	req := connect.NewRequest(&apiv1.UpdateAccountRequest{
		Account:    &apiv1.Account{Id: testAccountID, SystemScopes: []string{"market_data"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"system_scopes"}},
	})

	denied := &mockStore{}
	denied.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	h := newHandler(denied)
	_, err := h.UpdateAccount(ctxWithUser(testUserID), req)
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	_, err = h.UpdateAccount(context.Background(), req)
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	// A scope must be among the capabilities, which the handler now checks
	// before writing as the store always did.
	scoped := testAccount(testAccountID)
	scoped.Capabilities = []entity.AccountCapability{entity.CapabilityMarketData}
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(scoped, nil)
	s.On("UpdateAccount", mock.Anything, mock.Anything, []string{"system_scopes"}).Return(scoped, nil)
	h = newHandler(s)
	_, err = h.UpdateAccount(ctxWithAdmin(testUserID), req)
	require.NoError(t, err)
	s.AssertExpectations(t)
}

// TestCreateAccount_BaseURLRequiresAdmin: base_url sends the account's requests
// to a host of the caller's choosing, from inside the server's network, and
// SyncAccount reports back what answered (personal-5sgx). Only an operator may
// point an account somewhere.
func TestCreateAccount_BaseURLRequiresAdmin(t *testing.T) {
	account := &apiv1.Account{
		Name: "T-Invest",
		Type: apiv1.AccountType(entity.AccountTypeBroker),
		Data: map[string]string{"provider": "tinvest", "api_key": "t.token", "base_url": "http://10.0.0.5:8080/rest"},
	}

	h := newHandler(&mockStore{})
	_, err := h.CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{Account: account}))
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	s := &mockStore{}
	s.On("CreateAccount", mock.Anything, mock.Anything).Return(testAccount(testAccountID), nil)
	h = newHandler(s)
	_, err = h.CreateAccount(ctxWithAdmin(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{Account: account}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

// TestUpdateAccount_BaseURLRequiresAdmin: a user may not set or change base_url,
// but may echo back the value an admin set — the account form sends the whole
// data map — and may drop it, which only narrows where the account can reach.
func TestUpdateAccount_BaseURLRequiresAdmin(t *testing.T) {
	const replay = "http://127.0.0.1:9090/rest"
	stored := func() *entity.Account {
		a := testAccount(testAccountID)
		a.Data = map[string]string{"provider": "tinvest", "base_url": replay}
		return a
	}
	update := func(data map[string]string) *connect.Request[apiv1.UpdateAccountRequest] {
		return connect.NewRequest(&apiv1.UpdateAccountRequest{
			Account:    &apiv1.Account{Id: testAccountID, Data: data},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data"}},
		})
	}

	denied := &mockStore{}
	denied.On("GetAccount", mock.Anything, testAccountID).Return(stored(), nil)
	_, err := newHandler(denied).UpdateAccount(ctxWithUser(testUserID),
		update(map[string]string{"provider": "tinvest", "base_url": "http://169.254.169.254/"}))
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "changing it is refused")
	denied.AssertNotCalled(t, "UpdateAccount", mock.Anything, mock.Anything, mock.Anything)

	for name, value := range map[string]string{
		"padded":          " " + replay, // written as sent, so a change, not an echo
		"whitespace-only": "   ",        // not a drop: no adapter falls back to its default for it
	} {
		s := &mockStore{}
		s.On("GetAccount", mock.Anything, testAccountID).Return(stored(), nil)
		_, err := newHandler(s).UpdateAccount(ctxWithUser(testUserID),
			update(map[string]string{"provider": "tinvest", "base_url": value}))
		require.Error(t, err, name)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), name)
	}

	for name, data := range map[string]map[string]string{
		"echoed":  {"provider": "tinvest", "base_url": replay},
		"dropped": {"provider": "tinvest"},
	} {
		s := &mockStore{}
		s.On("GetAccount", mock.Anything, testAccountID).Return(stored(), nil)
		s.On("UpdateAccount", mock.Anything, mock.Anything, []string{"data"}).Return(stored(), nil)
		_, err := newHandler(s).UpdateAccount(ctxWithUser(testUserID), update(data))
		require.NoError(t, err, name)
		s.AssertExpectations(t)
	}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(stored(), nil)
	s.On("UpdateAccount", mock.Anything, mock.MatchedBy(func(a *entity.Account) bool {
		return a.Data["base_url"] == "http://replay.local:9090/rest"
	}), []string{"data"}).Return(stored(), nil)
	_, err = newHandler(s).UpdateAccount(ctxWithAdmin(testUserID),
		update(map[string]string{"provider": "tinvest", "base_url": "http://replay.local:9090/rest"}))
	require.NoError(t, err, "an admin may point the account anywhere")
	s.AssertExpectations(t)
}

// TestAccountData_ChainsKeyRefused: the sync reads a wallet's chains from
// "chain"; "chains" used to be stored and ignored, so the sync swept every
// chain the provider has instead of the one named.
func TestAccountData_ChainsKeyRefused(t *testing.T) {
	data := map[string]string{"provider": "alchemy", "address": "0xab", "chains": "fantom"}

	s := &mockStore{}
	_, err := newHandler(s).CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
		Account: &apiv1.Account{Name: "probe", Type: apiv1.AccountType(entity.AccountTypeWallet), Data: data},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Contains(t, err.Error(), `use "chain"`)
	s.AssertNotCalled(t, "CreateAccount", mock.Anything, mock.Anything)

	s = &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	_, err = newHandler(s).UpdateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateAccountRequest{
		Account:    &apiv1.Account{Id: testAccountID, Data: data},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data"}},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "UpdateAccount", mock.Anything, mock.Anything, mock.Anything)
}

// --- Tests: ownership (IDOR) ---

func TestOwnership_ForeignEntitiesReportNotFound(t *testing.T) {
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	// All entities are owned by testUserID; testUserID2 must see NotFound,
	// and no mutation must reach the store.
	ctx := ctxWithUser(testUserID2)

	calls := map[string]func() error{
		"GetPortfolio": func() error {
			_, err := h.GetPortfolio(ctx, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: testPortfolioID}))
			return err
		},
		"UpdatePortfolio": func() error {
			_, err := h.UpdatePortfolio(ctx, connect.NewRequest(&apiv1.UpdatePortfolioRequest{Portfolio: &apiv1.Portfolio{Id: testPortfolioID, Name: "pwn"}}))
			return err
		},
		"DeletePortfolio": func() error {
			_, err := h.DeletePortfolio(ctx, connect.NewRequest(&apiv1.DeletePortfolioRequest{Id: testPortfolioID}))
			return err
		},
		"CalculatePortfolioValue": func() error {
			_, err := h.clone().WithMarketDataClient(&mockMDClient{}).CalculatePortfolioValue(ctx, connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: testPortfolioID}))
			return err
		},
		"GetAccount": func() error {
			_, err := h.GetAccount(ctx, connect.NewRequest(&apiv1.GetAccountRequest{Id: testAccountID}))
			return err
		},
		"UpdateAccount": func() error {
			_, err := h.UpdateAccount(ctx, connect.NewRequest(&apiv1.UpdateAccountRequest{Account: &apiv1.Account{Id: testAccountID, Name: "pwn"}}))
			return err
		},
		"DeleteAccount": func() error {
			_, err := h.DeleteAccount(ctx, connect.NewRequest(&apiv1.DeleteAccountRequest{Id: testAccountID}))
			return err
		},
		"GetHolding": func() error {
			_, err := h.GetHolding(ctx, connect.NewRequest(&apiv1.GetHoldingRequest{Id: testHoldingID}))
			return err
		},
		"UpdateHolding": func() error {
			_, err := h.UpdateHolding(ctx, connect.NewRequest(&apiv1.UpdateHoldingRequest{Holding: &apiv1.Holding{Id: testHoldingID, Amount: "1", Decimals: 1}}))
			return err
		},
		"CreateHolding": func() error {
			_, err := h.CreateHolding(ctx, connect.NewRequest(&apiv1.CreateHoldingRequest{Holding: &apiv1.Holding{AccountId: testAccountID, AssetId: testAssetID, Amount: "1", Decimals: 1}}))
			return err
		},
	}
	for name, call := range calls {
		err := call()
		require.Error(t, err, name)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), name)
	}
	s.AssertNotCalled(t, "UpdatePortfolio")
	s.AssertNotCalled(t, "DeletePortfolio")
	s.AssertNotCalled(t, "UpdateAccount")
	s.AssertNotCalled(t, "DeleteAccount")
	s.AssertNotCalled(t, "UpdateHolding")
	s.AssertNotCalled(t, "CreateHolding")
}

func TestOwnership_AdminBypasses(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("DeleteAccount", mock.Anything, testAccountID).Return(nil)
	h := newHandler(s)

	// Admin with a different user ID may manage foreign accounts.
	_, err := h.DeleteAccount(ctxWithAdmin(testUserID2), connect.NewRequest(&apiv1.DeleteAccountRequest{Id: testAccountID}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

func TestListAccounts_UserOverrideIsAdminOnly(t *testing.T) {
	s := &mockStore{}
	// Non-admin asking for another user's accounts still gets their own scope.
	s.On("ListAccounts", mock.Anything, ListAccountsOpts{UserID: testUserID2}).Return([]*entity.Account{}, "", nil)
	h := newHandler(s)

	other := testUserID
	_, err := h.ListAccounts(ctxWithUser(testUserID2), connect.NewRequest(&apiv1.ListAccountsRequest{UserId: &other}))
	require.NoError(t, err)
	s.AssertExpectations(t)

	// Admin override works.
	s2 := &mockStore{}
	s2.On("ListAccounts", mock.Anything, ListAccountsOpts{UserID: testUserID}).Return([]*entity.Account{}, "", nil)
	h = newHandler(s2)
	_, err = h.ListAccounts(ctxWithAdmin(testUserID2), connect.NewRequest(&apiv1.ListAccountsRequest{UserId: &other}))
	require.NoError(t, err)
	s2.AssertExpectations(t)
}

// --- Tests: Holding ---

func TestCreateHolding_MissingHolding(t *testing.T) {
	h := newHandler(&mockStore{})
	_, err := h.CreateHolding(context.Background(), connect.NewRequest(&apiv1.CreateHoldingRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestCreateHolding_OK(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	resp, err := h.CreateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateHoldingRequest{
		Holding: &apiv1.Holding{AssetId: testAssetID, AccountId: testAccountID, Amount: "100000", Decimals: 8},
	}))
	require.NoError(t, err)
	assert.Equal(t, testHoldingID, resp.Msg.Id)
}

// TestCreateHolding_StampsManualSource verifies provenance is server-stamped:
// client-sent source/import_id are ignored and the RPC always records "manual".
func TestCreateHolding_StampsManualSource(t *testing.T) {
	spoofedImportID := "01926d35-6a1e-7007-8007-000000000001"

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.Source() == entity.SourceManual && h.ImportID == ""
	})).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	_, err := h.CreateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateHoldingRequest{
		Holding: &apiv1.Holding{
			AssetId:   testAssetID,
			AccountId: testAccountID,
			Amount:    "100000",
			Decimals:  8,
			Source:    apiv1.ProvenanceSource_PROVENANCE_SOURCE_SYNC,
			ImportId:  &spoofedImportID,
		},
	}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

// TestCreateHolding_ExclusionIsAPersons: an excluded holding made by hand is a
// person's exclusion, which no verdict or sync lifts.
func TestCreateHolding_ExclusionIsAPersons(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.Excluded() && h.ExcludedSource() == entity.ExcludedByUser
	})).Return(testHolding(testHoldingID), nil)

	_, err := newHandler(s).CreateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateHoldingRequest{
		Holding: &apiv1.Holding{AssetId: testAssetID, AccountId: testAccountID, Amount: "1", Decimals: 0, Excluded: true},
	}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

func TestCreateHolding_NegativeAmount(t *testing.T) {
	h := newHandler(&mockStore{})

	_, err := h.CreateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateHoldingRequest{
		Holding: &apiv1.Holding{AssetId: testAssetID, AccountId: testAccountID, Amount: "-1", Decimals: 8},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestUpdateHolding_NegativeAmount(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)
	update := func(amount, field string) error {
		_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
			Holding:    &apiv1.Holding{Id: testHoldingID, Amount: amount, Decimals: 8},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{field}},
		}))
		return err
	}

	err := update("-1", "amount")
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "UpdateHolding", mock.Anything, mock.Anything, mock.Anything)

	require.NoError(t, update("0", "amount"), "zero closes a position")
	require.NoError(t, update("-1", "excluded"), "an amount that is not written is not judged")
}

// TestUpdateHolding_SourceNotUpdatable: source is stamped by the server, so a
// mask naming it is a caller error rather than a write the store quietly drops.
func TestUpdateHolding_SourceMaskRejected(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	h := newHandler(s)

	_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
		Holding:    &apiv1.Holding{Id: testHoldingID, Amount: "1"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"source"}},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "UpdateHolding")
}

// TestUpdateHolding_ForeignPortfolioRejected: a holding's visibility follows the
// owner of its portfolio, so reassigning one to a stranger's portfolio would put
// a row of the caller's choosing in front of another user. The destination is
// checked here exactly as it is on create.
func TestUpdateHolding_ForeignPortfolioRejected(t *testing.T) {
	foreign := testPortfolio(testPortfolioID2)
	foreign.UserID = testUserID2

	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("GetPortfolio", mock.Anything, testPortfolioID2).Return(foreign, nil)
	h := newHandler(s)

	target := testPortfolioID2
	_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
		Holding:    &apiv1.Holding{Id: testHoldingID, PortfolioId: &target},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"portfolio_id"}},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	s.AssertNotCalled(t, "UpdateHolding")
}

// TestCreateHolding_AdminCannotUseAnotherUsersPortfolio: an admin may write
// to any account, but a holding of one user's account in another user's
// portfolio — the admin's included — would count in that owner's totals.
func TestCreateHolding_AdminCannotUseAnotherUsersPortfolio(t *testing.T) {
	adminsOwn := testPortfolio(testPortfolioID2)
	adminsOwn.UserID = testUserID2

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("GetPortfolio", mock.Anything, testPortfolioID2).Return(adminsOwn, nil)
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	create := func(portfolioID string) *connect.Request[apiv1.CreateHoldingRequest] {
		return connect.NewRequest(&apiv1.CreateHoldingRequest{
			Holding: &apiv1.Holding{AssetId: testAssetID, AccountId: testAccountID, Amount: "1", Decimals: 0, PortfolioId: &portfolioID},
		})
	}
	_, err := h.CreateHolding(ctxWithAdmin(testUserID2), create(testPortfolioID2))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "CreateHolding", mock.Anything, mock.Anything)

	_, err = h.CreateHolding(ctxWithAdmin(testUserID2), create(testPortfolioID))
	require.NoError(t, err, "the account owner's own portfolio stays open to an admin")
}

// TestUpdateHolding_AdminCannotMoveIntoAnotherUsersPortfolio: as on create, an
// admin editing another user's holding may not move it into a portfolio the
// account's owner does not own.
func TestUpdateHolding_AdminCannotMoveIntoAnotherUsersPortfolio(t *testing.T) {
	adminsOwn := testPortfolio(testPortfolioID2)
	adminsOwn.UserID = testUserID2
	held := testHolding(testHoldingID)
	held.PortfolioID = ""

	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(held, nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("GetPortfolio", mock.Anything, testPortfolioID2).Return(adminsOwn, nil)
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("UpdateHolding", mock.Anything, mock.Anything, []string{"portfolio_id"}).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	move := func(portfolioID string) *connect.Request[apiv1.UpdateHoldingRequest] {
		return connect.NewRequest(&apiv1.UpdateHoldingRequest{
			Holding:    &apiv1.Holding{Id: testHoldingID, PortfolioId: &portfolioID},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"portfolio_id"}},
		})
	}
	_, err := h.UpdateHolding(ctxWithAdmin(testUserID2), move(testPortfolioID2))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "UpdateHolding", mock.Anything, mock.Anything, mock.Anything)

	_, err = h.UpdateHolding(ctxWithAdmin(testUserID2), move(testPortfolioID))
	require.NoError(t, err, "the account owner's own portfolio stays open to an admin")
}

// TestUpdateHolding_OwnPortfolioAccepted keeps the check from swallowing the
// legitimate move, and clearing the assignment stays free of any lookup.
func TestUpdateHolding_OwnPortfolioAccepted(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("GetPortfolio", mock.Anything, testPortfolioID2).Return(testPortfolio(testPortfolioID2), nil)
	s.On("UpdateHolding", mock.Anything, mock.Anything, []string{"portfolio_id"}).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	for _, target := range []string{testPortfolioID2, ""} {
		_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
			Holding:    &apiv1.Holding{Id: testHoldingID, PortfolioId: &target},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"portfolio_id"}},
		}))
		require.NoError(t, err)
	}
	s.AssertExpectations(t)
}

// TestUpdateHolding_MaskRequired is the regression test for the exclude toggle
// wiping a position: a mask-less update used to fall back to the full field set,
// and the fields the caller never sent decoded as zero, so the row lost its
// amount, its decimals and its portfolio.
func TestUpdateHolding_MaskRequired(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	h := newHandler(s)

	for _, mask := range []*fieldmaskpb.FieldMask{nil, {}} {
		_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
			Holding:    &apiv1.Holding{Id: testHoldingID, Excluded: true},
			UpdateMask: mask,
		}))
		require.Error(t, err)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
	s.AssertNotCalled(t, "UpdateHolding")
}

// TestUpdateHolding_ExcludeTouchesOnlyExcluded is the acceptance criterion of
// the toggle in code: the store is handed the flag and the author that comes
// with it, and nothing else, so amount, decimals and portfolio_id keep whatever
// the row already holds. The author is server-stamped as the user, which is what
// makes this exclusion survive the next sync (personal-8gu1).
func TestUpdateHolding_ExcludeTouchesOnlyExcluded(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	stored := testHolding(testHoldingID)
	stored.SetExcluded(true, entity.ExclusionUnrecorded)
	s.On("UpdateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.ID == testHoldingID && h.Excluded() && h.ExcludedSource() == entity.ExcludedByUser
	}), []string{"excluded", "excluded_source"}).Return(stored, nil)
	h := newHandler(s)

	resp, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
		Holding:    &apiv1.Holding{Id: testHoldingID, Excluded: true},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"excluded"}},
	}))
	require.NoError(t, err)
	assert.True(t, resp.Msg.Excluded)
	s.AssertExpectations(t)
}

// TestUpdate_MaskRequired covers the siblings of the holding toggle: the same
// defaulted field list sat on every partial update of this service, and a
// portfolio rename that omitted `data` cleared it.
func TestUpdate_MaskRequired(t *testing.T) {
	newStore := func() *mockStore {
		s := &mockStore{}
		s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
		s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
		return s
	}

	cases := map[string]struct {
		call    func(*Handler, context.Context, *fieldmaskpb.FieldMask) error
		notCall string
	}{
		"UpdatePortfolio": {
			call: func(h *Handler, ctx context.Context, m *fieldmaskpb.FieldMask) error {
				_, err := h.UpdatePortfolio(ctx, connect.NewRequest(&apiv1.UpdatePortfolioRequest{
					Portfolio: &apiv1.Portfolio{Id: testPortfolioID, Name: "Renamed"}, UpdateMask: m,
				}))
				return err
			},
			notCall: "UpdatePortfolio",
		},
		"UpdateAccount": {
			call: func(h *Handler, ctx context.Context, m *fieldmaskpb.FieldMask) error {
				_, err := h.UpdateAccount(ctx, connect.NewRequest(&apiv1.UpdateAccountRequest{
					Account: &apiv1.Account{Id: testAccountID, Name: "Renamed"}, UpdateMask: m,
				}))
				return err
			},
			notCall: "UpdateAccount",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStore()
			h := newHandler(s)
			ctx := ctxWithUser(testUserID)

			for _, mask := range []*fieldmaskpb.FieldMask{nil, {}, {Paths: []string{"id"}}} {
				err := tc.call(h, ctx, mask)
				require.Error(t, err)
				assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
			}
			s.AssertNotCalled(t, tc.notCall)
		})
	}
}

func TestDeleteHolding_MissingID(t *testing.T) {
	h := newHandler(&mockStore{})
	_, err := h.DeleteHolding(context.Background(), connect.NewRequest(&apiv1.DeleteHoldingRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestDeleteHolding_OK(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("DeleteHolding", mock.Anything, testHoldingID).Return(nil)
	h := newHandler(s)

	_, err := h.DeleteHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.DeleteHoldingRequest{Id: testHoldingID}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

// TestDeleteHolding_ForeignOwner verifies a holding owned by another user reports
// NotFound (not PermissionDenied) and the delete never reaches the store.
func TestDeleteHolding_ForeignOwner(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	h := newHandler(s)

	_, err := h.DeleteHolding(ctxWithUser(testUserID2), connect.NewRequest(&apiv1.DeleteHoldingRequest{Id: testHoldingID}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	s.AssertNotCalled(t, "DeleteHolding")
}

func TestListHoldings_WithFilters(t *testing.T) {
	s := &mockStore{}
	portfolioID := testPortfolioID
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, ListHoldingsOpts{PortfolioID: testPortfolioID}).
		Return([]*entity.Holding{testHolding(testHoldingID), testHolding(testHoldingID2)}, "next", nil)
	h := newHandler(s)

	resp, err := h.ListHoldings(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListHoldingsRequest{
		PortfolioId: &portfolioID,
	}))
	require.NoError(t, err)
	assert.Len(t, resp.Msg.Holdings, 2)
	assert.Equal(t, "next", resp.Msg.NextPageToken)
}

func TestListHoldings_ForeignPortfolio(t *testing.T) {
	portfolioID := testPortfolioID

	t.Run("user gets not found", func(t *testing.T) {
		s := &mockStore{}
		s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
		h := newHandler(s)

		_, err := h.ListHoldings(ctxWithUser(testUserID2), connect.NewRequest(&apiv1.ListHoldingsRequest{
			PortfolioId: &portfolioID,
		}))
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
		s.AssertNotCalled(t, "ListHoldings")
	})

	t.Run("admin reads it", func(t *testing.T) {
		s := &mockStore{}
		s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
		s.On("ListHoldings", mock.Anything, ListHoldingsOpts{PortfolioID: testPortfolioID}).
			Return([]*entity.Holding{testHolding(testHoldingID)}, "", nil)
		h := newHandler(s)

		resp, err := h.ListHoldings(ctxWithAdmin(testUserID2), connect.NewRequest(&apiv1.ListHoldingsRequest{
			PortfolioId: &portfolioID,
		}))
		require.NoError(t, err)
		assert.Len(t, resp.Msg.Holdings, 1, "not narrowed to the admin's own holdings")
	})
}

func TestListHoldings_Unauthenticated(t *testing.T) {
	h := newHandler(&mockStore{})

	_, err := h.ListHoldings(context.Background(), connect.NewRequest(&apiv1.ListHoldingsRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

// --- Tests: Ledger ---

func TestListLedger_RequiresAccount(t *testing.T) {
	s := &mockStore{}
	_, err := newHandler(s).ListLedger(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListLedgerRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "ListLedgerEvents", mock.Anything, mock.Anything)
}

// TestListLedger_ScopedToCaller: the store is always asked for the caller's
// accounts only, the way ListHoldings asks, whatever account the request names.
func TestListLedger_ScopedToCaller(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	executedAt := from.Add(time.Hour)
	s := &mockStore{}
	s.On("ListLedgerEvents", mock.Anything, ListLedgerOpts{
		UserID: testUserID2, AccountID: testAccountID, AssetID: testAssetID,
		ExecutedFrom: from, ExecutedTo: to, PageSize: 10, PageToken: "tok",
	}).Return([]*entity.LedgerEvent{{
		ID: testTxID, AccountID: testAccountID, Kind: entity.LedgerKindTrade, ExecutedAt: executedAt,
		Source: string(entity.SourceLLMImport), Raw: []byte(`{"secret":"x"}`),
		Legs: []entity.LedgerLeg{{ID: "leg-1", AssetID: testAssetID, Direction: entity.LedgerIn,
			Role: entity.LedgerRolePrincipal, Amount: decimal.NewFromInt(25), Decimals: 4}},
	}}, "next", nil)

	resp, err := newHandler(s).ListLedger(ctxWithUser(testUserID2), connect.NewRequest(&apiv1.ListLedgerRequest{
		AccountId: testAccountID, AssetId: strPtr(testAssetID),
		ExecutedFrom: timestamppb.New(from), ExecutedTo: timestamppb.New(to),
		PageSize: proto.Int32(10), PageToken: strPtr("tok"),
	}))
	require.NoError(t, err)
	s.AssertExpectations(t)
	assert.Equal(t, "next", resp.Msg.NextPageToken)
	require.Len(t, resp.Msg.Events, 1)
	ev := resp.Msg.Events[0]
	assert.Equal(t, apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRADE, ev.Kind)
	assert.Equal(t, executedAt, ev.ExecutedAt.AsTime())
	assert.Equal(t, "llm_import", ev.Source)
	require.Len(t, ev.Legs, 1)
	assert.Equal(t, apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN, ev.Legs[0].Direction)
	assert.Equal(t, apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL, ev.Legs[0].Role)
	assert.Equal(t, "25", ev.Legs[0].Amount)
	assert.Equal(t, uint32(4), ev.Legs[0].Decimals)
	body, err := protojson.Marshal(resp.Msg)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "secret", "raw stays server-side")
}

// TestCalculatePortfolioValue_CrossRate verifies a holding priced only in its own
// traded pair (USDT) is valued in the requested quote (USD) via a cross rate, and that
// a depeg in the USDT/USD leg is reflected rather than assuming USDT == 1 USD.
func TestCalculatePortfolioValue_CrossRate(t *testing.T) {
	const (
		assetX   = "00000000-0000-0000-0000-0000000000a1"
		usdtUUID = "00000000-0000-0000-0000-0000000000d7"
	)
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{{
		ID: testHoldingID, AssetID: assetX, Amount: decimal.NewFromInt(100000000), Decimals: 8, // 1.0 token
	}}, "", nil)

	md := &mockMDClient{}
	// 1. X actually trades in USDT at 2.0 — this is its freshest print, and the
	//    question valuation asks first. Matched exactly, not through latestIn:
	//    the whole point here is that the two lookups answer differently.
	md.On("GetLatestPrice", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetLatestPriceRequest]) bool {
		return r.Msg.AssetId == assetX && r.Msg.BaseAssetId == ""
	})).Return(connect.NewResponse(&apiv1.Price{Last: "200000000", Decimals: 8, BaseAssetId: usdtUUID}), nil)
	// 2. No direct X/USD price.
	md.On("GetLatestPrice", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetLatestPriceRequest]) bool {
		return r.Msg.AssetId == assetX && r.Msg.BaseAssetId == "USD"
	})).Return(nil, connect.NewError(connect.CodeNotFound, errors.New("not found")))
	// 3. USDT depegged to 0.99 USD.
	md.On("GetLatestPrice", mock.Anything, latestIn(usdtUUID, "USD")).Return(connect.NewResponse(&apiv1.Price{Last: "99000000", Decimals: 8, BaseAssetId: "USD"}), nil)

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)
	// 1.0 token × 2.0 USDT × 0.99 USD/USDT = 1.98 USD → 198 (2 decimals).
	assert.Equal(t, "198", resp.Msg.TotalValueAmount)
	assert.Equal(t, uint32(2), resp.Msg.Decimals)
}

// unpricedReq builds a request, since every field on it is optional.
func unpricedReq(portfolioID string, pageSize int32, token string) *connect.Request[apiv1.ListUnpricedHoldingsRequest] {
	msg := &apiv1.ListUnpricedHoldingsRequest{}
	if portfolioID != "" {
		msg.PortfolioId = &portfolioID
	}
	if pageSize > 0 {
		msg.PageSize = &pageSize
	}
	if token != "" {
		msg.PageToken = &token
	}
	return connect.NewRequest(msg)
}

// TestListUnpricedHoldings_ResumesWithoutSkipping is the test this endpoint is
// for. The store compares cursors strictly (`h.id > token`), so a page token
// naming the first row NOT returned would skip that row on the next call — and
// the skipped row is a position with no price, which is the entire subject of
// the worklist. Losing one silently would reproduce the hole this RPC closes.
func TestListUnpricedHoldings_ResumesWithoutSkipping(t *testing.T) {
	const asset = "00000000-0000-0000-0000-0000000000c1"
	rows := []*entity.Holding{
		{ID: "00000000-0000-0000-0000-00000000aaa1", AssetID: asset, Amount: decimal.NewFromInt(1), Decimals: 0},
		{ID: "00000000-0000-0000-0000-00000000aaa2", AssetID: asset, Amount: decimal.NewFromInt(1), Decimals: 0},
		{ID: "00000000-0000-0000-0000-00000000aaa3", AssetID: asset, Amount: decimal.NewFromInt(1), Decimals: 0},
	}

	s := &mockStore{}
	s.On("ListPortfolios", mock.Anything, mock.Anything).Return([]*entity.Portfolio{}, "", nil)
	// One store page holds all three; the caller asks for two.
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return o.PageToken == ""
	})).Return(rows, "", nil)

	md := &mockMDClient{}
	// No quote at all: every row is unpriced.
	md.On("GetLatestPrice", mock.Anything, mock.Anything).
		Return((*connect.Response[apiv1.Price])(nil), connect.NewError(connect.CodeNotFound, errors.New("no price")))
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("GetAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.Asset{Symbol: strPtr("TAIL")}), nil)
	md.On("GetPricingStatus", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.GetPricingStatusResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.ListUnpricedHoldings(ctxWithUser(testUserID), unpricedReq("", 2, ""))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Holdings, 2)
	require.NotEmpty(t, resp.Msg.NextPageToken, "a held-back row means the walk continues")

	// The token must name the LAST RETURNED row, so that `id > token` lands on
	// the third one rather than past it.
	decoded, err := base64.StdEncoding.DecodeString(resp.Msg.NextPageToken)
	require.NoError(t, err, "the token has to decode the way the store decodes it")
	assert.Equal(t, rows[1].ID, string(decoded),
		"cursor names the last returned row; naming the first withheld row would skip it under h.id > token")
}

// TestListUnpricedHoldings_SkipsPricedAndQuarantined: the worklist carries only
// positions with no usable price. A quarantined holding is out of the total by
// decision rather than for want of a quote, and merging the two axes here would
// undo the distinction the coverage block is careful to keep.
func TestListUnpricedHoldings_SkipsPricedAndQuarantined(t *testing.T) {
	const (
		goodAsset     = "00000000-0000-0000-0000-0000000000d1"
		deadAsset     = "00000000-0000-0000-0000-0000000000d2"
		unpricedAsset = "00000000-0000-0000-0000-0000000000d3"
	)
	s := &mockStore{}
	s.On("ListPortfolios", mock.Anything, mock.Anything).Return([]*entity.Portfolio{}, "", nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{
		{ID: "h-priced", AssetID: goodAsset, Amount: decimal.NewFromInt(1), Decimals: 0},
		entitytest.Holding(entity.Holding{ID: "h-quarantined", AssetID: deadAsset, Amount: decimal.NewFromInt(1), Decimals: 0}, entitytest.HoldingState{Excluded: true}),
		{ID: "h-unpriced", AssetID: unpricedAsset, Amount: decimal.NewFromInt(1), Decimals: 0},
	}, "", nil)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, latestIn(goodAsset, "USD")).
		Return(connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD"}), nil)
	md.On("GetLatestPrice", mock.Anything, latestIn(unpricedAsset, "USD")).
		Return((*connect.Response[apiv1.Price])(nil), connect.NewError(connect.CodeNotFound, errors.New("no price")))
	md.On("ListAssets", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.ListAssetsResponse{Assets: []*apiv1.Asset{{
			Id: deadAsset, IdentityVerdict: strPtr("scam"),
		}}}), nil)
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil)
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("GetAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.Asset{Symbol: strPtr("DEAD")}), nil)
	md.On("GetPricingStatus", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.GetPricingStatusResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.ListUnpricedHoldings(ctxWithUser(testUserID), unpricedReq("", 0, ""))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Holdings, 1, "the priced row and the quarantined row both stay out")
	assert.Equal(t, "h-unpriced", resp.Msg.Holdings[0].HoldingId)
	assert.Empty(t, resp.Msg.NextPageToken, "nothing held back, so the walk is over")
}

func TestListUnpricedHoldings_UsesCurrentAssetVerdict(t *testing.T) {
	const asset = "00000000-0000-0000-0000-0000000000e1"
	s := &mockStore{}
	s.On("ListPortfolios", mock.Anything, mock.Anything).Return([]*entity.Portfolio{}, "", nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{{
		ID: "h-verdict", AssetID: asset, Amount: decimal.NewFromInt(1), Decimals: 0,
	}}, "", nil)

	md := &mockMDClient{}
	md.On("GetAsset", mock.Anything, assetReq("USD")).Return(
		connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil)
	md.On("GetAsset", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.Asset{Id: asset, Symbol: strPtr("FAKE")}), nil)
	md.On("ListAssets", mock.Anything, mock.MatchedBy(func(req *connect.Request[apiv1.ListAssetsRequest]) bool {
		return slices.Equal(req.Msg.Ids, []string{asset})
	})).Return(connect.NewResponse(&apiv1.ListAssetsResponse{Assets: []*apiv1.Asset{{
		Id: asset, IdentityVerdict: strPtr("scam"),
	}}}), nil)

	resp, err := newHandler(s).WithMarketDataClient(md).ListUnpricedHoldings(
		ctxWithUser(testUserID), unpricedReq("", 0, ""))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Holdings, "a quarantined asset is not an unpriced work item before sync")
}

func TestListUnpricedHoldings_ReleasesOnlyQuarantineExclusions(t *testing.T) {
	const (
		quarantineAsset = "00000000-0000-0000-0000-0000000000e3"
		userAsset       = "00000000-0000-0000-0000-0000000000e4"
	)
	s := &mockStore{}
	s.On("ListPortfolios", mock.Anything, mock.Anything).Return([]*entity.Portfolio{}, "", nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{
		entitytest.Holding(entity.Holding{ID: "h-machine", AssetID: quarantineAsset, Amount: decimal.NewFromInt(1)},
			entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByQuarantine}),
		entitytest.Holding(entity.Holding{ID: "h-user", AssetID: userAsset, Amount: decimal.NewFromInt(1)},
			entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByUser}),
	}, "", nil)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, mock.Anything).
		Return((*connect.Response[apiv1.Price])(nil), connect.NewError(connect.CodeNotFound, errors.New("no price")))
	md.On("GetAsset", mock.Anything, assetReq("USD")).Return(
		connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil)
	md.On("GetAsset", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.Asset{Symbol: strPtr("FAKE")}), nil)
	md.On("ListAssets", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.ListAssetsResponse{}), nil)
	md.On("GetPricingStatus", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.GetPricingStatusResponse{}), nil)

	resp, err := newHandler(s).WithMarketDataClient(md).ListUnpricedHoldings(
		ctxWithUser(testUserID), unpricedReq("", 0, ""))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Holdings, 1)
	assert.Equal(t, "h-machine", resp.Msg.Holdings[0].HoldingId,
		"a cleared verdict releases a machine exclusion immediately, while a user exclusion stays out")
}

func TestCalculatePortfolioValue_UsesCurrentAssetVerdict(t *testing.T) {
	const asset = "00000000-0000-0000-0000-0000000000e2"
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{{
		ID: "h-verdict", AssetID: asset, Amount: decimal.NewFromInt(100000000), Decimals: 8,
	}}, "", nil)

	md := &mockMDClient{}
	md.On("ListAssets", mock.Anything, mock.MatchedBy(func(req *connect.Request[apiv1.ListAssetsRequest]) bool {
		return slices.Equal(req.Msg.Ids, []string{asset})
	})).Return(connect.NewResponse(&apiv1.ListAssetsResponse{Assets: []*apiv1.Asset{{
		Id: asset, IdentityVerdict: strPtr("impersonation"),
	}}}), nil)
	md.On("GetLatestPrice", mock.Anything, latestIn(asset, "USD")).Return(
		connect.NewResponse(&apiv1.Price{Last: "300000000", Decimals: 8, BaseAssetId: "USD"}), nil)

	resp, err := newHandler(s).WithMarketDataClient(md).CalculatePortfolioValue(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: testPortfolioID}))
	require.NoError(t, err)
	assert.Equal(t, "0", resp.Msg.TotalValueAmount, "the current asset verdict applies before the next sync")
	assert.Equal(t, uint32(1), resp.Msg.ExcludedCount)
	assert.Equal(t, "300", resp.Msg.ExcludedValueAmount)
}

func TestCalculatePortfolioValue_ReleasesOnlyQuarantineExclusions(t *testing.T) {
	const (
		quarantineAsset = "00000000-0000-0000-0000-0000000000e5"
		userAsset       = "00000000-0000-0000-0000-0000000000e6"
	)
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{
		entitytest.Holding(entity.Holding{ID: "h-machine", AssetID: quarantineAsset, Amount: decimal.NewFromInt(100000000), Decimals: 8},
			entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByQuarantine}),
		entitytest.Holding(entity.Holding{ID: "h-user", AssetID: userAsset, Amount: decimal.NewFromInt(100000000), Decimals: 8},
			entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByUser}),
	}, "", nil)

	md := &mockMDClient{}
	md.On("ListAssets", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.ListAssetsResponse{}), nil)
	md.On("GetLatestPrice", mock.Anything, latestIn(quarantineAsset, "USD")).Return(
		connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD"}), nil)
	md.On("GetLatestPrice", mock.Anything, latestIn(userAsset, "USD")).Return(
		connect.NewResponse(&apiv1.Price{Last: "200000000", Decimals: 8, BaseAssetId: "USD"}), nil)

	resp, err := newHandler(s).WithMarketDataClient(md).CalculatePortfolioValue(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: testPortfolioID}))
	require.NoError(t, err)
	assert.Equal(t, "100", resp.Msg.TotalValueAmount, "a cleared quarantine exclusion returns to the total immediately")
	assert.Equal(t, uint32(1), resp.Msg.ExcludedCount)
	assert.Equal(t, "200", resp.Msg.ExcludedValueAmount, "a user-authored exclusion remains excluded")
}

// TestListUnpricedHoldings_FiltersByReason: NEVER_PRICED is bindings and markets
// to add, THIN_MARKET is a verdict to reach. Different work, so a caller can ask
// for one kind and get a worklist for one sitting.
func TestListUnpricedHoldings_FiltersByReason(t *testing.T) {
	const (
		noQuote = "00000000-0000-0000-0000-0000000000e1"
		thin    = "00000000-0000-0000-0000-0000000000e2"
	)
	s := &mockStore{}
	s.On("ListPortfolios", mock.Anything, mock.Anything).Return([]*entity.Portfolio{}, "", nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{
		{ID: "h-noquote", AssetID: noQuote, Amount: decimal.NewFromInt(1), Decimals: 0},
		{ID: "h-thin", AssetID: thin, Amount: decimal.NewFromInt(1), Decimals: 0},
	}, "", nil)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, latestIn(noQuote, "USD")).
		Return((*connect.Response[apiv1.Price])(nil), connect.NewError(connect.CodeNotFound, errors.New("no price")))
	// A real quote with no market behind it: priced, but not usable.
	md.On("GetLatestPrice", mock.Anything, latestIn(thin, "USD")).
		Return(connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD", Volume: strPtr("0")}), nil)
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("GetAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.Asset{Symbol: strPtr("X")}), nil)
	md.On("GetPricingStatus", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.GetPricingStatusResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md)

	want := apiv1.UnpricedReason_UNPRICED_REASON_NO_QUOTE
	req := unpricedReq("", 0, "")
	req.Msg.Reason = &want
	resp, err := h.ListUnpricedHoldings(ctxWithUser(testUserID), req)
	require.NoError(t, err)
	for _, got := range resp.Msg.Holdings {
		assert.NotEqual(t, apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET, got.Reason,
			"a thin-market row is a different piece of work and must not arrive under this filter")
	}
}

// TestListUnpricedHoldings_FiltersOnTheFinalReason guards a bug that shipped:
// reason=never_priced returned nothing at all on production data that had 31
// such rows.
//
// The cause is that a holding's reason is decided in two steps. The pricing path
// only tells NO_QUOTE from THIN_MARKET; NEVER_PRICED is a refinement made later,
// by labelUnpriced, from the attempt log. Filtering against the provisional
// value therefore matched a reason that no row could yet carry — and, worse than
// empty, reason=no_quote matched rows that would be relabelled NEVER_PRICED, so
// it answered a question with the wrong list rather than none.
func TestListUnpricedHoldings_FiltersOnTheFinalReason(t *testing.T) {
	const asset = "00000000-0000-0000-0000-0000000000f1"

	s := &mockStore{}
	s.On("ListPortfolios", mock.Anything, mock.Anything).Return([]*entity.Portfolio{}, "", nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{
		{ID: "h-never", AssetID: asset, Amount: decimal.NewFromInt(1), Decimals: 0},
	}, "", nil)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, mock.Anything).
		Return((*connect.Response[apiv1.Price])(nil), connect.NewError(connect.CodeNotFound, errors.New("no price")))
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("GetAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.Asset{Symbol: strPtr("NEV")}), nil)
	// The attempt log says every source was asked and none answered, which is
	// what turns NO_QUOTE into NEVER_PRICED.
	md.On("GetPricingStatus", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.GetPricingStatusResponse{
			Statuses: []*apiv1.AssetPricingStatus{{
				AssetId:      asset,
				EverPriced:   false,
				FirstAskedAt: timestamppb.New(time.Now().Add(-72 * time.Hour)),
			}},
		}), nil)

	h := newHandler(s).WithMarketDataClient(md)

	never := apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED
	req := unpricedReq("", 0, "")
	req.Msg.Reason = &never
	resp, err := h.ListUnpricedHoldings(ctxWithUser(testUserID), req)
	require.NoError(t, err)
	require.Len(t, resp.Msg.Holdings, 1,
		"a row the attempt log proves was never priced must match reason=never_priced")
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED, resp.Msg.Holdings[0].Reason)

	// And the same row must NOT answer the weaker question, or a caller asking
	// "what has nobody looked at yet" gets assets every source has already
	// refused.
	noQuote := apiv1.UnpricedReason_UNPRICED_REASON_NO_QUOTE
	req2 := unpricedReq("", 0, "")
	req2.Msg.Reason = &noQuote
	resp2, err := h.ListUnpricedHoldings(ctxWithUser(testUserID), req2)
	require.NoError(t, err)
	assert.Empty(t, resp2.Msg.Holdings,
		"a relabelled NEVER_PRICED row must not come back under no_quote")
}

// TestListUnpricedHoldings_ForeignPortfolioIsNotFound: naming somebody else's
// portfolio has to fail rather than return an empty page, which would read as
// "that portfolio has no gaps" — a false statement about data the caller cannot
// see.
func TestListUnpricedHoldings_ForeignPortfolioIsNotFound(t *testing.T) {
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).
		Return(testPortfolio(testPortfolioID), nil)

	md := &mockMDClient{}
	h := newHandler(s).WithMarketDataClient(md)

	_, err := h.ListUnpricedHoldings(ctxWithUser("00000000-0000-0000-0000-00000000ffff"), unpricedReq(testPortfolioID, 0, ""))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// TestOwnerPositions_CountsWhatTheTotalCounts: the gate's quantity follows the
// total's rule for exclusions. A quarantine the current verdict lifted is back
// in the total, so it is back in the position; a person's exclusion is not.
func TestOwnerPositions_CountsWhatTheTotalCounts(t *testing.T) {
	const asset = "00000000-0000-0000-0000-0000000000f1"
	s := &mockStore{}
	expectOwnerPositions(s,
		&entity.Holding{ID: "plain", AssetID: asset, Amount: decimal.NewFromInt(1), Decimals: 0},
		entitytest.Holding(entity.Holding{ID: "released", AssetID: asset, Amount: decimal.NewFromInt(10), Decimals: 0},
			entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByQuarantine}),
		entitytest.Holding(entity.Holding{ID: "by-user", AssetID: asset, Amount: decimal.NewFromInt(100), Decimals: 0},
			entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByUser}),
	)

	got, err := newHandler(s).positionsOf(ctxWithUser(testUserID), testUserID)
	require.NoError(t, err)
	assert.True(t, got.counted[asset].Equal(decimal.NewFromInt(11)), "plain + released quarantine, not the user's exclusion: %s", got.counted[asset])
}

// expectOwnerPositions answers the owner-wide holdings read the market-depth
// gate weighs positions with (positionsOf). Nothing in it: none of these
// fixtures report a volume, so the gate has nothing to weigh.
func expectOwnerPositions(s *mockStore, holdings ...*entity.Holding) {
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return o.PortfolioID == "" && o.UserID != "" && o.PageSize == holdingsPageSize
	})).Return(holdings, "", nil)
}

// ofPortfolio recognises the read of the holdings a value of the test portfolio is
// over.
func ofPortfolio(o ListHoldingsOpts) bool {
	return o.In != nil && slices.Equal(o.In.PortfolioIDs, []string{testPortfolioID}) && o.In.WithoutPortfolioOf == ""
}

// TestCalculatePortfolioValue_ReadsPastTheFirstPage: the store hands back one
// page plus a cursor, and every holding beyond that page must still reach the
// total.
//
// This is the failure worth a test rather than a comment. The unpaged read did
// not error, drop a row loudly, or shrink any count: the tail was simply never
// fetched, so the positions were not excluded, not unpriced, and not disclosed —
// the total just came out smaller, which reads as an outflow. Both counts are
// asserted alongside the sum, because a version that fetched the tail and then
// mislabelled it would pass a total-only check.
func TestCalculatePortfolioValue_ReadsPastTheFirstPage(t *testing.T) {
	const asset = "00000000-0000-0000-0000-0000000000b1"

	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	// First call: no cursor yet, so the store returns a page and a token.
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return ofPortfolio(o) && o.PageToken == ""
	})).Return([]*entity.Holding{
		{ID: "h1", AssetID: asset, Amount: decimal.NewFromInt(100000000), Decimals: 8}, // 1.0
	}, "cursor-1", nil).Once()
	// Second call carries the cursor and ends the walk with an empty token.
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return ofPortfolio(o) && o.PageToken == "cursor-1"
	})).Return([]*entity.Holding{
		{ID: "h2", AssetID: asset, Amount: decimal.NewFromInt(200000000), Decimals: 8}, // 2.0
	}, "", nil).Once()
	expectOwnerPositions(s)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, latestIn(asset, "USD")).
		Return(connect.NewResponse(&apiv1.Price{Last: "300000000", Decimals: 8, BaseAssetId: "USD"}), nil) // 3.0

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)
	assert.Equal(t, "900", resp.Msg.TotalValueAmount, "(1.0 + 2.0) x 3.0 — the second page is in the total")
	assert.Equal(t, uint32(2), resp.Msg.Coverage.GetPricedCount(), "both pages counted, not just the first")
	assert.Equal(t, uint32(0), resp.Msg.Coverage.GetUnpricedCount())
	s.AssertExpectations(t)
}

// TestCalculatePortfolioValue_GatesTheOwnersWholePosition: the market-depth
// gate weighs everything the owner holds of an asset, not the slice in the
// portfolio being valued. Judged per portfolio, a stake split across wallets
// would pass in pieces, and the total of one portfolio would disagree with the
// owner's balance about the same market.
func TestCalculatePortfolioValue_GatesTheOwnersWholePosition(t *testing.T) {
	const asset = "00000000-0000-0000-0000-0000000000d1"
	volume := "1000000000000" // $10,000 a day at 8 decimals

	run := func(t *testing.T, ownerTokens int64) *apiv1.PortfolioValueResponse {
		s := &mockStore{}
		s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
		// 100 tokens at $1 here: $100, 1% of the day.
		s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
			return ofPortfolio(o)
		})).Return([]*entity.Holding{
			{ID: "h1", AssetID: asset, Amount: decimal.NewFromInt(100), Decimals: 0},
		}, "", nil)
		expectOwnerPositions(s, &entity.Holding{ID: "all", AssetID: asset, Amount: decimal.NewFromInt(ownerTokens), Decimals: 0})

		md := &mockMDClient{}
		md.On("GetLatestPrice", mock.Anything, latestIn(asset, "USD")).
			Return(connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD", Volume: &volume}), nil)

		resp, err := newHandler(s).WithMarketDataClient(md).CalculatePortfolioValue(ctxWithUser(testUserID),
			connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: testPortfolioID}))
		require.NoError(t, err)
		return resp.Msg
	}

	t.Run("the owner's other wallets push the position over 5% of the day", func(t *testing.T) {
		got := run(t, 1000) // $1,000 across the owner: 10%
		assert.Equal(t, "0", got.TotalValueAmount)
		assert.Equal(t, uint32(1), got.Coverage.GetUnpricedCount())
	})

	t.Run("the whole position is a small share of the day", func(t *testing.T) {
		got := run(t, 100) // $100 across the owner: 1%
		assert.Equal(t, "10000", got.TotalValueAmount, "100 x $1.00 in cents")
		assert.Equal(t, uint32(0), got.Coverage.GetUnpricedCount())
	})
}

// TestAllHoldings_StopsOnAnEmptyPage: a store that repeats its cursor must not
// spin forever.
//
// Not hypothetical politeness — the walk's only exit is what the store says, so
// a cursor bug elsewhere would turn a valuation into an infinite loop holding a
// request open. An empty page ends the walk regardless of the token.
func TestAllHoldings_StopsOnAnEmptyPage(t *testing.T) {
	s := &mockStore{}
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return o.PageToken == ""
	})).Return([]*entity.Holding{{ID: "h1"}}, "stuck", nil).Once()
	// Same token back, and nothing in the page: the walk has to stop here.
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return o.PageToken == "stuck"
	})).Return([]*entity.Holding{}, "stuck", nil).Once()

	h := newHandler(s)
	got, err := h.allHoldings(context.Background(), ListHoldingsOpts{PortfolioID: testPortfolioID})
	require.NoError(t, err)
	assert.Len(t, got, 1)
	s.AssertExpectations(t)
}

// TestAllHoldings_IgnoresCallerPaging: the caller asks for a set, so a PageSize
// or PageToken it happens to carry must not silently bound the answer.
func TestAllHoldings_IgnoresCallerPaging(t *testing.T) {
	s := &mockStore{}
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return o.PageSize == holdingsPageSize && o.PageToken == ""
	})).Return([]*entity.Holding{{ID: "h1"}}, "", nil).Once()

	h := newHandler(s)
	got, err := h.allHoldings(context.Background(), ListHoldingsOpts{
		PortfolioID: testPortfolioID,
		PageSize:    1,
		PageToken:   "somebody-elses-cursor",
	})
	require.NoError(t, err)
	assert.Len(t, got, 1)
	s.AssertExpectations(t)
}

// TestCalculatePortfolioValue_DisclosesExcluded: a quarantined holding stays out
// of the total but is disclosed as excluded count and value, so the number never
// silently diverges from the wallet.
func TestCalculatePortfolioValue_DisclosesExcluded(t *testing.T) {
	const (
		legitAsset = "00000000-0000-0000-0000-0000000000a1"
		scamAsset  = "00000000-0000-0000-0000-0000000000a2"
	)
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	// Both holdings come back; the store no longer hides excluded here.
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return !o.HideExcluded
	})).Return([]*entity.Holding{
		{ID: "h1", AssetID: legitAsset, Amount: decimal.NewFromInt(100000000), Decimals: 8},                                                                           // 1.0
		entitytest.Holding(entity.Holding{ID: "h2", AssetID: scamAsset, Amount: decimal.NewFromInt(500000000), Decimals: 8}, entitytest.HoldingState{Excluded: true}), // 5.0, quarantined
	}, "", nil)
	expectOwnerPositions(s)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, latestIn(legitAsset, "USD")).Return(connect.NewResponse(&apiv1.Price{Last: "300000000", Decimals: 8, BaseAssetId: "USD"}), nil) // 3.0
	md.On("GetLatestPrice", mock.Anything, latestIn(scamAsset, "USD")).Return(connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD"}), nil)  // 1.0
	md.On("ListAssets", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.ListAssetsResponse{Assets: []*apiv1.Asset{{
			Id: scamAsset, IdentityVerdict: strPtr("scam"),
		}}}), nil)

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)
	assert.Equal(t, "300", resp.Msg.TotalValueAmount, "only the legit 1.0 × 3.0 counts")
	assert.Equal(t, uint32(1), resp.Msg.ExcludedCount)
	assert.Equal(t, "500", resp.Msg.ExcludedValueAmount, "quarantined 5.0 × 1.0 disclosed")
}

// TestCalculatePortfolioValue_ExcludedFromTotalsStillValuesInFull: the flag
// only keeps a portfolio out of totals that cross portfolios; asked for on its
// own, every holding counts.
func TestCalculatePortfolioValue_ExcludedFromTotalsStillValuesInFull(t *testing.T) {
	const asset = "00000000-0000-0000-0000-0000000000c1"
	paper := testPortfolio(testPortfolioID)
	paper.ExcludedFromTotals = true

	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(paper, nil)
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return ofPortfolio(o) && !o.OmitUncounted
	})).Return([]*entity.Holding{
		{ID: "h1", AssetID: asset, Amount: decimal.NewFromInt(200000000), Decimals: 8}, // 2.0
	}, "", nil)
	expectOwnerPositions(s)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, latestIn(asset, "USD")).
		Return(connect.NewResponse(&apiv1.Price{Last: "300000000", Decimals: 8, BaseAssetId: "USD"}), nil) // 3.0

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)
	assert.Equal(t, "600", resp.Msg.TotalValueAmount)
	s.AssertExpectations(t)
}

func TestUpdatePortfolio_ExcludedFromTotals(t *testing.T) {
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	flagged := testPortfolio(testPortfolioID)
	flagged.ExcludedFromTotals = true
	s.On("UpdatePortfolio", mock.Anything, mock.MatchedBy(func(p *entity.Portfolio) bool {
		return p.ID == testPortfolioID && p.ExcludedFromTotals
	}), []string{"excluded_from_totals"}).Return(flagged, nil)

	h := newHandler(s)
	resp, err := h.UpdatePortfolio(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdatePortfolioRequest{
		Portfolio:  &apiv1.Portfolio{Id: testPortfolioID, ExcludedFromTotals: true},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"excluded_from_totals"}},
	}))
	require.NoError(t, err)
	assert.True(t, resp.Msg.ExcludedFromTotals, "the flag is exposed on the Portfolio message")
	s.AssertExpectations(t)
}

func TestUpdatePortfolio_ExcludedFromTotalsOnAForeignPortfolio(t *testing.T) {
	s := &mockStore{}
	foreign := testPortfolio(testPortfolioID)
	foreign.UserID = "someone-else"
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(foreign, nil)

	h := newHandler(s)
	_, err := h.UpdatePortfolio(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdatePortfolioRequest{
		Portfolio:  &apiv1.Portfolio{Id: testPortfolioID, ExcludedFromTotals: true},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"excluded_from_totals"}},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	s.AssertNotCalled(t, "UpdatePortfolio", mock.Anything, mock.Anything, mock.Anything)
}

// exclusionRows is one holding per way the stored flag and the asset's current
// verdict can meet, by id, with what a total makes of each.
func exclusionRows() (rows []*entity.Holding, verdicts []*apiv1.Asset, want map[string]bool) {
	want = map[string]bool{}
	add := func(id, verdict string, state entitytest.HoldingState, out bool) {
		state.Source = entity.SourceSync
		rows = append(rows, entitytest.Holding(entity.Holding{ID: id, AssetID: "asset-" + id, AccountID: "acc", Amount: decimal.NewFromInt(1)}, state))
		verdicts = append(verdicts, &apiv1.Asset{Id: "asset-" + id, IdentityVerdict: &verdict})
		want[id] = out
	}
	add("condemned-since-sync", "scam", entitytest.HoldingState{}, true)
	add("cleared-since-sync", "legit", entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByQuarantine}, false)
	add("by-user", "legit", entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByUser}, true)
	add("by-provider", "legit", entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByProvider}, true)
	add("plain", "legit", entitytest.HoldingState{}, false)
	return rows, verdicts, want
}

// TestListHoldings_ExclusionFollowsTheCurrentVerdict: the list answers exclusion
// as the total does, not by the flag the last sync stored, and reads the
// verdicts of a page in one call.
func TestListHoldings_ExclusionFollowsTheCurrentVerdict(t *testing.T) {
	rows, verdicts, want := exclusionRows()
	s := &mockStore{}
	s.On("ListHoldings", mock.Anything, mock.Anything).Return(rows, "", nil)
	md := &mockMDClient{}
	md.On("ListAssets", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.ListAssetsResponse{Assets: verdicts}), nil)

	resp, err := newHandler(s).WithMarketDataClient(md).ListHoldings(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListHoldingsRequest{}))
	require.NoError(t, err)
	got := map[string]bool{}
	for _, hld := range resp.Msg.Holdings {
		got[hld.Id] = hld.Excluded
	}
	assert.Equal(t, want, got)
	md.AssertNumberOfCalls(t, "ListAssets", 1)
}

// TestGetHolding_ExclusionFollowsTheCurrentVerdict: one row read by id says the
// same about itself as the list does.
func TestGetHolding_ExclusionFollowsTheCurrentVerdict(t *testing.T) {
	rows, verdicts, want := exclusionRows()
	for i, row := range rows {
		t.Run(row.ID, func(t *testing.T) {
			s := &mockStore{}
			s.On("GetHolding", mock.Anything, row.ID).Return(row, nil)
			s.On("GetAccount", mock.Anything, "acc").Return(&entity.Account{ID: "acc", UserID: testUserID}, nil)
			md := &mockMDClient{}
			md.On("ListAssets", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.ListAssetsResponse{Assets: verdicts[i : i+1]}), nil).Maybe()

			resp, err := newHandler(s).WithMarketDataClient(md).GetHolding(
				ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetHoldingRequest{Id: row.ID}))
			require.NoError(t, err)
			assert.Equal(t, want[row.ID], resp.Msg.Excluded)
		})
	}
}

// TestListHoldings_UnreadVerdictsFail: a page whose verdicts could not be read
// is an error, not a page of stale flags the heatmap would sum.
func TestListHoldings_UnreadVerdictsFail(t *testing.T) {
	rows, _, _ := exclusionRows()
	s := &mockStore{}
	s.On("ListHoldings", mock.Anything, mock.Anything).Return(rows, "", nil)
	md := &mockMDClient{}
	md.On("ListAssets", mock.Anything, mock.Anything).Return(nil, assert.AnError)

	_, err := newHandler(s).WithMarketDataClient(md).ListHoldings(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListHoldingsRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

func TestListHoldings_PassesOmitExcludedFromTotals(t *testing.T) {
	s := &mockStore{}
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return o.UserID == testUserID && o.OmitExcludedFromTotals
	})).Return([]*entity.Holding{}, "", nil)

	h := newHandler(s)
	_, err := h.ListHoldings(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListHoldingsRequest{
		OmitExcludedFromTotals: true,
	}))
	require.NoError(t, err)
	s.AssertExpectations(t)
}

// TestListHoldings_RejectsEmptyCanonicalAssetID: canonical_asset_id names an
// asset; an explicitly set empty value is not a filter, but the store reads an
// empty string as "no filter" and would answer with every holding. The handler
// refuses it before the read.
func TestListHoldings_RejectsEmptyCanonicalAssetID(t *testing.T) {
	s := &mockStore{}
	// A read that reached the store would return holdings rather than fail.
	s.On("ListHoldings", mock.Anything, mock.Anything).
		Return([]*entity.Holding{testHolding(testHoldingID)}, "", nil)
	h := newHandler(s)

	empty := ""
	_, err := h.ListHoldings(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListHoldingsRequest{
		CanonicalAssetId: &empty,
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	s.AssertNotCalled(t, "ListHoldings")
}

// TestCalculatePortfolioValue_ReportsUnpricedCoverage: a holding with no price
// path stays out of the total, as before, but is now disclosed by count and
// identity. Absence of a quote is not a valuation of zero, and a total that
// silently drops it looks complete when it is not.
func TestCalculatePortfolioValue_ReportsUnpricedCoverage(t *testing.T) {
	const (
		pricedAsset   = "00000000-0000-0000-0000-0000000000a1"
		unpricedAsset = "00000000-0000-0000-0000-0000000000a2"
		scamAsset     = "00000000-0000-0000-0000-0000000000a3"
	)
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{
		{ID: "h1", AssetID: pricedAsset, Amount: decimal.NewFromInt(100000000), Decimals: 8},                                                                          // 1.0, priced
		{ID: "h2", AssetID: unpricedAsset, Amount: decimal.NewFromInt(700000000), Decimals: 8},                                                                        // 7.0, no quote
		entitytest.Holding(entity.Holding{ID: "h3", AssetID: scamAsset, Amount: decimal.NewFromInt(500000000), Decimals: 8}, entitytest.HoldingState{Excluded: true}), // quarantined
	}, "", nil)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, latestIn(pricedAsset, "USD")).Return(connect.NewResponse(&apiv1.Price{Last: "300000000", Decimals: 8, BaseAssetId: "USD"}), nil) // 3.0
	// The FinEx-style case: no direct quote and no traded pair to cross through.
	md.On("GetLatestPrice", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetLatestPriceRequest]) bool {
		return r.Msg.AssetId == unpricedAsset
	})).Return(nil, connect.NewError(connect.CodeNotFound, errors.New("not found")))
	md.On("GetLatestPrice", mock.Anything, latestIn(scamAsset, "USD")).Return(connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD"}), nil) // 1.0
	symbol := "FXUS"
	md.On("ListAssets", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.ListAssetsResponse{Assets: []*apiv1.Asset{
			{Id: scamAsset, IdentityVerdict: strPtr("scam")},
			{Id: unpricedAsset, Symbol: &symbol},
		}}), nil)
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)

	assert.Equal(t, "300", resp.Msg.TotalValueAmount, "only the priced 1.0 × 3.0 counts")
	assert.Equal(t, uint32(1), resp.Msg.ExcludedCount, "quarantine disclosure is unchanged")
	assert.Equal(t, "500", resp.Msg.ExcludedValueAmount)

	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	assert.Equal(t, uint32(1), cov.PricedCount)
	assert.Equal(t, uint32(1), cov.UnpricedCount, "the excluded holding is not counted here: quarantine is a separate axis")
	assert.False(t, cov.UnpricedTruncated)
	require.Len(t, cov.Unpriced, 1)
	assert.Equal(t, "h2", cov.Unpriced[0].HoldingId)
	assert.Equal(t, unpricedAsset, cov.Unpriced[0].AssetId)
	assert.Equal(t, "FXUS", cov.Unpriced[0].Symbol)
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_NO_QUOTE, cov.Unpriced[0].Reason,
		"nothing quoted this asset at all — distinct from a quote we refuse to trust")
}

// TestCalculatePortfolioValue_GatesThinMarket: the MNEP case. A price with no
// market behind it is not a valuation, so the holding leaves the total the same
// way an unquoted one does — disclosed, not written down to zero.
//
// The second half matters as much as the first: an asset the source reports NO
// volume for stays priced. The 11 such assets on dev are mostly Aave receipt
// tokens, real money with no market of their own.
func TestCalculatePortfolioValue_GatesThinMarket(t *testing.T) {
	const (
		liquidAsset  = "00000000-0000-0000-0000-0000000000a1"
		receiptAsset = "00000000-0000-0000-0000-0000000000a2"
		thinAsset    = "00000000-0000-0000-0000-0000000000a3"
	)
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{
		{ID: "h1", AssetID: liquidAsset, Amount: decimal.NewFromInt(100000000), Decimals: 8},    // 1.0
		{ID: "h2", AssetID: receiptAsset, Amount: decimal.NewFromInt(200000000), Decimals: 8},   // 2.0
		{ID: "h3", AssetID: thinAsset, Amount: decimal.NewFromInt(30000000000000), Decimals: 8}, // 300,000 units
	}, "", nil)

	bigVolume := "1500000000000000000" // $15bn — the healthy mode
	thinVolume := "4065500000000"      // $40,655 — MNEP's real 24h volume

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, latestIn(liquidAsset, "USD")).Return(connect.NewResponse(&apiv1.Price{Last: "300000000", Decimals: 8, BaseAssetId: "USD", Volume: &bigVolume}), nil) // 3.0
	md.On("GetLatestPrice", mock.Anything, latestIn(receiptAsset, "USD")).Return(connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD"}), nil)                    // 1.0, no volume reported
	md.On("GetLatestPrice", mock.Anything, latestIn(thinAsset, "USD")).Return(connect.NewResponse(&apiv1.Price{Last: "1391886", Decimals: 8, BaseAssetId: "USD", Volume: &thinVolume}), nil)    // $0.01391886
	symbol := "MNEP"
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("ListAssets", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.ListAssetsResponse{Assets: []*apiv1.Asset{{Id: thinAsset, Symbol: &symbol}}}), nil)

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)

	// 1.0 × 3.0 + 2.0 × 1.0 = 5.00. The 300,000 units × $0.01391886 = $4,175 the
	// gate exists for do not appear anywhere in the total.
	assert.Equal(t, "500", resp.Msg.TotalValueAmount)

	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	assert.Equal(t, uint32(2), cov.PricedCount, "the no-volume receipt token still counts")
	assert.Equal(t, uint32(1), cov.UnpricedCount)
	require.Len(t, cov.Unpriced, 1)
	assert.Equal(t, "h3", cov.Unpriced[0].HoldingId)
	assert.Equal(t, "MNEP", cov.Unpriced[0].Symbol)
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET, cov.Unpriced[0].Reason,
		"the quote existed; what it lacked was a market")
}

// TestCalculatePortfolioValue_FreshCrossBeatsStaleDirect is prod 2026-08-14 in
// miniature: CoinGecko's BTC/USD froze on the 11th behind a 429 while Binance
// kept writing BTC/USDT hourly, and the total showed the frozen number because
// resolution was ordered by path — direct first — rather than by age. Storing
// prices from two sources buys nothing if the read only ever looks at one.
func TestCalculatePortfolioValue_FreshCrossBeatsStaleDirect(t *testing.T) {
	const (
		btc      = "00000000-0000-0000-0000-0000000000b1"
		usdtUUID = "00000000-0000-0000-0000-0000000000d7"
	)
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{{
		ID: testHoldingID, AssetID: btc, Amount: decimal.NewFromInt(100000000), Decimals: 8, // 1.0 BTC
	}}, "", nil)

	stale := timestamppb.New(time.Now().Add(-72 * time.Hour))
	fresh := timestamppb.New(time.Now().Add(-time.Hour))

	md := &mockMDClient{}
	// The asset's freshest print: quoted in USDT, an hour old.
	md.On("GetLatestPrice", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetLatestPriceRequest]) bool {
		return r.Msg.AssetId == btc && r.Msg.BaseAssetId == ""
	})).Return(connect.NewResponse(&apiv1.Price{
		Last: "6369373000000", Decimals: 8, BaseAssetId: usdtUUID, Timestamp: fresh,
	}), nil)
	// A direct USD quote that stopped moving three days ago.
	md.On("GetLatestPrice", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetLatestPriceRequest]) bool {
		return r.Msg.AssetId == btc && r.Msg.BaseAssetId == "USD"
	})).Return(connect.NewResponse(&apiv1.Price{
		Last: "6414600000000", Decimals: 8, BaseAssetId: "USD", Timestamp: stale,
	}), nil)
	md.On("GetLatestPrice", mock.Anything, latestIn(usdtUUID, "USD")).Return(connect.NewResponse(&apiv1.Price{
		Last: "100000000", Decimals: 8, BaseAssetId: "USD", Timestamp: fresh,
	}), nil)

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)

	assert.Equal(t, "6369373", resp.Msg.TotalValueAmount,
		"the hour-old crossed quote, not the three-day-old direct one")
	require.NotNil(t, resp.Msg.Coverage)
	assert.Equal(t, uint32(0), resp.Msg.Coverage.StaleCount,
		"the total rests on a fresh quote, so nothing in it is stale")
	require.NotNil(t, resp.Msg.Coverage.PricesAsOf)
	assert.WithinDuration(t, fresh.AsTime(), resp.Msg.Coverage.PricesAsOf.AsTime(), time.Second,
		"the number is dated by the quote it actually used")
}

// TestCalculatePortfolioValue_ThinGateReadsAnyVolumeBearingQuote: the freshest
// quote is not always the one carrying the evidence. A source may quote a pair
// without measuring it, and marketdepth.Thin reads an absent volume as "no
// claim" — so selecting on freshness alone would let a volume-less row displace
// the one saying "$40,655 a day" and disarm ADR-009 by accident. The gate reads
// every candidate, not just the chosen one.
func TestCalculatePortfolioValue_ThinGateReadsAnyVolumeBearingQuote(t *testing.T) {
	const (
		mnep     = "00000000-0000-0000-0000-0000000000a3"
		usdtUUID = "00000000-0000-0000-0000-0000000000d7"
	)
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{{
		ID: "h1", AssetID: mnep, Amount: decimal.NewFromInt(30000000000000), Decimals: 8, // 300,000 units
	}}, "", nil)

	thinVolume := "4065500000000" // $40,655 — MNEP's real 24h volume
	stale := timestamppb.New(time.Now().Add(-72 * time.Hour))
	fresh := timestamppb.New(time.Now().Add(-time.Hour))

	md := &mockMDClient{}
	// Freshest print, from a source that reports no volume whatsoever.
	md.On("GetLatestPrice", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetLatestPriceRequest]) bool {
		return r.Msg.AssetId == mnep && r.Msg.BaseAssetId == ""
	})).Return(connect.NewResponse(&apiv1.Price{
		Last: "1391886", Decimals: 8, BaseAssetId: usdtUUID, Timestamp: fresh,
	}), nil)
	// Older, and the only row that says anything about the market behind it.
	md.On("GetLatestPrice", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetLatestPriceRequest]) bool {
		return r.Msg.AssetId == mnep && r.Msg.BaseAssetId == "USD"
	})).Return(connect.NewResponse(&apiv1.Price{
		Last: "1391886", Decimals: 8, BaseAssetId: "USD", Volume: &thinVolume, Timestamp: stale,
	}), nil)
	md.On("GetLatestPrice", mock.Anything, latestIn(usdtUUID, "USD")).Return(connect.NewResponse(&apiv1.Price{
		Last: "100000000", Decimals: 8, BaseAssetId: "USD", Timestamp: fresh,
	}), nil)
	symbol := "MNEP"
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("GetAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.Asset{Id: mnep, Symbol: &symbol}), nil)

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)

	assert.Equal(t, "0", resp.Msg.TotalValueAmount, "$4,175 of airdrop stays out of the total")
	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	require.Len(t, cov.Unpriced, 1)
	assert.Equal(t, apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET, cov.Unpriced[0].Reason,
		"a fresher quote with no volume does not overrule an older one that measured the market")
}

// TestCalculatePortfolioValue_UnpricedListIsCapped: the count stays exact while
// the per-holding list is a bounded sample, and a failed asset lookup costs a
// label rather than the whole valuation.
func TestCalculatePortfolioValue_UnpricedListIsCapped(t *testing.T) {
	holdings := make([]*entity.Holding, 0, maxUnpricedDisclosed+3)
	for i := range maxUnpricedDisclosed + 3 {
		holdings = append(holdings, &entity.Holding{
			ID:       fmt.Sprintf("h%d", i),
			AssetID:  fmt.Sprintf("00000000-0000-0000-0000-%012d", i),
			Amount:   decimal.NewFromInt(100000000),
			Decimals: 8,
		})
	}
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return(holdings, "", nil)

	md := &mockMDClient{}
	md.On("GetLatestPrice", mock.Anything, mock.Anything).
		Return(nil, connect.NewError(connect.CodeNotFound, errors.New("not found")))
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("GetAsset", mock.Anything, mock.Anything).
		Return(nil, connect.NewError(connect.CodeNotFound, errors.New("asset gone")))

	h := newHandler(s).WithMarketDataClient(md)
	resp, err := h.CalculatePortfolioValue(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
		PortfolioId: testPortfolioID,
	}))
	require.NoError(t, err)

	cov := resp.Msg.Coverage
	require.NotNil(t, cov)
	assert.Equal(t, uint32(0), cov.PricedCount)
	assert.Equal(t, uint32(maxUnpricedDisclosed+3), cov.UnpricedCount, "the count is exact")
	assert.Len(t, cov.Unpriced, maxUnpricedDisclosed, "the list is capped")
	assert.True(t, cov.UnpricedTruncated)
	assert.Empty(t, cov.Unpriced[0].Symbol, "a failed lookup degrades to no symbol")
	assert.NotEmpty(t, cov.Unpriced[0].AssetId, "the position is still identified")
	assert.Equal(t, "0", resp.Msg.TotalValueAmount, "nothing could be valued")
}

// --- Tests: Stubs return Unimplemented ---

func TestStubs_ReturnUnimplemented(t *testing.T) {
	h := newHandler(&mockStore{})
	ctx := context.Background()

	_, err := h.CalculatePortfolioValue(ctx, connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{}))
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))

	_, err = h.GetPortfolioPerformance(ctx, connect.NewRequest(&apiv1.GetPortfolioPerformanceRequest{}))
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
}

// --- Mock WalletSyncer ---

type mockWalletSyncer struct {
	mock.Mock
}

func (m *mockWalletSyncer) SyncWallet(ctx context.Context, address string, chains []string) ([]entity.WalletBalance, error) {
	args := m.Called(ctx, address, chains)
	if v := args.Get(0); v != nil {
		return v.([]entity.WalletBalance), args.Error(1)
	}
	return nil, args.Error(1)
}

// --- Mock MarketDataClient ---

type mockMDClient struct {
	mock.Mock
	// autoAsset makes FindOrCreateAsset resolve deterministically without an
	// explicit expectation: one asset per normalized symbol, Created only the
	// first time a symbol is seen — the find-vs-create semantics the sync path
	// relies on. Import tests leave it false and mock FindOrCreateAsset directly.
	autoAsset bool
	seenAsset map[string]bool
}

func (m *mockMDClient) CreateAsset(ctx context.Context, req *connect.Request[apiv1.CreateAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	args := m.Called(ctx, req)
	if v := args.Get(0); v != nil {
		return v.(*connect.Response[apiv1.Asset]), args.Error(1)
	}
	return nil, args.Error(1)
}

// GetAsset resolves to a catalogue row echoing the id asked for when no
// expectation is registered. Every valuation now resolves its display currency
// once before pricing anything (quoting.ResolveQuote), and a test about staleness
// or coverage should not have to stub the currency it never mentions. Tests that
// are about GetAsset set an expectation, and it wins.
func (m *mockMDClient) GetAsset(ctx context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	if !m.expects("GetAsset") {
		return connect.NewResponse(&apiv1.Asset{Id: req.Msg.Id}), nil
	}
	args := m.Called(ctx, req)
	if v := args.Get(0); v != nil {
		return v.(*connect.Response[apiv1.Asset]), args.Error(1)
	}
	return nil, args.Error(1)
}

// stubbed reports whether an expectation for method matches these arguments.
func (m *mockMDClient) stubbed(method string, args ...any) bool {
	for _, c := range m.ExpectedCalls {
		if c.Method != method {
			continue
		}
		if _, diffs := c.Arguments.Diff(args); diffs == 0 {
			return true
		}
	}
	return false
}

func (m *mockMDClient) expects(method string) bool {
	for _, c := range m.ExpectedCalls {
		if c.Method == method {
			return true
		}
	}
	return false
}

func (m *mockMDClient) FindOrCreateAsset(ctx context.Context, req *connect.Request[apiv1.FindOrCreateAssetRequest]) (*connect.Response[apiv1.FindOrCreateAssetResponse], error) {
	if m.autoAsset {
		sym := entity.NormalizeSymbol(req.Msg.Symbol)
		if m.seenAsset == nil {
			m.seenAsset = map[string]bool{}
		}
		created := !m.seenAsset[sym]
		m.seenAsset[sym] = true
		return connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
			Asset:   &apiv1.Asset{Id: "asset-" + sym, Symbol: &sym},
			Created: created,
		}), nil
	}
	args := m.Called(ctx, req)
	if v := args.Get(0); v != nil {
		return v.(*connect.Response[apiv1.FindOrCreateAssetResponse]), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockMDClient) ListAssets(ctx context.Context, req *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	if !m.expects("ListAssets") {
		return connect.NewResponse(&apiv1.ListAssetsResponse{}), nil
	}
	args := m.Called(ctx, req)
	if v := args.Get(0); v != nil {
		return v.(*connect.Response[apiv1.ListAssetsResponse]), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockMDClient) GetLatestPrice(ctx context.Context, req *connect.Request[apiv1.GetLatestPriceRequest]) (*connect.Response[apiv1.Price], error) {
	args := m.Called(ctx, req)
	if v := args.Get(0); v != nil {
		return v.(*connect.Response[apiv1.Price]), args.Error(1)
	}
	return nil, args.Error(1)
}

// GetPrices answers each lookup through the GetLatestPrice expectations, the
// way the server answers a batch: NotFound is a lookup without a price, any
// other error fails the batch. Tests keep stubbing pairs, and every stubbed
// pair the batch asked is recorded as a GetLatestPrice call for them to
// inspect.
//
// A pair no expectation matches answers "no price" instead of panicking: a
// batch collects every pair the pricing rule MIGHT read (both directions of a
// rate, say), and a test stubs only the ones its path does read.
func (m *mockMDClient) GetPrices(ctx context.Context, req *connect.Request[apiv1.GetPricesRequest]) (*connect.Response[apiv1.GetPricesResponse], error) {
	resp := &apiv1.GetPricesResponse{}
	for _, l := range req.Msg.GetLookups() {
		if l.From != nil {
			return nil, connect.NewError(connect.CodeUnimplemented, errors.New("mock: windowed lookups are not stubbed"))
		}
		r := &apiv1.PriceLookupResult{Lookup: l}
		single := connect.NewRequest(&apiv1.GetLatestPriceRequest{AssetId: l.GetAssetId(), BaseAssetId: l.GetBaseAssetId()})
		if !m.stubbed("GetLatestPrice", ctx, single) {
			resp.Results = append(resp.Results, r)
			continue
		}
		p, err := m.GetLatestPrice(ctx, single)
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
		case err != nil:
			return nil, err
		default:
			r.Price = p.Msg
		}
		resp.Results = append(resp.Results, r)
	}
	return connect.NewResponse(resp), nil
}

// latestIn matches a price lookup for `asset` that either names `base` or asks
// for the asset's freshest row in any base at all.
//
// Valuation asks the second question first: it selects on freshness, so it wants
// the newest print before it wants a particular pair. For an asset whose only
// row IS in the quote asset both questions have the same answer, which is why
// one expectation serves both.
// assetReq matches the resolution of one asset id, so a catch-all GetAsset stub
// answering for labels does not also answer for the display currency — that one
// has to come back carrying an id.
func assetReq(id string) any {
	return mock.MatchedBy(func(r *connect.Request[apiv1.GetAssetRequest]) bool {
		return r.Msg.Id == id
	})
}

func latestIn(asset, base string) any {
	return mock.MatchedBy(func(r *connect.Request[apiv1.GetLatestPriceRequest]) bool {
		return r.Msg.AssetId == asset && (r.Msg.BaseAssetId == base || r.Msg.BaseAssetId == "")
	})
}

func (m *mockMDClient) ListPriceHistory(ctx context.Context, req *connect.Request[apiv1.ListPriceHistoryRequest]) (*connect.Response[apiv1.ListPriceHistoryResponse], error) {
	args := m.Called(ctx, req)
	if v := args.Get(0); v != nil {
		return v.(*connect.Response[apiv1.ListPriceHistoryResponse]), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockMDClient) FetchExternalPrices(ctx context.Context, req *connect.Request[apiv1.FetchExternalPricesRequest]) (*connect.Response[apiv1.FetchExternalPricesResponse], error) {
	args := m.Called(ctx, req)
	if v := args.Get(0); v != nil {
		return v.(*connect.Response[apiv1.FetchExternalPricesResponse]), args.Error(1)
	}
	return nil, args.Error(1)
}

// TestSyncAccount_ScamVerdictExcludesHolding: a synced token whose asset comes
// back with a scam identity verdict is created as an excluded holding — it keeps
// syncing (no frozen position) but stays out of the sums — while a legit token
// alongside it is included.
func TestSyncAccount_ScamVerdictExcludesHolding(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.AssetID == "asset-scam" && h.Excluded()
	})).Return(&entity.Holding{ID: "h-scam"}, nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.AssetID == "asset-legit" && !h.Excluded()
	})).Return(&entity.Holding{ID: "h-legit"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "USDT", Name: "Fake USDT", Amount: "100", Decimals: 6, ContractAddress: "0xscam", Chain: "eth"},
		{Symbol: "DAI", Name: "Dai", Amount: "100", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
	}, nil)

	md := &mockMDClient{}
	scam, legit := "scam", "legit"
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "USDT"
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-scam", IdentityVerdict: &scam}, Created: true,
	}), nil)
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "DAI"
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-legit", IdentityVerdict: &legit}, Created: true,
	}), nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(2), resp.Msg.HoldingsUpserted)
	s.AssertExpectations(t)
}

// TestSyncAccount_LateVerdictExcludesExistingHolding: an impostor is usually
// unmasked long after its position started syncing — the ticker collision of
// personal-go65 only becomes visible once the genuine asset is listed. Deriving
// excluded on create alone left that row counted forever. The flag is raised,
// never lowered, so a user's own exclusion still survives a resync.
func TestSyncAccount_LateVerdictExcludesExistingHolding(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	impostor := entitytest.Holding(entity.Holding{
		ID:        "h-fake",
		AssetID:   "asset-fake",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("1894544900000"),
		Decimals:  6,
		Chain:     "eth",
	}, entitytest.HoldingState{
		Source:   entity.SourceSync,
		Excluded: false,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{impostor}, "", nil)

	var updatedFields []string
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { updatedFields = args.Get(2).([]string) }).
		Return(&entity.Holding{}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "USDT", Name: "USDT", Amount: "1894544900000", Decimals: 6, ContractAddress: "0x7f1ffe63", Chain: "eth"},
	}, nil)

	md := &mockMDClient{}
	impersonation := "impersonation"
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
			Asset: &apiv1.Asset{Id: "asset-fake", IdentityVerdict: &impersonation},
		}), nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.True(t, impostor.Excluded(), "a quarantine verdict must reach a row that already exists")
	assert.Contains(t, updatedFields, "excluded")
}

// TestSyncAccount_UserExclusionIsNotLowered: a person's exclusion is terminal in
// both directions. A sync may lift what a verdict put there, never what someone
// decided — the same asymmetry that makes a user identity verdict survive a
// rescore. Before the row recorded its author, this had to hold for EVERY
// exclusion, which is why the repaired ones could never come back (personal-8gu1).
func TestSyncAccount_UserExclusionIsNotLowered(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	userExcluded := entitytest.Holding(entity.Holding{
		ID:        "h-dai",
		AssetID:   "asset-DAI",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("100"),
		Decimals:  18,
		Chain:     "eth",
	}, entitytest.HoldingState{
		Source:         entity.SourceSync,
		Excluded:       true,
		ExcludedSource: entity.ExcludedByUser,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{userExcluded}, "", nil)

	var updatedFields []string
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { updatedFields = args.Get(2).([]string) }).
		Return(&entity.Holding{}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "DAI", Amount: "200", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.True(t, userExcluded.Excluded())
	assert.NotContains(t, updatedFields, "excluded", "a legit verdict does not touch a person's decision")
}

// TestSyncAccount_QuarantineExclusionIsReleased is the bug this column exists
// for: an asset repaired back to legit must bring its holding back into the sum
// on the next sync, with nobody remembering the incident. The AAVE case on prod
// 2026-08-07 — counterfeits unbound, asset rescored legit, and the genuine
// position still invisible (personal-8gu1).
func TestSyncAccount_QuarantineExclusionIsReleased(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	for name, source := range map[string]entity.ExclusionSource{
		"excluded by a verdict": entity.ExcludedByQuarantine,
		// A row excluded before the author was recorded. The sync path was the
		// only writer that ever raised the flag on its own, so it reads as the
		// machine's — otherwise every exclusion predating this column stays
		// stranded, which is the whole population the fix is for.
		"excluded before the author was recorded": entity.ExclusionUnrecorded,
	} {
		t.Run(name, func(t *testing.T) {
			repaired := entitytest.Holding(entity.Holding{
				ID:        "h-dai",
				AssetID:   "asset-DAI",
				AccountID: testAccountID,
				Amount:    decimal.RequireFromString("100"),
				Decimals:  18,
				Chain:     "eth",
			}, entitytest.HoldingState{
				Source:         entity.SourceSync,
				Excluded:       true,
				ExcludedSource: source,
			})

			s := &mockStore{}
			s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
			s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{repaired}, "", nil)

			var updated *entity.Holding
			var updatedFields []string
			s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) {
					updated = args.Get(1).(*entity.Holding)
					updatedFields = args.Get(2).([]string)
				}).
				Return(&entity.Holding{}, nil)

			ws := &mockWalletSyncer{}
			ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
				{Symbol: "DAI", Amount: "200", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
			}, nil)

			md := &mockMDClient{autoAsset: true}
			md.On("FetchExternalPrices", mock.Anything, mock.Anything).
				Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

			h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

			_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
				AccountId: testAccountID,
			}))
			require.NoError(t, err)

			require.NotNil(t, updated)
			assert.False(t, updated.Excluded(), "the verdict is gone, so the exclusion goes with it")
			assert.Equal(t, entity.ExclusionUnrecorded, updated.ExcludedSource())
			assert.Contains(t, updatedFields, "excluded")
			assert.Contains(t, updatedFields, "excluded_source")
		})
	}
}

// TestSyncAccount_PricesOnlySyncedAssets: the post-sync price fetch names the
// assets this sync wrote. An unfiltered request would re-price the entire
// catalogue on every sync, which is what exhausted the provider's monthly quota.
func TestSyncAccount_PricesOnlySyncedAssets(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: "h-1"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "DAI", Amount: "100", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
		{Symbol: "WETH", Amount: "200", Decimals: 18, ContractAddress: "0xweth", Chain: "eth"},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	var priced []string
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			req := args.Get(1).(*connect.Request[apiv1.FetchExternalPricesRequest])
			priced = req.Msg.AssetIds
		}).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"asset-DAI", "asset-WETH"}, priced)
	md.AssertNumberOfCalls(t, "FetchExternalPrices", 1)
}

// TestSyncAccount_NoBalancesSkipsPriceFetch: a sync that wrote nothing spends no
// provider quota.
func TestSyncAccount_NoBalancesSkipsPriceFetch(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{}, nil)

	md := &mockMDClient{autoAsset: true}
	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Zero(t, resp.Msg.HoldingsUpserted)
	md.AssertNotCalled(t, "FetchExternalPrices", mock.Anything, mock.Anything)
}

// TestSyncAccount_LargeBalance verifies a uint256 balance that overflows int64 is stored
// losslessly as a decimal string (regression for the bigint storage limit).
func TestSyncAccount_LargeBalance(t *testing.T) {
	// 1000 ETH at 18 decimals = 1e21, well above int64 max (~9.2e18).
	const bigAmount = "1000000000000000000000"

	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	// The created holding must carry the full uint256 string, not a truncated int64.
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.Amount.String() == bigAmount && h.Decimals == 18
	})).Return(&entity.Holding{ID: testHoldingID}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "ETH", Name: "Ethereum", Amount: bigAmount, Decimals: 18},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(1), resp.Msg.AssetsUpserted)
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	s.AssertExpectations(t)
}

// TestSyncAccount_MergeMixedDecimals verifies the same symbol across chains with
// different decimals (USDC is 6 on Ethereum, 18 on BSC) and mixed case is merged by
// real quantity, not by summing raw integers at mismatched scales.
func TestSyncAccount_MergeMixedDecimals(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth,bsc"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	// 1.0 USDC (6 dec) + 2.0 USDC (18 dec) = 3.0 USDC, stored at max decimals (18).
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.Amount.String() == "3000000000000000000" && h.Decimals == 18
	})).Return(&entity.Holding{ID: testHoldingID}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth", "bsc"}).Return([]entity.WalletBalance{
		{Symbol: "usdc", Name: "USD Coin", Amount: "1000000", Decimals: 6},              // 1.0 on Ethereum
		{Symbol: "USDC", Name: "USD Coin", Amount: "2000000000000000000", Decimals: 18}, // 2.0 on BSC
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	// One asset, one holding — the two chain balances collapsed into a single USDC holding.
	assert.Equal(t, int32(1), resp.Msg.AssetsUpserted)
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	s.AssertExpectations(t)
}

// TestSyncAccount_MultipleAddresses covers the UTXO shape: one wallet spread
// over several addresses must report one holding per asset, not one per address.
func TestSyncAccount_MultipleAddresses(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"addresses": "bc1aaa, bc1bbb", "chain": "bitcoin"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	// 0.5 BTC + 1.5 BTC across the two addresses = 2.0 BTC in one holding.
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.Amount.String() == "200000000" && h.Decimals == 8
	})).Return(&entity.Holding{ID: testHoldingID}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "bc1aaa", []string{"bitcoin"}).Return([]entity.WalletBalance{
		{Symbol: "BTC", Name: "Bitcoin", Amount: "50000000", Decimals: 8},
	}, nil)
	ws.On("SyncWallet", mock.Anything, "bc1bbb", []string{"bitcoin"}).Return([]entity.WalletBalance{
		{Symbol: "BTC", Name: "Bitcoin", Amount: "150000000", Decimals: 8},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	ws.AssertExpectations(t)
	s.AssertExpectations(t)
}

// TestSyncAccount_MultipleAddressesPartialFailure: one unreachable address must
// not discard the rest of the wallet, and the error has to say which address
// failed — otherwise a silently shrunk balance looks like a real outflow.
func TestSyncAccount_MultipleAddressesPartialFailure(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"addresses": "bc1good bc1bad", "chain": "bitcoin"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).
		Return(&entity.Holding{ID: testHoldingID}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "bc1good", []string{"bitcoin"}).Return([]entity.WalletBalance{
		{Symbol: "BTC", Name: "Bitcoin", Amount: "50000000", Decimals: 8},
	}, nil)
	ws.On("SyncWallet", mock.Anything, "bc1bad", []string{"bitcoin"}).
		Return([]entity.WalletBalance{}, errors.New("esplora status 503"))

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Errors, 1)
	assert.Contains(t, resp.Msg.Errors[0], "bc1bad")
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted, "the reachable address still syncs")
}

// TestSyncAccount_AddressRequired: both forms absent is a config error, not an
// empty wallet. An account whose addresses field parses to nothing must not be
// treated as a valid single-address account either.
func TestSyncAccount_AddressRequired(t *testing.T) {
	for _, data := range []map[string]string{
		{"chain": "bitcoin"},
		{"addresses": " , ", "chain": "bitcoin"},
	} {
		acct := testAccount(testAccountID)
		acct.Type = entity.AccountTypeWallet
		acct.Data = data

		s := &mockStore{}
		s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)

		h := newHandler(s).WithMarketDataClient(&mockMDClient{}).WithWalletSyncer(&mockWalletSyncer{})

		_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
			AccountId: testAccountID,
		}))
		require.Error(t, err)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
}

// --- Exchange sync ---

type mockExchangeSyncer struct {
	mock.Mock
}

func (m *mockExchangeSyncer) SyncExchange(ctx context.Context) ([]entity.ExchangeBalance, error) {
	args := m.Called(ctx)
	if v := args.Get(0); v != nil {
		return v.([]entity.ExchangeBalance), args.Error(1)
	}
	return nil, args.Error(1)
}

type mockExchangeSource struct {
	syncer entity.ExchangeSyncer
	err    error
}

func (m *mockExchangeSource) ExchangeSyncerForAccount(_ *entity.Account) (entity.ExchangeSyncer, error) {
	return m.syncer, m.err
}

func TestSyncAccount_Exchange(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeExchange
	acct.Data = map[string]string{"provider": "binance", "api_key": "k", "api_secret": "s"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.Amount.String() == "60000000" && h.Decimals == 8 && h.Source() == entity.SourceSync
	})).Return(&entity.Holding{ID: testHoldingID}, nil)

	syncer := &mockExchangeSyncer{}
	syncer.On("SyncExchange", mock.Anything).Return([]entity.ExchangeBalance{
		{Symbol: "BTC", Amount: "60000000", Decimals: 8},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithExchangeSyncerSource(&mockExchangeSource{syncer: syncer})

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(1), resp.Msg.AssetsUpserted)
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	s.AssertExpectations(t)
	syncer.AssertExpectations(t)
}

func TestSyncAccount_ExchangeNoAdapter(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeExchange
	acct.Data = map[string]string{"provider": "unknown"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)

	h := newHandler(s).WithMarketDataClient(&mockMDClient{}).WithExchangeSyncerSource(&mockExchangeSource{syncer: nil})

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// mockWalletSource resolves a wallet syncer per requested chains, standing in
// for the credentials resolver's chain routing.
type mockWalletSource struct {
	syncer entity.WalletSyncer
	err    error

	gotChains []string // chains the handler asked for
}

func (m *mockWalletSource) WalletSyncerFor(_ context.Context, _, _ string, chains []string) (entity.WalletSyncer, error) {
	m.gotChains = chains
	return m.syncer, m.err
}

// TestSyncAccount_NonEVMChainWithoutAdapter is the guard that makes non-EVM
// accounts safe to create before their adapter exists: an unroutable chain must
// fail loudly instead of falling through to the EVM syncer, which would report
// an empty wallet and silently zero out the position.
func TestSyncAccount_NonEVMChainWithoutAdapter(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "1FRMM8...", "chain": "polkadot"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)

	evmSyncer := &mockWalletSyncer{} // wired statically, must never be called
	source := &mockWalletSource{syncer: nil}
	h := newHandler(s).WithMarketDataClient(&mockMDClient{}).
		WithWalletSyncer(evmSyncer).
		WithWalletSyncerSource(source)

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "polkadot", "error must name the chain that could not be routed")
	assert.Equal(t, []string{"polkadot"}, source.gotChains)
	evmSyncer.AssertNotCalled(t, "SyncWallet", mock.Anything, mock.Anything, mock.Anything)
}

// TestSyncAccount_ChainsPassedToSource pins the routing input: the account's
// chain config reaches the resolver verbatim, and "auto" means auto-discovery
// (nil chains), not a chain literally named "auto".
func TestSyncAccount_ChainsPassedToSource(t *testing.T) {
	tests := []struct {
		name       string
		chainData  string
		wantChains []string
	}{
		{"explicit chain list", "eth,base", []string{"eth", "base"}},
		{"auto means discovery", "auto", nil},
		{"empty means discovery", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acct := testAccount(testAccountID)
			acct.Type = entity.AccountTypeWallet
			acct.Data = map[string]string{"address": "0xabc", "chain": tt.chainData}

			s := &mockStore{}
			s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
			s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)

			syncer := &mockWalletSyncer{}
			syncer.On("SyncWallet", mock.Anything, "0xabc", tt.wantChains).
				Return([]entity.WalletBalance{}, nil)

			md := &mockMDClient{}
			md.On("ListAssets", mock.Anything, mock.Anything).
				Return(connect.NewResponse(&apiv1.ListAssetsResponse{}), nil)

			source := &mockWalletSource{syncer: syncer}
			h := newHandler(s).WithMarketDataClient(md).WithWalletSyncerSource(source)

			_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
			require.NoError(t, err)
			assert.Equal(t, tt.wantChains, source.gotChains)
			syncer.AssertExpectations(t)
		})
	}
}

func TestSyncAccount_UnsupportedType(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeBank

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)

	h := newHandler(s).WithMarketDataClient(&mockMDClient{})

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// TestSyncAccount_ManualAccount verifies a manual account reports FailedPrecondition
// ("nothing to sync") — a distinct code from the generic unsupported-type error.
func TestSyncAccount_ManualAccount(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeManual

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)

	h := newHandler(s).WithMarketDataClient(&mockMDClient{})

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

// --- Tests: batch import ---

func manualAccount(id string) *entity.Account {
	a := testAccount(id)
	a.Type = entity.AccountTypeManual
	a.Capabilities = []entity.AccountCapability{entity.CapabilityManualPositions}
	return a
}

func newManualImportHandler() (*Handler, *mockStore) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	md := &mockMDClient{}
	md.On("GetAsset", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.Asset{Id: testAssetID}), nil)
	return newHandler(s).WithMarketDataClient(md), s
}

func TestImportPositions_RequiresManualAccount(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil) // exchange
	h := newHandler(s).WithMarketDataClient(&mockMDClient{})

	_, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		Positions: []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: "1"}},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

// TestImportPositions_DryRunPlan verifies the plan covers create/update/skip
// without a single write, and that a missing asset is reported as would-create.
func TestImportPositions_DryRunPlan(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	existing := testHolding(testHoldingID) // asset testAssetID, amount 100000, decimals 8
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{existing}, "", nil)

	md := &mockMDClient{}
	// ETH: exists -> holding exists with same raw amount -> SKIP is exercised via testAssetID below.
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "BTC" && r.Msg.DryRun
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)
	// NEW: does not exist -> would create.
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "NEW" && r.Msg.DryRun
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Created: true}), nil)

	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Positions: []*apiv1.ImportPositionItem{
			{Symbol: "BTC", Amount: "0.002"}, // raw 200000 != 100000 -> UPDATE
			{Symbol: "NEW", Amount: "5"},     // asset missing -> CREATE + asset_created
		},
	}))
	require.NoError(t, err)
	assert.True(t, resp.Msg.DryRun)
	assert.NotEmpty(t, resp.Msg.ImportId)
	require.Len(t, resp.Msg.Items, 2)

	update := resp.Msg.Items[0]
	assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_UPDATE, update.Action)
	require.NotNil(t, update.PreviousAmount)
	assert.Equal(t, "100000", *update.PreviousAmount)
	assert.Equal(t, "200000", update.Amount)

	created := resp.Msg.Items[1]
	assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_CREATE, created.Action)
	assert.True(t, created.AssetCreated)
	assert.Empty(t, created.AssetId)

	assert.Equal(t, int32(1), resp.Msg.Updated)
	assert.Equal(t, int32(1), resp.Msg.Created)
	assert.Equal(t, int32(1), resp.Msg.AssetsCreated)

	s.AssertNotCalled(t, "CreateHolding")
	s.AssertNotCalled(t, "UpdateHolding")
}

func TestImportPositions_HoldingOnSecondPage(t *testing.T) {
	h, s := newManualImportHandler()
	other := testHolding(testHoldingID2)
	other.AssetID = "01926d35-6a1e-7005-8005-000000000002"
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return o.PageToken == ""
	})).Return([]*entity.Holding{other}, "next", nil).Once()
	s.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool {
		return o.PageToken == "next"
	})).Return([]*entity.Holding{testHolding(testHoldingID)}, "", nil).Once()

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Positions: []*apiv1.ImportPositionItem{{AssetId: strPtr(testAssetID), Amount: "0.002"}},
	}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Items, 1)
	assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_UPDATE, resp.Msg.Items[0].Action)
	s.AssertExpectations(t)
}

func TestImportPositions_DecimalsOnly(t *testing.T) {
	// Both amounts scale to testHolding's raw 100000, so only the decimals change.
	for _, tc := range []struct {
		name     string
		amount   string
		decimals uint32
	}{
		{"fewer", "10", 4},
		{"more", "0.00001", 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s := newManualImportHandler()
			existing := testHolding(testHoldingID)
			s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{existing}, "", nil)
			s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) {
					updated := args.Get(1).(*entity.Holding)
					assert.Equal(t, existing.ID, updated.ID)
					assert.Equal(t, tc.decimals, updated.Decimals)
					assert.Contains(t, args.Get(2), "decimals")
				}).Return(existing, nil).Once()

			resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
				AccountId: testAccountID,
				Positions: []*apiv1.ImportPositionItem{{
					AssetId: strPtr(testAssetID), Amount: tc.amount, Decimals: &tc.decimals,
				}},
			}))
			require.NoError(t, err)
			require.Len(t, resp.Msg.Items, 1)
			assert.Equal(t, existing.Amount.String(), resp.Msg.Items[0].Amount)
			assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_UPDATE, resp.Msg.Items[0].Action)
			s.AssertExpectations(t)
		})
	}
}

// TestImportPositions_CommitStampsProvenance verifies the commit path writes
// holdings with source=llm_import and the batch import_id.
func TestImportPositions_CommitStampsProvenance(t *testing.T) {
	const importID = "01926d35-6a1e-7008-8008-000000000001"
	const newAssetID = "01926d35-6a1e-7005-8005-000000000002"

	s := &mockStore{}
	acct := manualAccount(testAccountID)
	acct.PortfolioID = testPortfolioID
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.Source() == entity.SourceLLMImport &&
			h.ImportID == importID &&
			h.AssetID == newAssetID &&
			h.PortfolioID == testPortfolioID &&
			h.Amount.String() == "500000000" && h.Decimals == 8
	})).Return(testHolding(testHoldingID), nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "DOT" && !r.Msg.DryRun
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: newAssetID}, Created: true}), nil)

	h := newHandler(s).WithMarketDataClient(md)

	iid := importID
	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		ImportId:  &iid,
		Positions: []*apiv1.ImportPositionItem{{Symbol: "DOT", Amount: "5"}},
	}))
	require.NoError(t, err)
	assert.Equal(t, importID, resp.Msg.ImportId)
	assert.Equal(t, int32(1), resp.Msg.Created)
	assert.Equal(t, int32(1), resp.Msg.AssetsCreated)
	s.AssertExpectations(t)
}

// TestImportPositions_PerItemErrors verifies bad items fail individually
// without sinking the batch, including duplicate assets within one batch.
func TestImportPositions_PerItemErrors(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)

	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Positions: []*apiv1.ImportPositionItem{
			{Symbol: "BTC", Amount: "abc"},          // bad amount
			{Symbol: "BTC", Amount: "-1"},           // negative
			{Amount: "1"},                           // no symbol, no asset_id
			{Symbol: "BTC", Amount: "0.0000000001"}, // more digits than decimals=8
			{Symbol: "BTC", Amount: "1"},            // OK
			{Symbol: "BTC", Amount: "2"},            // duplicate asset in batch
		},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(5), resp.Msg.Failed)
	assert.Equal(t, int32(1), resp.Msg.Created)
	for _, idx := range []int{0, 1, 2, 3, 5} {
		assert.NotNil(t, resp.Msg.Items[idx].Error, "item %d should carry an error", idx)
	}
	assert.Nil(t, resp.Msg.Items[4].Error)
}

func TestImportTransactions_DedupAndProvenance(t *testing.T) {
	const importID = "01926d35-6a1e-7008-8008-000000000002"
	at := func(day int) *timestamppb.Timestamp {
		return timestamppb.New(time.Date(2026, 7, day, 0, 0, 0, 0, time.UTC))
	}
	deposit := func(amount string) []*apiv1.ImportLedgerLeg {
		return []*apiv1.ImportLedgerLeg{{
			Symbol: strPtr("BTC"), Amount: amount,
			Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL,
		}}
	}
	storedLeg := []entity.LedgerLeg{{AssetID: testAssetID, Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal,
		Amount: decimal.NewFromInt(500), Decimals: 2}} // 5 BTC at another scale

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return([]*entity.LedgerEvent{
		{ID: testTxID, AccountID: testAccountID, Kind: entity.LedgerKindDeposit, ExecutedAt: at(1).AsTime(),
			ExternalRef: "ext-1", Source: string(entity.SourceLLMImport), Legs: storedLeg},
		{ID: testTxID, AccountID: testAccountID, Kind: entity.LedgerKindDeposit, ExecutedAt: at(1).AsTime(),
			Source: string(entity.SourceLLMImport), Legs: storedLeg},
		// Another source's ref does not stop an import of the same ref.
		{ID: testTxID, AccountID: testAccountID, Kind: entity.LedgerKindDeposit, ExecutedAt: at(1).AsTime(),
			ExternalRef: "ext-3", Source: entity.LedgerSyncSource("binance"), Legs: storedLeg},
	}, "", nil)
	s.On("CreateLedgerEvent", mock.Anything, mock.MatchedBy(func(e *entity.LedgerEvent) bool {
		return e.Source == string(entity.SourceLLMImport) && e.ImportID == importID && e.AccountID == testAccountID &&
			e.Kind == entity.LedgerKindDeposit && len(e.Legs) == 1 && e.Legs[0].Amount.String() == "700000000" &&
			(e.ExternalRef == "ext-2" || e.ExternalRef == "ext-3")
	})).Return(&entity.LedgerEvent{ID: "01926d35-6a1e-7006-8006-000000000009"}, nil).Twice()

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.DryRun // ledger import never creates assets
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)

	h := newHandler(s).WithMarketDataClient(md)

	iid := importID
	kind := apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT
	resp, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		ImportId:  &iid,
		Transactions: []*apiv1.ImportTransactionItem{
			// Duplicate by external_ref -> SKIP, even with different contents.
			{Kind: kind, ExecutedAt: at(9), ExternalRef: strPtr("ext-1"), Legs: deposit("9")},
			// No ref, same kind, time and legs -> SKIP by the heuristic.
			{Kind: kind, ExecutedAt: at(1), Legs: deposit("5")},
			// New ref -> CREATE with provenance.
			{Kind: kind, ExecutedAt: at(2), ExternalRef: strPtr("ext-2"), Legs: deposit("7")},
			// Same ref again in the batch -> SKIP.
			{Kind: kind, ExecutedAt: at(2), ExternalRef: strPtr("ext-2"), Legs: deposit("7")},
			// A ref only a sync has -> CREATE.
			{Kind: kind, ExecutedAt: at(2), ExternalRef: strPtr("ext-3"), Legs: deposit("7")},
		},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(3), resp.Msg.Skipped, "%v", resp.Msg.Items)
	assert.Equal(t, int32(2), resp.Msg.Created)
	assert.Equal(t, int32(0), resp.Msg.Failed)
	assert.Equal(t, "01926d35-6a1e-7006-8006-000000000009", resp.Msg.Items[2].GetEventId())
	s.AssertExpectations(t)
}

func TestImportTransactions_RepeatedWithoutRef(t *testing.T) {
	deposit := func() *apiv1.ImportTransactionItem {
		return &apiv1.ImportTransactionItem{
			Kind:       apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT,
			ExecutedAt: timestamppb.New(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)),
			Legs: []*apiv1.ImportLedgerLeg{
				{AssetId: strPtr(testAssetID), Amount: "5",
					Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL},
				{AssetId: strPtr(testAssetID), Amount: "0.1",
					Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_OUT, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_FEE},
			},
		}
	}
	for _, tc := range []struct {
		name    string
		reverse bool
	}{
		{"identical", false},
		{"reversed legs", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s := newManualImportHandler()
			s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return(nil, "", nil)
			s.On("CreateLedgerEvent", mock.Anything, mock.Anything).Return(&entity.LedgerEvent{ID: testTxID}, nil)
			first, second := deposit(), deposit()
			if tc.reverse {
				slices.Reverse(second.Legs)
			}

			resp, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
				AccountId:    testAccountID,
				Transactions: []*apiv1.ImportTransactionItem{first, second},
			}))
			require.NoError(t, err)
			require.Len(t, resp.Msg.Items, 2)
			assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_CREATE, resp.Msg.Items[0].Action)
			assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_SKIP, resp.Msg.Items[1].Action)
			s.AssertNumberOfCalls(t, "CreateLedgerEvent", 1)
		})
	}
}

func TestImportTransactions_MatchOnSecondPage(t *testing.T) {
	h, s := newManualImportHandler()
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	deposit := func(amount int64) *entity.LedgerEvent {
		return &entity.LedgerEvent{
			AccountID: testAccountID, Kind: entity.LedgerKindDeposit, ExecutedAt: at,
			Source: string(entity.SourceLLMImport),
			Legs: []entity.LedgerLeg{{AssetID: testAssetID, Amount: decimal.NewFromInt(amount),
				Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal}},
		}
	}
	s.On("ListLedgerEvents", mock.Anything, mock.MatchedBy(func(o ListLedgerOpts) bool {
		return o.PageToken == ""
	})).Return([]*entity.LedgerEvent{deposit(4)}, "next", nil).Once()
	s.On("ListLedgerEvents", mock.Anything, mock.MatchedBy(func(o ListLedgerOpts) bool {
		return o.PageToken == "next"
	})).Return([]*entity.LedgerEvent{deposit(5)}, "", nil).Once()

	resp, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Transactions: []*apiv1.ImportTransactionItem{{
			Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT, ExecutedAt: timestamppb.New(at),
			Legs: []*apiv1.ImportLedgerLeg{{AssetId: strPtr(testAssetID), Amount: "5",
				Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL}},
		}},
	}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Items, 1)
	assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_SKIP, resp.Msg.Items[0].Action)
	s.AssertExpectations(t)
}

// TestImportTransactions_HeuristicOnlyWithoutRef: an item that carries an
// external_ref is new when the ref is, even if an unreferenced event with the
// same contents exists — the ref says it is a separate event.
func TestImportTransactions_HeuristicOnlyWithoutRef(t *testing.T) {
	executedAt := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return([]*entity.LedgerEvent{{
		ID: testTxID, AccountID: testAccountID, Kind: entity.LedgerKindDeposit, ExecutedAt: executedAt,
		Source: string(entity.SourceLLMImport),
		Legs: []entity.LedgerLeg{{AssetID: testAssetID, Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal,
			Amount: decimal.NewFromInt(500000000), Decimals: 8}},
	}}, "", nil)
	md := &mockMDClient{}
	md.On("GetAsset", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.Asset{Id: testAssetID}), nil)

	resp, err := newHandler(s).WithMarketDataClient(md).ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Transactions: []*apiv1.ImportTransactionItem{{
			Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT, ExecutedAt: timestamppb.New(executedAt), ExternalRef: strPtr("ext-9"),
			Legs: []*apiv1.ImportLedgerLeg{{AssetId: strPtr(testAssetID), Amount: "5",
				Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL}},
		}},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.Created, "%v", resp.Msg.Items)
	s.AssertNotCalled(t, "CreateLedgerEvent", mock.Anything, mock.Anything)
}

// TestImportTransactions_InvalidItemsFail: what the ledger cannot record fails
// its own item, and the rest of the batch is still planned.
func TestImportTransactions_InvalidItemsFail(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return([]*entity.LedgerEvent{}, "", nil)
	md := &mockMDClient{}
	md.On("GetAsset", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.Asset{Id: testAssetID}), nil)

	now := timestamppb.Now()
	leg := func(amount string, dir apiv1.LedgerLegDirection) *apiv1.ImportLedgerLeg {
		return &apiv1.ImportLedgerLeg{AssetId: strPtr(testAssetID), Amount: amount, Direction: dir, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL}
	}
	in := apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN
	trade := apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRADE
	resp, err := newHandler(s).WithMarketDataClient(md).ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Transactions: []*apiv1.ImportTransactionItem{
			{ExecutedAt: now, Legs: []*apiv1.ImportLedgerLeg{leg("1", in)}},                        // no kind
			{Kind: trade, Legs: []*apiv1.ImportLedgerLeg{leg("1", in)}},                            // no executed_at
			{Kind: trade, ExecutedAt: now},                                                         // no legs
			{Kind: trade, ExecutedAt: now, Legs: []*apiv1.ImportLedgerLeg{leg("-1", in)}},          // negative
			{Kind: trade, ExecutedAt: now, Legs: []*apiv1.ImportLedgerLeg{leg("0.000000001", in)}}, // finer than decimals
			{Kind: trade, ExecutedAt: now, Legs: []*apiv1.ImportLedgerLeg{leg("1", 0)}},            // no direction
			{Kind: trade, ExecutedAt: now, Legs: []*apiv1.ImportLedgerLeg{leg("1", in)}},           // valid
		},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(6), resp.Msg.Failed, "%v", resp.Msg.Items)
	assert.Equal(t, int32(1), resp.Msg.Created)
	assert.Nil(t, resp.Msg.Items[6].Error)
}

func TestImportTransactions_UnknownAssetFailsItem(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return([]*entity.LedgerEvent{}, "", nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Created: true}), nil) // not found

	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Transactions: []*apiv1.ImportTransactionItem{{
			Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRADE, ExecutedAt: timestamppb.Now(),
			Legs: []*apiv1.ImportLedgerLeg{{Symbol: strPtr("GHOST"), Amount: "1",
				Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL}},
		}},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.Failed)
	require.NotNil(t, resp.Msg.Items[0].Error)
	assert.Contains(t, *resp.Msg.Items[0].Error, "not found")
	s.AssertNotCalled(t, "CreateLedgerEvent", mock.Anything, mock.Anything)
}

// TestImportTransactions_UnknownAssetIdFailsItem: an explicit asset_id the
// catalogue does not hold fails its own item, as the symbol path does, so the
// not-found sentinel only adds words to the message and changes nothing else.
func TestImportTransactions_UnknownAssetIdFailsItem(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return([]*entity.LedgerEvent{}, "", nil)

	md := &mockMDClient{}
	md.On("GetAsset", mock.Anything, mock.Anything).
		Return(nil, connect.NewError(connect.CodeNotFound, errors.New("asset not found")))

	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Transactions: []*apiv1.ImportTransactionItem{{
			Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_WITHDRAWAL, ExecutedAt: timestamppb.Now(),
			Legs: []*apiv1.ImportLedgerLeg{{AssetId: strPtr(testAssetID), Amount: "1",
				Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_OUT, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL}},
		}},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.Failed)
	require.NotNil(t, resp.Msg.Items[0].Error)
	assert.Contains(t, *resp.Msg.Items[0].Error, "asset not found")
	s.AssertNotCalled(t, "CreateLedgerEvent", mock.Anything, mock.Anything)
}

// TestImportTransactions_CatalogueRefusalReadsAsNotFound: since personal-a483 a
// non-admin's lookup of a missing asset is refused where a dry run would say
// "would create". This import never creates, so the item reads as not found
// rather than as a permission it never asked for.
func TestImportTransactions_CatalogueRefusalReadsAsNotFound(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return([]*entity.LedgerEvent{}, "", nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(nil, connect.NewError(connect.CodePermissionDenied, errors.New("adding an asset to the catalogue is admin-only")))

	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Transactions: []*apiv1.ImportTransactionItem{{
			Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRADE, ExecutedAt: timestamppb.Now(),
			Legs: []*apiv1.ImportLedgerLeg{{Symbol: strPtr("GHOST"), Amount: "1",
				Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN, Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL}},
		}},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.Failed)
	require.NotNil(t, resp.Msg.Items[0].Error)
	assert.Contains(t, *resp.Msg.Items[0].Error, "GHOST not found")
	assert.NotContains(t, *resp.Msg.Items[0].Error, "admin-only")
}

// TestImportPositions_CatalogueRefusalFailsTheItemInThePlan: a non-admin's new
// ticker fails its own item already in the dry run, names why, and leaves the
// rest of the batch alone (personal-a483).
func TestImportPositions_CatalogueRefusalFailsTheItemInThePlan(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "BTC"
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "NEWIPO"
	})).Return(nil, connect.NewError(connect.CodePermissionDenied, errors.New("adding an asset to the catalogue is admin-only")))

	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Positions: []*apiv1.ImportPositionItem{
			{Symbol: "BTC", Amount: "1"},
			{Symbol: "NEWIPO", Amount: "5"},
		},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.Created)
	assert.Equal(t, int32(1), resp.Msg.Failed)
	assert.Zero(t, resp.Msg.AssetsCreated)
	require.NotNil(t, resp.Msg.Items[1].Error)
	assert.Contains(t, *resp.Msg.Items[1].Error, "admin-only")
}

func strPtr(s string) *string { return &s }

// --- Tests: full-snapshot reconcile ---

// TestImportPositions_FullSnapshotPlan verifies reconcile mode: holdings absent
// from the batch are planned as DELETE, excluded holdings are never touched,
// and a dry run performs no writes.
func TestImportPositions_FullSnapshotPlan(t *testing.T) {
	const absentAssetID = "01926d35-6a1e-7005-8005-00000000000a"
	const excludedAssetID = "01926d35-6a1e-7005-8005-00000000000b"

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)

	kept := testHolding(testHoldingID) // asset testAssetID, present in the batch
	absent := testHolding(testHoldingID2)
	absent.AssetID = absentAssetID
	excluded := testHolding("01926d35-6a1e-7004-8004-000000000003")
	excluded.AssetID = excludedAssetID
	excluded.SetExcluded(true, entity.ExclusionUnrecorded)
	s.On("ListHoldings", mock.Anything, mock.Anything).
		Return([]*entity.Holding{kept, absent, excluded}, "", nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)
	sym := "GONE"
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("GetAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.GetAssetRequest]) bool {
		return r.Msg.Id == absentAssetID
	})).Return(connect.NewResponse(&apiv1.Asset{Id: absentAssetID, Symbol: &sym}), nil)

	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId:    testAccountID,
		DryRun:       true,
		FullSnapshot: true,
		Positions:    []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: "0.001"}}, // matches kept exactly
	}))
	require.NoError(t, err)
	assert.False(t, resp.Msg.DeletionsSuppressed)
	assert.Equal(t, int32(1), resp.Msg.Skipped)
	assert.Equal(t, int32(1), resp.Msg.Deleted)
	require.Len(t, resp.Msg.Items, 2)

	del := resp.Msg.Items[1]
	assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_DELETE, del.Action)
	assert.Equal(t, absentAssetID, del.AssetId)
	assert.Equal(t, "GONE", del.Symbol)
	require.NotNil(t, del.PreviousAmount)
	assert.Equal(t, "100000", *del.PreviousAmount)

	s.AssertNotCalled(t, "DeleteHolding")
}

func TestImportPositions_FullSnapshotCommitDeletes(t *testing.T) {
	const absentAssetID = "01926d35-6a1e-7005-8005-00000000000a"

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	absent := testHolding(testHoldingID2)
	absent.AssetID = absentAssetID
	s.On("ListHoldings", mock.Anything, mock.Anything).
		Return([]*entity.Holding{testHolding(testHoldingID), absent}, "", nil)
	s.On("DeleteHolding", mock.Anything, testHoldingID2).Return(nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)
	md.On("GetAsset", mock.Anything, assetReq("USD")).
		Return(connect.NewResponse(&apiv1.Asset{Id: "USD", Symbol: strPtr("USD")}), nil).Maybe()
	md.On("GetAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.Asset{Id: absentAssetID}), nil)

	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId:    testAccountID,
		FullSnapshot: true,
		Positions:    []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: "0.001"}},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.Deleted)
	s.AssertExpectations(t)
}

// TestImportPositions_FullSnapshotSuppressedOnFailure verifies the safety
// guard: any failed batch item suppresses deletions entirely — a partially
// parsed export must not close positions it merely failed to mention.
func TestImportPositions_FullSnapshotSuppressedOnFailure(t *testing.T) {
	const absentAssetID = "01926d35-6a1e-7005-8005-00000000000a"

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	absent := testHolding(testHoldingID2)
	absent.AssetID = absentAssetID
	s.On("ListHoldings", mock.Anything, mock.Anything).
		Return([]*entity.Holding{absent}, "", nil)

	h := newHandler(s).WithMarketDataClient(&mockMDClient{})

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId:    testAccountID,
		FullSnapshot: true, // commit mode — deletions would be real
		Positions:    []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: "not-a-number"}},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.Failed)
	assert.True(t, resp.Msg.DeletionsSuppressed)
	assert.Equal(t, int32(0), resp.Msg.Deleted)
	s.AssertNotCalled(t, "DeleteHolding")
}

// TestSyncAccount_SplitsPositionsByChain: the same token on two chains is two
// positions. Collapsing them by asset_id destroyed the only record of where an
// amount sits, and summed quantities across mismatched decimals on the way —
// USDC is 6 decimals on Ethereum and 18 on BSC, and the merged row was stored
// at whichever scale happened to be larger. Two addresses on the SAME chain
// still merge: that is one place.
func TestSyncAccount_SplitsPositionsByChain(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth,base"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)

	created := map[string]*entity.Holding{}
	s.On("CreateHolding", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			h := args.Get(1).(*entity.Holding)
			created[h.Chain] = h
		}).
		Return(&entity.Holding{ID: "h-1"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth", "base"}).Return([]entity.WalletBalance{
		{Symbol: "USDC", Amount: "1000000", Decimals: 6, ContractAddress: "0xusdc", Chain: "eth"},
		{Symbol: "USDC", Amount: "3000000", Decimals: 6, ContractAddress: "0xusdc", Chain: "eth"},
		{Symbol: "USDC", Amount: "7000000000000000000", Decimals: 18, ContractAddress: "0xusdc", Chain: "base"},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(2), resp.Msg.HoldingsUpserted, "one row per chain, not one summed row")

	require.Contains(t, created, "eth")
	require.Contains(t, created, "base")
	assert.Equal(t, "4000000", created["eth"].Amount.String(), "same chain, two addresses: merged")
	assert.Equal(t, uint32(6), created["eth"].Decimals)
	assert.Equal(t, "7000000000000000000", created["base"].Amount.String(), "the 18-decimal chain keeps its own scale")
	assert.Equal(t, uint32(18), created["base"].Decimals)
}

// TestSyncAccount_AdoptsPreChainHolding: rows written before positions carried a
// chain are one summed row per asset with an empty chain. The first chain seen
// adopts that row — keeping its id, portfolio and manual excluded override —
// instead of leaving it beside the new per-chain rows, where it would double the
// position until someone deleted it by hand.
func TestSyncAccount_AdoptsPreChainHolding(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth,base"}

	legacy := entitytest.Holding(entity.Holding{
		ID:        "h-legacy",
		AssetID:   "asset-USDC",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("4000000"),
		Decimals:  6,
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{legacy}, "", nil)

	var updated *entity.Holding
	var updatedFields []string
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			updated = args.Get(1).(*entity.Holding)
			updatedFields = args.Get(2).([]string)
		}).
		Return(&entity.Holding{ID: "h-legacy"}, nil)

	var createdChains []string
	s.On("CreateHolding", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			createdChains = append(createdChains, args.Get(1).(*entity.Holding).Chain)
		}).
		Return(&entity.Holding{ID: "h-new"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth", "base"}).Return([]entity.WalletBalance{
		{Symbol: "USDC", Amount: "1000000", Decimals: 6, ContractAddress: "0xusdc", Chain: "eth"},
		{Symbol: "USDC", Amount: "3000000", Decimals: 6, ContractAddress: "0xusdc", Chain: "base"},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(2), resp.Msg.HoldingsUpserted)

	require.NotNil(t, updated, "the pre-chain row must be reused, not orphaned")
	assert.Equal(t, "h-legacy", updated.ID)
	assert.Equal(t, "eth", updated.Chain, "the first chain seen adopts the row")
	assert.Contains(t, updatedFields, "chain")
	assert.Equal(t, "1000000", updated.Amount.String())
	assert.Equal(t, []string{"base"}, createdChains, "only the remaining chain becomes a new row")
}

// TestSyncAccount_SplitsPositionsByLiquidity: staked and spendable value on one
// chain is one asset in two states, and only one of them answers "how much can
// I use this month". Merging them is the same loss as merging two chains — the
// runway question cannot be reconstructed from the total afterwards.
func TestSyncAccount_SplitsPositionsByLiquidity(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "cosmos1abc", "chain": "cosmos"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)

	created := map[entity.Liquidity]*entity.Holding{}
	s.On("CreateHolding", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			h := args.Get(1).(*entity.Holding)
			created[h.Liquidity] = h
		}).
		Return(&entity.Holding{ID: "h-1"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "cosmos1abc", []string{"cosmos"}).Return([]entity.WalletBalance{
		{Symbol: "ATOM", Amount: "1000000", Decimals: 6, Chain: "cosmos", Liquidity: entity.LiquidityLiquid},
		{Symbol: "ATOM", Amount: "7000000", Decimals: 6, Chain: "cosmos", Liquidity: entity.LiquidityStaked},
		{Symbol: "ATOM", Amount: "500000", Decimals: 6, Chain: "cosmos", Liquidity: entity.LiquidityUnbonding},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(3), resp.Msg.HoldingsUpserted)

	require.Len(t, created, 3)
	assert.Equal(t, "1000000", created[entity.LiquidityLiquid].Amount.String())
	assert.Equal(t, "7000000", created[entity.LiquidityStaked].Amount.String())
	assert.Equal(t, "500000", created[entity.LiquidityUnbonding].Amount.String())
	for _, hld := range created {
		assert.Equal(t, "cosmos", hld.Chain, "the chain is the same; only the state differs")
	}
}

// TestSyncAccount_AdoptsPreDimensionHolding: the pre-chain, pre-liquidity row is
// adopted by the first position of that asset, not left beside the new ones.
// Same guard as the chain case, now that the key carries a second dimension.
func TestSyncAccount_AdoptsPreDimensionHolding(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "cosmos1abc", "chain": "cosmos"}

	legacy := entitytest.Holding(entity.Holding{
		ID:        "h-legacy",
		AssetID:   "asset-ATOM",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("8000000"),
		Decimals:  6,
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{legacy}, "", nil)

	var updated *entity.Holding
	var updatedFields []string
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			updated = args.Get(1).(*entity.Holding)
			updatedFields = args.Get(2).([]string)
		}).
		Return(&entity.Holding{ID: "h-legacy"}, nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: "h-new"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "cosmos1abc", []string{"cosmos"}).Return([]entity.WalletBalance{
		{Symbol: "ATOM", Amount: "1000000", Decimals: 6, Chain: "cosmos", Liquidity: entity.LiquidityLiquid},
		{Symbol: "ATOM", Amount: "7000000", Decimals: 6, Chain: "cosmos", Liquidity: entity.LiquidityStaked},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)

	require.NotNil(t, updated)
	assert.Equal(t, "h-legacy", updated.ID)
	assert.Equal(t, entity.LiquidityLiquid, updated.Liquidity)
	assert.Equal(t, "cosmos", updated.Chain)
	assert.Contains(t, updatedFields, "liquidity")
	assert.Equal(t, "1000000", updated.Amount.String())
}

// TestSyncAccount_AdoptsImportedPreDimensionHolding: provenance is not a filter
// for adoption. Before positions carried dimensions, sync refreshed whatever row
// it found for the asset, imported ones included. Skipping those would leave the
// imported row beside the new per-chain ones and double the position — which is
// exactly what happened on dev: an llm_import row of 66.54 ATOM next to a fresh
// 21.84 liquid + 45.00 staked.
func TestSyncAccount_AdoptsImportedPreDimensionHolding(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "cosmos1abc", "chain": "cosmos"}

	imported := entitytest.Holding(entity.Holding{
		ID:        "h-imported",
		AssetID:   "asset-ATOM",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("66542752"),
		Decimals:  6,
	}, entitytest.HoldingState{
		Source: entity.SourceLLMImport,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{imported}, "", nil)

	var updated *entity.Holding
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { updated = args.Get(1).(*entity.Holding) }).
		Return(&entity.Holding{ID: "h-imported"}, nil)
	createdCount := 0
	s.On("CreateHolding", mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { createdCount++ }).
		Return(&entity.Holding{ID: "h-new"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "cosmos1abc", []string{"cosmos"}).Return([]entity.WalletBalance{
		{Symbol: "ATOM", Amount: "21835346", Decimals: 6, Chain: "cosmos", Liquidity: entity.LiquidityLiquid},
		{Symbol: "ATOM", Amount: "45000000", Decimals: 6, Chain: "cosmos", Liquidity: entity.LiquidityStaked},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)

	require.NotNil(t, updated, "the imported row is reused, not left to double the position")
	assert.Equal(t, "h-imported", updated.ID)
	assert.Equal(t, entity.SourceLLMImport, updated.Source(), "provenance is not rewritten")
	assert.NotNil(t, updated.SyncedAt, "the adopted row is now the sync's to refresh")
	assert.Equal(t, "21835346", updated.Amount.String())
	assert.Equal(t, 1, createdCount, "only the second state becomes a new row")
}

// TestSyncAccount_FailedRowAbortsTheSnapshot: a holding that will not write used
// to be collected into Errors while the rows around it were committed, so the
// account ended up carrying part of one sync and part of another. A snapshot is
// written whole or not at all — the previous one is at least coherent.
func TestSyncAccount_FailedRowAbortsTheSnapshot(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.AssetID == "asset-ok"
	})).Return(&entity.Holding{ID: "h-ok"}, nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.AssetID == "asset-bad"
	})).Return(nil, errors.New("numeric field overflow"))

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "DAI", Amount: "100", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
		{Symbol: "WETH", Amount: "100", Decimals: 18, ContractAddress: "0xweth", Chain: "eth"},
	}, nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "DAI"
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-ok"}, Created: true,
	}), nil)
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "WETH"
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-bad"}, Created: true,
	}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.Error(t, err, "the sync fails rather than reporting a partial success")
	assert.Contains(t, err.Error(), "create holding for asset asset-bad")

	// No price fetch: there is no committed snapshot to price, and the provider
	// quota is monthly.
	md.AssertNotCalled(t, "FetchExternalPrices", mock.Anything, mock.Anything)
}

// TestSyncAccount_SurvivesCallerCancellation: the caller's deadline is not the
// operation's. The browser sends a blanket 10s fetch timeout while a heavy sync
// takes ~22s, and prod 2026-07-25 shows what inheriting it costs — cancellation
// landing inside the write. The sync now runs on syncTimeout, so a client
// hanging up stops nothing that is already underway.
func TestSyncAccount_SurvivesCallerCancellation(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: "h-1"}, nil)

	// Every leg of the sync asserts it was handed a live context.
	var seen []string
	requireLive := func(stage string) func(mock.Arguments) {
		return func(args mock.Arguments) {
			seen = append(seen, stage)
			assert.NoError(t, args.Get(0).(context.Context).Err(), "%s ran on a dead context", stage)
		}
	}

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).
		Run(requireLive("fetch")).
		Return([]entity.WalletBalance{
			{Symbol: "DAI", Amount: "100", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
		}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Run(requireLive("price")).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	// The caller is already gone when the handler starts, which is the worst
	// case of the browser hanging up mid-call.
	ctx, cancel := context.WithCancel(ctxWithUser(testUserID))
	cancel()

	resp, err := h.SyncAccount(ctx, connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	assert.Equal(t, []string{"fetch", "price"}, seen)
	s.AssertExpectations(t)
}

// TestSyncAccount_ZeroesVanishedHolding: sync used to only ever write the rows
// the provider returned, so a sold position kept its last amount forever and
// read as a live holding that merely stopped moving. Dev 2026-08-02: 563.99 USDT
// sold on 07-07 still counted as $564 of a $6917 portfolio.
func TestSyncAccount_ZeroesVanishedHolding(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	kept := entitytest.Holding(entity.Holding{
		ID:        "h-dai",
		AssetID:   "asset-DAI",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("100"),
		Decimals:  18,
		Chain:     "eth",
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	})
	sold := entitytest.Holding(entity.Holding{
		ID:        "h-usdt",
		AssetID:   "asset-USDT",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("563993463"),
		Decimals:  6,
		Chain:     "eth",
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{kept, sold}, "", nil)

	updated := map[string]decimal.Decimal{}
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			hld := args.Get(1).(*entity.Holding)
			updated[hld.ID] = hld.Amount
		}).
		Return(&entity.Holding{}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "DAI", Amount: "200", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	assert.Equal(t, int32(1), resp.Msg.HoldingsZeroed)

	assert.Equal(t, "200", updated["h-dai"].String(), "the returned position is refreshed")
	require.Contains(t, updated, "h-usdt", "the vanished position must be written, not skipped")
	assert.True(t, updated["h-usdt"].IsZero(), "a position the provider no longer reports is gone, not unchanged")
}

// TestSyncAccount_UnstorableBalanceDoesNotBlockRemoval: a balance with neither a
// symbol nor a contract cannot be stored and cannot be an existing row either, so
// dropping it is a filter rather than a failed observation. It used to fail
// resolution instead, and one such balance on dev's 'hot' wallet kept the whole
// account from ever shedding a position sold in July (personal-bjvc).
func TestSyncAccount_UnstorableBalanceDoesNotBlockRemoval(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	sold := entitytest.Holding(entity.Holding{
		ID:        "h-usdt",
		AssetID:   "asset-USDT",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("563993463"),
		Decimals:  6,
		Chain:     "eth",
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{sold}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: "h-dai"}, nil)
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).Return(&entity.Holding{}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "DAI", Amount: "100", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
		{Symbol: "", Amount: "42", Decimals: 18, Chain: "eth"},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors, "an unstorable balance is filtered, not failed")
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	assert.Equal(t, int32(1), resp.Msg.HoldingsZeroed, "the sold position still goes")
	assert.True(t, sold.Amount.IsZero())
}

// TestSyncAccount_PartialFetchKeepsVanishedHoldings: a chain that failed reports
// no balances, which looks exactly like a chain whose balances are gone. Removal
// is only allowed on a snapshot that came back whole.
func TestSyncAccount_PartialFetchKeepsVanishedHoldings(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"addresses": "bc1good bc1bad", "chain": "bitcoin"}

	stale := entitytest.Holding(entity.Holding{
		ID:        "h-ltc",
		AssetID:   "asset-LTC",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("100000000"),
		Decimals:  8,
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{stale}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: "h-btc"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "bc1good", []string{"bitcoin"}).Return([]entity.WalletBalance{
		{Symbol: "BTC", Amount: "50000000", Decimals: 8},
	}, nil)
	ws.On("SyncWallet", mock.Anything, "bc1bad", []string{"bitcoin"}).
		Return([]entity.WalletBalance{}, errors.New("esplora status 503"))

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Errors, 1)
	assert.Equal(t, int32(0), resp.Msg.HoldingsZeroed)
	s.AssertNotCalled(t, "UpdateHolding", mock.Anything, mock.Anything, mock.Anything)
	assert.Equal(t, "100000000", stale.Amount.String(), "an unreachable address is not an emptied wallet")
}

// TestSyncAccount_EmptySnapshotKeepsHoldings: an adapter that returns nothing
// and reports no error is the one case where "gone" and "not answered" cannot be
// told apart. Reading it as an emptied account would wipe the whole snapshot in
// one sync, so the rows survive and the caller is told why.
func TestSyncAccount_EmptySnapshotKeepsHoldings(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	existing := entitytest.Holding(entity.Holding{
		ID:        "h-dai",
		AssetID:   "asset-DAI",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("100"),
		Decimals:  18,
		Chain:     "eth",
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{existing}, "", nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{}, nil)

	md := &mockMDClient{autoAsset: true}

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(0), resp.Msg.HoldingsZeroed)
	require.Len(t, resp.Msg.Errors, 1, "silence about a skipped removal is the bug this replaces")
	assert.Contains(t, resp.Msg.Errors[0], "no positions")
	s.AssertNotCalled(t, "UpdateHolding", mock.Anything, mock.Anything, mock.Anything)
}

// TestSyncAccount_LeavesForeignProvenanceAlone: an imported or manually entered
// position is the user's own claim about the account. A provider that does not
// report it is not evidence it is gone — it may be something the provider never
// covered.
func TestSyncAccount_LeavesForeignProvenanceAlone(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	manual := entitytest.Holding(entity.Holding{
		ID:        "h-manual",
		AssetID:   "asset-XMR",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("500"),
		Decimals:  12,
	}, entitytest.HoldingState{
		Source: entity.SourceManual,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{manual}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: "h-dai"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "DAI", Amount: "100", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(0), resp.Msg.HoldingsZeroed)
	assert.Equal(t, "500", manual.Amount.String(), "sync does not erase what it did not write")
}

// TestSyncAccount_ZeroesAdoptedHoldingOnceGone: an imported row a sync adopted
// is refreshed by the provider, so the provider's silence must remove it too.
// Deciding by source left it refreshed forever and removable never.
func TestSyncAccount_ZeroesAdoptedHoldingOnceGone(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	imported := entitytest.Holding(entity.Holding{
		ID:        "h-imported",
		AssetID:   "asset-USDC",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("5000000"),
		Decimals:  6,
	}, entitytest.HoldingState{
		Source: entity.SourceLLMImport,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{imported}, "", nil)
	var zeroFields []string
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			if args.Get(1).(*entity.Holding).Amount.IsZero() {
				zeroFields = args.Get(2).([]string)
			}
		}).
		Return(&entity.Holding{}, nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: "h-dai"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "USDC", Amount: "1000000", Decimals: 6, ContractAddress: "0xusdc", Chain: "eth"},
	}, nil).Once()
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "DAI", Amount: "100", Decimals: 18, ContractAddress: "0xdai", Chain: "eth"},
	}, nil).Once()

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)
	sync := func() *apiv1.SyncAccountResponse {
		resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
			AccountId: testAccountID,
		}))
		require.NoError(t, err)
		return resp.Msg
	}

	first := sync()
	assert.Equal(t, int32(0), first.HoldingsZeroed)
	require.NotNil(t, imported.SyncedAt, "the first sync adopts the imported row")

	second := sync()
	assert.Equal(t, int32(1), second.HoldingsZeroed)
	assert.True(t, imported.Amount.IsZero(), "a position the provider stopped reporting is gone")
	assert.Equal(t, entity.SourceLLMImport, imported.Source(), "provenance survives the removal")
	assert.Contains(t, zeroFields, "synced_at")
}

// TestSyncAccount_EmptySnapshotGuardsAdoptedRows: the empty-snapshot guard
// counts the rows a sync answers for. Counting by source saw zero on an account
// whose only rows were adopted, and let an empty answer through as removal.
func TestSyncAccount_EmptySnapshotGuardsAdoptedRows(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	synced := time.Now().Add(-time.Hour)
	adopted := entitytest.Holding(entity.Holding{
		ID:        "h-adopted",
		AssetID:   "asset-DAI",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("100"),
		Decimals:  18,
		Chain:     "eth",
		SyncedAt:  &synced,
	}, entitytest.HoldingState{
		Source: entity.SourceLLMImport,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{adopted}, "", nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{}, nil)

	h := newHandler(s).WithMarketDataClient(&mockMDClient{autoAsset: true}).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(0), resp.Msg.HoldingsZeroed)
	require.Len(t, resp.Msg.Errors, 1)
	assert.Contains(t, resp.Msg.Errors[0], "no positions")
	s.AssertNotCalled(t, "UpdateHolding", mock.Anything, mock.Anything, mock.Anything)
}

// TestSyncAccount_AdoptedRowIsNotZeroed: adoption of a pre-chain row happens
// inside the write, not in the plan, so the vanished set can only be taken after
// the loop has run. Taking it before would zero the very row just refreshed.
func TestSyncAccount_AdoptedRowIsNotZeroed(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	legacy := entitytest.Holding(entity.Holding{
		ID:        "h-legacy",
		AssetID:   "asset-USDC",
		AccountID: testAccountID,
		Amount:    decimal.RequireFromString("4000000"),
		Decimals:  6,
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	})

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{legacy}, "", nil)

	var updates []decimal.Decimal
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			updates = append(updates, args.Get(1).(*entity.Holding).Amount)
		}).
		Return(&entity.Holding{ID: "h-legacy"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "USDC", Amount: "1000000", Decimals: 6, ContractAddress: "0xusdc", Chain: "eth"},
	}, nil)

	md := &mockMDClient{autoAsset: true}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	assert.Equal(t, int32(0), resp.Msg.HoldingsZeroed)
	require.Len(t, updates, 1, "the adopted row is written once, as an update")
	assert.Equal(t, "1000000", updates[0].String())
}

// GetPricingStatus answers empty unless a test sets an expectation. Every
// valuation with an unpriced holding calls it, and an empty answer is exactly
// the "no attempt record" case that leaves the reason at NO_QUOTE — so tests
// about anything else keep the behaviour they were written against.
func (m *mockMDClient) GetPricingStatus(ctx context.Context, req *connect.Request[apiv1.GetPricingStatusRequest]) (*connect.Response[apiv1.GetPricingStatusResponse], error) {
	if len(m.ExpectedCalls) > 0 {
		for _, c := range m.ExpectedCalls {
			if c.Method == "GetPricingStatus" {
				args := m.Called(ctx, req)
				if v := args.Get(0); v != nil {
					return v.(*connect.Response[apiv1.GetPricingStatusResponse]), args.Error(1)
				}
				return nil, args.Error(1)
			}
		}
	}
	return connect.NewResponse(&apiv1.GetPricingStatusResponse{}), nil
}

// TestSyncAccount_MirrorContractDoesNotAddToTheNativeCoin pins the invariant
// bought on production: a contract balance that lands on the same (asset,
// chain) as the chain's own coin is the SAME wei seen twice, and adding it
// doubles the position.
//
// Optimism's 0xdead...0000 was the live case; it is now dropped by address, so
// the mirror here is one nobody has listed and only the asset match catches it.
//
// A native coin has no contract by definition, so the coin wins and the mirror
// is dropped. It is NOT counted as a sync error: the position is not missing
// from the snapshot — its value is in it, once — and treating it as a failure
// would withhold the removal of positions that really are gone.
func TestSyncAccount_MirrorContractDoesNotAddToTheNativeCoin(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "optimism"}

	var written decimal.Decimal
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		written = h.Amount
		return true
	})).Return(&entity.Holding{ID: "h-eth"}, nil)

	ws := &mockWalletSyncer{}
	// The coin and its mirror, as a chain reader reports them. The two amounts
	// are deliberately DIFFERENT here although a real mirror equals the coin:
	// with equal numbers the test cannot tell "keep the coin" from "keep the
	// mirror", and which one survives is the whole claim.
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"optimism"}).Return([]entity.WalletBalance{
		{Symbol: "ETH", Name: "Ethereum", Amount: "164306601783350849", Decimals: 18, Chain: "optimism"},
		{Symbol: "ETH", Name: "Ether", Amount: "999000000000000000", Decimals: 18,
			ContractAddress: "0x00000000000000000000000000000000000e7e00", Chain: "optimism"},
	}, nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
			Asset: &apiv1.Asset{Id: "asset-eth"}, Created: false,
		}), nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)

	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted, "one position, not two")
	assert.Empty(t, resp.Msg.Errors,
		"a mirror is a duplicate to drop, not a hole to disclose — errors here would stop the sync zeroing sold positions")
	assert.Equal(t, "164306601783350849", written.String(),
		"the coin stands: neither summed with the mirror nor replaced by it")
	s.AssertExpectations(t)
}

// TestSyncAccount_KnownMirrorIsDroppedWhateverItResolvesTo: the catalogue may
// give the predeploy its own asset (dev did), and then the asset match above
// never fires and the wallet holds its ETH twice. The address decides instead,
// before any resolution, so no asset is looked up or minted for the mirror.
func TestSyncAccount_KnownMirrorIsDroppedWhateverItResolvesTo(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "optimism"}

	var written []decimal.Decimal
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		written = append(written, h.Amount)
		return true
	})).Return(&entity.Holding{ID: "h-eth"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"optimism"}).Return([]entity.WalletBalance{
		{Symbol: "ETH", Name: "Ethereum", Amount: "18470000000000000", Decimals: 18, Chain: "optimism"},
		// Checksummed, as a reader may report it.
		{Symbol: "ETH", Name: "Ether", Amount: "18470000000000000", Decimals: 18,
			ContractAddress: "0xDeadDeAddeAddEAddeadDEaDDEAdDeaDDeAD0000", Chain: "optimism"},
	}, nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.ExternalRef == nil
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-eth"}, Created: false,
	}), nil)
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
			Asset: &apiv1.Asset{Id: "asset-mirror"}, Created: false,
		}), nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)

	assert.Empty(t, resp.Msg.Errors)
	require.Len(t, written, 1, "the coin once, not the coin and its mirror")
	assert.Equal(t, "18470000000000000", written[0].String())
	md.AssertNumberOfCalls(t, "FindOrCreateAsset", 1)
}

// TestSyncAccount_TwoContractsOnOneAssetStillAccumulate guards the other
// direction: without a native coin in the picture, two contract balances that
// resolve to one asset on one chain are two real positions of it — a bridged
// token beside a wrapper, say — and must still be summed. The rule is about the
// coin, not about duplicate assets.
func TestSyncAccount_TwoContractsOnOneAssetStillAccumulate(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}

	var written decimal.Decimal
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		written = h.Amount
		return true
	})).Return(&entity.Holding{ID: "h-usdc"}, nil)

	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).Return([]entity.WalletBalance{
		{Symbol: "USDC", Name: "USD Coin", Amount: "1000000", Decimals: 6, ContractAddress: "0xaaa", Chain: "eth"},
		{Symbol: "USDC", Name: "USD Coin", Amount: "2000000", Decimals: 6, ContractAddress: "0xbbb", Chain: "eth"},
	}, nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
			Asset: &apiv1.Asset{Id: "asset-usdc"}, Created: false,
		}), nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws)

	_, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{
		AccountId: testAccountID,
	}))
	require.NoError(t, err)
	assert.Equal(t, "3000000", written.String(), "two contracts, two positions, one sum")
	s.AssertExpectations(t)
}

// --- Tests: batch import atomicity ---

// stagingStore gives the mock store a transaction that can roll back: writes
// made through InHoldingsTx are kept only when fn returns nil, writes made on
// the store directly commit at once. committed is what a reader would see.
type stagingStore struct {
	*mockStore
	committed []string
}

func (s *stagingStore) CreateHolding(ctx context.Context, h *entity.Holding) (*entity.Holding, error) {
	created, err := s.mockStore.CreateHolding(ctx, h)
	if err == nil {
		s.committed = append(s.committed, "create "+h.AssetID)
	}
	return created, err
}

func (s *stagingStore) UpdateHolding(ctx context.Context, h *entity.Holding, fields []string) (*entity.Holding, error) {
	updated, err := s.mockStore.UpdateHolding(ctx, h, fields)
	if err == nil {
		s.committed = append(s.committed, "update "+h.AssetID)
	}
	return updated, err
}

func (s *stagingStore) InHoldingsTx(_ context.Context, fn func(HoldingWriter) error) error {
	w := &stagingWriter{mockStore: s.mockStore}
	if err := fn(w); err != nil {
		return err
	}
	s.committed = append(s.committed, w.staged...)
	return nil
}

func (s *stagingStore) DeleteHolding(ctx context.Context, id string) error {
	err := s.mockStore.DeleteHolding(ctx, id)
	if err == nil {
		s.committed = append(s.committed, "delete "+id)
	}
	return err
}

type stagingWriter struct {
	*mockStore
	staged []string
}

func (w *stagingWriter) DeleteHolding(ctx context.Context, id string) error {
	err := w.mockStore.DeleteHolding(ctx, id)
	if err == nil {
		w.staged = append(w.staged, "delete "+id)
	}
	return err
}

func (w *stagingWriter) CreateHolding(ctx context.Context, h *entity.Holding) (*entity.Holding, error) {
	created, err := w.mockStore.CreateHolding(ctx, h)
	if err == nil {
		w.staged = append(w.staged, "create "+h.AssetID)
	}
	return created, err
}

func (w *stagingWriter) UpdateHolding(ctx context.Context, h *entity.Holding, fields []string) (*entity.Holding, error) {
	updated, err := w.mockStore.UpdateHolding(ctx, h, fields)
	if err == nil {
		w.staged = append(w.staged, "update "+h.AssetID)
	}
	return updated, err
}

// atomicImportFixture: the account holds testAssetID (the quote); the batch
// debits it and credits a new base asset, the shape of a paper fill.
func atomicImportFixture(t *testing.T) (*stagingStore, *Handler, []*apiv1.ImportPositionItem) {
	t.Helper()
	const baseAssetID = "01926d35-6a1e-7005-8005-00000000000c"

	s := &stagingStore{mockStore: &mockStore{}}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{testHolding(testHoldingID)}, "", nil)

	md := &mockMDClient{}
	for _, id := range []string{testAssetID, baseAssetID} {
		md.On("GetAsset", mock.Anything, assetReq(id)).Return(connect.NewResponse(&apiv1.Asset{Id: id}), nil)
	}
	quote, base := testAssetID, baseAssetID
	items := []*apiv1.ImportPositionItem{
		{AssetId: &quote, Amount: "0.0004"}, // 100000 -> 40000: UPDATE
		{AssetId: &base, Amount: "3"},       // no holding yet: CREATE
	}
	return s, newHandler(s).WithMarketDataClient(md), items
}

// TestImportPositions_FailedWriteLeavesTheBatchUnapplied: the second item's
// write fails after the first was written; the first must not stay written,
// or a paper fill debits the quote without crediting the base.
func TestImportPositions_FailedWriteLeavesTheBatchUnapplied(t *testing.T) {
	s, h, items := atomicImportFixture(t)
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(nil, errors.New("disk full"))

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		Positions: items,
	}))
	require.NoError(t, err)

	assert.Empty(t, s.committed, "nothing of a failed batch may land")
	assert.Equal(t, int32(2), resp.Msg.Failed)
	assert.Zero(t, resp.Msg.Updated)
	require.NotNil(t, resp.Msg.Items[0].Error, "the debit is reported as not applied")
	assert.Contains(t, *resp.Msg.Items[0].Error, "not applied")
	require.NotNil(t, resp.Msg.Items[1].Error)
	assert.Contains(t, *resp.Msg.Items[1].Error, "disk full")
}

// TestImportPositions_FailedItemLeavesTheBatchUnapplied: an item that fails its
// plan sinks the commit too; the plan alone reports failures per item.
func TestImportPositions_FailedItemLeavesTheBatchUnapplied(t *testing.T) {
	s, h, items := atomicImportFixture(t)
	items[1].Amount = "not-a-number"

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		Positions: items,
	}))
	require.NoError(t, err)

	assert.Empty(t, s.committed)
	s.AssertNotCalled(t, "UpdateHolding", mock.Anything, mock.Anything, mock.Anything)
	assert.Equal(t, int32(2), resp.Msg.Failed)
	require.NotNil(t, resp.Msg.Items[0].Error)
	assert.Contains(t, *resp.Msg.Items[0].Error, "not applied")
}

// TestImportPositions_CleanBatchCommitsEveryItem: the transaction does not
// cost a clean batch anything.
func TestImportPositions_CleanBatchCommitsEveryItem(t *testing.T) {
	s, h, items := atomicImportFixture(t)
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(testHolding(testHoldingID2), nil)

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		Positions: items,
	}))
	require.NoError(t, err)

	assert.Len(t, s.committed, 2)
	assert.Zero(t, resp.Msg.Failed)
	assert.Equal(t, int32(1), resp.Msg.Updated)
	assert.Equal(t, int32(1), resp.Msg.Created)
}

// TestImportPositions_FailedDeleteLeavesTheSnapshotUnapplied: a full snapshot
// closes the holdings it does not mention in the same transaction as its
// upserts, so a delete that fails takes the upserts down with it instead of
// leaving a refreshed balance next to a position that should have closed.
func TestImportPositions_FailedDeleteLeavesTheSnapshotUnapplied(t *testing.T) {
	const absentAssetID = "01926d35-6a1e-7005-8005-00000000000a"

	s := &stagingStore{mockStore: &mockStore{}}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	absent := testHolding(testHoldingID2)
	absent.AssetID = absentAssetID
	s.On("ListHoldings", mock.Anything, mock.Anything).
		Return([]*entity.Holding{testHolding(testHoldingID), absent}, "", nil)
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	s.On("DeleteHolding", mock.Anything, testHoldingID2).Return(errors.New("disk full"))

	md := &mockMDClient{}
	md.On("GetAsset", mock.Anything, assetReq(testAssetID)).Return(connect.NewResponse(&apiv1.Asset{Id: testAssetID}), nil)
	md.On("GetAsset", mock.Anything, assetReq(absentAssetID)).Return(connect.NewResponse(&apiv1.Asset{Id: absentAssetID}), nil)
	h := newHandler(s).WithMarketDataClient(md)

	quote := testAssetID
	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId:    testAccountID,
		FullSnapshot: true,
		Positions:    []*apiv1.ImportPositionItem{{AssetId: &quote, Amount: "0.0004"}}, // 100000 -> 40000: UPDATE
	}))
	require.NoError(t, err)

	assert.Empty(t, s.committed, "the update must roll back with the failed delete")
	assert.Equal(t, int32(2), resp.Msg.Failed, "%v", resp.Msg.Items)
	assert.Zero(t, resp.Msg.Updated)
	assert.Zero(t, resp.Msg.Deleted)
	require.Len(t, resp.Msg.Items, 2)
	require.NotNil(t, resp.Msg.Items[0].Error)
	assert.Contains(t, *resp.Msg.Items[0].Error, "not applied")
	require.NotNil(t, resp.Msg.Items[1].Error)
	assert.Equal(t, apiv1.ImportAction_IMPORT_ACTION_DELETE, resp.Msg.Items[1].Action)
	assert.Contains(t, *resp.Msg.Items[1].Error, "disk full")
}

// TestImportPositions_RolledBackBatchKeepsItsCatalogueAssets: the catalogue is
// another service and does not join the holdings transaction, so an asset
// created for a batch that rolls back stays. The response says so instead of
// pretending the batch left no trace.
func TestImportPositions_RolledBackBatchKeepsItsCatalogueAssets(t *testing.T) {
	const newAssetID = "01926d35-6a1e-7005-8005-000000000002"

	s := &stagingStore{mockStore: &mockStore{}}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(nil, errors.New("disk full"))

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: newAssetID}, Created: true}), nil)
	h := newHandler(s).WithMarketDataClient(md)

	resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		Positions: []*apiv1.ImportPositionItem{{Symbol: "DOT", Amount: "5"}},
	}))
	require.NoError(t, err)

	assert.Empty(t, s.committed)
	assert.Equal(t, int32(1), resp.Msg.Failed)
	assert.Equal(t, int32(1), resp.Msg.AssetsCreated, "the asset exists, rollback or not")
	require.NotNil(t, resp.Msg.Items[0].Error)
	assert.Contains(t, *resp.Msg.Items[0].Error, "stays in the catalogue")
}

// TestCalculatePortfolioValue_UnrecordedExclusionByHandStands: an exclusion with
// no recorded author on a hand-made row is a person's and stays when the asset
// has no quarantining verdict; the same on a synced row is released, as the
// next sync would release it.
func TestCalculatePortfolioValue_UnrecordedExclusionByHandStands(t *testing.T) {
	const (
		handAsset = "00000000-0000-0000-0000-0000000000f1"
		syncAsset = "00000000-0000-0000-0000-0000000000f2"
	)
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{
		entitytest.Holding(entity.Holding{ID: "h-hand", AssetID: handAsset, Amount: decimal.NewFromInt(100000000), Decimals: 8},
			entitytest.HoldingState{Source: entity.SourceManual, Excluded: true}),
		entitytest.Holding(entity.Holding{ID: "h-sync", AssetID: syncAsset, Amount: decimal.NewFromInt(100000000), Decimals: 8},
			entitytest.HoldingState{Source: entity.SourceSync, Excluded: true}),
	}, "", nil)

	md := &mockMDClient{}
	md.On("ListAssets", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.ListAssetsResponse{}), nil)
	md.On("GetLatestPrice", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD"}), nil)

	resp, err := newHandler(s).WithMarketDataClient(md).CalculatePortfolioValue(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: testPortfolioID}))
	require.NoError(t, err)
	assert.Equal(t, "100", resp.Msg.TotalValueAmount, "only the synced row is released (cents)")
	assert.Equal(t, uint32(1), resp.Msg.ExcludedCount)
}

// TestCalculatePortfolioValue_VerdictPastTheFirstBatch: the verdict lookup is
// split at 1000 ids; a quarantined asset in the second batch is still out.
func TestCalculatePortfolioValue_VerdictPastTheFirstBatch(t *testing.T) {
	holdings := make([]*entity.Holding, 0, 1001)
	for i := range 1001 {
		holdings = append(holdings, &entity.Holding{
			ID: fmt.Sprintf("h-%04d", i), AssetID: fmt.Sprintf("00000000-0000-0000-0000-%012d", i),
			Amount: decimal.NewFromInt(100000000), Decimals: 8,
		})
	}
	last := holdings[1000].AssetID
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return(holdings, "", nil)

	md := &batchedVerdicts{mockMDClient: &mockMDClient{}, scam: last}
	md.On("GetLatestPrice", mock.Anything, mock.Anything).Return(
		connect.NewResponse(&apiv1.Price{Last: "100000000", Decimals: 8, BaseAssetId: "USD"}), nil)

	resp, err := newHandler(s).WithMarketDataClient(md).CalculatePortfolioValue(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: testPortfolioID}))
	require.NoError(t, err)
	assert.Equal(t, []int{1000, 1}, md.batches)
	assert.Equal(t, "100000", resp.Msg.TotalValueAmount, "1000 counted, in cents")
	assert.Equal(t, uint32(1), resp.Msg.ExcludedCount)
}

// batchedVerdicts answers ListAssets with a scam verdict for one asset and
// records the size of every id batch it was asked.
type batchedVerdicts struct {
	*mockMDClient
	scam    string
	batches []int
}

func (m *batchedVerdicts) ListAssets(_ context.Context, req *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	m.batches = append(m.batches, len(req.Msg.Ids))
	resp := &apiv1.ListAssetsResponse{}
	if slices.Contains(req.Msg.Ids, m.scam) {
		resp.Assets = []*apiv1.Asset{{Id: m.scam, IdentityVerdict: strPtr("scam")}}
	}
	return connect.NewResponse(resp), nil
}

// TestCalculatePortfolioValue_StalledVerdictPageFails: a verdict page that is
// empty but carries a token leaves verdicts unread, and an unread scam verdict
// would count the asset in the total, so the valuation fails instead.
func TestCalculatePortfolioValue_StalledVerdictPageFails(t *testing.T) {
	s := &mockStore{}
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(testPortfolio(testPortfolioID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{{
		ID: "h-1", AssetID: "00000000-0000-0000-0000-000000000001",
		Amount: decimal.NewFromInt(100000000), Decimals: 8,
	}}, "", nil)

	md := &stalledVerdicts{mockMDClient: &mockMDClient{}}
	_, err := newHandler(s).WithMarketDataClient(md).CalculatePortfolioValue(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: testPortfolioID}))

	require.Error(t, err)
	assert.Equal(t, 1, md.calls, "the stuck token is not followed")
}

// stalledVerdicts answers ListAssets with no assets and a next token. A
// reader that follows the token gets an error, so it cannot spin.
type stalledVerdicts struct {
	*mockMDClient
	calls int
}

func (m *stalledVerdicts) ListAssets(context.Context, *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	m.calls++
	if m.calls > 1 {
		return nil, errors.New("followed a stalled token")
	}
	return connect.NewResponse(&apiv1.ListAssetsResponse{NextPageToken: "stuck"}), nil
}
