package portfolio

import (
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const expenseTestCategoryID = "cat-food"

func expenseBoolPtr(v bool) *bool { return &v }

func expenseLostAccount(id string) *entity.UnreadableAccount {
	return &entity.UnreadableAccount{
		ID: id, UserID: testUserID, Name: "lost", Type: entity.AccountTypeWallet,
		Failure: entity.ReadFailureUndecryptable,
	}
}

func expenseWallet(address string) *entity.Account {
	return &entity.Account{
		ID: testAccountID, UserID: testUserID, Name: "hot", Type: entity.AccountTypeWallet,
		Data: map[string]string{"address": address, "chain": "bsc"},
	}
}

func expenseManualAccount() *entity.Account {
	return &entity.Account{ID: testAccountID, UserID: testUserID, Name: "ledger", Type: entity.AccountTypeManual}
}

func expenseCandidate(id, counterparty string) *entity.LedgerEvent {
	return &entity.LedgerEvent{
		ID: id, AccountID: testAccountID, Kind: entity.LedgerKindWithdrawal,
		Counterparty: counterparty,
		Legs:         []entity.LedgerLeg{{Direction: entity.LedgerOut, Amount: decimal.NewFromInt(1)}},
	}
}

func expenseOwnerListOpts() ListAccountsOpts {
	return ListAccountsOpts{UserID: testUserID, PageSize: maxImportBatch}
}

func TestListUnclassifiedOutflows_UnreadableAccountWarns(t *testing.T) {
	s := &mockStore{}
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).
		Return([]*entity.UnreadableAccount{expenseLostAccount("lost-1")}, nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	event := expenseCandidate(testTxID, "0xcold")
	s.On("ListLedgerEvents", mock.Anything, ListLedgerOpts{
		UserID: testUserID, UnclassifiedOutflows: true,
		ExcludeCounterparties: []string{"0xhot"},
	}).Return([]*entity.LedgerEvent{event}, "", nil)

	resp, err := newHandler(s).ListUnclassifiedOutflows(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Outflows, 1, "the listed outflow is still returned")
	assert.Equal(t, "0xcold", resp.Msg.Outflows[0].GetCounterparty())
	require.Len(t, resp.Msg.Warnings, 1, "the list must warn that an own address could not be read")
	assert.Contains(t, resp.Msg.Warnings[0], "1 account of the owner cannot be read")
	assert.Contains(t, resp.Msg.Warnings[0], "transfers between the owner's own accounts")
}

func TestListUnclassifiedOutflows_NoUnreadableUnchanged(t *testing.T) {
	s := &mockStore{}
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).Return(nil, nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	event := expenseCandidate(testTxID, "0xoutside")
	s.On("ListLedgerEvents", mock.Anything, ListLedgerOpts{
		UserID: testUserID, UnclassifiedOutflows: true,
		ExcludeCounterparties: []string{"0xhot"},
	}).Return([]*entity.LedgerEvent{event}, "", nil)

	resp, err := newHandler(s).ListUnclassifiedOutflows(
		ctxWithUser(testUserID), connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Outflows, 1)
	assert.Empty(t, resp.Msg.Warnings, "a fully readable owner gets no warning")
}

func TestClassifyOutflows_UnreadableCommitRefused(t *testing.T) {
	s := &mockStore{}
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).
		Return([]*entity.UnreadableAccount{expenseLostAccount("lost-1"), expenseLostAccount("lost-2")}, nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	// The commit must stop before the event read or any write; these stubs
	// keep a regression from panicking on an unexpected store call and let
	// the assertion report that the commit was not refused.
	event := expenseCandidate(testTxID, "0xcold")
	s.On("ListLedgerEvents", mock.Anything, ListLedgerOpts{
		UserID: testUserID, IDs: []string{testTxID}, PageSize: maxImportBatch,
	}).Return([]*entity.LedgerEvent{event}, "", nil)
	s.On("GetExpenseCategory", mock.Anything, expenseTestCategoryID).
		Return(&entity.ExpenseCategory{ID: expenseTestCategoryID, Name: "Food"}, nil)
	s.On("SetLedgerEventExpense", mock.Anything, testTxID, entity.ExpenseSpend, expenseTestCategoryID, false).
		Return(true, nil)

	_, err := newHandler(s).ClassifyOutflows(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ClassifyOutflowsRequest{
		Classifications: []*apiv1.OutflowClassification{{
			EventId: testTxID, Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND,
			CategoryId: strPtr(expenseTestCategoryID),
		}},
		DryRun: expenseBoolPtr(false),
	}))
	require.ErrorIs(t, err, store.ErrUnreadable)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "2 accounts of the owner cannot be read")
	assert.Contains(t, err.Error(), "own-address rule cannot be applied")
	s.AssertNotCalled(t, "SetLedgerEventExpense", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	s.AssertNotCalled(t, "ListLedgerEvents", mock.Anything, mock.Anything)
}

