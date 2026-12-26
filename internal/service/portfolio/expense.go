package portfolio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// maxOutflowRawEntries and maxOutflowRawKeyLen / maxOutflowRawValueLen bound
	// the raw payload one manual row may store: a client-supplied map is data,
	// not a scratch pad. Keys get their own, smaller limit.
	maxOutflowRawEntries  = 100
	maxOutflowRawKeyLen   = 256
	maxOutflowRawValueLen = 4096
	// maxOutflowTextLen bounds the free-text fields a manual row carries (txid,
	// counterparty, chain, payee), in characters (runes).
	maxOutflowTextLen = 512
)

// normalizeAddress is the one spelling addresses are compared in: trimmed, lower
// case. The own-address set, a request's counterparty and a wallet transfer's
// counterparty all go through it.
func normalizeAddress(addr string) string { return strings.ToLower(strings.TrimSpace(addr)) }

// cleanPayee is a payee, or a part of one to search by, as it is stored. A zero
// byte is refused here because the database cannot hold one in a text.
func cleanPayee(raw string) (string, error) {
	payee := strings.TrimSpace(raw)
	if utf8.RuneCountInString(payee) > maxOutflowTextLen {
		return "", fmt.Errorf("payee is longer than %d characters", maxOutflowTextLen)
	}
	if strings.ContainsRune(payee, 0) {
		return "", errors.New("payee has a zero byte in it")
	}
	return payee, nil
}

// errExpenseCategoryNotFound is the one answer for a category that is missing
// and for one another user owns: a caller cannot tell the two apart.
var errExpenseCategoryNotFound = errors.New("expense category not found")

// --- Expense categories ---

// ListExpenseCategories returns the system categories and the caller's own, or
// those of the owner of the portfolio named: the two-level tree is built from the
// parent ids.
func (h *Handler) ListExpenseCategories(ctx context.Context, req *connect.Request[apiv1.ListExpenseCategoriesRequest]) (*connect.Response[apiv1.ListExpenseCategoriesResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	ownerID, viewed := user.ID, ""
	if id := req.Msg.GetPortfolioId(); id != "" {
		p, guest, err := h.readablePortfolio(ctx, id)
		if err != nil {
			return nil, err
		}
		ownerID = p.UserID
		if guest && p.Access != entity.AccessEdit {
			viewed = p.ID
		}
	}
	categories, err := h.store.ListExpenseCategories(ctx, ownerID)
	if err != nil {
		return nil, toConnectError(err)
	}
	if viewed != "" {
		if categories, err = h.categoriesInUse(ctx, viewed, categories); err != nil {
			return nil, err
		}
	}
	out := make([]*apiv1.ExpenseCategory, 0, len(categories))
	for _, c := range categories {
		out = append(out, expenseCategoryToProto(c))
	}
	return connect.NewResponse(&apiv1.ListExpenseCategoriesResponse{Categories: out}), nil
}

// CreateExpenseCategory adds a top-level category or a subcategory of one. A
// parent that is another user's category reads as not found; the system top
// level is shared and may be named.
func (h *Handler) CreateExpenseCategory(ctx context.Context, req *connect.Request[apiv1.CreateExpenseCategoryRequest]) (*connect.Response[apiv1.CreateExpenseCategoryResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required"))
	}
	category := &entity.ExpenseCategory{UserID: user.ID, Name: name}
	if parentID := strings.TrimSpace(req.Msg.GetParentId()); parentID != "" {
		parent, err := h.usableCategory(ctx, parentID)
		if err != nil {
			return nil, err
		}
		if parent.ParentID != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("categories are two levels: a parent must be a top level"))
		}
		category.ParentID = parent.ID
	}
	created, err := h.store.CreateExpenseCategory(ctx, category)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&apiv1.CreateExpenseCategoryResponse{Category: expenseCategoryToProto(created)}), nil
}

