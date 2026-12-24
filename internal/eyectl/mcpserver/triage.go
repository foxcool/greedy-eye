package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// Asset triage: the tools that let a caller act on an identity error instead of
// only reading one.
//
// These wrap three backend RPCs that have no dry_run of their own, unlike the
// import path where the server plans the batch. The plan is therefore built
// here, out of reads the caller could have made itself: what the binding is,
// what the verdict is now, what the holding holds. That is worth doing rather
// than skipping, because the alternative is a mutation whose consequences are
// only visible after it happens — and every one of these mutations is about
// repairing exactly that kind of surprise.
//
// A plan built from reads is weaker than one the server computes: state can
// move between the plan and the commit. The commit call carries the same
// identifiers, so a stale plan fails on the identifier rather than acting on
// something else.

const (
	// onchainRefPrefix marks an external ref whose namespace is a chain, as in
	// "onchain:polygon". The suffix is comparable to Holding.chain.
	onchainRefPrefix = "onchain:"

	// syncRewriteWarning is repeated wherever a caller might reach for a
	// deletion that the next sync will silently undo.
	syncRewriteWarning = "This holding came from sync. Deleting it is not a repair: " +
		"the wallet really holds the token, so the next sync writes the row back. " +
		"To keep a counterfeit out of the total, unbind its contract " +
		"(eye_unbind_asset_ref) or mark the asset (eye_set_asset_verdict)."
)

// registerTriageTools wires the asset-triage write tools. Registered under the
// same ENABLE_MUTATIONS gate as the other write tools.
func registerTriageTools(s *server.MCPServer, c *backend.Clients) {
	registerUnbindAssetRef(s, c)
	registerSetAssetVerdict(s, c)
	registerDeleteHolding(s, c)
	registerMergeAssets(s, c)
}

// isCoinIDRef reports whether a binding is a provider coin id. The backend
// releases those on unbind and deletes every other kind; the plan and the
// commit answer have to say which happened.
func isCoinIDRef(ref *apiv1.AssetExternalRef) bool {
	switch strings.ToLower(ref.GetSource()) {
	case "coingecko", "cmc":
		return true
	default:
		return false
	}
}

// unbindEffect says what committing the unbind does to the binding.
func unbindEffect(ref *apiv1.AssetExternalRef) string {
	if isCoinIDRef(ref) {
		return "The coin id is marked released: nothing reads it any more, and the curated seed does not " +
			"assign this asset an id from that source again. An admin can bind one by hand. Holdings are NOT reassigned."
	}
	return "The binding is removed from the catalogue. Holdings are NOT reassigned and no total " +
		"changes until the affected accounts are re-synced."
}

// unbindNextStep says what is left to do after the commit. Only a contract is
// resolved by an account sync; a coin id has nothing to re-sync.
func unbindNextStep(ref *apiv1.AssetExternalRef) string {
	if isCoinIDRef(ref) {
		return "The coin id is released and will not come back from the seed. If the asset needs the right " +
			"one, an admin binds it by hand."
	}
	return "Nothing has left the total yet. Run eye_sync_account on the accounts holding " +
		"this asset: the freed contract resolves on its own merits, its balance lands on a " +
		"separate asset, and the stale row is zeroed by the snapshot."
}