func TestClassifyOutflows_UnreadablePlanWarns(t *testing.T) {
	s := &mockStore{}
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).
		Return([]*entity.UnreadableAccount{expenseLostAccount("lost-1")}, nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	event := expenseCandidate(testTxID, "0xcold")
	s.On("ListLedgerEvents", mock.Anything, ListLedgerOpts{
		UserID: testUserID, IDs: []string{testTxID}, PageSize: maxImportBatch,
	}).Return([]*entity.LedgerEvent{event}, "", nil)
	s.On("GetExpenseCategory", mock.Anything, expenseTestCategoryID).
		Return(&entity.ExpenseCategory{ID: expenseTestCategoryID, Name: "Food"}, nil)

	resp, err := newHandler(s).ClassifyOutflows(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ClassifyOutflowsRequest{
		Classifications: []*apiv1.OutflowClassification{{
			EventId: testTxID, Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND,
			CategoryId: strPtr(expenseTestCategoryID),
		}},
		DryRun: expenseBoolPtr(true),
	}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Items, 1)
	require.Nil(t, resp.Msg.Items[0].Error)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, resp.Msg.Items[0].Kind,
		"a plan still runs and reports its classification")
	require.Len(t, resp.Msg.Warnings, 1, "the plan must warn that the own-address rule is incomplete")
	assert.Contains(t, resp.Msg.Warnings[0], "1 account of the owner cannot be read")
	assert.Contains(t, resp.Msg.Warnings[0], "may classify a transfer between the owner's own accounts as spending")
	s.AssertNotCalled(t, "SetLedgerEventExpense", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestClassifyOutflows_NoUnreadableUnchanged(t *testing.T) {
	s := &mockStore{}
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).Return(nil, nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	event := expenseCandidate(testTxID, "0xoutside")
	s.On("ListLedgerEvents", mock.Anything, ListLedgerOpts{
		UserID: testUserID, IDs: []string{testTxID}, PageSize: maxImportBatch,
	}).Return([]*entity.LedgerEvent{event}, "", nil)
	s.On("GetExpenseCategory", mock.Anything, expenseTestCategoryID).
		Return(&entity.ExpenseCategory{ID: expenseTestCategoryID, Name: "Food"}, nil)
	s.On("SetLedgerEventExpense", mock.Anything, testTxID, entity.ExpenseSpend, expenseTestCategoryID, false).
		Return(true, nil)

	resp, err := newHandler(s).ClassifyOutflows(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ClassifyOutflowsRequest{
		Classifications: []*apiv1.OutflowClassification{{
			EventId: testTxID, Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND,
			CategoryId: strPtr(expenseTestCategoryID),
		}},
		DryRun: expenseBoolPtr(false),
	}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Items, 1)
	require.Nil(t, resp.Msg.Items[0].Error)
	assert.Empty(t, resp.Msg.Warnings, "a fully readable owner gets no warning")
	assert.Equal(t, int32(1), resp.Msg.Changed)
}

func expenseImportRequest(dryRun *bool, counterparty string) *apiv1.ImportOutflowRequest {
	return &apiv1.ImportOutflowRequest{
		AccountId:    testAccountID,
		AssetId:      strPtr(testAssetID),
		Amount:       "10",
		ExecutedAt:   timestamppb.Now(),
		CategoryId:   expenseTestCategoryID,
		Counterparty: strPtr(counterparty),
		DryRun:       dryRun,
	}
}

func TestImportOutflow_UnreadableCommitRefused(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(expenseManualAccount(), nil)
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).
		Return([]*entity.UnreadableAccount{expenseLostAccount("lost-1")}, nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	// The commit must stop before any write; these stubs keep a regression
	// from panicking on an unexpected store call and let the assertion report
	// that the commit was not refused.
	s.On("GetExpenseCategory", mock.Anything, expenseTestCategoryID).
		Return(&entity.ExpenseCategory{ID: expenseTestCategoryID, Name: "Food"}, nil)
	s.On("CreateLedgerEvent", mock.Anything, mock.Anything).
		Return(&entity.LedgerEvent{ID: testTxID}, nil)

	_, err := newHandler(s).WithMarketDataClient(&mockMDClient{}).ImportOutflow(
		ctxWithUser(testUserID),
		connect.NewRequest(expenseImportRequest(expenseBoolPtr(false), "0xcold")))
	require.ErrorIs(t, err, store.ErrUnreadable)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "1 account of the owner cannot be read")
	assert.Contains(t, err.Error(), "own-address rule cannot be applied")
	s.AssertNotCalled(t, "CreateLedgerEvent", mock.Anything, mock.Anything)
	s.AssertNotCalled(t, "LedgerEventExpense", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestImportOutflow_UnreadablePlanWarns(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(expenseManualAccount(), nil)
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).
		Return([]*entity.UnreadableAccount{expenseLostAccount("lost-1")}, nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	s.On("GetExpenseCategory", mock.Anything, expenseTestCategoryID).
		Return(&entity.ExpenseCategory{ID: expenseTestCategoryID, Name: "Food"}, nil)

	resp, err := newHandler(s).WithMarketDataClient(&mockMDClient{}).ImportOutflow(
		ctxWithUser(testUserID),
		connect.NewRequest(expenseImportRequest(nil, "0xcold")))
	require.NoError(t, err)
	assert.True(t, resp.Msg.DryRun)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, resp.Msg.Kind,
		"a plan still runs and reports its classification")
	require.Len(t, resp.Msg.Warnings, 1, "the plan must warn that the own-address rule is incomplete")
	assert.Contains(t, resp.Msg.Warnings[0], "1 account of the owner cannot be read")
	assert.Contains(t, resp.Msg.Warnings[0], "may classify a transfer between the owner's own accounts as spending")
	s.AssertNotCalled(t, "CreateLedgerEvent", mock.Anything, mock.Anything)
}

func TestImportOutflow_NoUnreadableUnchanged(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(expenseManualAccount(), nil)
	s.On("ListUnreadableAccounts", mock.Anything, testUserID).Return(nil, nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	s.On("GetExpenseCategory", mock.Anything, expenseTestCategoryID).
		Return(&entity.ExpenseCategory{ID: expenseTestCategoryID, Name: "Food"}, nil)
	s.On("CreateLedgerEvent", mock.Anything, mock.Anything).
		Return(&entity.LedgerEvent{ID: testTxID}, nil)

	resp, err := newHandler(s).WithMarketDataClient(&mockMDClient{}).ImportOutflow(
		ctxWithUser(testUserID),
		connect.NewRequest(expenseImportRequest(expenseBoolPtr(false), "0xoutside")))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Warnings, "a fully readable owner gets no warning")
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, resp.Msg.Kind)
	require.NotNil(t, resp.Msg.EventId)
	assert.Equal(t, testTxID, resp.Msg.GetEventId())
}

