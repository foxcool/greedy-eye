package mcpserver

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// Outflow classification: the tools that let an owner say what each transfer
// out of their accounts was. The backend finds the candidates and applies the
// own-address rule; the decision is the owner's, so every description here
// tells the client to ask rather than guess.

// assetIDsPerRead is the most ids the backend takes in one ListAssets call.
const assetIDsPerRead = 1000

// registerExpenseTools wires the read-only expense tools.
func registerExpenseTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_list_unclassified_outflows",
			readOnlyTool(),
			mcp.WithDescription("List transfers out of the owner's accounts that nobody has classified yet, oldest "+
				"first: assets left and none came back, so a swap or a protocol deposit is not here. Each row in "+
				"`outflows_human` has the event id, the date, the account name, each asset with its amount in asset "+
				"units, the counterparty address, the payee of an imported row and the transaction hash, as far as the backend knows them. "+
				"Unclassified outflows COUNT TOWARDS BURN until they are classified. "+
				"A row is not proof of spending. Deposits to an exchange appear here because deposit addresses are "+
				"unknown to the backend. Transfers between the owner's own accounts can appear too: a transfer "+
				"recorded before the backend kept counterparties has none until an admin has run "+
				"BackfillCounterparties on the instance, one sent to several addresses never has one, and `warnings` names accounts whose addresses could not be read. Do NOT classify "+
				"those as spending. "+crossChainSwapWarning+" NEVER guess what an outflow was or which category it belongs to: show the rows "+
				"to the user, ask, and pass the answers to eye_classify_outflows. "+
				"The list can hold well over a thousand rows, mostly from old wallets, and the backend gives no "+
				"total. Narrow it with account_id and the date range or, for imported rows, by payee (there is no filter by asset or counterparty), "+
				"and report `page_note`: a page is not the whole list while `next_page_token` is non-empty. Read-only."),
			mcp.WithString("account_id", mcp.Description("Only this account UUID. Omit for every account of the caller.")),
			mcp.WithString("payee", mcp.Description(payeeFilter)),
			mcp.WithString("executed_from", mcp.Description("executed_at lower bound, inclusive, RFC 3339.")),
			mcp.WithString("executed_to", mcp.Description("executed_at upper bound, exclusive, RFC 3339.")),
			mcp.WithNumber("page_size", mcp.Description("Outflows per page. Defaults to 20, at most 1000. "+
				"A row takes about 600 bytes, so prefer 100 or fewer."), mcp.Min(0)),
			mcp.WithString("page_token", mcp.Description("Continue: the `next_page_token` from the previous call. "+
				"It stays valid while rows are being classified.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := listOutflowsRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.Portfolio.ListUnclassifiedOutflows(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultJSON(outflowsPage(ctx, c, resp.Msg))
		},
	)

	s.AddTool(
		mcp.NewTool("eye_list_expense_categories",
			readOnlyTool(),
			mcp.WithDescription("List the expense categories an outflow can be classified under: the system top level "+
				"(system=true, shared) and the caller's own. The tree has two levels: a category with parent_id is a "+
				"subcategory of that top level. Offer these to the user when asking what an outflow was; do not pick "+
				"one for them. Read-only."),
		),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			resp, err := c.Portfolio.ListExpenseCategories(ctx, connect.NewRequest(&apiv1.ListExpenseCategoriesRequest{}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProto(resp.Msg)
		},
	)
}

