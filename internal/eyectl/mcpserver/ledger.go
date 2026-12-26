package mcpserver

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// ledgerAmountNote is attached to every ledger answer. Leg amounts in `events`
// are raw integers scaled by the leg's `decimals` (as holdings are); the same
// legs in `events_human` carry them as asset units. Saying which is which in
// the answer keeps a reader from comparing a raw "50000000" with an export's
// "0.5" and reporting a mismatch.
const ledgerAmountNote = "Leg `amount` in `events` is a raw integer scaled by the leg's `decimals`; " +
	"`events_human` repeats each leg with `amount` in asset units."

// payeeFilter describes the payee argument of both lists that take it.
const payeeFilter = "Only events whose payee has this text in it, in any letter case, e.g. a shop's name. " +
	"Only imported events have a payee. Refused for an account in somebody else's portfolio."

// registerLedgerTools wires read-only ledger tools.
func registerLedgerTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_list_ledger",
			readOnlyTool(),
			mcp.WithDescription("List one account's ledger events with all their legs, oldest executed_at "+
				"first: trades, transfers, deposits, withdrawals, income, fees and opening balances, "+
				"whether imported (source=llm_import, with its import_id) or written by a sync. Use it to "+
				"read back what eye_import_transactions committed. A leg names its asset by asset_id, "+
				"its direction as seen by this account and its role. In `events`, an outflow somebody classified "+
				"has expense_kind (SPEND, ONE_OFF, OWN_TRANSFER, DUPLICATE) and, for the first two, category_id "+
				"(eye_list_expense_categories names it); no expense_kind means nobody classified it, not that "+
				"it was spending: eye_list_unclassified_outflows says which events still need an answer. counterparty is the other side's address of a "+
				"one-way wallet transfer, absent when the source named none; payee is whom an imported event paid, as its "+
				"statement names them, shown to the owner of the account only. Report `page_note`: a page is not "+
				"the whole ledger while `next_page_token` is non-empty. Read-only."),
			mcp.WithString("account_id", mcp.Required(), mcp.Description("Account UUID.")),
			mcp.WithString("asset_id", mcp.Description(
				"Only events with a leg in this asset UUID; each such event comes with all its legs.")),
			mcp.WithString("payee", mcp.Description(payeeFilter)),
			mcp.WithString("executed_from", mcp.Description("executed_at lower bound, inclusive, RFC 3339.")),
			mcp.WithString("executed_to", mcp.Description("executed_at upper bound, exclusive, RFC 3339.")),
			mcp.WithNumber("page_size", mcp.Description("Events per page. Defaults to 20, at most 1000."), mcp.Min(0)),
			mcp.WithString("page_token", mcp.Description("Continue: the `next_page_token` from the previous call.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := listLedgerRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.Portfolio.ListLedger(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, ledgerExtras(resp.Msg))
		},
	)
}

// listLedgerRequest builds the backend request from tool arguments. Bounds are
// optional; an unparsable one is refused rather than dropped, since a silently
// widened range would read as "no such events in that period".
func listLedgerRequest(req mcp.CallToolRequest) (*apiv1.ListLedgerRequest, error) {
	accountID, err := req.RequireString("account_id")
	if err != nil {
		return nil, err
	}
	in := &apiv1.ListLedgerRequest{
		AccountId: accountID,
		AssetId:   optString(req.GetString("asset_id", "")),
		Payee:     optString(req.GetString("payee", "")),
		PageSize:  optInt32(req.GetInt("page_size", 0)),
		PageToken: optString(req.GetString("page_token", "")),
	}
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

// ledgerExtras adds the legs in asset units, the amount convention and a page
// note beside the raw response.
func ledgerExtras(resp *apiv1.ListLedgerResponse) map[string]any {
	events := make([]map[string]any, 0, len(resp.GetEvents()))
	for _, e := range resp.GetEvents() {
		legs := make([]map[string]any, 0, len(e.GetLegs()))
		for _, l := range e.GetLegs() {
			leg := map[string]any{
				"asset_id":  l.GetAssetId(),
				"direction": enumShort(l.GetDirection().String(), "LEDGER_LEG_DIRECTION_"),
				"role":      enumShort(l.GetRole().String(), "LEDGER_LEG_ROLE_"),
				"amount":    scaledDecimal(l.GetAmount(), l.GetDecimals()),
			}
			if l.GetChain() != "" {
				leg["chain"] = l.GetChain()
			}
			legs = append(legs, leg)
		}
		event := map[string]any{
			"id":          e.GetId(),
			"kind":        enumShort(e.GetKind().String(), "LEDGER_EVENT_KIND_"),
			"executed_at": e.GetExecutedAt().AsTime().UTC().Format(time.RFC3339Nano),
			"legs":        legs,
		}
		if e.GetPayee() != "" {
			event["payee"] = e.GetPayee()
		}
		events = append(events, event)
	}
	return map[string]any{
		"events_human": events,
		"amount_note":  ledgerAmountNote,
		"page_note":    ledgerPageNote(len(events), resp.GetNextPageToken()),
	}
}

// ledgerPageNote says whether this page ends the listing; only an empty
// next_page_token does.
func ledgerPageNote(events int, nextToken string) string {
	if nextToken == "" {
		return fmt.Sprintf("%d event(s) on this page, and this is the last page.", events)
	}
	return fmt.Sprintf("%d event(s) on this page, and MORE REMAIN — call again with page_token=%q. "+
		"Do not report this page as the whole ledger.", events, nextToken)
}
