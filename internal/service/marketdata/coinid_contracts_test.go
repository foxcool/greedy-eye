package marketdata

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
	"github.com/foxcool/greedy-eye/internal/store"
)

func onchainRef(assetID, chain, address string) *entity.AssetExternalRef {
	return &entity.AssetExternalRef{AssetID: assetID, Source: entity.OnchainSource(chain), Ref: address}
}

func TestContractCheck(t *testing.T) {
	catalogue := map[string]listing{
		"eth/0xaave":  {coinID: "aave", symbol: "AAVE"},
		"base/0xaave": {coinID: "aave", symbol: "AAVE"},
		"bsc/0xsmall": {coinID: "small-aave", symbol: "AAVE"},
	}
	tests := []struct {
		name   string
		tags   []string
		refs   []*entity.AssetExternalRef
		reason ReferenceConflictReason
		claims []string
	}{
		{name: "no contracts: a native coin or a venue's position"},
		{name: "a venue's own id is not a contract", refs: []*entity.AssetExternalRef{{AssetID: "a1", Source: "binance", Ref: "AAVEUSDT"}}},
		{name: "deployments of the coin on two chains",
			refs: []*entity.AssetExternalRef{onchainRef("a1", "eth", "0xAAVE"), onchainRef("a1", "base", "0xaave")}},
		{name: "another coin's contract beside the coin's own",
			refs:   []*entity.AssetExternalRef{onchainRef("a1", "eth", "0xaave"), onchainRef("a1", "bsc", "0xsmall")},
			reason: ReferenceContractOther, claims: []string{"eth/0xaave=aave", "bsc/0xsmall=small-aave"}},
		{name: "a contract nobody lists beside the coin's own",
			refs:   []*entity.AssetExternalRef{onchainRef("a1", "eth", "0xaave"), onchainRef("a1", "bsc", "0xnew")},
			reason: ReferenceContractUnlisted, claims: []string{"eth/0xaave=aave", "bsc/0xnew=unlisted"}},
		{name: "a known stranger outweighs an unknown contract",
			refs:   []*entity.AssetExternalRef{onchainRef("a1", "bsc", "0xsmall"), onchainRef("a1", "bsc", "0xnew")},
			reason: ReferenceContractOther, claims: []string{"bsc/0xsmall=small-aave", "bsc/0xnew=unlisted"}},
		{name: "created from a contract whose ref is gone", tags: []string{"contract:0xaave"},
			reason: ReferenceContractUnlisted, claims: []string{"contract:0xaave"}},
		{name: "the ref answers for the tag", tags: []string{"contract:0xold"},
			refs: []*entity.AssetExternalRef{onchainRef("a1", "eth", "0xaave")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &mockStore{}
			s.On("ListAssetExternalRefs", mock.Anything, []string{"a1"}).Return(tt.refs, nil)
			h := newHandler(s).WithProvider("coingecko", &fakeContractResolver{listed: catalogue})

			reason, claims, err := h.newContractCheck("coingecko").row(context.Background(), &entity.Asset{ID: "a1", Tags: tt.tags}, "aave")
			require.NoError(t, err)
			assert.Equal(t, tt.reason, reason)
			assert.Equal(t, tt.claims, claims)
		})
	}
}

// A catalogue that is down is asked once per pass: the adapter downloads it
// whole and does not cache a failure.
func TestContractCheck_ProviderDownIsAskedOnce(t *testing.T) {
	s := &mockStore{}
	s.On("ListAssetExternalRefs", mock.Anything, mock.Anything).Return([]*entity.AssetExternalRef{
		onchainRef("a1", "eth", "0xaave"), onchainRef("a1", "base", "0xaave"),
	}, nil)
	resolver := &fakeContractResolver{err: errors.New("provider down")}
	check := newHandler(s).WithProvider("coingecko", resolver).newContractCheck("coingecko")

	for range 2 {
		reason, claims, err := check.row(context.Background(), &entity.Asset{ID: "a1"}, "aave")
		require.NoError(t, err)
		assert.Equal(t, ReferenceContractUnchecked, reason)
		assert.Equal(t, []string{"eth/0xaave=unchecked", "base/0xaave=unchecked"}, claims)
	}
	assert.Equal(t, 1, resolver.calls)
}

// Ids of another provider cannot be compared with this one's.
func TestContractCheck_TakesNoOtherProvidersIDs(t *testing.T) {
	s := &mockStore{}
	s.On("ListAssetExternalRefs", mock.Anything, mock.Anything).Return([]*entity.AssetExternalRef{onchainRef("a1", "eth", "0xaave")}, nil)
	other := &fakeContractResolver{listed: map[string]listing{"eth/0xaave": {coinID: "7278", symbol: "AAVE"}}}

	reason, _, err := newHandler(s).WithProvider("cmc", other).newContractCheck("coingecko").
		row(context.Background(), &entity.Asset{ID: "a1"}, "aave")
	require.NoError(t, err)
	assert.Equal(t, ReferenceContractUnchecked, reason)
	assert.Zero(t, other.calls)
}

