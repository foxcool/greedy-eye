package portfolio

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	outflowA = "01926d35-6a1e-7006-8006-00000000000a"
	outflowB = "01926d35-6a1e-7006-8006-00000000000b"
	outflowC = "01926d35-6a1e-7006-8006-00000000000c"
	outflowD = "01926d35-6a1e-7006-8006-00000000000d"
	outflowE = "01926d35-6a1e-7006-8006-00000000000e"

	storedCategoryID = "cat-stored"
)

// outflowStore holds outflow events in memory and applies classifications to
// them. Every category exists and is a system one, the empty id included, so a
// request without a category is refused by the handler or not at all.
type outflowStore struct {
	*mockStore
	events map[string]*entity.LedgerEvent
	// failWrite is the event whose classification cannot be written.
	failWrite string
}

func newOutflowStore(events ...*entity.LedgerEvent) *outflowStore {
	s := &outflowStore{mockStore: &mockStore{}, events: map[string]*entity.LedgerEvent{}}
	s.On("ListAccounts", mock.Anything, expenseOwnerListOpts()).Return([]*entity.Account{}, "", nil)
	for _, e := range events {
		s.events[e.ID] = e
	}
	return s
}

func (s *outflowStore) ListLedgerEvents(_ context.Context, opts ListLedgerOpts) ([]*entity.LedgerEvent, string, error) {
	var out []*entity.LedgerEvent
	for _, id := range opts.IDs {
		if e := s.events[id]; e != nil {
			copied := *e
			out = append(out, &copied)
		}
	}
	return out, "", nil
}

func (s *outflowStore) GetExpenseCategory(_ context.Context, id string) (*entity.ExpenseCategory, error) {
	return &entity.ExpenseCategory{ID: id, Name: "any"}, nil
}

func (s *outflowStore) SetLedgerEventExpense(_ context.Context, id string, kind entity.ExpenseKind, categoryID string, _ bool) (bool, error) {
	if id == s.failWrite {
		return false, errors.New("write refused")
	}
	e := s.events[id]
	changed := e.ExpenseKind != kind || e.CategoryID != categoryID
	e.ExpenseKind, e.CategoryID = kind, categoryID
	return changed, nil
}

func classifiedOutflow(id string, kind entity.ExpenseKind, categoryID string) *entity.LedgerEvent {
	return classifiedAs(expenseCandidate(id, "0xoutside"), kind, categoryID)
}

func classification(id string, kind apiv1.ExpenseKind, categoryID string) *apiv1.OutflowClassification {
	c := &apiv1.OutflowClassification{EventId: id, Kind: kind}
	if categoryID != "" {
		c.CategoryId = &categoryID
	}
	return c
}

