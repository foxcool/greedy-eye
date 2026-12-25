// Package mcpserver wires the greedy-eye backend into an MCP server that
// any MCP client can connect to over stdio. Each tool is a thin, typed
// proxy onto a backend Connect-RPC call.
package mcpserver

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/buildinfo"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

const serverName = "greedy-eye-mcp"

// serverInstructions is returned to the client on initialize. Keep it short:
// the full import workflow lives in docs/importing.md.
const serverInstructions = `greedy-eye portfolio tools. Money amounts are raw integers scaled by a
'decimals' field unless a *_human field is present. Write tools (when enabled)
follow a simulation-first contract: they default to dry_run=true and return a
plan — show the plan to the user and get explicit confirmation before repeating
the call with dry_run=false. The plans of a price fetch and of an account sync
say what would be asked and not what would change: 'cannot_say' names the gap,
so tell the user, and that a commit spends provider quota. Never invent amounts or symbols: ask the user when
an export is ambiguous. When a total looks wrong, suspect identity before
arithmetic: eye_get_asset reports the bindings and signals behind an asset, and
the triage tools repair them. eye_list_asset_candidates lists rows that may be
the same real thing; whether to merge, link or leave a pair is the user's choice.`

// New builds an MCP server and registers the tool set. The caller drives it over
// a transport (stdio).
func New(cfg config.Config, clients *backend.Clients) *server.MCPServer {
	s := server.NewMCPServer(
		serverName,
		buildinfo.String(),
		server.WithToolCapabilities(true),
		server.WithInstructions(serverInstructions),
	)

	// Read-only tools are always registered.
	registerVersionTool(s)
	registerMarketDataTools(s, clients)
	registerYieldTools(s, clients)
	registerAssetCandidates(s, clients)
	registerPortfolioTools(s, clients)
	registerLedgerTools(s, clients)
	registerExpenseTools(s, clients)
	registerSpendingTools(s, clients)
	registerBudgetTool(s, clients)
	registerPlannedTools(s, clients)
	registerRunwayTool(s, clients)
	registerAutomationTools(s, clients)
	registerAnalyticsTools(s, clients)

	// Mutating tools are opt-in: they write accounts, assets, holdings,
	// transaction history, expense classifications and planned expenses, and they
	// repair catalogue identity. Everything that can destroy or hide existing
	// data — the imports, the triage and link tools, the classification of
	// outflows and the planned expenses — defaults to dry_run=true and commits
	// only on an explicit dry_run=false after the plan is confirmed.
	if cfg.EnableMutations {
		registerMutatingTools(s, clients)
		registerTriageTools(s, clients)
		registerAssetLinkTools(s, clients)
		registerExpenseWriteTools(s, clients)
		registerBudgetWriteTool(s, clients)
		registerPlannedWriteTools(s, clients)
		registerFetchExternalPrices(s, clients)
		registerSyncAccount(s, clients)
	}

	return s
}

// registerVersionTool lets a client ask which build is running. The same string
// is the MCP server info version and the startup log line; the tool covers
// clients that do not surface server info. The backend's own version is not
// reported: the pinned backend API has no version or build RPC to ask.
func registerVersionTool(s *server.MCPServer) {
	s.AddTool(
		mcp.NewTool("eye_get_server_version",
			readOnlyTool(),
			mcp.WithDescription("Report which build of the greedy-eye MCP server is running (version, commit, build time). Use it when a tool is missing or behaviour looks stale."),
		),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(buildinfo.String()), nil
		},
	)
}