func TestContractCheck_UnreadableRefsFail(t *testing.T) {
	s := &mockStore{}
	s.On("ListAssetExternalRefs", mock.Anything, mock.Anything).Return(nil, assert.AnError)
	_, _, err := newHandler(s).newContractCheck("coingecko").row(context.Background(), &entity.Asset{ID: "a1"}, "aave")
	require.ErrorIs(t, err, assert.AnError)
}

// The curated seed binds by ticker as well, so it obeys the same rule. An id it
// finds bound is kept, and only a contradiction is named.
func TestSeedCuratedCoinIDs_ChecksContracts(t *testing.T) {
	catalogue := map[string]listing{
		"eth/0xgood":  {coinID: "aave", symbol: "AAVE"},
		"bsc/0xsmall": {coinID: "small-aave", symbol: "AAVE"},
	}
	tests := []struct {
		name  string
		held  bool
		refs  []*entity.AssetExternalRef
		bound int
		want  map[string]ReferenceConflictReason
	}{
		{name: "the coin's own contract", refs: []*entity.AssetExternalRef{onchainRef("a1", "eth", "0xgood")},
			bound: 1, want: map[string]ReferenceConflictReason{}},
		{name: "another coin's", refs: []*entity.AssetExternalRef{onchainRef("a1", "bsc", "0xsmall")},
			want: map[string]ReferenceConflictReason{"AAVE": ReferenceContractOther}},
		{name: "nobody's", refs: []*entity.AssetExternalRef{onchainRef("a1", "bsc", "0xnew")},
			want: map[string]ReferenceConflictReason{"AAVE": ReferenceContractUnlisted}},
		{name: "bound, another coin's", held: true, refs: []*entity.AssetExternalRef{onchainRef("a1", "bsc", "0xsmall")},
			want: map[string]ReferenceConflictReason{"AAVE": ReferenceBoundContractOther}},
		{name: "bound, nobody's", held: true, refs: []*entity.AssetExternalRef{onchainRef("a1", "bsc", "0xnew")},
			want: map[string]ReferenceConflictReason{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &mockStore{}
			if tt.held {
				s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "aave").Return("a1", nil)
			} else {
				s.On("FindAssetIDByExternalRef", mock.Anything, "coingecko", "aave").Return("", store.ErrNotFound)
			}
			s.On("FindAssetsInNamespace", mock.Anything, "AAVE", mock.Anything).
				Return([]*entity.Asset{globalRow("a1", "AAVE", entity.AssetTypeCryptocurrency)}, nil).Maybe()
			s.On("AssetHasOrHadRef", mock.Anything, "a1", "coingecko").Return(false, nil).Maybe()
			s.On("ListAssetExternalRefs", mock.Anything, []string{"a1"}).Return(tt.refs, nil)
			s.On("CreateAssetExternalRef", mock.Anything, mock.Anything).Return(&entity.AssetExternalRef{}, nil).Maybe()

			report, err := newHandler(s).WithProvider("coingecko", &fakeContractResolver{listed: catalogue}).
				WithCuratedCoinIDs(map[string]string{"AAVE": "aave"}).SeedCuratedCoinIDs(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tt.want, report.Contracts)
			assert.Equal(t, tt.bound, report.Bound)
			s.AssertNumberOfCalls(t, "CreateAssetExternalRef", tt.bound)
		})
	}
}

// Without its refs a row bound to one coin looks unbound and would take the
// price of the coin its symbol names, so nothing is asked and nothing recorded.
func TestFetchExternalPrices_UnreadableRefsPriceNothing(t *testing.T) {
	s := &mockStore{}
	expectBaseAsset(s)
	s.On("ListAssetExternalRefs", mock.Anything, mock.Anything).Return(nil, assert.AnError)
	s.On("ContestedAssets", mock.Anything, mock.Anything, scamfilter.QuarantineVerdicts()).Return(map[string]bool{}, nil)
	s.On("ListAssets", mock.Anything, mock.Anything).Return([]*entity.Asset{marketAsset("a1", "AAVE", entity.MarketCrypto)}, "", nil)
	p := &bindingProvider{binding: entity.PriceBinding{Markets: []string{entity.MarketCrypto}}}

	resp, err := newHandler(s).WithProvider("venue", p).FetchExternalPrices(syncContext(),
		connect.NewRequest(&apiv1.FetchExternalPricesRequest{AssetIds: []string{"a1"}}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Errors, 1)
	assert.Contains(t, resp.Msg.Errors[0], "load asset external refs")
	assert.Empty(t, p.discovered)
	assert.Empty(t, p.priced)
	s.AssertNotCalled(t, "RecordPriceAttempts", mock.Anything, mock.Anything)
	s.AssertNotCalled(t, "DeferUnaskedPricing", mock.Anything, mock.Anything)
}
