package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/execution"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/robfig/cron/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Handler implements apiv1connect.AutomationServiceHandler.
type Handler struct {
	apiv1connect.UnimplementedAutomationServiceHandler
	store    Store
	log      *slog.Logger
	engines  execution.Engines
	venues   execution.Venues
	pClient  PortfolioClient
	mdClient MarketDataClient
	// submitTimeout is the submit budget; a field so a test need not wait it out.
	submitTimeout time.Duration
	locks         *ruleLocks
}

func NewHandler(store Store, log *slog.Logger) *Handler {
	return &Handler{store: store, log: log, submitTimeout: submitTimeout, locks: newRuleLocks()}
}

// WithEngines sets the engines rules are planned by; a rule type without one
// cannot be simulated or executed.
func (h *Handler) WithEngines(e execution.Engines) *Handler {
	h.engines = e
	return h
}

// WithVenues sets the venues trades are placed on, by account type.
func (h *Handler) WithVenues(v execution.Venues) *Handler {
	h.venues = v
	return h
}

func (h *Handler) WithPortfolioClient(c PortfolioClient) *Handler {
	h.pClient = c
	return h
}

func (h *Handler) WithMarketDataClient(c MarketDataClient) *Handler {
	h.mdClient = c
	return h
}

// --- Rule CRUD ---

func (h *Handler) CreateRule(ctx context.Context, req *connect.Request[apiv1.CreateRuleRequest]) (*connect.Response[apiv1.Rule], error) {
	if req.Msg.Rule == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rule is required"))
	}

	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	r, err := ruleFromProto(req.Msg.Rule)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if r.UserID, err = h.ownerOfNewRule(ctx, user, r); err != nil {
		return nil, err
	}
	if err := h.validateConfiguration(ctx, r); err != nil {
		return nil, err
	}

	created, err := h.store.CreateRule(ctx, r)
	if err != nil {
		return nil, notTheirs(err, "portfolio not found")
	}

	proto, err := ruleToProto(created)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(proto), nil
}

// ownedRule loads a rule and enforces ownership.
func (h *Handler) ownedRule(ctx context.Context, id string) (*entity.Rule, error) {
	r, err := h.store.GetRule(ctx, id)
	if err != nil {
		return nil, toConnectError(err)
	}
	if err := middleware.EnsureOwner(ctx, r.UserID); err != nil {
		return nil, err
	}
	return r, nil
}

func (h *Handler) GetRule(ctx context.Context, req *connect.Request[apiv1.GetRuleRequest]) (*connect.Response[apiv1.Rule], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rule ID is required"))
	}

	r, access, err := h.readableRule(ctx, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	proto, err := ruleToProto(r)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if access != nil {
		if err := h.rulesForGuest(ctx, r.PortfolioID, proto); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(proto), nil
}

func (h *Handler) UpdateRule(ctx context.Context, req *connect.Request[apiv1.UpdateRuleRequest]) (*connect.Response[apiv1.Rule], error) {
	if req.Msg.Rule == nil || req.Msg.Rule.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rule with ID is required"))
	}

	existing, guest, err := h.editableRule(ctx, req.Msg.Rule.Id)
	if err != nil {
		return nil, err
	}

	var fields []string
	if req.Msg.UpdateMask != nil {
		fields = req.Msg.UpdateMask.Paths
	}
	if guest {
		if err := refuseOwnersFields(fields); err != nil {
			return nil, err
		}
		if slices.Contains(fields, "configuration") {
			if err := h.refuseHiddenConfiguration(ctx, existing); err != nil {
				return nil, err
			}
		}
	}

	r, err := ruleFromProto(req.Msg.Rule)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	// The store never changes a rule's type or portfolio, so the new
	// configuration is judged against the stored ones.
	if len(fields) == 0 || slices.Contains(fields, "configuration") {
		merged := *existing
		merged.Configuration = r.Configuration
		if err := h.validateConfiguration(ctx, &merged); err != nil {
			return nil, err
		}
	}

	var updated *entity.Rule
	if guest && slices.Contains(fields, "configuration") {
		// What the owner added since existing was read may be hidden from the guest.
		updated, err = h.store.UpdateRuleIfUnchanged(ctx, r, fields, existing.Configuration)
	} else {
		updated, err = h.store.UpdateRule(ctx, r, fields)
	}
	if err != nil {
		return nil, toConnectError(err)
	}

	proto, err := ruleToProto(updated)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if guest {
		if err := h.rulesForGuest(ctx, existing.PortfolioID, proto); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(proto), nil
}

func (h *Handler) DeleteRule(ctx context.Context, req *connect.Request[apiv1.DeleteRuleRequest]) (*connect.Response[emptypb.Empty], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rule ID is required"))
	}

	if _, _, err := h.editableRule(ctx, req.Msg.Id); err != nil {
		return nil, err
	}

	if err := h.store.DeleteRule(ctx, req.Msg.Id); err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&emptypb.Empty{}), nil
}