// usableCategory loads a category the caller may name, checked against the
// caller: ClassifyOutflows reads the caller's own events, so the caller is the
// owner there.
func (h *Handler) usableCategory(ctx context.Context, categoryID string) (*entity.ExpenseCategory, error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	return h.usableCategoryFor(ctx, user.ID, categoryID)
}

// usableCategoryFor loads a category ownerID may name: a system one, which
// belongs to nobody, or one of ownerID's own. Categories are personal, so an
// administrator gets no exception: another user's category reads as missing,
// exactly as one that does not exist, so its existence is not leaked and its
// owner can still delete it. It is ownerID and not the caller because a manual
// import into another owner's account validates against that account's owner.
func (h *Handler) usableCategoryFor(ctx context.Context, ownerID, categoryID string) (*entity.ExpenseCategory, error) {
	category, err := h.store.GetExpenseCategory(ctx, categoryID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errExpenseCategoryNotFound)
		}
		return nil, toConnectError(err)
	}
	if !category.IsSystem() && category.UserID != ownerID {
		return nil, connect.NewError(connect.CodeNotFound, errExpenseCategoryNotFound)
	}
	return category, nil
}

// --- Outflows ---

// ListUnclassifiedOutflows pages the caller's candidate outflows that are not
// classified yet, oldest executed_at first. An outflow to an address of another
// account of the same owner is a transfer, and the query leaves it out, so it
// never occupies a row of the page.
func (h *Handler) ListUnclassifiedOutflows(ctx context.Context, req *connect.Request[apiv1.ListUnclassifiedOutflowsRequest]) (*connect.Response[apiv1.ListUnclassifiedOutflowsResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	payee, err := cleanPayee(req.Msg.GetPayee())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	accountID, ownerID := strings.TrimSpace(req.Msg.GetAccountId()), user.ID
	shared, err := h.store.SharedAccount(ctx, user.ID, accountID)
	if err != nil {
		return nil, toConnectError(err)
	}
	if shared != nil {
		ownerID = shared.OwnerID
	}
	own, gaps, err := h.ownerAddresses(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	toProto := ledgerEventToProto
	opts := ListLedgerOpts{
		UserID:                user.ID,
		AccountID:             accountID,
		UnclassifiedOutflows:  true,
		ExcludeCounterparties: own.all(),
		Payee:                 payee,
		PageSize:              int(req.Msg.GetPageSize()),
		PageToken:             req.Msg.GetPageToken(),
	}
	if shared != nil {
		if opts.Payee != "" {
			return nil, errPayeeOfOwner
		}
		opts.UserID, opts.PortfolioID = "", shared.PortfolioID
		gaps = gaps.forGuest()
		toProto = ledgerEventForGuest
	}
	if req.Msg.ExecutedFrom != nil {
		opts.ExecutedFrom = req.Msg.ExecutedFrom.AsTime()
	}
	if req.Msg.ExecutedTo != nil {
		opts.ExecutedTo = req.Msg.ExecutedTo.AsTime()
	}
	events, next, err := h.store.ListLedgerEvents(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}
	out := make([]*apiv1.Outflow, 0, len(events))
	for _, e := range events {
		outflow := &apiv1.Outflow{Event: toProto(e)}
		if e.Counterparty != "" {
			outflow.Counterparty = &e.Counterparty
		}
		out = append(out, outflow)
	}
	return connect.NewResponse(&apiv1.ListUnclassifiedOutflowsResponse{
		Outflows:      out,
		NextPageToken: next,
		// The listing leaves out an unreadable account, so its addresses are
		// missing from the query and an own transfer can surface here.
		Warnings: gaps.warnings("this list may contain transfers between the owner's own accounts"),
	}), nil
}

// addressGaps is what is missing from the addresses a transfer to self is told
// by. A list or a plan warns about it; a commit refuses while an account of the
// owner's own is missing, which the owner can repair.
type addressGaps struct {
	// unreadable is how many of the owner's accounts could not be read.
	unreadable int
	// others says that so could not an account of somebody whose portfolios and the
	// owner's are open to each other, or, for a guest, that something is missing
	// and not what.
	others bool
}

// addresses is what tells a transfer from spending: an outflow's counterparty is
// looked up in it, lower case.
type addresses struct {
	// own is the user's own accounts. An outflow to one is a transfer to self,
	// whatever it was classified as.
	own map[string]bool
	// others is the accounts of other people, in the portfolios opened to the user
	// by somebody to whom the user opened one too (ADR-015, decision 9). What is in
	// it is somebody else's to say, so it speaks only of an outflow nobody
	// classified, and a report says how much was left out by it.
	others map[string]bool
}

func (a addresses) all() []string {
	out := maps.Clone(a.own)
	maps.Copy(out, a.others)
	return sortedKeys(out)
}

// ownerAddresses is the addresses of the accounts a user has or is shown. Account
// data is encrypted, so it is read through the store and handed to a query as a
// list, not read in SQL.
func (h *Handler) ownerAddresses(ctx context.Context, userID string) (addresses, addressGaps, error) {
	unreadable, err := h.store.ListUnreadableAccounts(ctx, userID)
	if err != nil {
		return addresses{}, addressGaps{}, toConnectError(err)
	}
	mutual, partial, err := h.store.AccountsOpenBothWays(ctx, userID)
	if err != nil {
		return addresses{}, addressGaps{}, toConnectError(err)
	}
	out := addresses{own: map[string]bool{}, others: map[string]bool{}}
	add := func(to map[string]bool, accounts []*entity.Account) {
		for _, a := range accounts {
			for _, addr := range walletAddresses(a) {
				if n := normalizeAddress(addr); n != "" {
					to[n] = true
				}
			}
		}
	}
	add(out.others, mutual)
	pageToken := ""
	for {
		accounts, next, err := h.store.ListAccounts(ctx, ListAccountsOpts{UserID: userID, PageSize: maxImportBatch, PageToken: pageToken})
		if err != nil {
			return addresses{}, addressGaps{}, toConnectError(err)
		}
		add(out.own, accounts)
		if next == "" {
			return out, addressGaps{unreadable: len(unreadable), others: partial}, nil
		}
		pageToken = next
	}
}

// forGuest says that something is missing and nothing of the owner's accounts.
func (g addressGaps) forGuest() addressGaps {
	return addressGaps{others: g.others || g.unreadable > 0}
}

// warnings says that a list or plan was built without some addresses, so the
// own-address rule is incomplete. It is nil when nothing is missing, leaving the
// response unchanged.
func (g addressGaps) warnings(effect string) []string {
	var out []string
	if g.unreadable > 0 {
		out = append(out, fmt.Sprintf("%d %s of the owner cannot be read, so %s", g.unreadable, accountWord(g.unreadable), effect))
	}
	if g.others {
		out = append(out, "not every address is known, so "+effect)
	}
	return out
}

// refuseUnreadableOwnAddresses stops a commit while any of the owner's
// accounts cannot be read: its addresses are missing, so the own-address rule
// cannot tell a transfer to self from spending.
func refuseUnreadableOwnAddresses(unreadable int) error {
	// FailedPrecondition, not a bare error as for broker work: the caller must repair the account before retrying.
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("%w: %d %s of the owner cannot be read, so the own-address rule cannot be applied",
			store.ErrUnreadable, unreadable, accountWord(unreadable)))
}

func accountWord(n int) string {
	if n == 1 {
		return "account"
	}
	return "accounts"
}

// sortedKeys is the map's keys in a fixed order, so the same query is sent for
// the same set.
func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ClassifyOutflows plans (dry_run, the default) or records the classification
// of outflow events. An outflow whose counterparty is an address of another
// account of the same owner is a transfer whatever the request says, so it can
// never be recorded as spending. Repeating a committed plan writes nothing:
// each item then reports unchanged.
//
// Every item's failure is its own: an unknown kind, an event that is not a
// candidate, a missing category, a malformed or repeated event id all land in
// the item's error and the rest of the plan still applies.
func (h *Handler) ClassifyOutflows(ctx context.Context, req *connect.Request[apiv1.ClassifyOutflowsRequest]) (*connect.Response[apiv1.ClassifyOutflowsResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	items := req.Msg.GetClassifications()
	if len(items) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("classifications are required"))
	}
	if len(items) > maxImportBatch {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("plan too large: %d classifications, max %d", len(items), maxImportBatch))
	}

	// Validate and canonicalise each event id before any lookup, so one
	// malformed or repeated id is that item's failure and not the whole batch's:
	// ListLedgerEvents refuses a set that holds a non-UUID, and the contract is
	// per item. uuid.Parse accepts urn:uuid:, braces and no hyphens; the store's
	// uuid cast and the lower-case byID keys do not, so the canonical spelling is
	// what goes into the set, the lookup and the duplicate check.
	seen := map[string]bool{}
	itemErr := make([]error, len(items))
	id := make([]string, len(items))
	var valid []string
	for i, item := range items {
		raw := strings.TrimSpace(item.GetEventId())
		if raw == "" {
			itemErr[i] = errors.New("event_id is required")
			continue
		}
		parsed, err := uuid.Parse(raw)
		if err != nil {
			itemErr[i] = errors.New("event_id is not a UUID")
			continue
		}
		if seen[parsed.String()] {
			itemErr[i] = errors.New("event classified twice in one request")
			continue
		}
		id[i] = parsed.String()
		seen[id[i]] = true
		valid = append(valid, id[i])
	}

	// The plan is dry by default: a caller has to say so to commit one.
	dryRun := true
	if req.Msg.DryRun != nil {
		dryRun = req.Msg.GetDryRun()
	}
	own, gaps, err := h.ownerAddresses(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if gaps.unreadable > 0 && !dryRun {
		return nil, refuseUnreadableOwnAddresses(gaps.unreadable)
	}
	events, _, err := h.store.ListLedgerEvents(ctx, ListLedgerOpts{UserID: user.ID, IDs: valid, PageSize: maxImportBatch})
	if err != nil {
		return nil, toConnectError(err)
	}
	byID := make(map[string]*entity.LedgerEvent, len(events))
	for _, e := range events {
		byID[e.ID] = e
	}
	judges, err := h.judgeSharedOutflows(ctx, user.ID, valid, byID)
	if err != nil {
		return nil, err
	}
	out := &apiv1.ClassifyOutflowsResponse{
		DryRun: dryRun,
		// A plan still runs, but without the missing addresses it can call an
		// own transfer spending.
		Warnings: gaps.warnings("this plan may classify a transfer between the owner's own accounts as spending"),
	}
	for i, item := range items {
		// Results are reported under the id the caller sent, not the canonical
		// one.
		result := &apiv1.OutflowClassificationResult{EventId: item.GetEventId()}
		switch {
		case itemErr[i] != nil:
			setResultError(result, itemErr[i])
		case judges[id[i]].refusal != nil:
			setResultError(result, judges[id[i]].refusal)
		case judges[id[i]].own != nil:
			result = h.planOutflow(ctx, byID[id[i]], judges[id[i]].own, item, dryRun, judges[id[i]].ownerID, true)
		default:
			result = h.planOutflow(ctx, byID[id[i]], own.own, item, dryRun, user.ID, false)
		}
		if result.Error != nil {
			out.Failed++
		} else if result.Unchanged {
			out.UnchangedCount++
		} else {
			out.Changed++
		}
		if result.Error == nil && expenseKindFromProto(result.Kind).IsSpending() {
			out.SpendEvents++
		}
		out.Items = append(out.Items, result)
	}
	return connect.NewResponse(out), nil
}

