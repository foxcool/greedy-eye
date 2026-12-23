package marketdata

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/foxcool/greedy-eye/internal/store"
)

type stubRanker struct {
	ranking entity.MarketRanking
	err     error
	calls   int
}

func (r *stubRanker) TopByMarketCap(context.Context, int) (entity.MarketRanking, error) {
	r.calls++
	return r.ranking, r.err
}
func (r *stubRanker) RankedCoinID(*entity.Asset) (string, bool) { return "", false }

type stubRankings []entity.MarketRanker

func (s stubRankings) MarketRankersFor(context.Context, string) ([]entity.MarketRanker, error) {
	return s, nil
}

// The store mock has no expectations, so any catalogue read or write panics.
func TestReferenceRanking_KeysAndRefusals(t *testing.T) {
	ctx := middleware.WithSyncAuthority(context.Background())
	run := func(rankers ...entity.MarketRanker) error {
		_, err := newHandler(&mockStore{}).WithReferenceRanking(stubRankings(rankers)).SyncReferenceCatalogue(ctx)
		return err
	}

	t.Run("a refused key hands over to the next", func(t *testing.T) {
		second := &stubRanker{err: errors.New("outage")}
		require.Error(t, run(&stubRanker{err: spend.ErrQuotaExhausted}, second))
		assert.Equal(t, 1, second.calls)
	})
	t.Run("an outage does not", func(t *testing.T) {
		second := &stubRanker{}
		require.ErrorContains(t, run(&stubRanker{err: errors.New("outage")}, second), "outage")
		assert.Zero(t, second.calls)
	})
	t.Run("an empty ranking is a failed read", func(t *testing.T) {
		require.ErrorContains(t, run(&stubRanker{ranking: entity.MarketRanking{Source: "coingecko"}}), "empty")
	})
	t.Run("a source without coin ids is refused", func(t *testing.T) {
		require.ErrorContains(t, run(&stubRanker{ranking: entity.MarketRanking{
			Source: "moex", Coins: []entity.RankedCoin{{CoinID: "x", Symbol: "X"}},
		}}), "no coin ids")
	})
	t.Run("no key can rank", func(t *testing.T) {
		require.ErrorContains(t, run(), "no market data provider")
	})
}

// A row or an id taken between the read and the write stands; the coin is
// counted and the run goes on.
func TestSyncReferenceCatalogue_Raced(t *testing.T) {
	refused := uniqueRefusal("asset_external_ref_source_ref")
	tests := []struct {
		name         string
		rows         []*entity.Asset
		create, bind error
	}{
		{"row created by someone else", nil, refused, nil},
		{"id taken after the row was created", nil, nil, refused},
		{"id taken before the adoption", []*entity.Asset{globalRow("a1", "BTC", entity.AssetTypeCryptocurrency)}, nil, refused},
		{"row deleted before the adoption", []*entity.Asset{globalRow("a1", "BTC", entity.AssetTypeCryptocurrency)}, nil, fkRefusal("asset_external_refs_assets")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &mockStore{}
			s.On("FindAssetsInNamespace", mock.Anything, "BTC", mock.Anything).Return(tt.rows, nil)
			s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "bitcoin").Return("", store.ErrNotFound)
			s.On("ListAssetExternalRefsIn", mock.Anything, mock.Anything, mock.Anything).Return([]*entity.AssetExternalRef{}, nil).Maybe()
			s.On("ListAssetExternalRefs", mock.Anything, mock.Anything).Return(nil, nil).Maybe()
			s.On("AssetHasOrHadRef", mock.Anything, "a1", "coingecko").Return(false, nil).Maybe()
			s.On("DeleteAsset", mock.Anything, "a1").Return(nil).Maybe()
			s.On("CreateAsset", mock.Anything, mock.Anything).Return(&entity.Asset{ID: "a1"}, tt.create).Maybe()
			s.On("CreateAssetExternalRef", mock.Anything, mock.Anything).Return(&entity.AssetExternalRef{}, tt.bind).Maybe()

			ranker := &stubRanker{ranking: entity.MarketRanking{Source: "coingecko", Coins: []entity.RankedCoin{{CoinID: "bitcoin", Symbol: "BTC"}}}}
			report, err := newHandler(s).WithReferenceRanking(stubRankings{ranker}).
				SyncReferenceCatalogue(middleware.WithSyncAuthority(context.Background()))
			require.NoError(t, err)
			assert.Equal(t, ReferenceReport{Coins: 1, Raced: 1}, report)
		})
	}
}

// The row a run created and could not bind goes away, unless someone bound or
// used it in the meantime.
func TestSyncReferenceCatalogue_RacedRowIsRemoved(t *testing.T) {
	contract := []*entity.AssetExternalRef{{AssetID: "a1", Source: "onchain:eth", Ref: "0x1"}}
	tests := []struct {
		name    string
		refs    []*entity.AssetExternalRef
		delete  error
		deletes int
	}{
		{"unused", nil, nil, 1},
		{"held by someone", nil, fkRefusal("holdings_assets_holdings"), 1},
		{"bound by someone", contract, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &mockStore{}
			s.On("FindAssetsInNamespace", mock.Anything, "BTC", mock.Anything).Return([]*entity.Asset{}, nil)
			s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "bitcoin").Return("", store.ErrNotFound)
			s.On("CreateAsset", mock.Anything, mock.Anything).Return(&entity.Asset{ID: "a1"}, nil)
			s.On("CreateAssetExternalRef", mock.Anything, mock.Anything).Return(nil, uniqueRefusal("asset_external_ref_source_ref"))
			s.On("ListAssetExternalRefs", mock.Anything, []string{"a1"}).Return(tt.refs, nil)
			s.On("DeleteAsset", mock.Anything, "a1").Return(tt.delete).Maybe()

			ranker := &stubRanker{ranking: entity.MarketRanking{Source: "coingecko", Coins: []entity.RankedCoin{{CoinID: "bitcoin", Symbol: "BTC"}}}}
			report, err := newHandler(s).WithReferenceRanking(stubRankings{ranker}).
				SyncReferenceCatalogue(middleware.WithSyncAuthority(context.Background()))
			require.NoError(t, err)
			assert.Equal(t, 1, report.Raced)
			s.AssertNumberOfCalls(t, "DeleteAsset", tt.deletes)
		})
	}
}