func (h *Handler) ListRules(ctx context.Context, req *connect.Request[apiv1.ListRulesRequest]) (*connect.Response[apiv1.ListRulesResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	// Scope to the caller; explicit override is admin-only like PortfolioService.
	opts := ListRulesOpts{UserID: user.ID}
	if req.Msg.UserId != nil && *req.Msg.UserId != "" && user.IsAdmin() {
		opts.UserID = *req.Msg.UserId
	}
	if req.Msg.PortfolioId != nil {
		opts.PortfolioID = *req.Msg.PortfolioId
	}
	if req.Msg.RuleType != nil {
		opts.RuleType = *req.Msg.RuleType
	}
	if req.Msg.Status != nil {
		opts.Status = entity.RuleStatus(*req.Msg.Status)
	}
	if req.Msg.PageSize != nil {
		opts.PageSize = int(*req.Msg.PageSize)
	}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}

	guest := false
	if opts.UserID == user.ID {
		ownerID, err := h.ownerOfShared(ctx, opts.PortfolioID, "")
		if err != nil {
			return nil, err
		}
		if ownerID != "" {
			opts.UserID, guest = ownerID, true
		}
	}
	rules, nextPageToken, err := h.store.ListRules(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}

	protoRules := make([]*apiv1.Rule, 0, len(rules))
	for _, r := range rules {
		p, err := ruleToProto(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		protoRules = append(protoRules, p)
	}

	if guest {
		if err := h.rulesForGuest(ctx, opts.PortfolioID, protoRules...); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(&apiv1.ListRulesResponse{
		Rules:         protoRules,
		NextPageToken: nextPageToken,
	}), nil
}

// --- Rule status management ---
// These are thin wrappers: fetch rule → update status → persist.

func (h *Handler) EnableRule(ctx context.Context, req *connect.Request[apiv1.EnableRuleRequest]) (*connect.Response[apiv1.Rule], error) {
	return h.setRuleStatus(ctx, req.Msg.RuleId, entity.RuleStatusActive)
}

func (h *Handler) DisableRule(ctx context.Context, req *connect.Request[apiv1.DisableRuleRequest]) (*connect.Response[apiv1.Rule], error) {
	return h.setRuleStatus(ctx, req.Msg.RuleId, entity.RuleStatusDisabled)
}

func (h *Handler) PauseRule(ctx context.Context, req *connect.Request[apiv1.PauseRuleRequest]) (*connect.Response[apiv1.Rule], error) {
	return h.setRuleStatus(ctx, req.Msg.RuleId, entity.RuleStatusPaused)
}

func (h *Handler) ResumeRule(ctx context.Context, req *connect.Request[apiv1.ResumeRuleRequest]) (*connect.Response[apiv1.Rule], error) {
	return h.setRuleStatus(ctx, req.Msg.RuleId, entity.RuleStatusActive)
}

func (h *Handler) setRuleStatus(ctx context.Context, ruleID string, status entity.RuleStatus) (*connect.Response[apiv1.Rule], error) {
	if ruleID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rule ID is required"))
	}

	r, err := h.ownedRule(ctx, ruleID)
	if err != nil {
		return nil, err
	}

	r.Status = status
	updated, err := h.store.UpdateRule(ctx, r, []string{"status"})
	if err != nil {
		return nil, toConnectError(err)
	}

	proto, err := ruleToProto(updated)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(proto), nil
}

// --- Rule validation ---

func (h *Handler) ValidateRule(ctx context.Context, req *connect.Request[apiv1.ValidateRuleRequest]) (*connect.Response[apiv1.ValidateRuleResponse], error) {
	if req.Msg.Rule == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rule is required"))
	}

	var errs []string
	r := req.Msg.Rule
	if r.Name == "" {
		errs = append(errs, "rule name is required")
	}
	if r.RuleType == "" {
		errs = append(errs, "rule_type is required")
	}
	if r.PortfolioId == "" {
		errs = append(errs, "portfolio_id is required")
	}
	if r.Schedule != nil {
		if err := validateCronExpression(r.Schedule.CronExpression); err != nil {
			errs = append(errs, err.Error())
		}
	}

	// The engine's configuration and the portfolio membership are judged by the
	// check CreateRule runs. Without a type and portfolio its verdict would only
	// repeat what is already reported. The schedule was judged above.
	if r.RuleType != "" && r.PortfolioId != "" {
		noSchedule := proto.Clone(r).(*apiv1.Rule)
		noSchedule.Schedule = nil
		candidate, err := ruleFromProto(noSchedule)
		if err != nil {
			errs = append(errs, fmt.Sprintf("configuration: %v", err))
		} else if err := h.validateConfiguration(ctx, candidate); err != nil {
			var ce *connect.Error
			if !errors.As(err, &ce) || ce.Code() != connect.CodeInvalidArgument {
				return nil, err
			}
			errs = append(errs, ce.Message())
		}
	}

	return connect.NewResponse(&apiv1.ValidateRuleResponse{
		Valid:            len(errs) == 0,
		ValidationErrors: errs,
	}), nil
}