// registerExpenseWriteTools wires the expense write tools. Registered under the
// same ENABLE_MUTATIONS gate as the other write tools.
func registerExpenseWriteTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_classify_outflows",
			writeTool(true, true),
			mcp.WithDescription("Record what outflows were, as the USER said: spending under a category, a one-off "+
				"spend, a transfer to the owner's own account, or a duplicate. Take event ids from "+
				"eye_list_unclassified_outflows and category ids from eye_list_expense_categories. NEVER guess a kind "+
				"or a category: ask the user about every outflow, and leave out the ones they are unsure of. "+
				"A deposit to the owner's own exchange account is own_transfer, and so is a transfer between their "+
				"own accounts, which can be listed while its counterparty is missing. Unclassified outflows count "+
				"towards burn; own_transfer and duplicate do not. "+
				"Simulation-first: dry_run defaults to true and returns the plan per item; show it with the date, "+
				"account, asset and amount of each outflow from the list, and repeat with dry_run=false only after "+
				"the user confirms. Report `classify_note`: items fail one by one while the rest are written, and an "+
				"outflow to an address of another account of the owner is recorded as own_transfer whatever was "+
				"asked. Repeating a committed call changes nothing. Classifying an event again overwrites its "+
				"classification; it can be replaced but not withdrawn. Replacing the own_transfer of a swap confirmed "+
				"elsewhere also undoes that confirmation. A commit is refused while an account of the "+
				"owner cannot be read."),
			mcp.WithString("classifications", mcp.Required(), mcp.Description(
				`JSON array, at most 500 items: [{"event_id":"...","kind":"spend","category_id":"..."}, ...]. Fields: `+
					`event_id (required), kind (required: spend = ordinary spending; one_off = spending kept out of `+
					`the monthly average; own_transfer = moved to another account of the owner; duplicate = the same `+
					`transfer is already recorded by another event), category_id (required for spend and one_off, `+
					`refused for the other two).`)),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := classifyOutflowsRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.Portfolio.ClassifyOutflows(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, classifyExtras(ctx, c.Portfolio, in, resp.Msg))
		},
	)

	s.AddTool(
		mcp.NewTool("eye_create_expense_category",
			writeTool(false, true),
			mcp.WithDescription("Add an expense category of the caller's own: a top level, or a subcategory of one. "+
				"Create one only when the user asks for it; prefer an existing category, because two names for one "+
				"thing split its spending. Simulation-first: dry_run defaults to true and answers with where the "+
				"category would go, the names already there and a warning when one matches; repeat with dry_run=false "+
				"after the user confirms. No tool here renames or deletes a category."),
			mcp.WithString("name", mcp.Required(), mcp.Description("Category name.")),
			mcp.WithString("parent_id", mcp.Description("UUID of the top-level category to put it under, a system one "+
				"or the caller's own. Omit to create a top level.")),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			name := strings.TrimSpace(req.GetString("name", ""))
			if name == "" {
				return mcp.NewToolResultError("name is required"), nil
			}
			parentID := strings.TrimSpace(req.GetString("parent_id", ""))

			// The RPC has no dry_run, so the plan is composed here from the
			// categories the new one would join.
			if req.GetBool("dry_run", true) { // default to the safe path
				resp, err := c.Portfolio.ListExpenseCategories(ctx, connect.NewRequest(&apiv1.ListExpenseCategoriesRequest{}))
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				plan, err := planExpenseCategory(resp.Msg.GetCategories(), name, parentID)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return resultJSON(plan)
			}

			resp, err := c.Portfolio.CreateExpenseCategory(ctx, connect.NewRequest(&apiv1.CreateExpenseCategoryRequest{
				Name:     name,
				ParentId: optString(parentID),
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProto(resp.Msg)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_import_outflow",
			writeTool(false, false),
			mcp.WithDescription("Record one outflow by hand on a MANUAL account and classify it in the same write: a "+
				"withdrawal the backend cannot see, e.g. from an exchange or a chain it does not read. Any other "+
				"account type is refused, because its own sync writes its ledger. Do not use it for a transfer that "+
				"a synced wallet already lists: classify that one with eye_classify_outflows, or the money is "+
				"counted twice. It changes no holding. NEVER guess the amount, date or category: ask the user. "+
				"Simulation-first: dry_run defaults to true; show the plan and repeat with dry_run=false after the "+
				"user confirms. With a txid a repeated import is skipped; WITHOUT one every commit writes a new "+
				"event, so commit once, and after an unclear failure look with eye_list_ledger before trying again. "+
				"When counterparty is an address of another account of the owner the row is recorded as own_transfer "+
				"with no category. A commit is refused while an account of the owner cannot be read."),
			mcp.WithString("account_id", mcp.Required(), mcp.Description("Manual account UUID.")),
			mcp.WithString("asset_id", mcp.Description("Asset UUID. Either this or symbol; asset_id wins when both are given.")),
			mcp.WithString("symbol", mcp.Description("Symbol of an existing asset, looked up as a cryptocurrency; pass "+
				"asset_id for anything else. Never creates an asset.")),
			mcp.WithString("amount", mcp.Required(), mcp.Description("Positive amount in asset units, "+amountFormat+".")),
			mcp.WithNumber("decimals", mcp.Description("Optional storage scale, default 8, "+maxDecimals+"."), mcp.Min(0)),
			mcp.WithString("executed_at", mcp.Required(), mcp.Description("When the money left, RFC 3339.")),
			mcp.WithString("category_id", mcp.Description("Expense category UUID (eye_list_expense_categories). Required "+
				"unless counterparty is an address of another account of the owner.")),
			mcp.WithBoolean("one_off", mcp.Description("Spending kept out of the monthly average. Defaults to false.")),
			mcp.WithString("txid", mcp.Description("Transaction id, when known; the dedup key within the account.")),
			mcp.WithString("counterparty", mcp.Description("Address the assets went to, when known.")),
			mcp.WithString("payee", mcp.Description("Whom it paid, as the user or the statement names them, at most 512 characters.")),
			mcp.WithString("chain", mcp.Description("Chain of the transfer, when there is one.")),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
			mcp.WithString("import_id", mcp.Description("Batch UUID; pass the same value for every row of one session to link them.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := importOutflowRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.Portfolio.ImportOutflow(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, importOutflowExtras(ctx, c, in, resp.Msg))
		},
	)
}

// listOutflowsRequest builds the backend request from tool arguments. As in
// listLedgerRequest, an unparsable bound is refused rather than dropped.
func listOutflowsRequest(req mcp.CallToolRequest) (*apiv1.ListUnclassifiedOutflowsRequest, error) {
	in := &apiv1.ListUnclassifiedOutflowsRequest{
		AccountId: optString(req.GetString("account_id", "")),
		Payee:     optString(req.GetString("payee", "")),
		PageSize:  optInt32(req.GetInt("page_size", 0)),
		PageToken: optString(req.GetString("page_token", "")),
	}
	var err error
	if raw := req.GetString("executed_from", ""); raw != "" {
		if in.ExecutedFrom, err = parseTimestamp(raw); err != nil {
			return nil, fmt.Errorf("executed_from: %w", err)
		}
	}
	if raw := req.GetString("executed_to", ""); raw != "" {
		if in.ExecutedTo, err = parseTimestamp(raw); err != nil {
			return nil, fmt.Errorf("executed_to: %w", err)
		}
	}
	return in, nil
}

// outflowsPage renders a page for a person to recognise each outflow. Unlike
// the ledger answer it does not repeat the raw events: a page can hold a
// thousand rows, and everything a decision needs is in the human row.
func outflowsPage(ctx context.Context, c *backend.Clients, resp *apiv1.ListUnclassifiedOutflowsResponse) map[string]any {
	names := readOutflowNames(ctx, c, resp.GetOutflows())
	rows := make([]map[string]any, 0, len(resp.GetOutflows()))
	unaddressed := 0
	for _, o := range resp.GetOutflows() {
		row := outflowRow(o, names)
		if _, ok := row["counterparty"]; !ok {
			unaddressed++
		}
		rows = append(rows, row)
	}
	out := map[string]any{
		"outflows_human": rows,
		"page_note":      outflowPageNote(len(rows), resp.GetNextPageToken()),
	}
	if resp.GetNextPageToken() != "" {
		out["next_page_token"] = resp.GetNextPageToken()
	}
	if unaddressed > 0 {
		out["counterparty_note"] = fmt.Sprintf("%d outflow(s) on this page have no counterparty, so the backend could "+
			"not check them against the owner's own addresses: any of them may be a transfer between the owner's own "+
			"accounts. Ask the user before classifying any of them as spending.", unaddressed)
	}
	if len(resp.GetWarnings()) > 0 {
		out["warnings"] = resp.GetWarnings()
	}
	if len(names.failed) > 0 {
		out["names_note"] = "Some names could not be read, those rows carry ids only: " + strings.Join(names.failed, "; ")
	}
	return out
}

// outflowRow is one outflow as its owner would recognise it. A field the
// backend did not give is left out rather than printed empty.
func outflowRow(o *apiv1.Outflow, names outflowNames) map[string]any {
	e := o.GetEvent()
	legs := make([]map[string]any, 0, len(e.GetLegs()))
	for _, l := range e.GetLegs() {
		leg := map[string]any{
			"asset_id": l.GetAssetId(),
			"role":     enumShort(l.GetRole().String(), "LEDGER_LEG_ROLE_"),
			"amount":   scaledDecimal(l.GetAmount(), l.GetDecimals()),
		}
		if a, ok := names.assets[l.GetAssetId()]; ok {
			leg["asset"] = a
		}
		if l.GetChain() != "" {
			leg["chain"] = l.GetChain()
		}
		legs = append(legs, leg)
	}
	row := map[string]any{
		"event_id":    e.GetId(),
		"executed_at": e.GetExecutedAt().AsTime().UTC().Format(time.RFC3339Nano),
		"account_id":  e.GetAccountId(),
		"kind":        enumShort(e.GetKind().String(), "LEDGER_EVENT_KIND_"),
		"legs":        legs,
	}
	if name, ok := names.accounts[e.GetAccountId()]; ok {
		row["account"] = name
	}
	if cp := o.GetCounterparty(); cp != "" {
		row["counterparty"] = cp
	}
	if e.GetPayee() != "" {
		row["payee"] = e.GetPayee()
	}
	if tx, ok := syncedTxHash(e); ok {
		row["tx_hash"] = tx
	} else if e.GetExternalRef() != "" {
		row["external_ref"] = e.GetExternalRef()
	}
	return row
}

// syncedTxHash takes the transaction hash out of a wallet sync's external_ref,
// which is "<chain>:<hash>". Any other source writes its own kind of id there,
// which must not be shown as a hash.
func syncedTxHash(e *apiv1.LedgerEvent) (string, bool) {
	if !strings.HasPrefix(e.GetSource(), "sync:") || len(e.GetLegs()) == 0 {
		return "", false
	}
	chain := e.GetLegs()[0].GetChain()
	if chain == "" {
		return "", false
	}
	return strings.CutPrefix(e.GetExternalRef(), chain+":")
}

// outflowPageNote says whether this page ends the listing.
func outflowPageNote(rows int, nextToken string) string {
	switch {
	case rows == 0 && nextToken == "":
		return "No unclassified outflows match."
	case nextToken == "":
		return fmt.Sprintf("%d outflow(s) on this page, and this is the last page.", rows)
	default:
		return fmt.Sprintf("%d outflow(s) on this page, and MORE REMAIN — call again with page_token=%q. "+
			"Do not report this page as the whole list.", rows, nextToken)
	}
}

// outflowNames holds the labels of the accounts and assets a page mentions.
// Reading them is an enrichment: a failure is named in failed and the rows keep
// their ids.
type outflowNames struct {
	accounts, assets map[string]string
	failed           []string
}

func readOutflowNames(ctx context.Context, c *backend.Clients, outflows []*apiv1.Outflow) outflowNames {
	var names outflowNames
	if len(outflows) == 0 {
		return names
	}
	var assetIDs []string
	for _, o := range outflows {
		for _, l := range o.GetEvent().GetLegs() {
			assetIDs = append(assetIDs, l.GetAssetId())
		}
	}
	var err error
	if names.accounts, err = accountNames(ctx, c.Portfolio); err != nil {
		names.failed = append(names.failed, fmt.Sprintf("accounts: %v", err))
	}
	if names.assets, err = assetLabels(ctx, c.MarketData, assetIDs); err != nil {
		names.failed = append(names.failed, fmt.Sprintf("assets: %v", err))
	}
	return names
}

// accountNames maps the caller's account ids to names. On an error it returns
// what it had read.
func accountNames(ctx context.Context, pf apiv1connect.PortfolioServiceClient) (map[string]string, error) {
	names := map[string]string{}
	token := ""
	for {
		resp, err := pf.ListAccounts(ctx, connect.NewRequest(&apiv1.ListAccountsRequest{
			PageSize:  optInt32(countPageSize),
			PageToken: optString(token),
		}))
		if err != nil {
			return names, err
		}
		for _, a := range resp.Msg.GetAccounts() {
			names[a.GetId()] = a.GetName()
		}
		next := resp.Msg.GetNextPageToken()
		if next == "" || next == token {
			return names, nil
		}
		token = next
	}
}

// assetLabels maps asset ids to "SYMBOL (name)": a symbol alone does not tell a
// token from another one that borrowed its ticker. On an error it returns what
// it had read.
func assetLabels(ctx context.Context, md apiv1connect.MarketDataServiceClient, ids []string) (map[string]string, error) {
	labels := map[string]string{}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	for chunk := range slices.Chunk(slices.Compact(ids), assetIDsPerRead) {
		resp, err := md.ListAssets(ctx, connect.NewRequest(&apiv1.ListAssetsRequest{
			Ids:      chunk,
			PageSize: optInt32(assetIDsPerRead),
		}))
		if err != nil {
			return labels, err
		}
		for _, a := range resp.Msg.GetAssets() {
			labels[a.GetId()] = fmt.Sprintf("%s (%s)", a.GetSymbol(), a.GetName())
		}
	}
	return labels, nil
}

// assetBySymbol finds the asset the backend books a symbol on. ImportOutflow
// makes this same lookup and does not return its result, so repeating it is how
// the user sees which asset a ticker meant. dry_run=true never creates one.
func assetBySymbol(ctx context.Context, md apiv1connect.MarketDataServiceClient, symbol string) (*apiv1.Asset, error) {
	resp, err := md.FindOrCreateAsset(ctx, connect.NewRequest(&apiv1.FindOrCreateAssetRequest{
		Symbol: symbol,
		DryRun: true,
	}))
	if err != nil {
		return nil, err
	}
	return resp.Msg.GetAsset(), nil
}

// categoryLabels maps category ids to "Top level / Subcategory".
func categoryLabels(ctx context.Context, pf apiv1connect.PortfolioServiceClient) (map[string]string, error) {
	resp, err := pf.ListExpenseCategories(ctx, connect.NewRequest(&apiv1.ListExpenseCategoriesRequest{}))
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, c := range resp.Msg.GetCategories() {
		names[c.GetId()] = c.GetName()
	}
	labels := make(map[string]string, len(names))
	for _, c := range resp.Msg.GetCategories() {
		label := c.GetName()
		if parent, ok := names[c.GetParentId()]; ok {
			label = parent + " / " + label
		}
		labels[c.GetId()] = label
	}
	return labels, nil
}

// classifyOutflowsRequest maps the tool's arguments onto ClassifyOutflows,
// sending dry_run explicitly either way.
func classifyOutflowsRequest(req mcp.CallToolRequest) (*apiv1.ClassifyOutflowsRequest, error) {
	raw, err := req.RequireString("classifications")
	if err != nil {
		return nil, err
	}
	items, err := parseProtoArray(raw, func() *apiv1.OutflowClassification { return &apiv1.OutflowClassification{} })
	if err != nil {
		return nil, fmt.Errorf("classifications: %w", err)
	}
	return &apiv1.ClassifyOutflowsRequest{
		Classifications: items,
		DryRun:          new(req.GetBool("dry_run", true)), // default to the safe path
	}, nil
}

// classifyExtras names the category of each item, since a person cannot confirm
// a UUID, and says in words what happened to the batch.
func classifyExtras(ctx context.Context, pf apiv1connect.PortfolioServiceClient, in *apiv1.ClassifyOutflowsRequest, resp *apiv1.ClassifyOutflowsResponse) map[string]any {
	extras := map[string]any{"classify_note": classifyNote(in, resp)}
	labels, err := categoryLabels(ctx, pf)
	if err != nil {
		extras["names_note"] = fmt.Sprintf("Category names could not be read: %v", err)
	}
	items := make([]map[string]any, 0, len(resp.GetItems()))
	for _, r := range resp.GetItems() {
		item := map[string]any{"event_id": r.GetEventId()}
		if r.Error != nil {
			item["error"] = r.GetError()
		} else {
			item["kind"] = enumShort(r.GetKind().String(), "EXPENSE_KIND_")
			item["unchanged"] = r.GetUnchanged()
		}
		if label, ok := labels[r.GetCategoryId()]; ok {
			item["category"] = label
		}
		items = append(items, item)
	}
	extras["items_human"] = items
	return extras
}

// classifyNote says what was or would be written. The counts are spoken because
// the encoding drops a zero, and an item the backend turned into a transfer to
// self is named because the answer differs from what the user confirmed.
func classifyNote(in *apiv1.ClassifyOutflowsRequest, resp *apiv1.ClassifyOutflowsResponse) string {
	verb := "Written"
	if resp.GetDryRun() {
		verb = "PLAN, nothing written yet. Would change"
	}
	parts := []string{fmt.Sprintf("%s: %d; already so: %d; failed: %d.",
		verb, resp.GetChanged(), resp.GetUnchangedCount(), resp.GetFailed())}
	if resp.GetFailed() > 0 {
		parts = append(parts, "A failed item is not written and the others still are; each names its `error`.")
	}

	// The backend answers one result per item, in the order asked.
	var overridden []string
	for i, r := range resp.GetItems() {
		if r.Error == nil && i < len(in.GetClassifications()) && r.GetKind() != in.GetClassifications()[i].GetKind() {
			overridden = append(overridden, r.GetEventId())
		}
	}
	if len(overridden) > 0 {
		parts = append(parts, fmt.Sprintf("%d item(s) go to an address of the owner's own account and are own_transfer, "+
			"not what was asked: %s. Tell the user.", len(overridden), strings.Join(overridden, ", ")))
	}
	return strings.Join(parts, " ")
}

// planExpenseCategory describes the category that would be created, refusing
// what the backend would refuse. A matching name is a warning and not a refusal:
// the backend lets a caller reuse a system name, and a second "Food" is exactly
// what the user should see before agreeing to it.
func planExpenseCategory(categories []*apiv1.ExpenseCategory, name, parentID string) (map[string]any, error) {
	plan := map[string]any{
		"dry_run":      true,
		"action":       "create_category",
		"name":         name,
		"level":        "top level",
		"confirm_with": "Repeat this call with dry_run=false to create it.",
	}
	if parentID != "" {
		i := slices.IndexFunc(categories, func(c *apiv1.ExpenseCategory) bool {
			return strings.EqualFold(c.GetId(), parentID)
		})
		if i < 0 {
			return nil, fmt.Errorf("parent category %s not found", parentID)
		}
		parent := categories[i]
		if parent.GetParentId() != "" {
			return nil, fmt.Errorf("%q is a subcategory: categories are two levels, so the parent must be a top level", parent.GetName())
		}
		parentID = parent.GetId()
		plan["level"] = "subcategory of " + parent.GetName()
	}

	siblings := []string{}
	for _, c := range categories {
		if c.GetParentId() != parentID {
			continue
		}
		siblings = append(siblings, c.GetName())
		if strings.EqualFold(c.GetName(), name) {
			plan["warning"] = fmt.Sprintf("%q already exists at this level (id %s). Use it instead of creating a second one.",
				c.GetName(), c.GetId())
		}
	}
	plan["existing_at_this_level"] = siblings
	return plan, nil
}

// importOutflowRequest maps the tool's arguments onto ImportOutflow, sending
// dry_run explicitly either way. The request's `raw` payload is not offered: a
// row dictated by a person has no source record to keep.
func importOutflowRequest(req mcp.CallToolRequest) (*apiv1.ImportOutflowRequest, error) {
	accountID, err := req.RequireString("account_id")
	if err != nil {
		return nil, err
	}
	amount, err := req.RequireString("amount")
	if err != nil {
		return nil, err
	}
	rawAt, err := req.RequireString("executed_at")
	if err != nil {
		return nil, err
	}
	executedAt, err := parseTimestamp(rawAt)
	if err != nil {
		return nil, fmt.Errorf("executed_at: %w", err)
	}
	in := &apiv1.ImportOutflowRequest{
		AccountId:    accountID,
		AssetId:      optString(req.GetString("asset_id", "")),
		Symbol:       optString(req.GetString("symbol", "")),
		Amount:       amount,
		ExecutedAt:   executedAt,
		Txid:         optString(req.GetString("txid", "")),
		Counterparty: optString(req.GetString("counterparty", "")),
		Payee:        optString(req.GetString("payee", "")),
		Chain:        optString(req.GetString("chain", "")),
		CategoryId:   req.GetString("category_id", ""),
		OneOff:       req.GetBool("one_off", false),
		DryRun:       new(req.GetBool("dry_run", true)), // default to the safe path
		ImportId:     optString(req.GetString("import_id", "")),
	}
	// Zero is a real scale, so absence is told by the key and not by the value.
	if _, ok := req.GetArguments()["decimals"]; ok {
		n, err := req.RequireInt("decimals")
		if err != nil {
			return nil, err
		}
		if n < 0 || n > math.MaxUint32 {
			return nil, fmt.Errorf("decimals %d is out of range", n)
		}
		in.Decimals = new(uint32(n))
	}
	return in, nil
}

// importOutflowExtras repeats the row beside the backend's answer, which names
// neither the account nor the asset or amount, so the user can confirm it.
func importOutflowExtras(ctx context.Context, c *backend.Clients, in *apiv1.ImportOutflowRequest, resp *apiv1.ImportOutflowResponse) map[string]any {
	requested := map[string]any{
		"account_id":  in.GetAccountId(),
		"asset":       in.GetSymbol(),
		"amount":      in.GetAmount(),
		"executed_at": in.GetExecutedAt().AsTime().UTC().Format(time.RFC3339Nano),
	}
	for key, value := range map[string]string{
		"counterparty": in.GetCounterparty(), "payee": in.GetPayee(), "txid": in.GetTxid(), "chain": in.GetChain(),
	} {
		if value != "" {
			requested[key] = value
		}
	}

	var failed []string
	accounts, err := accountNames(ctx, c.Portfolio)
	if err != nil {
		failed = append(failed, fmt.Sprintf("accounts: %v", err))
	}
	if name, ok := accounts[in.GetAccountId()]; ok {
		requested["account"] = name
	}
	if id := in.GetAssetId(); id != "" {
		requested["asset"] = id
		labels, err := assetLabels(ctx, c.MarketData, []string{id})
		if err != nil {
			failed = append(failed, fmt.Sprintf("assets: %v", err))
		}
		if label, ok := labels[id]; ok {
			requested["asset"] = label
		}
	} else if symbol := in.GetSymbol(); symbol != "" {
		asset, err := assetBySymbol(ctx, c.MarketData, symbol)
		if err != nil {
			failed = append(failed, fmt.Sprintf("assets: %v", err))
		} else if asset != nil {
			requested["asset"] = assetLabel(asset)
		}
	}
	extras := map[string]any{"requested": requested, "outflow_note": importOutflowNote(in, resp)}
	if id := resp.GetCategoryId(); id != "" {
		labels, err := categoryLabels(ctx, c.Portfolio)
		if err != nil {
			failed = append(failed, fmt.Sprintf("categories: %v", err))
		}
		if label, ok := labels[id]; ok {
			extras["category"] = label
		}
	}
	if len(failed) > 0 {
		extras["names_note"] = "Some names could not be read: " + strings.Join(failed, "; ")
	}
	return extras
}

// importOutflowNote says what was or would be written.
func importOutflowNote(in *apiv1.ImportOutflowRequest, resp *apiv1.ImportOutflowResponse) string {
	if resp.GetSkipped() {
		return "Skipped: this account already has an outflow with this txid. Nothing is written, and the kind and " +
			"category shown are the stored ones, not the requested ones."
	}
	kind := enumShort(resp.GetKind().String(), "EXPENSE_KIND_")
	var parts []string
	if resp.GetDryRun() {
		parts = append(parts, fmt.Sprintf("PLAN, nothing written yet: would be recorded as %s.", kind))
		if in.GetTxid() == "" {
			parts = append(parts, "There is no txid, so nothing recognises a repeat: every commit writes a new event. Commit once.")
		}
	} else {
		parts = append(parts, fmt.Sprintf("Recorded as %s.", kind))
	}
	if resp.GetKind() == apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER {
		parts = append(parts, "The counterparty is an address of the owner's own account, so this is not spending and has no category.")
	}
	return strings.Join(parts, " ")
}
