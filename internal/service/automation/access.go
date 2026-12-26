package automation

import (
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// Rules of a portfolio its owner gave somebody access to (ADR-015, decision 3).
// A guest reads them all and their runs; with edit they change those of the types
// listed here. ownedRule knows nothing of access, so whatever does not ask below,
// running, enabling and scheduling a rule first of all, stays the owner's.
var editableRuleTypes = []string{targetAllocationType}

// targetAllocationType is what share of a portfolio each asset should have. It
// is read, compared and drawn; nothing runs it.
const targetAllocationType = "target_allocation"

var errNoEditAccess = connect.NewError(connect.CodePermissionDenied, errors.New("you may view this portfolio, not edit it"))

// accessTo is the portfolio with what the caller was given on it, nil when they
// were given nothing: it is their own, an administrator's to see, or not theirs
// to know of. The portfolio service decides; this asks as the caller.
func (h *Handler) accessTo(ctx context.Context, portfolioID string) (*apiv1.Portfolio, error) {
	if h.pClient == nil || portfolioID == "" {
		return nil, nil
	}
	resp, err := h.pClient.GetPortfolio(ctx, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: portfolioID}))
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodeInvalidArgument:
		return nil, nil // answered by whatever the caller asked for, as before
	}
	if err != nil {
		return nil, err
	}
	if resp.Msg.GetAccess() == apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_UNSPECIFIED {
		return nil, nil
	}
	return resp.Msg, nil
}

// readableRule loads a rule the caller may read: as ownedRule does, or, with
// access set, because of the portfolio it is in. Anyone else gets the refusal
// ownedRule gives.
func (h *Handler) readableRule(ctx context.Context, id string) (r *entity.Rule, access *apiv1.Portfolio, err error) {
	r, refusal := h.ownedRule(ctx, id)
	if connect.CodeOf(refusal) != connect.CodeNotFound {
		return r, nil, refusal
	}
	r, err = h.store.GetRule(ctx, id)
	if err != nil {
		return nil, nil, refusal
	}
	access, err = h.accessTo(ctx, r.PortfolioID)
	if err != nil {
		return nil, nil, err
	}
	if access == nil {
		return nil, nil, refusal
	}
	return r, access, nil
}

