package portfolio

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boundCatalogue lists every asset for any query, in order and without its
// bindings; only GetAsset carries them, as in the real catalogue.
type boundCatalogue struct {
	*mockMDClient
	assets []*apiv1.Asset
}

func (c *boundCatalogue) ListAssets(context.Context, *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	resp := &apiv1.ListAssetsResponse{}
	for _, a := range c.assets {
		resp.Assets = append(resp.Assets, &apiv1.Asset{Id: a.Id})
	}
	return connect.NewResponse(resp), nil
}

func (c *boundCatalogue) GetAsset(_ context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	for _, a := range c.assets {
		if a.Id == req.Msg.Id {
			return connect.NewResponse(a), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, nil)
}

func boundAsset(id, source, ref string) *apiv1.Asset {
	return &apiv1.Asset{Id: id, ExternalRefs: []*apiv1.AssetExternalRef{{Source: source, Ref: ref}}}
}

// The payer is the asset bound to the paper by the provider that issued the id.
// The same id under another source, or another id of the same provider, names
// another asset, and a paper bound only elsewhere stays unresolved.
func TestBackfillIncomePayers_MatchesSourceAndRef(t *testing.T) {
	s := newLedgerStore()
	for _, ref := range []string{"paper-1", "paper-2"} {
		e := incomeEvent("event-"+ref, time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC), entity.IncomeDividend,
			incomeLeg("rub", entity.LedgerIn, "1", 2))
		e.Source = entity.LedgerSyncSource("broker")
		e.Raw = json.RawMessage(`{"operation":"` + ref + `"}`)
		s.events[ref] = e
	}
	catalogue := &boundCatalogue{mockMDClient: &mockMDClient{}, assets: []*apiv1.Asset{
		boundAsset("same-ref-elsewhere", "other", "paper-1"),
		boundAsset("other-ref", "broker", "paper-10"),
		boundAsset("payer", "broker", "paper-1"),
		boundAsset("elsewhere-only", "other", "paper-2"),
	}}
	h := newHandler(s).WithMarketDataClient(catalogue).WithIncomePayerRefs(map[string]IncomePayerRefFunc{
		"broker": func(op json.RawMessage) (ref string, err error) { return ref, json.Unmarshal(op, &ref) },
	})

	resp, err := h.BackfillIncomePayers(ctxWithAdmin(testUserID), connect.NewRequest(&apiv1.BackfillIncomePayersRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "payer", s.events["paper-1"].PayerAssetID)
	assert.Empty(t, s.events["paper-2"].PayerAssetID)
	assert.Equal(t, int32(1), resp.Msg.PayersSet)
	require.Len(t, resp.Msg.UnresolvedPayers, 1)
	assert.Equal(t, "broker", resp.Msg.UnresolvedPayers[0].RefSource)
	assert.Equal(t, "paper-2", resp.Msg.UnresolvedPayers[0].Ref)
}
