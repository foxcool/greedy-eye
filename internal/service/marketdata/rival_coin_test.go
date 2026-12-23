package marketdata

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// Which row a listed contract lands on: the ticker's shared one only when that
// row is the contract's own coin (ADR-014, decision 7).
func TestFindOrCreateAsset_ContractJoinsOnlyItsOwnCoin(t *testing.T) {
	const shared, own = entity.MarketCrypto, "onchain:base/0xnew"
	coinID := func(id string) *entity.AssetExternalRef {
		return &entity.AssetExternalRef{AssetID: "row", Source: entity.SourceCoinGecko, Ref: id}
	}
	catalogue := map[string]listing{
		"eth/0xtether": {"tether", "USDT"}, "base/0xtether": {"tether", "USDT"},
		"eth/0xbridge": {"bridge", "USDT"}, "base/0xbridge": {"bridge", "USDT"},
	}
	curated := map[string]string{"USDT": "tether"}
	tests := []struct {
		name    string
		coin    string // what 0xnew on base is listed as
		curated map[string]string
		noRow   bool
		other   bool // the row exists under another type
		refs    []*entity.AssetExternalRef
		market  string
	}{
		{name: "bound to the same coin", coin: "tether", refs: []*entity.AssetExternalRef{coinID("tether")}, market: shared},
		{name: "bound to another coin", coin: "bridge", refs: []*entity.AssetExternalRef{coinID("tether")}, market: own},
		{name: "bound to another coin, under another type", coin: "bridge", other: true, refs: []*entity.AssetExternalRef{coinID("tether")}, market: own},
		{name: "bound to the same coin beside a stranger on this chain", coin: "tether",
			refs: []*entity.AssetExternalRef{coinID("tether"), onchainRef("row", "base", "0xbridge")}, market: shared},
		{name: "bound to another coin that already holds this coin's contract", coin: "bridge",
			refs: []*entity.AssetExternalRef{coinID("tether"), onchainRef("row", "eth", "0xbridge")}, market: own},
		{name: "the binding outranks the curated list", coin: "bridge", curated: curated, refs: []*entity.AssetExternalRef{coinID("bridge")}, market: shared},
		{name: "unbound, the curated list names the same coin", coin: "tether", curated: curated,
			refs: []*entity.AssetExternalRef{onchainRef("row", "eth", "0xbridge")}, market: shared},
		{name: "unbound, the curated list names another", coin: "bridge", curated: curated, market: own},
		{name: "no row, the curated list names the same coin", coin: "tether", curated: curated, noRow: true, market: shared},
		{name: "no row, the curated list names another", coin: "bridge", curated: curated, noRow: true, market: own},
		{name: "no row and nothing names the ticker", coin: "bridge", noRow: true, market: shared},
		{name: "unnamed row, the same coin on another chain", coin: "tether", refs: []*entity.AssetExternalRef{onchainRef("row", "eth", "0xtether")}, market: shared},
		{name: "unnamed row, another coin on another chain", coin: "bridge", refs: []*entity.AssetExternalRef{onchainRef("row", "eth", "0xtether")}, market: own},
		{name: "unnamed row, both coins on other chains", coin: "tether",
			refs: []*entity.AssetExternalRef{onchainRef("row", "eth", "0xbridge"), onchainRef("row", "eth", "0xtether")}, market: shared},
		{name: "unnamed row, the same coin elsewhere and another here", coin: "tether",
			refs: []*entity.AssetExternalRef{onchainRef("row", "eth", "0xtether"), onchainRef("row", "base", "0xbridge")}, market: own},
		{name: "unnamed row, an unlisted contract does not hide the stranger beside it", coin: "tether",
			refs: []*entity.AssetExternalRef{onchainRef("row", "base", "0xpool"), onchainRef("row", "base", "0xbridge")}, market: own},
		{name: "unnamed row, an unlisted contract", coin: "tether", refs: []*entity.AssetExternalRef{onchainRef("row", "eth", "0xpool")}, market: shared},
		{name: "the row holds this contract in another spelling", coin: "bridge",
			refs: []*entity.AssetExternalRef{coinID("tether"), onchainRef("row", "base", "0xNEW")}, market: shared},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listed := map[string]listing{"base/0xnew": {tt.coin, "USDT"}}
			for k, v := range catalogue {
				listed[k] = v
			}
			row := globalRow("row", "USDT", entity.AssetTypeCryptocurrency)
			s := &mockStore{}
			s.On("FindAssetIDByExternalRef", mock.Anything, "onchain:base", "0xnew").Return("", store.ErrNotFound)
			switch {
			case tt.noRow:
				s.On("FindAssetByIdentity", mock.Anything, "USDT", shared, mock.Anything).Return(nil, store.ErrNotFound)
			case tt.other:
				s.On("FindAssetByIdentity", mock.Anything, "USDT", shared, mock.Anything).Return(nil, store.ErrNotFound)
				s.On("FindAssetsInNamespace", mock.Anything, "USDT", []string{entity.MarketCrypto, entity.MarketForex}).Return([]*entity.Asset{row}, nil)
				s.On("FindAssetsInNamespace", mock.Anything, "USDT", []string{own}).Return([]*entity.Asset{}, nil).Maybe()
			default:
				s.On("FindAssetByIdentity", mock.Anything, "USDT", shared, mock.Anything).Return(row, nil)
			}
			s.On("FindAssetByIdentity", mock.Anything, "USDT", own, mock.Anything).Return(nil, store.ErrNotFound).Maybe()
			s.On("ListAssetExternalRefs", mock.Anything, []string{"row"}).Return(tt.refs, nil).Maybe()

			created := ""
			s.On("CreateAsset", mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) { created = args.Get(1).(*entity.Asset).Market }).
				Return(&entity.Asset{ID: "made", Symbol: "USDT"}, nil).Maybe()
			bound := ""
			s.On("CreateAssetExternalRef", mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) { bound = args.Get(1).(*entity.AssetExternalRef).AssetID }).
				Return(&entity.AssetExternalRef{}, nil)
			expectVerdict(s)

			source, ref := "onchain:base", "0xnew"
			_, err := newHandler(s).WithCuratedCoinIDs(tt.curated).WithProvider("coingecko", &fakeContractResolver{listed: listed}).
				FindOrCreateAsset(syncContext(), connect.NewRequest(&apiv1.FindOrCreateAssetRequest{Symbol: "USDT", ExternalRefSource: &source, ExternalRef: &ref}))
			require.NoError(t, err)
			if tt.market == own || tt.noRow {
				assert.Equal(t, tt.market, created)
				assert.Equal(t, "made", bound)
			} else {
				assert.Empty(t, created)
				assert.Equal(t, "row", bound)
			}
		})
	}
}