func classifyOutflows(t *testing.T, s Store, dryRun bool, items ...*apiv1.OutflowClassification) *apiv1.ClassifyOutflowsResponse {
	t.Helper()
	resp, err := newHandler(s).ClassifyOutflows(ctxWithUser(testUserID), connect.NewRequest(
		&apiv1.ClassifyOutflowsRequest{Classifications: items, DryRun: &dryRun}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Items, len(items))
	return resp.Msg
}

const (
	spendKind     = apiv1.ExpenseKind_EXPENSE_KIND_SPEND
	oneOffKind    = apiv1.ExpenseKind_EXPENSE_KIND_ONE_OFF
	duplicateKind = apiv1.ExpenseKind_EXPENSE_KIND_DUPLICATE
)

// An item without a usable event id fails alone and says what is wrong with it.
func TestClassifyOutflows_UnusableIdIsPerItem(t *testing.T) {
	s := newOutflowStore(expenseCandidate(outflowA, "0xoutside"))

	resp := classifyOutflows(t, s, false,
		classification("", spendKind, expenseTestCategoryID),
		classification("  ", spendKind, expenseTestCategoryID),
		classification("first", spendKind, expenseTestCategoryID),
		classification("second", spendKind, expenseTestCategoryID),
		classification(outflowA, spendKind, expenseTestCategoryID))

	assert.Equal(t, "event_id is required", resp.Items[0].GetError())
	assert.Equal(t, "event_id is required", resp.Items[1].GetError(), "blanks are no id either")
	assert.Equal(t, "event_id is not a UUID", resp.Items[2].GetError())
	assert.Equal(t, "event_id is not a UUID", resp.Items[3].GetError(), "two malformed ids are not one repeated event")
	assert.Nil(t, resp.Items[4].Error)
	assert.Equal(t, entity.ExpenseSpend, s.events[outflowA].ExpenseKind, "the valid item is still applied")
}

// Each counter counts its own items. A spend that could not be written is a
// failure and not spending, although its item names the kind.
func TestClassifyOutflows_CountersMatchTheItems(t *testing.T) {
	s := newOutflowStore(
		classifiedOutflow(outflowA, entity.ExpenseSpend, expenseTestCategoryID),
		expenseCandidate(outflowB, "0xoutside"),
		expenseCandidate(outflowC, "0xoutside"),
		expenseCandidate(outflowD, "0xoutside"),
		expenseCandidate(outflowE, "0xoutside"),
	)
	s.failWrite = outflowE

	resp := classifyOutflows(t, s, false,
		classification("", spendKind, expenseTestCategoryID),        // failed
		classification(outflowA, spendKind, expenseTestCategoryID),  // unchanged, spending
		classification(outflowB, spendKind, expenseTestCategoryID),  // changed, spending
		classification(outflowC, oneOffKind, expenseTestCategoryID), // changed, spending
		classification(outflowD, duplicateKind, ""),                 // changed, not spending
		classification(outflowE, spendKind, expenseTestCategoryID),  // failed on write
	)

	require.Equal(t, "write refused", resp.Items[5].GetError())
	assert.Equal(t, int32(2), resp.Failed)
	assert.Equal(t, int32(1), resp.UnchangedCount)
	assert.Equal(t, int32(3), resp.Changed)
	assert.Equal(t, int32(3), resp.SpendEvents)
}

// A plan has no write to tell it that nothing changes: it compares with what is
// stored, and the one-off mark is part of what it compares.
func TestClassifyOutflows_PlanComparesWithTheStored(t *testing.T) {
	s := newOutflowStore(classifiedOutflow(outflowA, entity.ExpenseSpend, expenseTestCategoryID))

	same := classifyOutflows(t, s, true, classification(outflowA, spendKind, expenseTestCategoryID))
	assert.True(t, same.Items[0].Unchanged)
	assert.Equal(t, int32(1), same.UnchangedCount)
	assert.Zero(t, same.Changed)

	marked := classifyOutflows(t, s, true, classification(outflowA, oneOffKind, expenseTestCategoryID))
	assert.False(t, marked.Items[0].Unchanged, "only the one-off mark differs")
	assert.Equal(t, int32(1), marked.Changed)

	classifyOutflows(t, s, false, classification(outflowA, oneOffKind, expenseTestCategoryID))
	assert.Equal(t, entity.ExpenseOneOff, s.events[outflowA].ExpenseKind, "and the commit writes it")
}

// Spending without a category is refused and leaves the event unclassified.
func TestClassifyOutflows_SpendNeedsACategory(t *testing.T) {
	for name, kind := range map[string]apiv1.ExpenseKind{"spend": spendKind, "one-off": oneOffKind} {
		t.Run(name, func(t *testing.T) {
			s := newOutflowStore(expenseCandidate(outflowA, "0xoutside"))
			resp := classifyOutflows(t, s, false, classification(outflowA, kind, ""))
			assert.Contains(t, resp.Items[0].GetError(), "needs a category")
			assert.Equal(t, int32(1), resp.Failed)
			assert.Empty(t, s.events[outflowA].ExpenseKind)
		})
	}
}

func TestImportOutflow_SpendNeedsACategory(t *testing.T) {
	s := newOutflowStore()
	s.On("GetAccount", mock.Anything, testAccountID).Return(expenseManualAccount(), nil)

	req := expenseImportRequest(expenseBoolPtr(true), "0xoutside")
	req.CategoryId = " "
	_, err := newHandler(s).WithMarketDataClient(&mockMDClient{}).ImportOutflow(
		ctxWithUser(testUserID), connect.NewRequest(req))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "category_id is required")
}

// racedImport commits an import whose txid another import stores between the
// lookup and the write. reread is what the store then answers about it.
func racedImport(t *testing.T, kind entity.ExpenseKind, categoryID string, exists bool, rereadErr error) *apiv1.ImportOutflowResponse {
	t.Helper()
	s := newOutflowStore()
	s.On("GetAccount", mock.Anything, testAccountID).Return(expenseManualAccount(), nil)
	s.On("LedgerEventExpense", mock.Anything, testAccountID, string(entity.SourceManual), "0xtx").
		Return(entity.ExpenseKind(""), "", false, nil).Once()
	s.On("CreateLedgerEvent", mock.Anything, mock.Anything).Return(nil, store.ErrAlreadyExists)
	s.On("LedgerEventExpense", mock.Anything, testAccountID, string(entity.SourceManual), "0xtx").
		Return(kind, categoryID, exists, rereadErr)

	req := expenseImportRequest(expenseBoolPtr(false), "0xoutside")
	req.Txid = strPtr("0xtx")
	resp, err := newHandler(s).WithMarketDataClient(&mockMDClient{}).ImportOutflow(
		ctxWithUser(testUserID), connect.NewRequest(req))
	require.NoError(t, err, "losing the race is a skip, not a failure")
	assert.True(t, resp.Msg.Skipped)
	assert.Nil(t, resp.Msg.EventId)
	return resp.Msg
}

// An import that loses the race for its txid reports the classification the
// winner stored, not the one it asked for.
func TestImportOutflow_RaceReportsStoredClassification(t *testing.T) {
	resp := racedImport(t, entity.ExpenseOneOff, storedCategoryID, true, nil)
	assert.Equal(t, oneOffKind, resp.Kind)
	assert.Equal(t, storedCategoryID, resp.GetCategoryId())
}

// When the winner's row cannot be read back, the answer names no
// classification rather than passing off the request's as stored.
func TestImportOutflow_RaceWithUnreadableRowReportsNone(t *testing.T) {
	for name, rereadErr := range map[string]error{"gone": nil, "read failed": errors.New("connection lost")} {
		t.Run(name, func(t *testing.T) {
			resp := racedImport(t, "", "", false, rereadErr)
			assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_UNSPECIFIED, resp.Kind)
			assert.Nil(t, resp.CategoryId)
		})
	}
}