// --- RuleExecution CRUD ---

func (h *Handler) CreateRuleExecution(ctx context.Context, req *connect.Request[apiv1.CreateRuleExecutionRequest]) (*connect.Response[apiv1.RuleExecution], error) {
	if req.Msg.RuleExecution == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rule_execution is required"))
	}

	e, err := ruleExecutionFromProto(req.Msg.RuleExecution)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// The execution's rule must belong to the caller.
	rule, err := h.ownedRule(ctx, e.RuleID)
	if err != nil {
		return nil, err
	}
	if e.UserID == "" {
		e.UserID = rule.UserID // keep executions visible to the rule owner's scope
	}

	created, err := h.store.CreateRuleExecution(ctx, e)
	if err != nil {
		return nil, notTheirs(err, "portfolio or user not found")
	}

	proto, err := ruleExecutionToProto(created)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(proto), nil
}

func (h *Handler) GetRuleExecution(ctx context.Context, req *connect.Request[apiv1.GetRuleExecutionRequest]) (*connect.Response[apiv1.RuleExecution], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("execution ID is required"))
	}

	e, err := h.store.GetRuleExecution(ctx, req.Msg.Id)
	if err != nil {
		return nil, toConnectError(err)
	}
	_, access, err := h.readableRule(ctx, e.RuleID)
	if err != nil {
		return nil, err
	}

	proto, err := ruleExecutionToProto(e)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if access != nil {
		proto = executionForGuest(proto)
	}
	return connect.NewResponse(proto), nil
}

func (h *Handler) UpdateRuleExecution(ctx context.Context, req *connect.Request[apiv1.UpdateRuleExecutionRequest]) (*connect.Response[apiv1.RuleExecution], error) {
	if req.Msg.RuleExecution == nil || req.Msg.RuleExecution.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rule_execution with ID is required"))
	}

	existing, err := h.store.GetRuleExecution(ctx, req.Msg.RuleExecution.Id)
	if err != nil {
		return nil, toConnectError(err)
	}
	if _, err := h.ownedRule(ctx, existing.RuleID); err != nil {
		return nil, err
	}

	var fields []string
	if req.Msg.UpdateMask != nil {
		fields = req.Msg.UpdateMask.Paths
	}

	e, err := ruleExecutionFromProto(req.Msg.RuleExecution)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	updated, err := h.store.UpdateRuleExecution(ctx, e, fields)
	if err != nil {
		return nil, toConnectError(err)
	}

	proto, err := ruleExecutionToProto(updated)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(proto), nil
}

func (h *Handler) ListRuleExecutions(ctx context.Context, req *connect.Request[apiv1.ListRuleExecutionsRequest]) (*connect.Response[apiv1.ListRuleExecutionsResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	// Scope to the caller; explicit override is admin-only.
	opts := ListRuleExecutionsOpts{UserID: user.ID}
	if req.Msg.RuleId != nil {
		opts.RuleID = *req.Msg.RuleId
	}
	if req.Msg.PortfolioId != nil {
		opts.PortfolioID = *req.Msg.PortfolioId
	}
	if req.Msg.UserId != nil && *req.Msg.UserId != "" && user.IsAdmin() {
		opts.UserID = *req.Msg.UserId
	}
	if req.Msg.Status != nil {
		opts.Status = entity.ExecutionStatus(*req.Msg.Status)
	}
	if req.Msg.From != nil {
		t := req.Msg.From.AsTime()
		opts.From = &t
	}
	if req.Msg.To != nil {
		t := req.Msg.To.AsTime()
		opts.To = &t
	}
	if req.Msg.PageSize != nil {
		opts.PageSize = int(*req.Msg.PageSize)
	}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}

	guest := false
	if opts.UserID == user.ID {
		ownerID, err := h.ownerOfShared(ctx, opts.PortfolioID, opts.RuleID)
		if err != nil {
			return nil, err
		}
		if ownerID != "" {
			opts.UserID, guest = ownerID, true
		}
	}
	executions, nextPageToken, err := h.store.ListRuleExecutions(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}

	protoExecs := make([]*apiv1.RuleExecution, 0, len(executions))
	for _, e := range executions {
		p, err := ruleExecutionToProto(e)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if guest {
			p = executionForGuest(p)
		}
		protoExecs = append(protoExecs, p)
	}

	return connect.NewResponse(&apiv1.ListRuleExecutionsResponse{
		RuleExecutions: protoExecs,
		NextPageToken:  nextPageToken,
	}), nil
}

