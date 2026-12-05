package marketdata

import (
	"context"
	"slices"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestListAssets_RefSourcesOneReadPerPage: a page of N assets costs one ref
// read whatever N is, narrowed to the namespaces asked for, and an asset with
// nothing bound there carries an empty list.
func TestListAssets_RefSourcesOneReadPerPage(t *testing.T) {
	s := &mockStore{}
	page := []*entity.Asset{testAsset("id-btc"), testAsset("id-usdt-eth"), testAsset("id-bare")}
	s.On("ListAssets", mock.Anything, mock.Anything).Return(page, "", nil)
	s.On("ListAssetExternalRefsIn", mock.Anything,
		[]string{"id-btc", "id-usdt-eth", "id-bare"}, []string{"coingecko", "onchain:eth"}).
		Return([]*entity.AssetExternalRef{
			{ID: "r1", AssetID: "id-btc", Source: "coingecko", Ref: "bitcoin"},
			{ID: "r2", AssetID: "id-usdt-eth", Source: "onchain:eth", Ref: "0xdac1"},
		}, nil).Once()
	h := newHandler(s)

	// Spelled the way a client might; matched the way a binding is stored.
	resp, err := h.ListAssets(context.Background(), connect.NewRequest(&apiv1.ListAssetsRequest{
		RefSources: []string{" CoinGecko", "onchain:ETH", "coingecko"},
	}))
	require.NoError(t, err)
	s.AssertNumberOfCalls(t, "ListAssetExternalRefsIn", 1)
	s.AssertNotCalled(t, "ListAssetExternalRefs", mock.Anything, mock.Anything)

	got := map[string][]string{}
	for _, a := range resp.Msg.Assets {
		got[a.Id] = []string{}
		for _, r := range a.ExternalRefs {
			got[a.Id] = append(got[a.Id], r.Source+"/"+r.Ref)
		}
	}
	assert.Equal(t, map[string][]string{
		"id-btc":      {"coingecko/bitcoin"},
		"id-usdt-eth": {"onchain:eth/0xdac1"},
		"id-bare":     {},
	}, got)
}

// Without ref_sources the field stays "not loaded", as before the option.
func TestListAssets_NoRefSourcesLoadsNoRefs(t *testing.T) {
	s := &mockStore{}
	s.On("ListAssets", mock.Anything, mock.Anything).Return([]*entity.Asset{testAsset("id-1")}, "", nil)
	h := newHandler(s)

	resp, err := h.ListAssets(context.Background(), connect.NewRequest(&apiv1.ListAssetsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Assets[0].ExternalRefs)
	s.AssertNotCalled(t, "ListAssetExternalRefsIn", mock.Anything, mock.Anything, mock.Anything)
	s.AssertNotCalled(t, "ListAssetExternalRefs", mock.Anything, mock.Anything)
}

// A failed ref read fails the call: with ref_sources set, an empty list would
// read as "nothing bound".
func TestListAssets_RefReadFailureFailsTheCall(t *testing.T) {
	s := &mockStore{}
	s.On("ListAssets", mock.Anything, mock.Anything).Return([]*entity.Asset{testAsset("id-1")}, "", nil)
	s.On("ListAssetExternalRefsIn", mock.Anything, mock.Anything, mock.Anything).Return(nil, assert.AnError)
	h := newHandler(s)

	_, err := h.ListAssets(context.Background(), connect.NewRequest(&apiv1.ListAssetsRequest{RefSources: []string{"cmc"}}))
	require.Error(t, err)
}

func TestListAssets_RefSourcesBounds(t *testing.T) {
	s := &mockStore{}
	h := newHandler(s)
	for name, sources := range map[string][]string{
		"empty namespace":   {"coingecko", "  "},
		"chainless onchain": {"ONCHAIN:"},
		"too many":          slices.Repeat([]string{"x"}, maxListRefSources+1),
	} {
		_, err := h.ListAssets(context.Background(), connect.NewRequest(&apiv1.ListAssetsRequest{RefSources: sources}))
		require.Error(t, err, name)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
	}
	s.AssertNotCalled(t, "ListAssets", mock.Anything, mock.Anything)
}
