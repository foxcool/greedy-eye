package automation

import (
	"context"
	"encoding/json"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/execution"
	"github.com/foxcool/greedy-eye/internal/middleware"
)

func guestOf(s Store, level apiv1.PortfolioAccessLevel) *Handler {
	return newHandler(s).WithPortfolioClient(&fakePortfolio{portfolioID: "p-1", access: level})
}

func guestCtx() context.Context {
	return middleware.ContextWithUser(context.Background(), &entity.User{ID: "guest"})
}

const edit = apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT

func targetRule() *entity.Rule {
	return &entity.Rule{ID: "r-1", UserID: "owner", PortfolioID: "p-1", RuleType: targetAllocationType, Status: entity.RuleStatusActive}
}

func update(h *Handler, fields ...string) error {
	_, err := h.UpdateRule(guestCtx(), connect.NewRequest(&apiv1.UpdateRuleRequest{
		Rule: &apiv1.Rule{Id: "r-1", Name: "x"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: fields}}))
	return err
}

// The rule an editor makes is the owner's: it goes on when the editor is gone.
func TestGuest_CreatesTargetSharesForTheOwner(t *testing.T) {
	s := &mockStore{}
	s.On("CreateRule", mock.Anything, mock.MatchedBy(func(r *entity.Rule) bool { return r.UserID == "owner" })).Return(targetRule(), nil).Once()
	h := guestOf(s, edit)
	rule := &apiv1.Rule{Name: "x", RuleType: targetAllocationType, PortfolioId: "p-1", UserId: "guest"}
	_, err := h.CreateRule(guestCtx(), connect.NewRequest(&apiv1.CreateRuleRequest{Rule: rule}))
	require.NoError(t, err)
	s.AssertExpectations(t)

	rule.Schedule = &apiv1.RuleSchedule{CronExpression: "0 0 * * *"}
	_, err = h.CreateRule(guestCtx(), connect.NewRequest(&apiv1.CreateRuleRequest{Rule: rule}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a schedule is the owner's")
}

func TestGuest_ChangesSharesOnly(t *testing.T) {
	s := &mockStore{}
	s.On("GetRule", mock.Anything, "r-1").Return(targetRule(), nil)
	s.On("UpdateRuleIfUnchanged", mock.Anything, mock.Anything, []string{"name", "configuration"}, targetRule().Configuration).Return(targetRule(), nil).Once()
	h := guestOf(s, edit)
	require.NoError(t, update(h, "name", "configuration"))
	for _, fields := range [][]string{nil, {"status"}, {"schedule"}, {"configuration", "description"}} {
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(update(h, fields...)), "%v", fields)
	}
	s.AssertExpectations(t)
}

// From the day an engine trades by target shares, a guest changes them no more.
func TestGuest_StopsWhereTradingStarts(t *testing.T) {
	s := &mockStore{}
	s.On("GetRule", mock.Anything, "r-1").Return(targetRule(), nil)
	h := guestOf(s, edit).WithEngines(execution.Engines{targetAllocationType: &fakeEngine{}})
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(update(h, "configuration")))
}

// A guest reads every rule of the portfolio and changes those of the listed
// types: a trading rule is not found when they try, whatever their level.
func TestGuest_ReadsTradingRulesOnly(t *testing.T) {
	s := &mockStore{}
	trading := targetRule()
	trading.RuleType = "dca"
	s.On("GetRule", mock.Anything, "r-1").Return(trading, nil)
	h := guestOf(s, edit)
	got, err := h.GetRule(guestCtx(), connect.NewRequest(&apiv1.GetRuleRequest{Id: "r-1"}))
	require.NoError(t, err)
	assert.Equal(t, "dca", got.Msg.RuleType)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(update(h, "configuration")))
	_, err = h.DeleteRule(guestCtx(), connect.NewRequest(&apiv1.DeleteRuleRequest{Id: "r-1"}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = h.EnableRule(guestCtx(), connect.NewRequest(&apiv1.EnableRuleRequest{RuleId: "r-1"}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	portfolioID := "p-1"
	s.On("ListRules", mock.Anything, ListRulesOpts{UserID: "owner", PortfolioID: "p-1"}).Return([]*entity.Rule{trading}, "", nil).Once()
	list, err := h.ListRules(guestCtx(), connect.NewRequest(&apiv1.ListRulesRequest{PortfolioId: &portfolioID}))
	require.NoError(t, err)
	assert.Len(t, list.Msg.Rules, 1)
}

// What a venue said and where a trade went are the owner's; that a run went wrong
// is not.
func TestExecutionForGuest(t *testing.T) {
	summary, err := structpb.NewStruct(map[string]any{"note": "secret", "trades": []any{
		map[string]any{"state": "rejected", "price": "110", "reason": "secret", "tx_hash": "secret", "venue_ref": "secret", "later": "secret"}}})
	require.NoError(t, err)
	message := "secret"
	got := executionForGuest(&apiv1.RuleExecution{Id: "e-1", ErrorMessage: &message, ExecutionSummary: summary})
	assert.NotContains(t, got.String(), "secret")
	assert.Equal(t, guestRunError, got.GetErrorMessage())
	assert.Equal(t, map[string]any{"trades": []any{map[string]any{"state": "rejected", "price": "110"}}}, got.ExecutionSummary.AsMap())
	assert.Nil(t, executionForGuest(&apiv1.RuleExecution{Id: "e-2"}).ErrorMessage)
}

// An account outside the portfolio is not named to a guest, wherever the
// configuration has it.
func TestGuest_RuleNamesNoAccountOutside(t *testing.T) {
	config := map[string]any{
		"account_id": "outside", "asset_id": "a-1", "steps": []any{map[string]any{"sourceAccount": "outside", "amount": "1"}},
		"accounts": []any{"inside", "outside"}, "account": "inside",
		"source": "outside", "from": map[string]any{"main": "outside", "second": "inside"}, "of": []any{"outside", "inside", "a-1"},
		"weights": map[string]any{"outside": 1, "inside": 2}}
	raw, err := json.Marshal(config)
	require.NoError(t, err)
	s := &mockStore{}
	rule := targetRule()
	rule.Configuration = raw
	s.On("GetRule", mock.Anything, "r-1").Return(rule, nil)
	s.On("ListRules", mock.Anything, mock.Anything).Return([]*entity.Rule{rule}, "", nil)
	s.On("UpdateRule", mock.Anything, mock.Anything, []string{"name"}).Return(rule, nil)
	h, portfolioID := guestOf(s, edit), "p-1"
	one, err := h.GetRule(guestCtx(), connect.NewRequest(&apiv1.GetRuleRequest{Id: "r-1"}))
	require.NoError(t, err)
	list, err := h.ListRules(guestCtx(), connect.NewRequest(&apiv1.ListRulesRequest{PortfolioId: &portfolioID}))
	require.NoError(t, err)
	changed, err := h.UpdateRule(guestCtx(), connect.NewRequest(&apiv1.UpdateRuleRequest{
		Rule: &apiv1.Rule{Id: "r-1", Name: "x"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name"}}}))
	require.NoError(t, err)
	want := map[string]any{"asset_id": "a-1", "account": "inside", "steps": []any{map[string]any{"amount": "1"}},
		"from": map[string]any{"second": "inside"}, "of": []any{"inside", "a-1"}, "weights": map[string]any{"inside": 2.0}}
	for _, r := range []*apiv1.Rule{one.Msg, list.Msg.Rules[0], changed.Msg} {
		assert.Equal(t, want, r.Configuration.AsMap())
	}
}
