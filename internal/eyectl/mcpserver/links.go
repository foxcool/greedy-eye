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

// linkVsMerge is the choice a person makes about two related rows. Every tool
// that touches the choice repeats it, because a client may read only one of the
// descriptions, and one of the two actions cannot be undone.
const linkVsMerge = "Link against merge: a link says two rows are the same real thing in different places, 1:1 " +
	"(a bridged or pegged copy, a listing on another venue); it never moves holdings, prices or verdicts, and it " +
	"can be undone. A merge (eye_merge_assets) says one row is a duplicate of the other: it moves everything to " +
	"the surviving row, deletes the source row and cannot be undone. Derivatives with their own rate or risk " +
	"(staked or wrapped coins, LP tokens) are neither: do not link them. "

// registerAssetCandidates exposes ListAssetCandidates. It only reads, so it is
// registered without the mutations gate.
func registerAssetCandidates(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_list_asset_candidates",
			readOnlyTool(),
			mcp.WithDescription("List pairs of catalogue assets that share a symbol and may be the same real thing, "+
				"for a person to merge, link or leave alone. At least one row of a pair is held; pairs already linked "+
				"to each other or to the same asset, and rows with a scam or impersonation verdict, are left out. "+
				"The tool recommends nothing and a pair is not evidence of a duplicate: show the signals and let the "+
				"user choose. "+linkVsMerge+
				"Signals per pair: each row's name, type, market and coingecko_id (absent when the row has no live "+
				"coin id; a bridged token carries its own, and a merge of two different ids is refused), and holdings_overlap (true when one account holds both rows under the same chain and "+
				"liquidity: a merge is refused until one of those holdings is deleted, a link is not affected). "+
				"A row's link to a third asset is not among them; eye_get_asset shows it. "+
				"Paged: `page_note` says whether more remain. Admin-only on the backend. Read-only."),
			mcp.WithNumber("page_size", mcp.Description("Pairs per page. Defaults to 20, at most 1000."), mcp.Min(0)),
			mcp.WithString("page_token", mcp.Description("Continue: the `next_page_token` from the previous call.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			resp, err := c.MarketData.ListAssetCandidates(ctx, connect.NewRequest(&apiv1.ListAssetCandidatesRequest{
				PageSize:  optInt32(req.GetInt("page_size", 0)),
				PageToken: optString(req.GetString("page_token", "")),
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoExplicit(resp.Msg, map[string]any{
				"page_note": candidatesPageNote(len(resp.Msg.GetPairs()), resp.Msg.GetNextPageToken()),
			})
		},
	)
}

