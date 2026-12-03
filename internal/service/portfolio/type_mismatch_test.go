package portfolio

import (
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A sync that lands on an asset of another type than its source declared keeps
// the asset's type and counts the mismatch: correcting it is UpdateAsset.

func TestSyncAccount_BrokerRefBoundUnderAnotherTypeIsCounted(t *testing.T) {
	acct := brokerAccount()

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.MatchedBy(func(h *entity.Holding) bool {
		return h.AssetID == "asset-stock"
	})).Return(&entity.Holding{ID: testHoldingID}, nil).Once()

	// The broker now calls the paper a fund; the catalogue bound its FIGI as a stock.
	syncer := &mockBrokerSyncer{}
	syncer.On("SyncBroker", mock.Anything).Return([]entity.BrokerPosition{
		{Ref: "BBG004730RP0", Symbol: "GAZP", Name: "Gazprom", Type: entity.AssetTypeFund, Market: "moex", Currency: "rub", Amount: "310000000000", Decimals: 9, Liquidity: entity.LiquidityLiquid},
	}, entity.BrokerSkips{}, nil)

	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Type == apiv1.AssetType_ASSET_TYPE_FUND && r.Msg.GetExternalRef() == "BBG004730RP0"
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-stock", Type: apiv1.AssetType_ASSET_TYPE_STOCK},
	}), nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithBrokerSyncerSource(&mockBrokerSource{syncer: syncer})

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors, "a mismatch is not a failure")
	assert.Equal(t, int32(1), resp.Msg.HoldingsUpserted)
	assert.Equal(t, int32(1), resp.Msg.PositionsTypeMismatched)
	md.AssertNotCalled(t, "UpdateAsset", mock.Anything, mock.Anything)
	s.AssertExpectations(t)
}

func TestSyncAccount_ExchangeHittingTheTypeGuardIsCounted(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeExchange
	acct.Data = map[string]string{"provider": "binance", "api_key": "k", "api_secret": "s"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: testHoldingID}, nil).Twice()

	syncer := &mockExchangeSyncer{}
	syncer.On("SyncExchange", mock.Anything).Return([]entity.ExchangeBalance{
		{Symbol: "USDT", Amount: "100000000", Decimals: 6},
		{Symbol: "BTC", Amount: "60000000", Decimals: 8},
	}, nil)

	md := &mockMDClient{}
	// USDT is held as forex (the guard took it); BTC matches exactly.
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "USDT"
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-usdt", Type: apiv1.AssetType_ASSET_TYPE_FOREX},
	}), nil)
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "BTC"
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-btc", Type: apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY},
	}), nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithExchangeSyncerSource(&mockExchangeSource{syncer: syncer})

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(2), resp.Msg.HoldingsUpserted)
	assert.Equal(t, int32(1), resp.Msg.PositionsTypeMismatched, "only the guard's answer is a mismatch; BTC matched exactly")
}

// Cash on an exchange is the currency: declared forex, it resolves to the forex
// row exactly, so nothing is reported. A stablecoin stays a token.
func TestSyncAccount_ExchangeFiatIsDeclaredForex(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeExchange
	acct.Data = map[string]string{"provider": "binance", "api_key": "k", "api_secret": "s"}

	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(&entity.Holding{ID: testHoldingID}, nil).Twice()

	syncer := &mockExchangeSyncer{}
	syncer.On("SyncExchange", mock.Anything).Return([]entity.ExchangeBalance{
		{Symbol: "USD", Amount: "1500", Decimals: 2},
		{Symbol: "USDT", Amount: "100000000", Decimals: 6},
	}, nil)

	md := &mockMDClient{}
	// Each mock answers only the declaration it expects: a USD declared crypto,
	// or a USDT declared forex, matches nothing and fails the call.
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "USD" && r.Msg.Type == apiv1.AssetType_ASSET_TYPE_FOREX && r.Msg.Market == nil
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-usd", Type: apiv1.AssetType_ASSET_TYPE_FOREX},
	}), nil)
	md.On("FindOrCreateAsset", mock.Anything, mock.MatchedBy(func(r *connect.Request[apiv1.FindOrCreateAssetRequest]) bool {
		return r.Msg.Symbol == "USDT" && r.Msg.Type == apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY
	})).Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "asset-usdt", Type: apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY},
	}), nil)
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	h := newHandler(s).WithMarketDataClient(md).WithExchangeSyncerSource(&mockExchangeSource{syncer: syncer})

	resp, err := h.SyncAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	assert.Equal(t, int32(2), resp.Msg.HoldingsUpserted)
	assert.Equal(t, int32(0), resp.Msg.PositionsTypeMismatched)
}