// planOutflow decides and, unless planning, writes one classification, under a
// category of ownerID, whose account the event is in; a guest is anybody but them
// and takes no confirmed arrival off. Failures are the item's, so the rest of the
// plan still applies.
func (h *Handler) planOutflow(ctx context.Context, event *entity.LedgerEvent, own map[string]bool, item *apiv1.OutflowClassification, dryRun bool, ownerID string, guest bool) *apiv1.OutflowClassificationResult {
	result := &apiv1.OutflowClassificationResult{EventId: item.GetEventId()}
	fail := func(err error) *apiv1.OutflowClassificationResult {
		setResultError(result, err)
		return result
	}
	switch {
	case event == nil:
		return fail(errors.New("outflow event not found"))
	case !event.IsOutflowCandidate():
		return fail(errors.New("event is not an outflow candidate"))
	}

	requestedKind := expenseKindFromProto(item.GetKind())
	if requestedKind == "" {
		// Unspecified is the absence of a decision: it would clear the event's
		// classification, so it is refused rather than written.
		return fail(errors.New("a classification needs a kind"))
	}
	kind, categoryID, ownTransfer := applyOwnTransfer(requestedKind, strings.TrimSpace(item.GetCategoryId()), event.Counterparty, own)
	if !ownTransfer {
		if err := entity.ValidExpense(kind, categoryID); err != nil {
			return fail(err)
		}
		if kind.RequiresCategory() {
			if _, err := h.usableCategoryFor(ctx, ownerID, categoryID); err != nil {
				return fail(err)
			}
		}
	}

	result.Kind = expenseKindToProto[kind]
	if categoryID != "" {
		result.CategoryId = &categoryID
	}
	// Saying "own transfer" again about one whose confirmed arrival is gone is an
	// answer: it needs none.
	if event.ExpenseKind == kind && event.CategoryID == categoryID && !arrivalLost(event) {
		result.Unchanged = true
		return result
	}
	if dryRun {
		return result
	}
	changed, err := h.store.SetLedgerEventExpense(ctx, event.ID, kind, categoryID, guest)
	if err != nil {
		return fail(err)
	}
	result.Unchanged = !changed
	return result
}