// --- Execution ---
// ExecuteRule and SimulateRule live in execute.go.

func (h *Handler) CancelRuleExecution(ctx context.Context, req *connect.Request[apiv1.CancelRuleExecutionRequest]) (*connect.Response[emptypb.Empty], error) {
	if req.Msg.ExecutionId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("execution_id is required"))
	}

	exec, err := h.store.GetRuleExecution(ctx, req.Msg.ExecutionId)
	if err != nil {
		return nil, toConnectError(err)
	}
	if _, err := h.ownedRule(ctx, exec.RuleID); err != nil {
		return nil, err
	}
	// Under the rule's lock the execution is read again: a run or the
	// confirmation pass may have moved it since the read above.
	defer h.locks.lock(exec.RuleID)()
	if exec, err = h.store.GetRuleExecution(ctx, exec.ID); err != nil {
		return nil, toConnectError(err)
	}

	// Only a pending execution can be cancelled: its trades wait on a
	// signature or a block. A run in progress is placing trades that cannot be
	// recalled, and its own record would overwrite the cancel anyway.
	if exec.Status != entity.ExecutionStatusPending {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("execution cannot be cancelled"))
	}
	results, err := execution.ParseSummary(exec.ExecutionSummary)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	for i := range results {
		switch results[i].State {
		case execution.StateSubmitted:
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("execution has a transaction on its way to a block; it cannot be withdrawn"))
		case execution.StatePendingSignature:
			if results[i], err = execution.Expire(results[i], "cancelled by its owner"); err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
		}
	}
	// Cancelled whatever the trades say: an execution with no trades left to
	// expire is still one its owner stopped.
	summary, err := execution.Summary(results)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	now := time.Now()
	exec.Status = entity.ExecutionStatusCancelled
	exec.ErrorMessage = "cancelled by its owner"
	exec.ExecutionSummary = summary
	exec.CompletedAt = &now
	if _, err := h.store.UpdateRuleExecution(ctx, exec, []string{"status", "error_message", "execution_summary", "completed_at"}); err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&emptypb.Empty{}), nil
}

// --- Error conversion ---

// notTheirs is toConnectError for a write that names a row which has to belong to
// the owner of the rule. The database refuses one that does not, by a foreign key;
// the caller is told what they are told of a row that does not exist, and nothing
// in the words of the database.
func notTheirs(err error, notFound string) error {
	var refused *store.ConstraintError
	if errors.As(err, &refused) && refused.Kind == store.ConstraintForeignKey {
		return connect.NewError(connect.CodeNotFound, errors.New(notFound))
	}
	return toConnectError(err)
}

func toConnectError(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	if errors.Is(err, store.ErrInvalidArgument) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	if errors.Is(err, store.ErrRuleChanged) {
		return connect.NewError(connect.CodeAborted, err)
	}
	if errors.Is(err, store.ErrConstraint) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// --- Conversion helpers ---

func ruleFromProto(p *apiv1.Rule) (*entity.Rule, error) {
	r := &entity.Rule{
		ID:          p.Id,
		Name:        p.Name,
		Description: p.Description,
		RuleType:    p.RuleType,
		PortfolioID: p.PortfolioId,
		UserID:      p.UserId,
		Status:      entity.RuleStatus(p.Status),
	}

	if p.Configuration != nil {
		b, err := p.Configuration.MarshalJSON()
		if err != nil {
			return nil, err
		}
		r.Configuration = json.RawMessage(b)
	}

	if p.Schedule != nil {
		s := &entity.RuleSchedule{
			CronExpression: p.Schedule.CronExpression,
			Timezone:       p.Schedule.Timezone,
			OneTime:        p.Schedule.OneTime,
		}
		if p.Schedule.ExecuteAfter != nil {
			t := p.Schedule.ExecuteAfter.AsTime()
			s.ExecuteAfter = &t
		}
		if err := validateCronExpression(s.CronExpression); err != nil {
			return nil, err
		}
		r.Schedule = s
	}

	return r, nil
}

// minRuleInterval is the shortest period a rule may fire on. Rule executions
// will drive syncs and price fetches, each of which spends a provider's metered
// allowance — "@every 1s" would be a fan-out generator, and it is far easier to
// refuse it now than to explain the bill later.
const minRuleInterval = time.Minute

// validateCronExpression rejects a schedule the scheduler could not honour, at
// the point it is written rather than at the next reload where it would only be
// skipped and silently never run.
func validateCronExpression(spec string) error {
	if spec == "" {
		return nil
	}
	sched, err := cron.ParseStandard(spec)
	if err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", spec, err)
	}

	// ParseStandard accepts "@every 1s"; the five-field form cannot express
	// anything under a minute, so only the descriptors need this check.
	first := sched.Next(time.Now())
	if sched.Next(first).Sub(first) < minRuleInterval {
		return fmt.Errorf("cron expression %q fires more often than once a minute", spec)
	}
	return nil
}

