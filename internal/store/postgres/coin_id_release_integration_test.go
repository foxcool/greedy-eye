//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// releaseRef marks a row released the way DeleteAssetExternalRef does for a
// coin id, for namespaces the RPC deletes instead: every read must skip a
// released row whatever its namespace.
func releaseRef(t *testing.T, id string) {
	t.Helper()
	_, err := testDB.Pool.Exec(context.Background(),
		`UPDATE asset_external_refs SET released_at = NOW(), released_by = 'admin-1' WHERE id = $1`, id)
	require.NoError(t, err)
}

func bindRef(t *testing.T, s *MarketDataStore, assetID, source, ref string) *entity.AssetExternalRef {
	t.Helper()
	created, err := s.CreateAssetExternalRef(context.Background(), &entity.AssetExternalRef{
		AssetID: assetID, Source: source, Ref: ref, Origin: entity.RefOriginManual,
	})
	require.NoError(t, err)
	return created
}

// TestDeleteAssetExternalRef_ReleasesACoinID: a coin id is kept, marked, and
// invisible to every read; any other namespace is deleted as before; the same
// or another id can be bound again (ADR-014).
func TestDeleteAssetExternalRef_ReleasesACoinID(t *testing.T) {
	s := NewMarketDataStore(testDB.Pool)
	ctx := context.Background()
	a := createTestAsset(t, s, "Release Coin")
	b := createTestAsset(t, s, "Release Other")
	coinID := "rel-" + uuid.NewString()[:8]

	cg := bindRef(t, s, a.ID, entity.SourceCoinGecko, coinID)
	contract := bindRef(t, s, a.ID, entity.OnchainSource("eth"), "0x"+uuid.NewString()[:8])

	require.NoError(t, s.DeleteAssetExternalRef(ctx, a.ID, cg.ID, "admin-1"))

	var releasedBy string
	var releasedAt *time.Time
	require.NoError(t, testDB.Pool.QueryRow(ctx,
		`SELECT released_by, released_at FROM asset_external_refs WHERE id = $1`, cg.ID).Scan(&releasedBy, &releasedAt))
	assert.Equal(t, "admin-1", releasedBy)
	assert.NotNil(t, releasedAt, "the row is kept and marked")

	t.Run("FindAssetIDByExternalRef skips it", func(t *testing.T) {
		_, err := s.FindAssetIDByExternalRef(ctx, entity.SourceCoinGecko, coinID)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
	t.Run("ListAssetExternalRefs skips it", func(t *testing.T) {
		refs, err := s.ListAssetExternalRefs(ctx, []string{a.ID})
		require.NoError(t, err)
		require.Len(t, refs, 1)
		assert.Equal(t, contract.ID, refs[0].ID)
	})
	t.Run("ListAssets search skips it", func(t *testing.T) {
		got, _, err := s.ListAssets(ctx, marketdata.ListAssetsOpts{Query: coinID, PageSize: 10})
		require.NoError(t, err)
		assert.Empty(t, got)
	})
	t.Run("the seed still sees it", func(t *testing.T) {
		had, err := s.AssetHasOrHadRef(ctx, a.ID, entity.SourceCoinGecko)
		require.NoError(t, err)
		assert.True(t, had)
		had, err = s.AssetHasOrHadRef(ctx, a.ID, "cmc")
		require.NoError(t, err)
		assert.False(t, had)
	})
	t.Run("releasing it twice is not found", func(t *testing.T) {
		require.ErrorIs(t, s.DeleteAssetExternalRef(ctx, a.ID, cg.ID, "admin-1"), store.ErrNotFound)
	})
	t.Run("another namespace is deleted", func(t *testing.T) {
		require.NoError(t, s.DeleteAssetExternalRef(ctx, a.ID, contract.ID, "admin-1"))
		var n int
		require.NoError(t, testDB.Pool.QueryRow(ctx,
			`SELECT count(*) FROM asset_external_refs WHERE id = $1`, contract.ID).Scan(&n))
		assert.Zero(t, n)
	})
	t.Run("the same id can be bound again, as a new row", func(t *testing.T) {
		again := bindRef(t, s, a.ID, entity.SourceCoinGecko, coinID)
		assert.NotEqual(t, cg.ID, again.ID)
		got, err := s.FindAssetIDByExternalRef(ctx, entity.SourceCoinGecko, coinID)
		require.NoError(t, err)
		assert.Equal(t, a.ID, got)

		// And released again, then bound to another asset.
		require.NoError(t, s.DeleteAssetExternalRef(ctx, a.ID, again.ID, "admin-1"))
		moved := bindRef(t, s, b.ID, entity.SourceCoinGecko, coinID)
		assert.Equal(t, b.ID, moved.AssetID)
	})
	t.Run("another id can be bound after a release", func(t *testing.T) {
		bindRef(t, s, a.ID, entity.SourceCoinGecko, "rel-other-"+uuid.NewString()[:8])
	})
}

// TestFindTickerIncumbent_SkipsReleasedRefs: a released contract binding
// neither makes an incumbent nor a claimant.
func TestFindTickerIncumbent_SkipsReleasedRefs(t *testing.T) {
	s := NewMarketDataStore(testDB.Pool)
	ctx := context.Background()
	usd := createTestAsset(t, s, "Released Incumbent Base")
	symbol := "RLI" + uuid.NewString()[:4]
	mint := func(market string) *entity.Asset {
		a, err := s.CreateAsset(ctx, &entity.Asset{Symbol: symbol, Name: symbol, Market: market, Type: entity.AssetTypeCryptocurrency})
		require.NoError(t, err)
		return a
	}

	incumbent := mint(entity.MarketCrypto)
	incRef := bindRef(t, s, incumbent.ID, entity.OnchainSource("eth"), "0xinc"+uuid.NewString()[:8])
	createTestPrice(t, s, incumbent.ID, usd.ID, "coingecko")
	claim := mint("onchain:eth/0xclaim")
	bindRef(t, s, claim.ID, entity.OnchainSource("eth"), "0xclaim"+uuid.NewString()[:8])

	got, err := s.FindTickerIncumbent(ctx, claim.ID)
	require.NoError(t, err)
	require.Equal(t, incumbent.ID, got, "precondition: the live binding makes an incumbent")

	// A claim whose own binding is released claims nothing.
	gone := mint("onchain:eth/0xgone")
	releaseRef(t, bindRef(t, s, gone.ID, entity.OnchainSource("eth"), "0xgone"+uuid.NewString()[:8]).ID)
	_, err = s.FindTickerIncumbent(ctx, gone.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	releaseRef(t, incRef.ID)
	_, err = s.FindTickerIncumbent(ctx, claim.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestMergeAssets_ReleasedRefs: a released coin id is no provider claim, so it
// does not refuse a merge; it moves to the target uncounted, so the admin's
// removal outlives the source.
func TestMergeAssets_ReleasedRefs(t *testing.T) {
	s := NewMarketDataStore(testDB.Pool)
	ctx := context.Background()
	src := createTestAsset(t, s, "Merge Released Src")
	tgt := createTestAsset(t, s, "Merge Released Tgt")

	released := bindRef(t, s, src.ID, entity.SourceCoinGecko, "mrel-"+uuid.NewString()[:8])
	require.NoError(t, s.DeleteAssetExternalRef(ctx, src.ID, released.ID, "admin-1"))
	bindRef(t, s, tgt.ID, entity.SourceCoinGecko, "mlive-"+uuid.NewString()[:8])

	res, err := s.MergeAssets(ctx, mergeOpts(src, tgt, false))
	require.NoError(t, err, "a released id does not name the source as another instrument")
	assert.Zero(t, res.ExternalRefsMoved, "a released row is not a ref the merge reports")

	var owner string
	require.NoError(t, testDB.Pool.QueryRow(ctx,
		`SELECT asset_id::text FROM asset_external_refs WHERE id = $1`, released.ID).Scan(&owner))
	assert.Equal(t, tgt.ID, owner)
}

// TestSeedDoesNotRebindAReleasedCoinID: delete-then-seed leaves the id off;
// an admin binding it again is not undone either.
func TestSeedDoesNotRebindAReleasedCoinID(t *testing.T) {
	s := NewMarketDataStore(testDB.Pool)
	ctx := context.Background()
	symbol := "SRB" + uuid.NewString()[:4]
	coinID := "seed-rel-" + uuid.NewString()[:8]
	row, err := s.CreateAsset(ctx, &entity.Asset{Symbol: symbol, Name: symbol, Market: entity.MarketCrypto, Type: entity.AssetTypeCryptocurrency})
	require.NoError(t, err)
	h := marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).
		WithCuratedCoinIDs(map[string]string{symbol: coinID})

	report, err := h.SeedCuratedCoinIDs(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, report.Bound)
	refs, err := s.ListAssetExternalRefs(ctx, []string{row.ID})
	require.NoError(t, err)
	require.Len(t, refs, 1)

	require.NoError(t, s.DeleteAssetExternalRef(ctx, row.ID, refs[0].ID, "admin-1"))

	report, err = h.SeedCuratedCoinIDs(ctx)
	require.NoError(t, err)
	assert.Zero(t, report.Bound, "the seed does not write back an id an admin removed")
	assert.Equal(t, 1, report.Held)
	refs, err = s.ListAssetExternalRefs(ctx, []string{row.ID})
	require.NoError(t, err)
	assert.Empty(t, refs)

	bindRef(t, s, row.ID, entity.SourceCoinGecko, coinID)
	report, err = h.SeedCuratedCoinIDs(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, report.Held)
}