// A provider outage costs known tokens nothing and makes no row for a new one:
// its position waits for the next sync.
func TestFindOrCreateAsset_ProviderDown(t *testing.T) {
	source, ref := "onchain:base", "0xnew"
	req := connect.NewRequest(&apiv1.FindOrCreateAssetRequest{Symbol: "USDT", ExternalRefSource: &source, ExternalRef: &ref})
	resolver := &fakeContractResolver{err: errors.New("provider down")}

	t.Run("a known contract", func(t *testing.T) {
		s := &mockStore{}
		s.On("FindAssetIDByExternalRef", mock.Anything, source, ref).Return("row", nil)
		s.On("GetAsset", mock.Anything, "row").Return(globalRow("row", "USDT", entity.AssetTypeCryptocurrency), nil)
		s.On("ListAssetExternalRefs", mock.Anything, mock.Anything).Return(nil, nil).Maybe()
		expectVerdict(s)
		resp, err := newHandler(s).WithProvider("coingecko", resolver).FindOrCreateAsset(syncContext(), req)
		require.NoError(t, err)
		assert.Equal(t, "row", resp.Msg.Asset.Id)
		assert.Zero(t, resolver.calls)
	})
	t.Run("a new contract", func(t *testing.T) {
		s := &mockStore{}
		s.On("FindAssetIDByExternalRef", mock.Anything, source, ref).Return("", store.ErrNotFound)
		_, err := newHandler(s).WithProvider("coingecko", resolver).FindOrCreateAsset(syncContext(), req)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
		s.AssertNotCalled(t, "CreateAsset", mock.Anything, mock.Anything)
	})
}
