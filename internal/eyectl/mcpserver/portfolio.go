package mcpserver

import (
	"context"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// registerPortfolioTools wires read-only PortfolioService tools.
func registerPortfolioTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_list_portfolios",
			readOnlyTool(),
			mcp.WithDescription("List the user's own portfolios. `marks` says where each counts for the user: in their "+
				"total, in their runway. That is their choice, and `excluded_from_totals` is only what a portfolio "+
				"nobody marked goes by, so never explain a total by it. Report `totals_note`, which names the "+
				"portfolios that do not count everywhere."),
			mcp.WithString("user_id", mcp.Description("Filter by owner user ID.")),
			mcp.WithNumber("page_size", mcp.Description("Max results per page."), mcp.Min(0)),
			mcp.WithString("page_token", mcp.Description("Pagination token.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in := &apiv1.ListPortfoliosRequest{
				UserId:    optString(req.GetString("user_id", "")),
				PageSize:  optInt32(req.GetInt("page_size", 0)),
				PageToken: optString(req.GetString("page_token", "")),
			}
			resp, err := c.Portfolio.ListPortfolios(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, map[string]any{
				"totals_note": marksNote(resp.Msg.GetPortfolios()...),
			})
		},
	)

	s.AddTool(
		mcp.NewTool("eye_get_portfolio",
			readOnlyTool(),
			mcp.WithDescription("Get a single portfolio by its ID. "+
				"`totals_note` says so when it does not count in the user's total or in their runway. That goes by "+
				"their own marks and not by `excluded_from_totals`."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Portfolio UUID.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id, err := req.RequireString("id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.Portfolio.GetPortfolio(ctx, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: id}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, map[string]any{
				"totals_note": marksNoteOf(ctx, c.Portfolio, id),
			})
		},
	)

	s.AddTool(
		mcp.NewTool("eye_list_accounts",
			readOnlyTool(),
			mcp.WithDescription("List accounts (wallets, exchanges, manual sources), optionally filtered by type. "+
				"Secrets in account data are masked. Use this to find an existing account before creating one. "+
				"An account with `disabled: true` was stood down by its owner (since `disabled_at`): it keeps its "+
				"key and positions, but nothing syncs it or takes it as a provider — do not read its stale "+
				"positions or its silence as a fault."),
			mcp.WithString("type", mcp.Description("Filter by account type, e.g. manual or wallet."),
				mcp.Enum("", "wallet", "exchange", "bank", "broker", "service", "manual")),
			mcp.WithNumber("page_size", mcp.Description("Max results per page."), mcp.Min(0)),
			mcp.WithString("page_token", mcp.Description("Pagination token.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in := &apiv1.ListAccountsRequest{
				PageSize:  optInt32(req.GetInt("page_size", 0)),
				PageToken: optString(req.GetString("page_token", "")),
			}
			if raw := req.GetString("type", ""); raw != "" {
				t, err := enumValue[apiv1.AccountType](
					apiv1.AccountType_ACCOUNT_TYPE_UNSPECIFIED.Descriptor(), "type", raw)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				in.Type = &t
			}
			resp, err := c.Portfolio.ListAccounts(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProto(resp.Msg)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_list_holdings",
			readOnlyTool(),
			mcp.WithDescription("List holdings, optionally filtered by portfolio, account, or asset. "+
				"Without portfolio_id it is what makes up the user's total: the portfolios they count in it, other "+
				"people's among them, and accounts in none. `holdings_note` says which are other people's and whose, "+
				"and how many holdings that leaves out and where — report it. With portfolio_id the portfolio is listed in full, counted or not. "+
				"liquidity says how soon a position can be spent; absent, its source did not say, and it is in no runway."),
			mcp.WithString("portfolio_id", mcp.Description("Filter by portfolio UUID.")),
			mcp.WithString("account_id", mcp.Description("Filter by account UUID.")),
			mcp.WithString("asset_id", mcp.Description("Filter by asset UUID.")),
			mcp.WithNumber("page_size", mcp.Description("Max results per page."), mcp.Min(0)),
			mcp.WithString("page_token", mcp.Description("Pagination token.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in := &apiv1.ListHoldingsRequest{
				PortfolioId: optString(req.GetString("portfolio_id", "")),
				AccountId:   optString(req.GetString("account_id", "")),
				AssetId:     optString(req.GetString("asset_id", "")),
				PageSize:    optInt32(req.GetInt("page_size", 0)),
				PageToken:   optString(req.GetString("page_token", "")),
			}
			in.InMyTotal = in.PortfolioId == nil // see totals.go
			resp, err := c.Portfolio.ListHoldings(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if !in.InMyTotal {
				return resultProto(resp.Msg)
			}
			return resultProtoWith(resp.Msg, map[string]any{
				"holdings_note": omittedHoldingsNote(ctx, c.Portfolio, in),
			})
		},
	)

	s.AddTool(
		mcp.NewTool("eye_list_unpriced_holdings",
			readOnlyTool(),
			mcp.WithDescription("Walk the positions a valuation leaves out of its total. "+
				"This is the worklist behind `coverage.unpriced`, which is only a capped sample: "+
				"the count there is exact, the list is a prefix. Here the whole tail is reachable, "+
				"a page at a time. "+
				"Without portfolio_id it is over the positions the user counts in their total, those in portfolios other "+
				"people opened to them and they count included, and has a row for each that eye_get_heatmap of the balance "+
				"calls unpriced; with in_my_runway, over those of their runway, a row for each that eye_get_runway does. "+
				"The two may differ, and a portfolio counted in neither is in no list but its own: `scope_note` says which set "+
				"this is, so say it too. "+
				"Each row is a piece of work, and the reason says which: NEVER_PRICED means every "+
				"source available was asked and none ever answered — usually an asset to bind or a "+
				"market to add, not a delisting verdict; THIN_MARKET means a quote exists but no "+
				"market behind it, which is a judgement its owner has to make; NO_CROSS_RATE means "+
				"the position IS priced, but in a base with no path to the display currency — one "+
				"exchange rate is missing, not coverage for the asset; AMBIGUOUS_TICKER means another "+
				"live asset on the same market claims the same ticker and holds the price, so no source "+
				"is asked about this one. The listed asset is NOT necessarily the impostor — it may be "+
				"the real one: find the other claimant (eye_list_assets by the symbol), compare both "+
				"with eye_get_asset, and only then propose a verdict on whichever is the impostor. "+
				"A PAGE IS NOT THE SET: report what this page holds, and say more remain whenever "+
				"`next_page_token` is non-empty. Pass it back to continue. "+
				"Positions excluded by a scam verdict are NOT here — they are out of the total by "+
				"decision rather than for want of a price, and are counted separately."),
			mcp.WithString("portfolio_id", mcp.Description(
				"Limit to one portfolio, counted or not. Omit to walk everything the user counts in a single pass.")),
			mcp.WithBoolean("in_my_runway", mcp.Description(
				"Walk what the user counts in their runway, and not what they count in their total. Not with portfolio_id. Defaults to false.")),
			mcp.WithString("reason", mcp.Description(
				"Filter to one kind of gap: never_priced, thin_market, no_quote, "+
					"no_cross_rate, or ambiguous_ticker. Omit for all of them.")),
			mcp.WithNumber("page_size", mcp.Description("Rows per page. Defaults to 100."), mcp.Min(0)),
			mcp.WithString("page_token", mcp.Description(
				"Continue a walk: the `next_page_token` from the previous call.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			reason, err := enumValue[apiv1.UnpricedReason](
				apiv1.UnpricedReason(0).Descriptor(), "reason", req.GetString("reason", ""))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			in := &apiv1.ListUnpricedHoldingsRequest{
				PortfolioId: optString(req.GetString("portfolio_id", "")),
				PageSize:    optInt32(req.GetInt("page_size", 0)),
				PageToken:   optString(req.GetString("page_token", "")),
				InMyRunway:  req.GetBool("in_my_runway", false),
			}
			if reason != apiv1.UnpricedReason_UNPRICED_REASON_UNSPECIFIED {
				in.Reason = &reason
			}
			resp, err := c.Portfolio.ListUnpricedHoldings(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			// The same discipline the coverage note keeps: a partial answer has to
			// say it is partial in words, next to the data. A model that reads
			// only the rows would otherwise report a page as the whole tail —
			// which is the failure this endpoint exists to end, reintroduced one
			// layer up.
			return resultProtoWith(resp.Msg, map[string]any{
				"page_note":  unpricedPageNote(len(resp.Msg.GetHoldings()), resp.Msg.GetNextPageToken()),
				"scope_note": unpricedScopeNote(in, resp.Msg.GetScope()),
			})
		},
	)

	s.AddTool(
		mcp.NewTool("eye_calculate_portfolio_value",
			readOnlyTool(),
			mcp.WithDescription("Compute the value of one portfolio or, without portfolio_id, the user's total: the "+
				"portfolios they marked to count in it, other people's too, and their accounts in no portfolio. "+
				"Report `scope_note`: it says which of the two the number is. "+
				"Read-only: it values holdings, it does not change anything. "+
				"Adds a human-readable total alongside the raw scaled integer. "+
				"The total covers PRICED holdings only: positions with no usable quote stay out of "+
				"it and are reported in `coverage` / `coverage_note`. Quote the total together with "+
				"that coverage — a total presented alone reads as the whole portfolio. "+
				"`coverage_note` keeps two different doubts apart: holdings OUT of the total for want "+
				"of a price, and holdings IN it on a quote older than the instance's freshness policy. "+
				"Only the first kind is missing from the number; do not subtract the second."),
			mcp.WithString("portfolio_id", mcp.Description("Portfolio UUID. Leave out for the user's total.")),
			mcp.WithString("quote_asset_id", mcp.Description("Quote currency: asset UUID or ticker (e.g. USD). Defaults to USD.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if err := refuseEmpty(req, "portfolio_id"); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			in := &apiv1.CalculatePortfolioValueRequest{
				PortfolioId:  req.GetString("portfolio_id", ""),
				QuoteAssetId: req.GetString("quote_asset_id", ""),
			}
			resp, err := c.Portfolio.CalculatePortfolioValue(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(namelessRefusal(err).Error()), nil
			}

			val := resp.Msg
			return resultProtoWith(val, map[string]any{
				"total_value_human": scaledDecimal(val.GetTotalValueAmount(), val.GetDecimals()),
				"coverage_note":     coverageNote(val.GetCoverage()),
				"scope_note":        scopeNote(in.GetPortfolioId() != "", "total", val.GetPortfolios(), val.GetLostPortfolioIds()),
			})
		},
	)

	s.AddTool(
		mcp.NewTool("eye_income_report",
			readOnlyTool(),
			mcp.WithDescription("Sum the income over a period of one portfolio, of one account or, with neither named, of "+
				"what the user counts in their runway: the portfolios they marked for it, other people's too, and their "+
				"accounts in no portfolio. Report `scope_note`: it says which it is. A row per "+
				"month (UTC) x income kind (coupon, dividend, interest, staking reward, other) x asset with "+
				"gross, tax withheld and net, each valued in the display currency at its event's date. "+
				"Income is cash flow and is never part of a portfolio total. An event with no price on its "+
				"date adds to the amounts but not to the values and is listed in `unvalued`: report "+
				"`income_note`, because a total that leaves such events out reads as all the income. "+
				"Read-only."),
			mcp.WithString("portfolio_id", mcp.Description("Portfolio UUID. Not with account_id.")),
			mcp.WithString("account_id", mcp.Description("Account UUID. Not with portfolio_id.")),
			mcp.WithString("from", mcp.Required(), mcp.Description("Start, inclusive, RFC 3339 (e.g. 2026-01-01T00:00:00Z).")),
			mcp.WithString("to", mcp.Required(), mcp.Description("End, exclusive, RFC 3339.")),
			mcp.WithString("quote_asset_id", mcp.Description("Display currency: asset UUID or ticker. Defaults to the instance's.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := incomeReportRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.Portfolio.GetIncomeReport(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(namelessRefusal(err).Error()), nil
			}
			extras := incomeReportExtras(resp.Msg)
			extras["scope_note"] = scopeNote(in.PortfolioId != nil || in.AccountId != nil, "runway",
				resp.Msg.GetPortfolios(), resp.Msg.GetLostPortfolioIds())
			return resultProtoWith(resp.Msg, extras)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_get_account_health",
			readOnlyTool(),
			mcp.WithDescription("Say, per account, whether it is producing anything and if not why — "+
				"and the same for every price source the caller's prices depend on, shared ones "+
				"included (named by provider only). Answers 'the account is configured and nothing "+
				"moves': a credential that cannot be built, a provider with no adapter, a duplicate "+
				"that is never asked, a plan spent or a provider pausing after refusals, a chain of a "+
				"wallet failing sync after sync, a provider whose recent requests keep failing, an account the "+
				"balance sweep stood down. "+
				"An ACCOUNT in DISABLED is the owner's own choice, not a fault: it is named but not "+
				"counted among those that should be working. A PRICE SOURCE in DISABLED is a gap: no "+
				"enabled account serves it, so what only it prices is unpriced. "+
				"Report `health_note`: it names every account and source that is not OK, and says "+
				"so when all are. A sources state of UNKNOWN means this instance cannot tell, not "+
				"that sources are fine. Read-only; eye_reset_sweep_schedule withdraws a deferral."),
			mcp.WithString("account_id", mcp.Description("Optional account UUID to limit the accounts to one; sources are always reported.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in := &apiv1.GetAccountHealthRequest{AccountId: optString(req.GetString("account_id", ""))}
			resp, err := c.Portfolio.GetAccountHealth(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, map[string]any{
				"health_note": healthNote(resp.Msg),
			})
		},
	)
}

// registerSyncAccount is gated behind ENABLE_MUTATIONS with the write tools: a
// sync calls the account's provider and upserts assets and holdings (and can
// create accounts for a broker credential).
func registerSyncAccount(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_sync_account",
			writeTool(true, false),
			mcp.WithDescription("Re-read one account's holdings from its source. A data-refresh "+
				"action: it upserts assets and holdings for the account and moves no funds. "+
				"Wallet, exchange and broker accounts can be synced; a manual account cannot, "+
				"because its positions come from a human. A broker account carrying only a "+
				"credential is not one account but the key to several: syncing it reaches every "+
				"brokerage account that token opens, CREATING one local account per brokerage "+
				"account rather than merging them. "+
				"Report `sync_note` with the counts: a snapshot that could not speak for every "+
				"position is not the same snapshot as one that could, and the difference does not "+
				"show in the holdings it wrote. The unattended balance sweep re-reads accounts on "+
				"its own schedule, so call this when the answer is wanted NOW, or to let a broker "+
				"credential go looking for an account opened since the last sync. "+
				"A wallet sync also continues the wallet's transfer history in the ledger once it was "+
				"asked for: backfill_ledger=true starts it from the first block on every chain the "+
				"wallet holds whose history is not read yet. It does NOT read again a chain that was read before, and no "+
				"tool here does. That full read spends far more provider quota than a balance read, so "+
				"confirm it with the user first; a long history is finished by the syncs that follow, so a "+
				"plain sync of such a wallet spends that quota too. Every sync also requests the prices of the assets it "+
				"found, which spends the quota of the price sources. "+
				"dry_run defaults to true and asks no provider: it names the account, its type and how many holdings it "+
				"has now. It CANNOT say which holdings would change, because only the provider knows and the backend has "+
				"no dry run for a sync; tell the user so, and repeat with dry_run=false after they confirm."),
			mcp.WithString("account_id", mcp.Required(), mcp.Description("Account UUID to sync.")),
			mcp.WithBoolean("backfill_ledger", mcp.Description("Wallet accounts only: start reading the transfer "+
				"history into the ledger from the first block. Defaults to false.")),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without asking the provider. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			accountID, err := req.RequireString("account_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			in := &apiv1.SyncAccountRequest{AccountId: accountID, BackfillLedger: req.GetBool("backfill_ledger", false)}
			if req.GetBool("dry_run", true) { // default to the safe path
				plan, err := planSync(ctx, c, in)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return resultJSON(plan)
			}
			resp, err := c.Portfolio.SyncAccount(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, map[string]any{
				"sync_note": syncNote(resp.Msg),
			})
		},
	)
}
