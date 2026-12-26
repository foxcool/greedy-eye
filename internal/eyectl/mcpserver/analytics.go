package mcpserver

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// registerAnalyticsTools wires read-only AnalyticsService tools.
func registerAnalyticsTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_get_heatmap",
			readOnlyTool(),
			mcp.WithDescription("Portfolio heatmap: treemap nodes where size = holding value in the "+
				"quote asset and color_value = price change % over the window. A color_value of 0 is a "+
				"price that did not move; a node without color_value has no known change (a server up to "+
				"0.38.0 leaves out both), so never report it as 0%. Group nodes (empty "+
				"parent_id, no asset_id) aggregate their children. "+
				"Assets linked to one canonical asset (a wrapped or bridged form of a coin) share ONE leaf by "+
				"default: it carries the canonical asset's id, label and price, sums the linked rows, and lists "+
				"each in `members` with its own size. So a held asset with no leaf of its own may be a member "+
				"of another; look there before calling it missing. split_rows=true draws one leaf per asset "+
				"instead, and then `members` is empty. "+
				"The map draws PRICED holdings only: a position with no usable quote produces no "+
				"node at all rather than a small one, so the nodes are not the whole portfolio. "+
				"What is missing is in `coverage` / `coverage_note`; report it alongside the map. "+
				"The note also names the drawn nodes whose price is older than the instance's "+
				"freshness policy — those are on the map, not absent from it."),
			mcp.WithString("portfolio_id", mcp.Required(), mcp.Description("Portfolio UUID (heatmap scope).")),
			mcp.WithString("group_by", mcp.Description("Grouping axis: 'account' or empty for a flat map."),
				mcp.Enum("", "account")),
			mcp.WithString("window", mcp.Description("Change window: 24h (default), 7d, or 30d."),
				mcp.Enum("", "24h", "7d", "30d")),
			mcp.WithString("quote_asset_id", mcp.Description("Asset the values are quoted in; defaults to USD.")),
			mcp.WithBoolean("split_rows", mcp.Description("Draw linked assets as separate leaves instead of one leaf "+
				"per canonical asset. Defaults to false.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := heatmapRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			resp, err := c.Analytics.GetHeatmap(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, map[string]any{
				"coverage_note": coverageNote(resp.Msg.GetCoverage()),
			})
		},
	)
}

// heatmapRequest maps the tool's arguments onto GetHeatmap.
func heatmapRequest(req mcp.CallToolRequest) (*apiv1.GetHeatmapRequest, error) {
	portfolioID, err := req.RequireString("portfolio_id")
	if err != nil {
		return nil, err
	}

	in := &apiv1.GetHeatmapRequest{
		Scope:        apiv1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO,
		ScopeId:      portfolioID,
		QuoteAssetId: req.GetString("quote_asset_id", ""),
		SplitRows:    req.GetBool("split_rows", false),
	}

	switch groupBy := req.GetString("group_by", ""); groupBy {
	case "":
	case "account":
		in.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
	default:
		return nil, fmt.Errorf("unsupported group_by %q", groupBy)
	}

	switch window := req.GetString("window", ""); window {
	case "", "24h":
		in.Window = apiv1.HeatmapWindow_HEATMAP_WINDOW_24H
	case "7d":
		in.Window = apiv1.HeatmapWindow_HEATMAP_WINDOW_7D
	case "30d":
		in.Window = apiv1.HeatmapWindow_HEATMAP_WINDOW_30D
	default:
		return nil, fmt.Errorf("unsupported window %q", window)
	}
	return in, nil
}
