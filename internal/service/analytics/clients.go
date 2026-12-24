package analytics

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
)

// MarketDataClient is the subset of MarketDataServiceClient that Analytics needs.
// Satisfied by *marketdata.Handler (monolith) and apiv1connect.MarketDataServiceClient
// (microservice), same as portfolio.MarketDataClient.
//
// Only set reads: prices and labels come through GetPrices and ListAssets, one
// call per set (see Handler.priceAssets), so the per-pair RPCs are not part of
// this port and a per-holding loop over them cannot come back unnoticed.
type MarketDataClient interface {
	GetAsset(context.Context, *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error)
	ListAssets(context.Context, *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error)
	GetPrices(context.Context, *connect.Request[apiv1.GetPricesRequest]) (*connect.Response[apiv1.GetPricesResponse], error)
	GetPricingStatus(context.Context, *connect.Request[apiv1.GetPricingStatusRequest]) (*connect.Response[apiv1.GetPricingStatusResponse], error)
}

// PortfolioClient is the subset of PortfolioServiceClient that Analytics needs.
// Satisfied by *portfolio.Handler (monolith) and apiv1connect.PortfolioServiceClient
// (microservice). Ownership is enforced by the portfolio service, not here.
type PortfolioClient interface {
	GetPortfolio(context.Context, *connect.Request[apiv1.GetPortfolioRequest]) (*connect.Response[apiv1.Portfolio], error)
	GetAccount(context.Context, *connect.Request[apiv1.GetAccountRequest]) (*connect.Response[apiv1.Account], error)
	ListHoldings(context.Context, *connect.Request[apiv1.ListHoldingsRequest]) (*connect.Response[apiv1.ListHoldingsResponse], error)
	ListPortfolios(context.Context, *connect.Request[apiv1.ListPortfoliosRequest]) (*connect.Response[apiv1.ListPortfoliosResponse], error)
	ListAccounts(context.Context, *connect.Request[apiv1.ListAccountsRequest]) (*connect.Response[apiv1.ListAccountsResponse], error)
	ListUnpricedHoldings(context.Context, *connect.Request[apiv1.ListUnpricedHoldingsRequest]) (*connect.Response[apiv1.ListUnpricedHoldingsResponse], error)
	GetLiquidity(context.Context, *connect.Request[apiv1.GetLiquidityRequest]) (*connect.Response[apiv1.GetLiquidityResponse], error)
	GetIncomeReport(context.Context, *connect.Request[apiv1.GetIncomeReportRequest]) (*connect.Response[apiv1.GetIncomeReportResponse], error)
	GetBurn(context.Context, *connect.Request[apiv1.GetBurnRequest]) (*connect.Response[apiv1.GetBurnResponse], error)
}

// holdingFromProto maps a holding read back from the portfolio service,
// keeping the server-stamped provenance that entity.Holding.Swept reads.
func holdingFromProto(h *apiv1.Holding) (*entity.Holding, error) {
	amount, err := decimal.NewFromString(h.Amount)
	if err != nil {
		return nil, fmt.Errorf("holding %s: invalid amount %q: %w", h.Id, h.Amount, err)
	}
	result := &entity.Holding{
		ID:          h.Id,
		Amount:      amount,
		Decimals:    h.Decimals,
		AssetID:     h.AssetId,
		AccountID:   h.AccountId,
		PortfolioID: h.GetPortfolioId(),
		Chain:       h.Chain,
		Liquidity:   entity.Liquidity(h.Liquidity),
		UpdatedAt:   h.UpdatedAt.AsTime(),
	}
	// The wire does not carry the exclusion author; nothing here reads it.
	result.SetExcluded(h.Excluded, entity.ExclusionUnrecorded)
	if err := result.StampSource(provenanceFromProto(h.Source)); err != nil {
		return nil, fmt.Errorf("holding %s: %w", h.Id, err)
	}
	if h.SyncedAt != nil {
		t := h.SyncedAt.AsTime()
		result.SyncedAt = &t
	}
	return result, nil
}

func provenanceFromProto(s apiv1.ProvenanceSource) entity.ProvenanceSource {
	switch s {
	case apiv1.ProvenanceSource_PROVENANCE_SOURCE_SYNC:
		return entity.SourceSync
	case apiv1.ProvenanceSource_PROVENANCE_SOURCE_MANUAL:
		return entity.SourceManual
	case apiv1.ProvenanceSource_PROVENANCE_SOURCE_LLM_IMPORT:
		return entity.SourceLLMImport
	default:
		return ""
	}
}
