package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// protoJSONIn parses tool JSON arguments into proto request messages. Accepts
// both proto (snake_case) and JSON (camelCase) field names.
var protoJSONIn = protojson.UnmarshalOptions{DiscardUnknown: false}

// amountFormat and maxDecimals restate the backend's limits for the client; the
// backend is what enforces them, so nothing here validates.
const (
	amountFormat = "plain decimal string: no exponent, leading +, spaces or thousands separators, " +
		"at most 50 integer and 36 fraction digits"
	maxDecimals = "at most 36"
)

// parseProtoArray unmarshals a JSON array string into proto messages built by mk.
func parseProtoArray[T proto.Message](raw string, mk func() T) ([]T, error) {
	var elems []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &elems); err != nil {
		return nil, fmt.Errorf("expected a JSON array: %w", err)
	}
	items := make([]T, 0, len(elems))
	for i, e := range elems {
		msg := mk()
		e, err := normalizeEnumFields(msg.ProtoReflect().Descriptor(), e)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		if err := protoJSONIn.Unmarshal(e, msg); err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		items = append(items, msg)
	}
	return items, nil
}

// registerMutatingTools wires write tools. Registered only when
// ENABLE_MUTATIONS=true: these create accounts, assets, holdings, and
// transaction history on the backend.
func registerMutatingTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_create_manual_account",
			writeTool(false, false),
			mcp.WithDescription("Create a manual account: no connector or credentials, positions are entered "+
				"by hand or imported via eye_import_positions. Use one account per real-world source "+
				"(a broker, a bank, a cold wallet). Simulation-first: dry_run defaults to true and shows the account "+
				"that would be created, with a warning when one has that name already; repeat with dry_run=false after "+
				"the user confirms. Every commit creates a new account."),
			mcp.WithString("name", mcp.Required(), mcp.Description("Account name, e.g. 'IB broker' or 'cold BTC'.")),
			mcp.WithString("description", mcp.Description("Optional free-form description.")),
			mcp.WithString("portfolio_id", mcp.Description("Portfolio UUID that imported holdings join by default.")),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			name, err := req.RequireString("name")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			account := &apiv1.Account{
				Name:         name,
				Type:         apiv1.AccountType_ACCOUNT_TYPE_MANUAL,
				Capabilities: []string{"manual_positions"},
				Description:  optString(req.GetString("description", "")),
				PortfolioId:  optString(req.GetString("portfolio_id", "")),
			}
			if req.GetBool("dry_run", true) { // default to the safe path
				plan, err := planManualAccount(ctx, c, account)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return resultJSON(plan)
			}
			resp, err := c.Portfolio.CreateAccount(ctx, connect.NewRequest(&apiv1.CreateAccountRequest{Account: account}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProto(resp.Msg)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_find_or_create_asset",
			writeTool(false, true),
			mcp.WithDescription("Resolve an asset by (symbol, market, type), creating it only when nothing "+
				"matches and dry_run is false (dry_run defaults to true: show the result, confirm, then commit). Find-first: always prefer an existing asset over creating "+
				"a duplicate. Market is implied only for cryptocurrency (crypto) and forex (forex); for "+
				"stock, bond, fund and commodity it is required, and it is validated before the lookup — "+
				"so it must be passed even when the asset already exists."),
			mcp.WithString("symbol", mcp.Required(), mcp.Description("Ticker symbol, e.g. BTC or AAPL.")),
			mcp.WithString("market", mcp.Description("Listing market: crypto, forex, nasdaq, moex, spbex, ... "+
				"Optional for cryptocurrency and forex, required for every other type.")),
			mcp.WithString("type", mcp.Description("Asset type; defaults to cryptocurrency. ETF is an alias for fund: "+
				"the exchange-traded part is carried by market."),
				mcp.Enum("", "cryptocurrency", "stock", "bond", "commodity", "forex", "fund", "etf")),
			mcp.WithString("name", mcp.Description("Asset name when created; defaults to the symbol.")),
			mcp.WithBoolean("dry_run", mcp.Description("Report whether the asset exists or would be created, without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := findOrCreateAssetRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.MarketData.FindOrCreateAsset(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if in.GetDryRun() {
				plan, err := findOrCreatePlan(resp.Msg)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return resultJSON(plan)
			}
			return resultProto(resp.Msg)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_import_positions",
			writeTool(true, false),
			mcp.WithDescription("Batch-import positions into a MANUAL account. Simulation-first workflow: "+
				"ALWAYS call with dry_run=true first, show the returned plan (create/update/skip per item, "+
				"assets to be created) to the user, and only after explicit confirmation repeat the exact "+
				"same call with dry_run=false. One holding per (account, asset): existing holdings get their "+
				"amount refreshed, new ones are created with source=llm_import and the batch import_id. "+
				"Money on a manual account counts in the runway only when its position is marked liquid: ask the user "+
				"whether it can be spent at once, never tell it from the asset. "+
				"With full_snapshot=true the batch is treated as the COMPLETE position list: holdings "+
				"absent from it are planned as DELETE and closed on commit (excluded holdings are never "+
				"touched; deletions are suppressed when any item fails). Use full_snapshot to reconcile "+
				"an account against a fresh export."),
			mcp.WithString("account_id", mcp.Required(), mcp.Description("Manual account UUID.")),
			mcp.WithString("positions", mcp.Required(), mcp.Description(
				`JSON array of position items: [{"symbol":"BTC","amount":"0.5"}, ...]. Fields: `+
					`symbol (or asset_id), amount (asset units, `+amountFormat+`), `+
					`asset_type (cryptocurrency|stock|bond|commodity|forex|fund, etf aliases fund; default cryptocurrency), `+
					`market (listing venue: crypto, forex, nasdaq, moex, spbex, ...; optional only for cryptocurrency `+
					`and forex, REQUIRED for stock, bond, fund and commodity — including when the asset already exists), `+
					`name (optional, used if the asset is created), decimals (optional storage scale, default 8, `+maxDecimals+`), `+
					`liquidity (optional: liquid = can be spent at once, locked = cannot, e.g. a term deposit; left out, `+
					`a position keeps the mark it has, and a new one has none and is in no runway).`)),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
			mcp.WithString("import_id", mcp.Description("Batch UUID; pass the same value on the commit call to keep one id for the whole import.")),
			mcp.WithBoolean("full_snapshot", mcp.Description("Reconcile mode: positions is the complete list for the account; absent holdings get closed. Confirm deletions with the user explicitly.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			accountID, err := req.RequireString("account_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			rawPositions, err := req.RequireString("positions")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			positions, err := parseProtoArray(rawPositions, func() *apiv1.ImportPositionItem { return &apiv1.ImportPositionItem{} })
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("positions: %v", err)), nil
			}
			in := &apiv1.ImportPositionsRequest{
				AccountId:    accountID,
				Positions:    positions,
				DryRun:       req.GetBool("dry_run", true), // default to the safe path
				ImportId:     optString(req.GetString("import_id", "")),
				FullSnapshot: req.GetBool("full_snapshot", false),
			}
			resp, err := c.Portfolio.ImportPositions(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProto(resp.Msg)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_import_transactions",
			writeTool(false, true),
			mcp.WithDescription("Batch-import movement history into an account's ledger: each item is one "+
				"event with one or more legs (asset movements). A manual account takes every kind. Any other "+
				"account of the caller takes income only (e.g. staking rewards an exchange pays, a coupon "+
				"from a statement), and refuses per item the income kinds its own sync records (a broker's "+
				"coupons, dividends and interest), so one payment is not recorded twice. It never writes "+
				"holdings. Same simulation-first workflow as eye_import_positions: dry_run=true, confirm the "+
				"plan, then commit. Duplicates are skipped by external_ref, or without one when kind, "+
				"executed_at, legs and income kind all match, so re-importing the same export is safe. Never "+
				"creates assets: an unknown symbol fails its item. eye_income_report sums what was imported."),
			mcp.WithString("account_id", mcp.Required(), mcp.Description("Account UUID: manual for any kind, any other account of yours for income.")),
			mcp.WithString("transactions", mcp.Required(), mcp.Description(
				`JSON array of ledger events: [{"kind":"trade","executed_at":"2026-07-01T10:00:00Z",`+
					`"external_ref":"tx-1","legs":[{"symbol":"BTC","direction":"in","role":"principal","amount":"0.1"},`+
					`{"symbol":"USDT","direction":"out","role":"counter","amount":"6000"},`+
					`{"symbol":"USDT","direction":"out","role":"fee","amount":"6"}]}, ...]. Event fields: `+
					`kind (required: trade|transfer_in|transfer_out|deposit|withdrawal|income|fee|opening), executed_at (required, RFC 3339), `+
					`external_ref (optional, the export's own id; the dedup key), payee (optional, whom the event paid or was paid `+
					`by, a name or a number as the statement has it, at most 512 characters), raw (optional string map: the row as `+
					`exported, stored and never returned), income_kind (required when kind is income, refused otherwise: `+
					`coupon|dividend|interest|staking_reward|other), legs (required, at least one). An income event has its `+
					`payment as an in leg and a tax withheld as an out leg, both with role income. Leg fields: symbol or asset_id, `+
					`direction (in|out, as seen by this account), role (principal|counter|fee|income), amount (positive, `+
					amountFormat+`), decimals (optional storage scale, default 8, `+maxDecimals+`), chain (optional).`)),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
			mcp.WithString("import_id", mcp.Description("Batch UUID; pass the same value on the commit call to keep one id for the whole import.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			accountID, err := req.RequireString("account_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			rawTxs, err := req.RequireString("transactions")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			transactions, err := parseProtoArray(rawTxs, func() *apiv1.ImportTransactionItem { return &apiv1.ImportTransactionItem{} })
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("transactions: %v", err)), nil
			}
			in := &apiv1.ImportTransactionsRequest{
				AccountId:    accountID,
				Transactions: transactions,
				DryRun:       req.GetBool("dry_run", true), // default to the safe path
				ImportId:     optString(req.GetString("import_id", "")),
			}
			resp, err := c.Portfolio.ImportTransactions(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProto(resp.Msg)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_reset_sweep_schedule",
			writeTool(true, true),
			mcp.WithDescription("Forgive the price-sweep back-off accrued against named sources: their assets "+
				"become due again instead of waiting out a deferral earned under conditions that no longer hold. "+
				"Use when a source was unreachable or was being asked for assets it never covered, and its "+
				"schedule outlived the fix — the shape where a correct deploy produces no observable change for days. "+
				"ALWAYS call with dry_run=true first (the default), show the plan, and only repeat with "+
				"dry_run=false once the user confirms. This is an operator's statement, not an inference: it "+
				"withdraws the conclusion drawn from the attempt log without touching the log, and asserts "+
				"nothing about whether a price exists. The next sweep finds out. "+
				"Sources must be named — there is deliberately no 'all'."),
			mcp.WithArray("source_ids", mcp.Required(),
				mcp.Description("Sources to forgive, e.g. binance, cbr, coingecko, moex. Required: an empty list is rejected, not read as 'all'."),
				mcp.WithStringItems()),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			sourceIDs := req.GetStringSlice("source_ids", nil)
			if len(sourceIDs) == 0 {
				return mcp.NewToolResultError("source_ids is required: name the sources to reset"), nil
			}

			// The backend RPC has no dry_run — a reset is unconditional there. So the
			// plan is composed here from the schedule the reset would act on, which is
			// also the honest thing to show: how many rows are actually deferred is the
			// number that says whether the schedule was ever the problem.
			if req.GetBool("dry_run", true) { // default to the safe path
				sched, err := c.MarketData.GetSweepSchedule(ctx, connect.NewRequest(&apiv1.GetSweepScheduleRequest{}))
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				known := make(map[string]*apiv1.SourceSchedule, len(sched.Msg.GetSources()))
				for _, s := range sched.Msg.GetSources() {
					known[s.GetSourceId()] = s
				}
				plan := make([]map[string]any, 0, len(sourceIDs))
				for _, id := range sourceIDs {
					s, ok := known[id]
					if !ok {
						// Named but absent from the registry: the real call answers
						// NotFound, so say so now rather than promise a reset.
						plan = append(plan, map[string]any{"source_id": id, "error": "no such price source — the reset would fail with NotFound"})
						continue
					}
					plan = append(plan, resetPlanEntry(id, s))
				}
				return resultJSON(map[string]any{
					"dry_run": true,
					"plan":    plan,
					"note": "would_free counts assets currently deferred plus unaskable ones; rows carrying misses but already due are " +
						"reset too, so the committed assets_freed can exceed it. Repeat with dry_run=false to commit.",
				})
			}

			in := &apiv1.ResetSweepScheduleRequest{SourceIds: sourceIDs}
			resp, err := c.MarketData.ResetSweepSchedule(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, map[string]any{
				"note": "Back-off withdrawn. Confirm with eye_get_sweep_schedule: deferred and unaskable should fall " +
					"and due_now rise by roughly the same amount. Zero freed means the schedule was already clear.",
			})
		},
	)
}

// resetPlanEntry is the dry-run line for one known source. The reset clears
// unaskable deferrals as well as ordinary back-off, and unaskable rows are not
// counted in deferred, so both feed would_free. latest_deferred is left out
// when the backend sent none: a nil timestamp would format as the epoch.
func resetPlanEntry(id string, s *apiv1.SourceSchedule) map[string]any {
	e := map[string]any{
		"source_id":  id,
		"would_free": s.GetDeferred() + s.GetUnaskable(),
		"unaskable":  s.GetUnaskable(),
		"due_now":    s.GetDueNow(),
		"max_misses": s.GetMaxMisses(),
	}
	if ts := s.GetLatestDeferred(); ts != nil {
		e["latest_deferred"] = ts.AsTime().Format(time.RFC3339)
	}
	return e
}

// findOrCreatePlan words a dry run as a plan. The backend sets `created` in one
// too, for "would be created", and read alone that says the asset exists.
func findOrCreatePlan(resp *apiv1.FindOrCreateAssetResponse) (map[string]any, error) {
	plan, err := protoMap(resp)
	if err != nil {
		return nil, err
	}
	delete(plan, "created")
	plan["dry_run"] = true
	if resp.GetCreated() {
		plan["action"], plan["confirm_with"] = "create", planOnly
	} else {
		plan["action"], plan["plan_note"] = "use_existing", "The asset exists already: a commit would create nothing."
	}
	return plan, nil
}

// findOrCreateAssetRequest maps the tool's arguments onto the RPC. dry_run
// defaults to true like every other write tool: creating an asset is a write,
// so the plan comes first and a commit needs an explicit dry_run=false.
func findOrCreateAssetRequest(req mcp.CallToolRequest) (*apiv1.FindOrCreateAssetRequest, error) {
	symbol, err := req.RequireString("symbol")
	if err != nil {
		return nil, err
	}
	assetType, err := enumValue[apiv1.AssetType](
		apiv1.AssetType_ASSET_TYPE_UNSPECIFIED.Descriptor(), "type", req.GetString("type", ""))
	if err != nil {
		return nil, err
	}
	return &apiv1.FindOrCreateAssetRequest{
		Symbol: symbol,
		Market: optString(req.GetString("market", "")),
		Type:   assetType,
		Name:   optString(req.GetString("name", "")),
		DryRun: req.GetBool("dry_run", true), // default to the safe path
	}, nil
}