// registerUnbindAssetRef exposes DeleteAssetExternalRef: the repair primitive
// for a contract bound to the wrong asset.
func registerUnbindAssetRef(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_unbind_asset_ref",
			writeTool(true, true),
			mcp.WithDescription("Detach one external identifier (a contract, a mint, a coin id) from an asset. "+
				"Use when a contract is bound to an asset it is not: a counterfeit token that merged into a "+
				"real ticker inherits that asset's price and enters the total as real money. Read the bindings "+
				"first with eye_get_asset, which lists external_refs with their ids. "+
				"Simulation-first: dry_run defaults to true and answers with the binding that would be removed "+
				"and what remains; show that to the user and repeat with dry_run=false to commit. "+
				"This does NOT reassign holdings and does NOT change the total by itself — it frees the "+
				"contract, and the next eye_sync_account of the affected accounts resolves it on its own "+
				"merits and zeroes the stale row. Admin-only: a binding is catalogue identity, shared by "+
				"every user. Unbinding is not a verdict: it says this contract is not that asset, and leaves "+
				"the real asset alone. "+
				"A coin id (source coingecko or cmc) is marked released rather than erased: nothing reads it "+
				"any more, and the backend's curated seed does not assign that asset an id from that source "+
				"again. An admin can still bind the same or another id by hand."),
			mcp.WithString("asset_id", mcp.Required(), mcp.Description("Asset UUID the binding is attached to.")),
			mcp.WithString("ref_id", mcp.Required(), mcp.Description(
				"External ref UUID to remove, from Asset.external_refs[].id (eye_get_asset).")),
			mcp.WithBoolean("dry_run", mcp.Description(
				"Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			assetID, err := req.RequireString("asset_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			refID, err := req.RequireString("ref_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			asset, err := c.MarketData.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: assetID}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			target, remaining := partitionRefs(asset.Msg.GetExternalRefs(), refID)
			if target == nil {
				return mcp.NewToolResultError(fmt.Sprintf(
					"asset %s has no external ref %s. Its bindings are: %s",
					assetID, refID, describeRefs(asset.Msg.GetExternalRefs()))), nil
			}

			if req.GetBool("dry_run", true) {
				plan, err := planUnbind(ctx, c, asset.Msg, target, remaining)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return resultJSON(plan)
			}

			_, err = c.MarketData.DeleteAssetExternalRef(ctx, connect.NewRequest(&apiv1.DeleteAssetExternalRefRequest{
				AssetId: assetID,
				Id:      refID,
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			return resultJSON(map[string]any{
				"unbound":        refDescription(target),
				"asset":          assetLabel(asset.Msg),
				"remaining_refs": describeRefs(remaining),
				"next_step":      unbindNextStep(target),
			})
		},
	)
}

// registerSetAssetVerdict exposes SetAssetVerdict: the tool that ends an
// argument with the heuristic.
func registerSetAssetVerdict(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_set_asset_verdict",
			writeTool(true, true),
			mcp.WithDescription("Set the identity verdict on an asset by hand. A user verdict is TERMINAL: "+
				"rescoring never overwrites it, so this ends the automatic judgement rather than nudging it. "+
				"scam and impersonation quarantine the asset — every holding of it leaves every total, on all "+
				"surfaces. legit and suspect do not quarantine, and setting one of them on a quarantined asset returns "+
				"its holdings to the totals at once. "+
				"Simulation-first: dry_run defaults to true and answers with the current verdict, what the new "+
				"one changes, and how many holdings are affected; show that and repeat with dry_run=false. "+
				"This is NOT the tool for a counterfeit that stole a real ticker — quarantining there marks "+
				"the whole asset, including the genuine holdings merged into it. Unbind the contract instead "+
				"(eye_unbind_asset_ref). Use a verdict when the asset itself is what it is judged to be. Admin-only."),
			mcp.WithString("asset_id", mcp.Required(), mcp.Description("Asset UUID.")),
			mcp.WithString("verdict", mcp.Required(), mcp.Description(
				"Verdict to set. scam and impersonation exclude every holding of this asset from every total."),
				mcp.Enum("legit", "suspect", "scam", "impersonation")),
			mcp.WithBoolean("dry_run", mcp.Description(
				"Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			assetID, err := req.RequireString("asset_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			verdict, err := req.RequireString("verdict")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if !isSettableVerdict(verdict) {
				return mcp.NewToolResultError(fmt.Sprintf(
					"verdict must be one of legit, suspect, scam, impersonation; got %q", verdict)), nil
			}

			asset, err := c.MarketData.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: assetID}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			if req.GetBool("dry_run", true) {
				plan, err := planVerdict(ctx, c, asset.Msg, verdict)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return resultJSON(plan)
			}

			resp, err := c.MarketData.SetAssetVerdict(ctx, connect.NewRequest(&apiv1.SetAssetVerdictRequest{
				AssetId: assetID,
				Verdict: verdict,
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, map[string]any{
				"note": verdictCommitNote(asset.Msg.GetIdentityVerdict(), verdict),
			})
		},
	)
}

// registerDeleteHolding exposes DeleteHolding, with the warning that makes it
// the wrong first reach for a synced position.
func registerDeleteHolding(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_delete_holding",
			writeTool(true, true),
			mcp.WithDescription("Delete one holding row. Appropriate for a manual or imported position entered "+
				"in error. Almost never the right repair for a SYNCED position: the wallet really holds the "+
				"token, so the next sync writes the row back and the fix reads as successful while changing "+
				"nothing. For a counterfeit that inherited a real asset's price, unbind its contract "+
				"(eye_unbind_asset_ref); for an asset that is what it is judged to be, set a verdict "+
				"(eye_set_asset_verdict). "+
				"Simulation-first: dry_run defaults to true and answers with the row that would be deleted "+
				"and whether sync would restore it; show that and repeat with dry_run=false."),
			mcp.WithString("holding_id", mcp.Required(), mcp.Description("Holding UUID.")),
			mcp.WithBoolean("dry_run", mcp.Description(
				"Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			holdingID, err := req.RequireString("holding_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			holding, err := c.Portfolio.GetHolding(ctx, connect.NewRequest(&apiv1.GetHoldingRequest{Id: holdingID}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			synced := holding.Msg.GetSource() == apiv1.ProvenanceSource_PROVENANCE_SOURCE_SYNC
			if req.GetBool("dry_run", true) {
				plan := map[string]any{
					"action":           "delete",
					"holding":          describeHolding(holding.Msg),
					"restored_by_sync": synced,
					"confirm_with":     "Repeat this call with dry_run=false to delete.",
				}
				if synced {
					plan["warning"] = syncRewriteWarning
				}
				return resultJSON(plan)
			}

			_, err = c.Portfolio.DeleteHolding(ctx, connect.NewRequest(&apiv1.DeleteHoldingRequest{Id: holdingID}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			out := map[string]any{
				"deleted": describeHolding(holding.Msg),
			}
			if synced {
				out["warning"] = "Deleted, but this row came from sync: the next sync of its account " +
					"recreates it. Treat the deletion as temporary."
			}
			return resultJSON(out)
		},
	)
}

// planUnbind describes what removing target would do, including which holdings
// sit on the same chain as the binding.
func planUnbind(
	ctx context.Context,
	c *backend.Clients,
	asset *apiv1.Asset,
	target *apiv1.AssetExternalRef,
	remaining []*apiv1.AssetExternalRef,
) (map[string]any, error) {
	plan := map[string]any{
		"action":         "unbind",
		"asset":          assetLabel(asset),
		"binding":        refDescription(target),
		"remaining_refs": describeRefs(remaining),
		"effect":         unbindEffect(target),
		"confirm_with":   "Repeat this call with dry_run=false to commit.",
	}

	chain, ok := chainOfRef(target)
	if !ok {
		return plan, nil
	}

	holdings, err := c.Portfolio.ListHoldings(ctx, connect.NewRequest(&apiv1.ListHoldingsRequest{
		AssetId: optString(asset.GetId()),
	}))
	if err != nil {
		// The chain breakdown is an enrichment; losing it must not block a plan
		// the caller can already act on.
		plan["holdings_note"] = fmt.Sprintf("Could not read holdings of this asset: %v", err)
		return plan, nil
	}

	var onChain []string
	for _, h := range holdings.Msg.GetHoldings() {
		if h.GetChain() != chain {
			continue
		}
		onChain = append(onChain, fmt.Sprintf("%s (%s on %s)",
			h.GetId(), scaledDecimal(h.GetAmount(), h.GetDecimals()), h.GetChain()))
	}

	if len(onChain) == 0 {
		plan["holdings_on_chain"] = fmt.Sprintf("No holdings of this asset sit on %s.", chain)
		return plan, nil
	}

	plan["holdings_on_chain"] = onChain
	plan["holdings_note"] = fmt.Sprintf(
		"%d holding(s) of this asset sit on %s. A holding records its chain, not the contract it came "+
			"from, so this is the set that COULD be affected — not proof that each came from this binding. "+
			"After the unbind and a re-sync, the ones that came from it move to their own asset and these "+
			"rows are zeroed; the rest are rewritten unchanged.",
		len(onChain), chain)
	return plan, nil
}

// planVerdict describes the verdict change against what is set now.
func planVerdict(ctx context.Context, c *backend.Clients, asset *apiv1.Asset, verdict string) (map[string]any, error) {
	current := asset.GetIdentityVerdict()
	if current == "" {
		current = "unknown"
	}

	plan := map[string]any{
		"action":          "set_verdict",
		"asset":           assetLabel(asset),
		"current_verdict": current,
		"current_source":  asset.GetVerdictSource(),
		"new_verdict":     verdict,
		"effect":          verdictEffect(current, verdict),
		"requires":        "An administrator: the backend refuses a verdict set by anyone else. This plan does not check who is asking.",
		"terminal": "A user verdict is terminal: rescoring will not overwrite it, and the automatic " +
			"signals stop being able to correct this asset.",
		"confirm_with": "Repeat this call with dry_run=false to commit.",
	}
	if score := asset.GetIdentityScore(); score > 0 {
		plan["current_score"] = score
	}
	if len(asset.GetIdentitySignals()) > 0 {
		plan["current_signals"] = asset.GetIdentitySignals()
	}

	holdings, err := c.Portfolio.ListHoldings(ctx, connect.NewRequest(&apiv1.ListHoldingsRequest{
		AssetId: optString(asset.GetId()),
	}))
	if err != nil {
		plan["holdings_note"] = fmt.Sprintf("Could not read holdings of this asset: %v", err)
		return plan, nil
	}

	var total, excluded int
	for _, h := range holdings.Msg.GetHoldings() {
		total++
		if h.GetExcluded() {
			excluded++
		}
	}
	plan["holdings_total"] = total
	plan["holdings_already_excluded"] = excluded

	if isQuarantineVerdict(verdict) {
		plan["holdings_effect"] = fmt.Sprintf(
			"All %d holding(s) of this asset leave every total, including any genuine position that was "+
				"merged into this asset by a wrong binding.", total)
	} else if isQuarantineVerdict(current) && excluded > 0 {
		plan["holdings_effect"] = fmt.Sprintf(
			"%d holding(s) are out of the totals now. Those the quarantine keeps out return to every total at once, "+
				"without a sync, and the totals change. One that a person excluded, or that a provider flagged on the "+
				"holder's wallet, stays out; the backend does not say here which those are.",
			excluded)
	}
	return plan, nil
}

// verdictEffect states, in one sentence, what crossing the quarantine boundary
// in this direction does.
func verdictEffect(current, next string) string {
	switch {
	case isQuarantineVerdict(next) && !isQuarantineVerdict(current):
		return "Quarantines the asset: its holdings are excluded from every total."
	case !isQuarantineVerdict(next) && isQuarantineVerdict(current):
		return "Withdraws the quarantine: the holdings it kept out return to every total at once."
	case isQuarantineVerdict(next):
		return "Stays quarantined; the label changes."
	default:
		return "No quarantine either way: this records a judgement without changing any total."
	}
}

// verdictCommitNote is the after-the-fact half of verdictEffect.
func verdictCommitNote(previous, next string) string {
	if !isQuarantineVerdict(next) && isQuarantineVerdict(previous) {
		return "Quarantine withdrawn: the holdings it kept out are back in every total. One that a person excluded, " +
			"or that a provider flagged on the holder's wallet, is still out; eye_list_holdings shows it as excluded."
	}
	if isQuarantineVerdict(next) {
		return "Asset quarantined: its holdings are now out of every total."
	}
	return ""
}

// isQuarantineVerdict reports whether a verdict excludes holdings from totals.
// Mirrors the backend rule; the two must agree or the plan will describe an
// effect the commit does not produce.
func isQuarantineVerdict(v string) bool {
	return v == "scam" || v == "impersonation"
}

// isSettableVerdict guards the enum before the round trip: "unknown" is a state
// the heuristic can hold but not one a caller can set.
func isSettableVerdict(v string) bool {
	switch v {
	case "legit", "suspect", "scam", "impersonation":
		return true
	default:
		return false
	}
}

// partitionRefs splits refs into the one matching id and the rest.
func partitionRefs(refs []*apiv1.AssetExternalRef, id string) (*apiv1.AssetExternalRef, []*apiv1.AssetExternalRef) {
	var target *apiv1.AssetExternalRef
	remaining := make([]*apiv1.AssetExternalRef, 0, len(refs))
	for _, r := range refs {
		if r.GetId() == id {
			target = r
			continue
		}
		remaining = append(remaining, r)
	}
	return target, remaining
}

// chainOfRef returns the chain an "onchain:<chain>" ref names.
func chainOfRef(ref *apiv1.AssetExternalRef) (string, bool) {
	source := ref.GetSource()
	if !strings.HasPrefix(source, onchainRefPrefix) {
		return "", false
	}
	chain := strings.TrimPrefix(source, onchainRefPrefix)
	if chain == "" {
		return "", false
	}
	return chain, true
}

func refDescription(ref *apiv1.AssetExternalRef) string {
	return fmt.Sprintf("%s = %s (id %s, origin %s)",
		ref.GetSource(), ref.GetRef(), ref.GetId(), ref.GetOrigin())
}

func describeRefs(refs []*apiv1.AssetExternalRef) []string {
	if len(refs) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, refDescription(r))
	}
	return out
}

func assetLabel(a *apiv1.Asset) string {
	return fmt.Sprintf("%s (%s, id %s)", a.GetSymbol(), a.GetName(), a.GetId())
}

func describeHolding(h *apiv1.Holding) map[string]any {
	out := map[string]any{
		"id":         h.GetId(),
		"asset_id":   h.GetAssetId(),
		"account_id": h.GetAccountId(),
		"amount":     scaledDecimal(h.GetAmount(), h.GetDecimals()),
		"source":     h.GetSource().String(),
		"excluded":   h.GetExcluded(),
	}
	if h.GetChain() != "" {
		out["chain"] = h.GetChain()
	}
	if h.GetPortfolioId() != "" {
		out["portfolio_id"] = h.GetPortfolioId()
	}
	return out
}

// registerMergeAssets exposes MergeAssets: the repair for a catalogue that holds
// one instrument as two rows. Unlike the other triage tools the backend plans
// it itself, by running the merge and rolling it back.
func registerMergeAssets(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_merge_assets",
			writeTool(true, false),
			mcp.WithDescription("Fold a duplicate catalogue asset (source) into the asset it duplicates (target): "+
				"holdings, ledger legs, prices, external refs, risk flags, automation rules and asset links that name "+
				"source move to target, and source is deleted. Planned expenses in source move too, and no count shows them. "+
				"Target keeps its name, tags and verdict. IRREVERSIBLE "+
				"once committed. Simulation-first: dry_run defaults to true and returns the counts the commit would "+
				"move and drop; show them and repeat with dry_run=false only after the user confirms. A count that is "+
				"absent is zero. Of the link counts, members_repointed is how many assets linked to source now link "+
				"to target, and links_dropped is a link between source and target themselves, removed. When source was "+
				"linked to a third asset, target is linked to it after the merge (carried_underlying_asset_id). "+
				"Refused, writing nothing, when a symbol is not the expected one, when a provider gives the two "+
				"different ids (they are two instruments, not a duplicate), when both hold a position under the "+
				"same account, chain and liquidity (delete one of each named pair first, eye_delete_holding), or "+
				"when an automation rule names both. Asset links add three refusals: target is linked to a third asset "+
				"while source has members of its own; source has members and target or one of them carries a scam or "+
				"impersonation verdict; source is linked to a third asset and target cannot take that link over (it is "+
				"linked elsewhere, has members, or either side carries such a verdict). Report such a refusal "+
				"to the user; eye_unlink_asset removes a link that causes one, if they agree. For the same thing in "+
				"another place rather than a duplicate, use eye_link_asset, which can be undone. Use eye_get_asset on "+
				"both first: merging two real instruments cannot be undone."),
			mcp.WithString("source_id", mcp.Required(), mcp.Description("UUID of the duplicate; it is deleted.")),
			mcp.WithString("target_id", mcp.Required(), mcp.Description("UUID of the asset that survives.")),
			mcp.WithString("expected_source_symbol", mcp.Required(), mcp.Description(
				"Symbol of source as you saw it; the merge refuses if the row now differs.")),
			mcp.WithString("expected_target_symbol", mcp.Required(), mcp.Description(
				"Symbol of target as you saw it; the merge refuses if the row now differs.")),
			mcp.WithBoolean("dry_run", mcp.Description(
				"Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := mergeAssetsRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.MarketData.MergeAssets(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProto(resp.Msg)
		},
	)
}

// mergeAssetsRequest builds the request, sending dry_run explicitly either way:
// the backend also plans when it is absent, but the tool should not lean on that.
func mergeAssetsRequest(req mcp.CallToolRequest) (*apiv1.MergeAssetsRequest, error) {
	in := &apiv1.MergeAssetsRequest{DryRun: new(req.GetBool("dry_run", true))}
	for _, f := range []struct {
		name string
		dst  *string
	}{
		{"source_id", &in.SourceId},
		{"target_id", &in.TargetId},
		{"expected_source_symbol", &in.ExpectedSourceSymbol},
		{"expected_target_symbol", &in.ExpectedTargetSymbol},
	} {
		v, err := req.RequireString(f.name)
		if err != nil {
			return nil, err
		}
		*f.dst = v
	}
	return in, nil
}
