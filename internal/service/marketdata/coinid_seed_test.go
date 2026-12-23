package marketdata

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

func globalRow(id, symbol string, typ entity.AssetType) *entity.Asset {
	return &entity.Asset{ID: id, Symbol: symbol, Market: entity.MarketCrypto, Type: typ}
}

// TestSeedCuratedCoinIDs: a curated id goes onto the one global row of its
// symbol and nowhere else; an existing binding is never replaced, and two
// global rows leave the choice to an admin (ADR-014).
func TestSeedCuratedCoinIDs(t *testing.T) {
	s := &mockStore{}
	s.On("ListAssetExternalRefs", mock.Anything, mock.Anything).Return(nil, nil)
	crypto := []string{entity.MarketCrypto}

	// BTC: one global row, unbound -> bound with origin seed.
	s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "bitcoin").Return("", store.ErrNotFound)
	s.On("FindAssetsInNamespace", mock.Anything, "BTC", crypto).
		Return([]*entity.Asset{globalRow("id-btc", "BTC", entity.AssetTypeCryptocurrency)}, nil)
	s.On("AssetHasOrHadRef", mock.Anything, "id-btc", "coingecko").Return(false, nil)
	s.On("CreateAssetExternalRef", mock.Anything, mock.MatchedBy(func(r *entity.AssetExternalRef) bool {
		return r.AssetID == "id-btc" && r.Source == "coingecko" && r.Ref == "bitcoin" && r.Origin == entity.RefOriginSeed
	})).Return(&entity.AssetExternalRef{}, nil).Once()

	// ETH: the id is already bound (by an admin, say) -> left alone.
	s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "ethereum").Return("id-somewhere", nil)

	// USDT: two global rows under two types -> nothing written.
	s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "tether").Return("", store.ErrNotFound)
	s.On("FindAssetsInNamespace", mock.Anything, "USDT", crypto).Return([]*entity.Asset{
		globalRow("id-usdt-1", "USDT", entity.AssetTypeCryptocurrency),
		globalRow("id-usdt-2", "USDT", entity.AssetTypeForex),
	}, nil)

	// DOT: the row already carries another coin id -> left alone.
	s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "polkadot").Return("", store.ErrNotFound)
	s.On("FindAssetsInNamespace", mock.Anything, "DOT", crypto).
		Return([]*entity.Asset{globalRow("id-dot", "DOT", entity.AssetTypeCryptocurrency)}, nil)
	s.On("AssetHasOrHadRef", mock.Anything, "id-dot", "coingecko").Return(true, nil)

	// SOL: no global row yet.
	s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "solana").Return("", store.ErrNotFound)
	s.On("FindAssetsInNamespace", mock.Anything, "SOL", crypto).Return([]*entity.Asset{}, nil)

	// AAVE and STKAAVE share one id in the map (a receipt priced as its
	// underlying): neither gets it, and the store is not even asked.
	h := newHandler(s).WithCuratedCoinIDs(map[string]string{
		"BTC": "bitcoin", "ETH": "ethereum", "USDT": "tether", "DOT": "polkadot", "SOL": "solana",
		"AAVE": "aave", "STKAAVE": "aave",
	})
	report, err := h.SeedCuratedCoinIDs(context.Background())
	require.NoError(t, err)

	assert.Equal(t, 1, report.Bound)
	assert.Equal(t, 2, report.Held, "ETH bound elsewhere, DOT carrying an id")
	assert.Equal(t, 1, report.NoRow)
	assert.Equal(t, []string{"AAVE", "STKAAVE", "USDT"}, report.Ambiguous)
	s.AssertNumberOfCalls(t, "CreateAssetExternalRef", 1)
}

// TestSeedCuratedCoinIDs_RefusalKinds: only a unique refusal means the id is
// held by someone else. A foreign-key refusal is the row deleted under the
// pass and is counted apart; any other refusal fails the pass.
func TestSeedCuratedCoinIDs_RefusalKinds(t *testing.T) {
	crypto := []string{entity.MarketCrypto}
	seed := func(t *testing.T, refusal error) (CoinIDSeedReport, error) {
		t.Helper()
		s := &mockStore{}
		s.On("ListAssetExternalRefs", mock.Anything, mock.Anything).Return(nil, nil)
		s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "bitcoin").Return("", store.ErrNotFound)
		s.On("FindAssetsInNamespace", mock.Anything, "BTC", crypto).
			Return([]*entity.Asset{globalRow("id-btc", "BTC", entity.AssetTypeCryptocurrency)}, nil)
		s.On("AssetHasOrHadRef", mock.Anything, "id-btc", "coingecko").Return(false, nil)
		s.On("CreateAssetExternalRef", mock.Anything, mock.Anything).Return(nil, refusal)
		return newHandler(s).WithCuratedCoinIDs(map[string]string{"BTC": "bitcoin"}).SeedCuratedCoinIDs(context.Background())
	}

	t.Run("unique is held", func(t *testing.T) {
		report, err := seed(t, uniqueRefusal("asset_external_ref_source_ref"))
		require.NoError(t, err)
		assert.Equal(t, 1, report.Held)
		assert.Zero(t, report.RowGone)
	})
	t.Run("foreign key is the row gone, not held", func(t *testing.T) {
		report, err := seed(t, fkRefusal("asset_external_refs_assets"))
		require.NoError(t, err)
		assert.Zero(t, report.Held)
		assert.Equal(t, 1, report.RowGone)
	})
	t.Run("another refusal fails the pass", func(t *testing.T) {
		_, err := seed(t, &store.ConstraintError{Kind: store.ConstraintCheck, Message: "check"})
		require.ErrorIs(t, err, store.ErrConstraint)
	})
}

// TestSeedCuratedCoinIDs_LeavesAQuarantinedRow: an id on a row judged a fake
// would confirm it as the coin.
func TestSeedCuratedCoinIDs_LeavesAQuarantinedRow(t *testing.T) {
	s := &mockStore{}
	row := globalRow("id-btc", "BTC", entity.AssetTypeCryptocurrency)
	row.IdentityVerdict = "impersonation"
	s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "bitcoin").Return("", store.ErrNotFound)
	s.On("FindAssetsInNamespace", mock.Anything, "BTC", []string{entity.MarketCrypto}).Return([]*entity.Asset{row}, nil)
	s.On("AssetHasOrHadRef", mock.Anything, "id-btc", "coingecko").Return(false, nil).Maybe()
	s.On("CreateAssetExternalRef", mock.Anything, mock.Anything).Return(&entity.AssetExternalRef{}, nil).Maybe()

	report, err := newHandler(s).WithCuratedCoinIDs(map[string]string{"BTC": "bitcoin"}).SeedCuratedCoinIDs(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"BTC"}, report.Quarantined)
	s.AssertNotCalled(t, "CreateAssetExternalRef", mock.Anything, mock.Anything)
}
