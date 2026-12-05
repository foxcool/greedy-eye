package marketdata

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// maxListRefSources bounds ListAssetsRequest.ref_sources: a list view links to
// a handful of namespaces, and the set travels into one SQL array.
const maxListRefSources = 16

// listRefSources canonicalises the namespaces a ListAssets caller asks for the
// way a binding is written (FindOrCreateAsset), so "CoinGecko" or
// "onchain:ETH" finds the refs stored as lower case rather than none.
// The caller names the namespaces; nothing here knows a provider.
func listRefSources(raw []string) ([]string, error) {
	if len(raw) > maxListRefSources {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("at most %d ref_sources per request", maxListRefSources))
	}
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		switch {
		case s == "":
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("ref_sources holds an empty namespace"))
		case entity.IsCoinIDSource(s):
			s = strings.ToLower(s)
		default:
			if chain, ok := entity.ChainFromOnchainSource(s); ok {
				s = entity.OnchainSource(chain)
			} else if entity.InOnchainNamespace(s) {
				return nil, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("ref_sources %q needs a chain", s))
			}
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// attachListRefs puts the page's live refs in sources onto its assets with
// one store read. Unlike GetAsset's best-effort load it fails the call: with
// ref_sources set an empty list means "none bound", so a failed read must not
// pass for that.
func (h *Handler) attachListRefs(ctx context.Context, assets []*entity.Asset, sources []string) error {
	if len(sources) == 0 || len(assets) == 0 {
		return nil
	}
	ids := make([]string, len(assets))
	byID := make(map[string]*entity.Asset, len(assets))
	for i, a := range assets {
		ids[i] = a.ID
		byID[a.ID] = a
	}
	refs, err := h.store.ListAssetExternalRefsIn(ctx, ids, sources)
	if err != nil {
		return toConnectError(fmt.Errorf("loading external refs: %w", err))
	}
	for _, r := range refs {
		if a, ok := byID[r.AssetID]; ok {
			a.ExternalRefs = append(a.ExternalRefs, *r)
		}
	}
	return nil
}
