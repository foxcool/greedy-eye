//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListAssets_RefSources: a list view links to a provider only from a real
// ref (ADR-014). With ref_sources the page carries its live refs in those
// namespaces and nothing else: a per-contract USDT row and an unbound ticker
// carry none, a released coin id is not a ref, and another namespace bound on
// the same asset stays out. Without ref_sources no refs are loaded.
func TestListAssets_RefSources(t *testing.T) {
	s := NewMarketDataStore(testDB.Pool)
	ctx := context.Background()
	h := marketdata.NewHandler(s, slog.New(slog.DiscardHandler))
	tag := uuid.NewString()[:8]
	coinID := "lar-" + tag

	bound := createTestAsset(t, s, "LarBound"+tag)
	cgRef := bindRef(t, s, bound.ID, entity.SourceCoinGecko, coinID)
	bindRef(t, s, bound.ID, "cmc", "cmc-"+tag)

	usdt := createTestAsset(t, s, "LarUsdt"+tag)
	bindRef(t, s, usdt.ID, entity.OnchainSource("eth"), "0x"+tag)

	bare := createTestAsset(t, s, "LarBare"+tag)

	released := createTestAsset(t, s, "LarReleased"+tag)
	rel := bindRef(t, s, released.ID, entity.SourceCoinGecko, "lar-rel-"+tag)
	require.NoError(t, s.DeleteAssetExternalRef(ctx, released.ID, rel.ID, "admin-1"))

	ids := []string{bound.ID, usdt.ID, bare.ID, released.ID}
	list := func(sources ...string) map[string][]*apiv1.AssetExternalRef {
		t.Helper()
		resp, err := h.ListAssets(ctx, connect.NewRequest(&apiv1.ListAssetsRequest{Ids: ids, RefSources: sources}))
		require.NoError(t, err)
		require.Len(t, resp.Msg.Assets, len(ids))
		out := map[string][]*apiv1.AssetExternalRef{}
		for _, a := range resp.Msg.Assets {
			out[a.Id] = a.ExternalRefs
		}
		return out
	}

	t.Run("coingecko only where bound", func(t *testing.T) {
		got := list(entity.SourceCoinGecko)
		require.Len(t, got[bound.ID], 1, "the cmc ref on the same asset stays out")
		assert.Equal(t, cgRef.ID, got[bound.ID][0].Id)
		assert.Equal(t, coinID, got[bound.ID][0].Ref)
		assert.Empty(t, got[usdt.ID], "a per-contract row carries no coin id")
		assert.Empty(t, got[bare.ID])
		assert.Empty(t, got[released.ID], "a released coin id is not a ref")
	})
	t.Run("no ref_sources loads none", func(t *testing.T) {
		for id, refs := range list() {
			assert.Empty(t, refs, id)
		}
	})
	t.Run("store read narrows by source and skips released rows", func(t *testing.T) {
		refs, err := s.ListAssetExternalRefsIn(ctx, ids, []string{entity.SourceCoinGecko, entity.OnchainSource("eth")})
		require.NoError(t, err)
		got := map[string]string{}
		for _, r := range refs {
			got[r.AssetID] = r.Source
		}
		assert.Equal(t, map[string]string{bound.ID: entity.SourceCoinGecko, usdt.ID: entity.OnchainSource("eth")}, got)

		none, err := s.ListAssetExternalRefsIn(ctx, ids, nil)
		require.NoError(t, err)
		assert.Empty(t, none)
	})
}