// registerAssetLinkTools wires the link write tools. Registered under the same
// ENABLE_MUTATIONS gate as the other write tools. The backend plans both by
// running them and rolling back, so nothing is planned here.
func registerAssetLinkTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_link_asset",
			// Not destructive: relinking a linked row is refused, never overwritten.
			writeTool(false, true),
			mcp.WithDescription("Link one catalogue asset (asset_id, the member) to the canonical asset it is the same "+
				"real thing as (underlying_asset_id). Readers then group the member under the canonical asset. "+
				linkVsMerge+
				"Undo with eye_unlink_asset. Simulation-first: dry_run defaults to true and returns the backend's plan "+
				"(both rows, and `changed`: false when the link already exists); show it and repeat with "+
				"dry_run=false only after the user confirms. Refused, writing nothing, when underlying_asset_id is "+
				"itself linked to another asset, when asset_id has members of its own or is already linked elsewhere "+
				"(unlink it first), when either row carries a scam or impersonation verdict, or when both ids are the "+
				"same asset. Report a refusal with its reason. Admin-only: a link is catalogue identity, shared by "+
				"every user. Compare the two with eye_get_asset first."),
			mcp.WithString("asset_id", mcp.Required(), mcp.Description(
				"UUID of the member: the bridged copy or the other listing.")),
			mcp.WithString("underlying_asset_id", mcp.Required(), mcp.Description(
				"UUID of the canonical asset the member is the same thing as.")),
			mcp.WithBoolean("dry_run", mcp.Description(
				"Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			assetID, err := req.RequireString("asset_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			underlyingID, err := req.RequireString("underlying_asset_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.MarketData.LinkAsset(ctx, connect.NewRequest(&apiv1.LinkAssetRequest{
				AssetId:           assetID,
				UnderlyingAssetId: underlyingID,
				DryRun:            new(req.GetBool("dry_run", true)),
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoExplicit(resp.Msg, map[string]any{
				"link_note": linkWriteNote(resp.Msg.GetDryRun(), resp.Msg.GetChanged(), "the link already exists"),
			})
		},
	)

	s.AddTool(
		mcp.NewTool("eye_unlink_asset",
			writeTool(true, true),
			mcp.WithDescription("Remove a catalogue asset's link to its canonical asset. Undoes eye_link_asset: the row "+
				"stands on its own again, and its holdings, prices and verdict stay as they are. It does not undo a "+
				"merge. Takes the member, not the canonical asset; eye_get_asset on a canonical asset lists its "+
				"members. Simulation-first: dry_run defaults to true and returns the backend's plan "+
				"(previous_underlying_asset_id is the asset the link points at; `changed` is false when there is no "+
				"link); show it and repeat with dry_run=false only after the user confirms. Admin-only: a link is "+
				"catalogue identity, shared by every user."),
			mcp.WithString("asset_id", mcp.Required(), mcp.Description("UUID of the member whose link is removed.")),
			mcp.WithBoolean("dry_run", mcp.Description(
				"Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			assetID, err := req.RequireString("asset_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.MarketData.UnlinkAsset(ctx, connect.NewRequest(&apiv1.UnlinkAssetRequest{
				AssetId: assetID,
				DryRun:  new(req.GetBool("dry_run", true)),
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoExplicit(resp.Msg, map[string]any{
				"link_note": linkWriteNote(resp.Msg.GetDryRun(), resp.Msg.GetChanged(), "the asset has no link"),
			})
		},
	)
}

// linkWriteNote says whether anything was written, from the answer rather than
// from the request.
func linkWriteNote(dryRun, changed bool, noChange string) string {
	switch {
	case !changed:
		return fmt.Sprintf("Nothing to change: %s. Nothing was written.", noChange)
	case dryRun:
		return "Plan only: nothing was written. Repeat this call with dry_run=false to commit once the user confirms."
	default:
		return "Committed."
	}
}

// candidatesPageNote says whether this page ends the listing; only an empty
// next_page_token does.
func candidatesPageNote(pairs int, nextToken string) string {
	if nextToken == "" {
		return fmt.Sprintf("%d pair(s) on this page, and this is the last page.", pairs)
	}
	return fmt.Sprintf("%d pair(s) on this page, and MORE REMAIN — call again with page_token=%q. "+
		"Do not report this page as the whole list.", pairs, nextToken)
}

// assetLinkNote says in words where an asset read by GetAsset stands in a link.
//
// The backend loads the linked rows best-effort: when that read fails it still
// answers, with underlying and members empty. A member gives the failure away,
// since its underlying_asset_id comes with the row itself. On any other asset an
// empty answer means "no link" or "not loaded" and nothing tells which, so the
// note states the doubt instead of printing "no members".
func assetLinkNote(a *apiv1.Asset) string {
	switch {
	case a.GetUnderlying() != nil:
		return fmt.Sprintf("Linked: the same real thing as its canonical asset %s.", linkedAssetLabel(a.GetUnderlying()))
	case a.GetUnderlyingAssetId() != "":
		return fmt.Sprintf("Linked to canonical asset %s, but the backend did not load the linked rows: "+
			"read that asset by its id for its name.", a.GetUnderlyingAssetId())
	case len(a.GetMembers()) > 0:
		return fmt.Sprintf("Canonical asset: %d linked asset(s) are the same real thing, listed in members.",
			len(a.GetMembers()))
	default:
		return "The backend reported no linked assets. It answers the same way when it fails to load them, " +
			"so this does not prove that the asset has no members."
	}
}

func linkedAssetLabel(a *apiv1.LinkedAsset) string {
	return fmt.Sprintf("%s (%s, market %s, id %s)", a.GetSymbol(), a.GetName(), a.GetMarket(), a.GetId())
}