// editableRule is readableRule for a change: a guest needs edit, and a rule of a
// type they may not change is not found, as to a stranger.
func (h *Handler) editableRule(ctx context.Context, id string) (r *entity.Rule, guest bool, err error) {
	r, access, err := h.readableRule(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if access == nil {
		return r, false, nil
	}
	if !slices.Contains(editableRuleTypes, r.RuleType) {
		_, refusal := h.ownedRule(ctx, id)
		return nil, false, refusal
	}
	return r, true, h.mayEdit(access, r.RuleType)
}

// mayEdit refuses a guest who may only view, and a type an engine runs: from the
// day one trades by target shares, they are the owner's alone until somebody
// decides otherwise here.
func (h *Handler) mayEdit(access *apiv1.Portfolio, ruleType string) error {
	if access.GetAccess() != apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT {
		return errNoEditAccess
	}
	if _, runs := h.engines.Lookup(ruleType); runs {
		return connect.NewError(connect.CodePermissionDenied, errors.New("this rule leads to trades, so only the owner of the portfolio changes it"))
	}
	return nil
}

// ownerOfNewRule is whose the rule will be: the caller's, or, when they may edit
// the portfolio it names, its owner's. A guest's rule has no schedule.
func (h *Handler) ownerOfNewRule(ctx context.Context, user *entity.User, r *entity.Rule) (ownerID string, err error) {
	if !slices.Contains(editableRuleTypes, r.RuleType) {
		return user.ID, nil
	}
	access, err := h.accessTo(ctx, r.PortfolioID)
	if err != nil || access == nil {
		return user.ID, err
	}
	if err := h.mayEdit(access, r.RuleType); err != nil {
		return "", err
	}
	if r.Schedule != nil {
		return "", connect.NewError(connect.CodePermissionDenied, errors.New("only the owner of the portfolio schedules a rule"))
	}
	return access.GetUserId(), nil
}

// guestRuleFields are the fields of a rule a guest with edit changes.
var guestRuleFields = []string{"name", "configuration"}

func refuseOwnersFields(fields []string) error {
	if len(fields) == 0 || slices.ContainsFunc(fields, func(f string) bool { return !slices.Contains(guestRuleFields, f) }) {
		return connect.NewError(connect.CodePermissionDenied, errors.New("only name and configuration of this rule are yours to change; name them in update_mask"))
	}
	return nil
}

// ownerOfShared is whose rules and runs a guest is shown when they name a
// portfolio they have access to, or a rule in one; "" for everybody else.
func (h *Handler) ownerOfShared(ctx context.Context, portfolioID, ruleID string) (string, error) {
	if portfolioID == "" && ruleID != "" {
		// A rule that is not theirs to read gives an empty list, as before.
		_, access, err := h.readableRule(ctx, ruleID)
		switch connect.CodeOf(err) {
		case connect.CodeNotFound, connect.CodeInvalidArgument:
			return "", nil
		}
		return access.GetUserId(), err
	}
	access, err := h.accessTo(ctx, portfolioID)
	return access.GetUserId(), err
}

// rulesForGuest leaves out of the configurations the accounts that are not in the
// portfolio: a rule may name one that has left it since, or that never was there
// where no engine checks. A guest is told of no account outside.
func (h *Handler) rulesForGuest(ctx context.Context, portfolioID string, rules ...*apiv1.Rule) error {
	inside := map[string]bool{}
	var token *string
	for {
		resp, err := h.pClient.ListAccounts(ctx, connect.NewRequest(&apiv1.ListAccountsRequest{PortfolioId: &portfolioID, PageToken: token}))
		if err != nil {
			return err
		}
		for _, a := range resp.Msg.GetAccounts() {
			inside[a.GetId()] = true
		}
		next := resp.Msg.GetNextPageToken()
		if next == "" {
			break
		}
		token = &next
	}
	ids, err := h.store.AccountsOutside(ctx, portfolioID)
	if err != nil {
		return toConnectError(err)
	}
	outside := map[string]bool{}
	for _, id := range ids {
		outside[id] = true
	}
	for _, r := range rules {
		hideAccounts(r.GetConfiguration(), inside, outside)
	}
	return nil
}

// refuseHiddenConfiguration refuses a guest who would rewrite a configuration they
// were shown a part of: what they send lacks the rest, and the owner would lose it.
func (h *Handler) refuseHiddenConfiguration(ctx context.Context, r *entity.Rule) error {
	whole, err := ruleToProto(r)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	shown := proto.CloneOf(whole)
	if err := h.rulesForGuest(ctx, r.PortfolioID, shown); err != nil {
		return err
	}
	if !proto.Equal(whole, shown) {
		return connect.NewError(connect.CodePermissionDenied, errors.New("the configuration of this rule holds something you are not shown, so only the owner of the portfolio changes it"))
	}
	return nil
}

// hideAccounts drops, at any depth, whatever is or is called by an id in outside,
// and every field called after an account that names one not in inside.
func hideAccounts(s *structpb.Struct, inside, outside map[string]bool) {
	for name, v := range s.GetFields() {
		if outside[name] || outside[v.GetStringValue()] ||
			strings.Contains(strings.ToLower(name), "account") && namesOther(v, inside) {
			delete(s.Fields, name)
			continue
		}
		hideAccountsIn(v, inside, outside)
	}
}

func hideAccountsIn(v *structpb.Value, inside, outside map[string]bool) {
	hideAccounts(v.GetStructValue(), inside, outside)
	list := v.GetListValue()
	if list == nil {
		return
	}
	list.Values = slices.DeleteFunc(list.Values, func(item *structpb.Value) bool { return outside[item.GetStringValue()] })
	for _, item := range list.Values {
		hideAccountsIn(item, inside, outside)
	}
}

func namesOther(v *structpb.Value, inside map[string]bool) bool {
	if id, ok := v.GetKind().(*structpb.Value_StringValue); ok {
		return !inside[id.StringValue]
	}
	return slices.ContainsFunc(v.GetListValue().GetValues(), func(item *structpb.Value) bool { return namesOther(item, inside) })
}

// guestTradeFields are what a guest sees of a trade of a run. The reason is a
// venue's own words, and its reference and the transaction lead to the account.
var guestTradeFields = []string{"index", "side", "asset_id", "quote_asset_id", "quote_amount", "price", "price_as_of", "state", "base_amount"}

const guestRunError = "the run did not complete as planned; the owner of the portfolio can see why"

func executionForGuest(p *apiv1.RuleExecution) *apiv1.RuleExecution {
	if p.GetErrorMessage() != "" {
		message := guestRunError
		p.ErrorMessage = &message
	}
	shown := []*structpb.Value{}
	for _, trade := range p.GetExecutionSummary().GetFields()["trades"].GetListValue().GetValues() {
		fields := map[string]*structpb.Value{}
		for _, name := range guestTradeFields {
			if v, ok := trade.GetStructValue().GetFields()[name]; ok {
				fields[name] = v
			}
		}
		shown = append(shown, structpb.NewStructValue(&structpb.Struct{Fields: fields}))
	}
	if p.ExecutionSummary != nil {
		p.ExecutionSummary = &structpb.Struct{Fields: map[string]*structpb.Value{
			"trades": structpb.NewListValue(&structpb.ListValue{Values: shown})}}
	}
	return p
}