func ruleToProto(r *entity.Rule) (*apiv1.Rule, error) {
	p := &apiv1.Rule{
		Id:          r.ID,
		Name:        r.Name,
		Description: r.Description,
		RuleType:    r.RuleType,
		PortfolioId: r.PortfolioID,
		UserId:      r.UserID,
		Status:      apiv1.RuleStatus(r.Status),
		CreatedAt:   timestamppb.New(r.CreatedAt),
		UpdatedAt:   timestamppb.New(r.UpdatedAt),
	}

	if len(r.Configuration) > 0 {
		s := &structpb.Struct{}
		if err := s.UnmarshalJSON(r.Configuration); err != nil {
			return nil, err
		}
		p.Configuration = s
	}

	if r.Schedule != nil {
		s := &apiv1.RuleSchedule{
			CronExpression: r.Schedule.CronExpression,
			Timezone:       r.Schedule.Timezone,
			OneTime:        r.Schedule.OneTime,
		}
		if r.Schedule.ExecuteAfter != nil {
			s.ExecuteAfter = timestamppb.New(*r.Schedule.ExecuteAfter)
		}
		p.Schedule = s
	}

	return p, nil
}

func ruleExecutionFromProto(p *apiv1.RuleExecution) (*entity.RuleExecution, error) {
	e := &entity.RuleExecution{
		ID:                    p.Id,
		RuleID:                p.RuleId,
		Status:                entity.ExecutionStatus(p.Status),
		CreatedTransactionIDs: p.CreatedTransactionIds,
		AffectedHoldingIDs:    p.AffectedHoldingIds,
		TransactionsCreated:   p.TransactionsCreated,
	}
	if p.PortfolioId != nil {
		e.PortfolioID = *p.PortfolioId
	}
	if p.UserId != nil {
		e.UserID = *p.UserId
	}
	if p.ErrorMessage != nil {
		e.ErrorMessage = *p.ErrorMessage
	}
	if p.StartedAt != nil {
		e.StartedAt = p.StartedAt.AsTime()
	}
	if p.CompletedAt != nil {
		t := p.CompletedAt.AsTime()
		e.CompletedAt = &t
	}
	if p.ExecutionSummary != nil {
		b, err := p.ExecutionSummary.MarshalJSON()
		if err != nil {
			return nil, err
		}
		e.ExecutionSummary = json.RawMessage(b)
	}
	return e, nil
}

func ruleExecutionToProto(e *entity.RuleExecution) (*apiv1.RuleExecution, error) {
	p := &apiv1.RuleExecution{
		Id:                    e.ID,
		RuleId:                e.RuleID,
		Status:                apiv1.ExecutionStatus(e.Status),
		CreatedTransactionIds: e.CreatedTransactionIDs,
		AffectedHoldingIds:    e.AffectedHoldingIDs,
		TransactionsCreated:   e.TransactionsCreated,
		StartedAt:             timestamppb.New(e.StartedAt),
	}
	if e.PortfolioID != "" {
		p.PortfolioId = &e.PortfolioID
	}
	if e.UserID != "" {
		p.UserId = &e.UserID
	}
	if e.ErrorMessage != "" {
		p.ErrorMessage = &e.ErrorMessage
	}
	if e.CompletedAt != nil {
		p.CompletedAt = timestamppb.New(*e.CompletedAt)
	}
	if len(e.ExecutionSummary) > 0 {
		s := &structpb.Struct{}
		if err := s.UnmarshalJSON(e.ExecutionSummary); err != nil {
			return nil, err
		}
		p.ExecutionSummary = s
	}
	return p, nil
}