// ImportOutflow records one outflow by hand on a manual account of the caller.
// The event is a withdrawal with one out leg, classified as spending under the
// given category, and its source is manual — the only path that writes that
// source. A counterparty that is an address of another account of the owner is
// recorded as a transfer to self instead, exactly as ClassifyOutflows does. A
// txid is the dedup key when given; without one every commit writes a new
// event.
func (h *Handler) ImportOutflow(ctx context.Context, req *connect.Request[apiv1.ImportOutflowRequest]) (*connect.Response[apiv1.ImportOutflowResponse], error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("asset resolution not configured"))
	}
	if _, ok := middleware.UserFromContext(ctx); !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	if strings.TrimSpace(req.Msg.GetAccountId()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("account_id is required"))
	}
	account, err := h.ownedAccount(ctx, req.Msg.GetAccountId())
	if err != nil {
		return nil, err
	}
	if account.Type != entity.AccountTypeManual {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("a %s account's ledger is written by its sync; a manual outflow goes into a manual account", account.Type))
	}
	if req.Msg.GetExecutedAt() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("executed_at is required"))
	}
	txid := strings.TrimSpace(req.Msg.GetTxid())
	counterparty := normalizeAddress(req.Msg.GetCounterparty())
	chain := strings.TrimSpace(req.Msg.GetChain())
	payee, err := cleanPayee(req.Msg.GetPayee())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	for name, value := range map[string]string{"txid": txid, "counterparty": counterparty, "chain": chain} {
		if utf8.RuneCountInString(value) > maxOutflowTextLen {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("%s is longer than %d characters", name, maxOutflowTextLen))
		}
	}
	if len(req.Msg.Raw) > maxOutflowRawEntries {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("raw has %d entries, max %d", len(req.Msg.Raw), maxOutflowRawEntries))
	}
	for key, value := range req.Msg.Raw {
		if utf8.RuneCountInString(key) > maxOutflowRawKeyLen || utf8.RuneCountInString(value) > maxOutflowRawValueLen {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("a raw key is longer than %d characters or a value longer than %d", maxOutflowRawKeyLen, maxOutflowRawValueLen))
		}
	}

	// A simulation by default: only an explicit false writes.
	dryRun := true
	if req.Msg.DryRun != nil {
		dryRun = req.Msg.GetDryRun()
	}

	// A manual import into another owner's account is validated against that
	// owner, not the caller: an administrator may act on the account, but its
	// addresses and categories are the owner's.
	own, gaps, err := h.ownerAddresses(ctx, account.UserID)
	if err != nil {
		return nil, err
	}
	if gaps.unreadable > 0 && !dryRun {
		return nil, refuseUnreadableOwnAddresses(gaps.unreadable)
	}
	kind := entity.ExpenseSpend
	if req.Msg.GetOneOff() {
		kind = entity.ExpenseOneOff
	}
	kind, categoryID, ownTransfer := applyOwnTransfer(kind, strings.TrimSpace(req.Msg.GetCategoryId()), counterparty, own.own)
	if !ownTransfer {
		if categoryID == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("category_id is required"))
		}
		if _, err := h.usableCategoryFor(ctx, account.UserID, categoryID); err != nil {
			return nil, err
		}
	}

	assetID, err := h.resolveLedgerAsset(ctx, &apiv1.ImportLedgerLeg{AssetId: req.Msg.AssetId, Symbol: req.Msg.Symbol})
	if err != nil {
		if errors.Is(err, errAssetNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	parsed, err := amount.Parse(req.Msg.GetAmount())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid amount %q: %w", req.Msg.GetAmount(), err))
	}
	if !parsed.IsPositive() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("amount must be positive; direction carries the sign"))
	}
	decimals := uint32(defaultImportDecimals)
	if req.Msg.Decimals != nil {
		decimals = *req.Msg.Decimals
	}
	if err := amount.CheckDecimals(decimals); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	rawAmount := parsed.Shift(entity.DecI32(decimals))
	if !rawAmount.IsInteger() {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("amount %s has more fractional digits than decimals=%d", req.Msg.GetAmount(), decimals))
	}
	importID, err := resolveImportID(req.Msg.ImportId)
	if err != nil {
		return nil, err
	}

	event := &entity.LedgerEvent{
		AccountID:    account.ID,
		Kind:         entity.LedgerKindWithdrawal,
		ExecutedAt:   req.Msg.ExecutedAt.AsTime().UTC().Truncate(time.Microsecond),
		ExternalRef:  txid,
		Source:       string(entity.SourceManual),
		ImportID:     importID,
		Counterparty: counterparty,
		Payee:        payee,
		ExpenseKind:  kind,
		CategoryID:   categoryID,
		Legs: []entity.LedgerLeg{{
			AssetID:   assetID,
			Direction: entity.LedgerOut,
			Role:      entity.LedgerRolePrincipal,
			Amount:    rawAmount,
			Decimals:  decimals,
			Chain:     chain,
		}},
	}
	if len(req.Msg.Raw) > 0 {
		raw, err := json.Marshal(req.Msg.Raw)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("raw: %w", err))
		}
		event.Raw = raw
	}
	if err := event.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	resp := &apiv1.ImportOutflowResponse{
		ImportId: importID,
		DryRun:   dryRun,
		Kind:     expenseKindToProto[kind],
		// A plan still runs, but without the missing addresses it can call an
		// own transfer spending.
		Warnings: gaps.warnings("this plan may classify a transfer between the owner's own accounts as spending"),
	}
	if categoryID != "" {
		resp.CategoryId = &categoryID
	}
	if event.ExternalRef != "" {
		storedKind, storedCategory, exists, err := h.store.LedgerEventExpense(ctx, account.ID, event.Source, event.ExternalRef)
		if err != nil {
			return nil, toConnectError(err)
		}
		if exists {
			// A skipped row reports what the stored event carries, not what the
			// request asked for.
			resp.Skipped = true
			setStoredClassification(resp, storedKind, storedCategory)
			return connect.NewResponse(resp), nil
		}
	}
	if dryRun {
		return connect.NewResponse(resp), nil
	}
	created, err := h.store.CreateLedgerEvent(ctx, event)
	switch {
	case errors.Is(err, store.ErrAlreadyExists):
		resp.Skipped = true
		// A concurrent import landed first: report what it stored when it is
		// readable, and otherwise no classification rather than the request's.
		if storedKind, storedCategory, exists, rerr := h.store.LedgerEventExpense(ctx, account.ID, event.Source, event.ExternalRef); rerr == nil && exists {
			setStoredClassification(resp, storedKind, storedCategory)
		} else {
			setStoredClassification(resp, "", "")
		}
	case err != nil:
		return nil, toConnectError(err)
	default:
		resp.EventId = &created.ID
	}
	return connect.NewResponse(resp), nil
}