// The request's decimals scale the stored leg. Without them an amount is
// written at the default import scale, and the row still looks valid.
func TestImportOutflow_RequestDecimalsScaleTheLeg(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(expenseManualAccount(), nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	s.On("GetExpenseCategory", mock.Anything, expenseTestCategoryID).
		Return(&entity.ExpenseCategory{ID: expenseTestCategoryID, Name: "Food"}, nil)
	var written *entity.LedgerEvent
	s.On("CreateLedgerEvent", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { written = args.Get(1).(*entity.LedgerEvent) }).
		Return(&entity.LedgerEvent{ID: testTxID}, nil)

	req := expenseImportRequest(expenseBoolPtr(false), "0xoutside")
	req.Amount, req.Decimals = "1.5", new(uint32(2))
	_, err := newHandler(s).WithMarketDataClient(&mockMDClient{}).ImportOutflow(
		ctxWithUser(testUserID), connect.NewRequest(req))
	require.NoError(t, err)
	require.NotNil(t, written)
	require.Len(t, written.Legs, 1)
	assert.Equal(t, "150", written.Legs[0].Amount.String())
	assert.Equal(t, uint32(2), written.Legs[0].Decimals)
}

func TestImportOutflow_DecimalsPastTheLimitRefused(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(expenseManualAccount(), nil)
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).
		Return([]*entity.Account{expenseWallet("0xhot")}, "", nil)
	s.On("GetExpenseCategory", mock.Anything, expenseTestCategoryID).
		Return(&entity.ExpenseCategory{ID: expenseTestCategoryID, Name: "Food"}, nil)
	// Stubbed so that a regression fails the assertion, not the mock.
	s.On("CreateLedgerEvent", mock.Anything, mock.Anything).
		Return(&entity.LedgerEvent{ID: testTxID}, nil)

	req := expenseImportRequest(expenseBoolPtr(false), "0xoutside")
	req.Decimals = new(uint32(37))
	_, err := newHandler(s).WithMarketDataClient(&mockMDClient{}).ImportOutflow(
		ctxWithUser(testUserID), connect.NewRequest(req))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "decimals")
	s.AssertNotCalled(t, "CreateLedgerEvent", mock.Anything, mock.Anything)
}
