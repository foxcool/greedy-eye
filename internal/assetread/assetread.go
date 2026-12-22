// Package assetread reads catalogue assets by id from market data, in the
// batches market data accepts, for services that hold ids and need the asset
// rows behind them (labels, identity verdicts).
//
// A sibling of quoting rather than part of it: quoting is the pricing rule,
// this is a plain set read. Both read a narrow port that *marketdata.Handler
// (monolith) and apiv1connect.MarketDataServiceClient (microservice) satisfy,
// so no service imports another to share it.
package assetread

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
)

// Lister is the one call this package needs from market data.
type Lister interface {
	ListAssets(context.Context, *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error)
}

// MaxIDs is the most ids one ListAssets request carries, the bound market data
// enforces. A larger set costs one more call per batch, not one per asset.
const MaxIDs = 1000

// ErrStalled reports a page that carried a token but no assets, or that handed
// back the token it was asked with. Following such a token cannot make progress, so the read stops; whether the assets not yet
// read matter is the caller's decision, which is why this is an error and not
// a silent end.
var ErrStalled = errors.New("market data returned an empty asset page with a next-page token")

// Each calls fn for every catalogue asset among ids, one ListAssets per batch
// of MaxIDs plus one per further page the server splits a batch into. An id
// the catalogue does not hold is skipped, not reported.
//
// The read is strict: a failed call, a missing response or ErrStalled ends it
// with an error, and batches after that one are not read. fn has already seen
// every asset read before the failure, so a best-effort caller keeps what it
// got and a caller whose answer depends on the whole set fails.
//
// refSources names the external-ref namespaces to load onto the assets; with
// none they carry no refs.
func Each(ctx context.Context, r Lister, ids []string, fn func(*apiv1.Asset), refSources ...string) error {
	for batch := range slices.Chunk(ids, MaxIDs) {
		pageSize := int32(len(batch)) // #nosec G115 -- bounded by MaxIDs
		req := &apiv1.ListAssetsRequest{Ids: batch, PageSize: &pageSize, RefSources: refSources}
		for {
			resp, err := r.ListAssets(ctx, connect.NewRequest(req))
			if err != nil {
				return err
			}
			if resp == nil || resp.Msg == nil {
				return errors.New("market data returned no assets response")
			}
			for _, a := range resp.Msg.GetAssets() {
				if a != nil {
					fn(a)
				}
			}
			next := resp.Msg.GetNextPageToken()
			if next == "" {
				break
			}
			if len(resp.Msg.GetAssets()) == 0 || next == req.GetPageToken() {
				return fmt.Errorf("batch of %d ids: %w", len(batch), ErrStalled)
			}
			req.PageToken = &next
		}
	}
	return nil
}