// setStoredClassification fills a response with a stored event's classification,
// clearing what the request asked for: an unclassified row answers unspecified.
func setStoredClassification(resp *apiv1.ImportOutflowResponse, kind entity.ExpenseKind, categoryID string) {
	resp.Kind = expenseKindToProto[kind]
	resp.CategoryId = nil
	if categoryID != "" {
		resp.CategoryId = &categoryID
	}
}

// --- Converters ---

var expenseKindToProto = map[entity.ExpenseKind]apiv1.ExpenseKind{
	entity.ExpenseSpend:       apiv1.ExpenseKind_EXPENSE_KIND_SPEND,
	entity.ExpenseOwnTransfer: apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER,
	entity.ExpenseOneOff:      apiv1.ExpenseKind_EXPENSE_KIND_ONE_OFF,
	entity.ExpenseDuplicate:   apiv1.ExpenseKind_EXPENSE_KIND_DUPLICATE,
}

// expenseKindFromProto is the inverse of expenseKindToProto; an unspecified
// value maps to the empty kind, which the caller refuses per item (see
// planOutflow) rather than writing it.
func expenseKindFromProto(k apiv1.ExpenseKind) entity.ExpenseKind {
	for kind, proto := range expenseKindToProto {
		if proto == k {
			return kind
		}
	}
	return ""
}

// setResultError sets a plan item's failure message.
func setResultError(result *apiv1.OutflowClassificationResult, err error) {
	msg := err.Error()
	result.Error = &msg
}

// applyOwnTransfer turns an outflow whose counterparty is an address of another
// account of the owner into a transfer to self with no category — the one rule
// the classification plan and the manual import share. It reports whether it
// applied, so a caller validates a category only when it was not overridden.
func applyOwnTransfer(kind entity.ExpenseKind, categoryID, counterparty string, own map[string]bool) (entity.ExpenseKind, string, bool) {
	if own[normalizeAddress(counterparty)] {
		return entity.ExpenseOwnTransfer, "", true
	}
	return kind, categoryID, false
}

func expenseCategoryToProto(c *entity.ExpenseCategory) *apiv1.ExpenseCategory {
	out := &apiv1.ExpenseCategory{
		Id:        c.ID,
		Name:      c.Name,
		System:    c.IsSystem(),
		CreatedAt: timestamppb.New(c.CreatedAt),
		UpdatedAt: timestamppb.New(c.UpdatedAt),
	}
	if c.ParentID != "" {
		out.ParentId = &c.ParentID
	}
	return out
}
