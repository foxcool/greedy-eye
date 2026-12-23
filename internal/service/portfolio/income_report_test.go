package portfolio

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	reportQuote = "asset-usd"
	reportCash  = "asset-rub"   // a currency, valued at a central bank rate
	reportToken = "asset-token" // anything else, valued at the nearest price
)

var reportPaid = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)

// historyClient answers ListPriceHistory from a list of prices the way the
// store does: filtered by pair, source and inclusive bounds, oldest first, a
// page at a time.
type historyClient struct {
	*mockMDClient
	prices []*apiv1.Price
}

func (c *historyClient) GetAsset(_ context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	a := &apiv1.Asset{Id: req.Msg.Id, Type: apiv1.AssetType_ASSET_TYPE_FOREX}
	if req.Msg.Id == reportToken {
		a.Type = apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY
	}
	return connect.NewResponse(a), nil
}

func (c *historyClient) ListPriceHistory(_ context.Context, req *connect.Request[apiv1.ListPriceHistoryRequest]) (*connect.Response[apiv1.ListPriceHistoryResponse], error) {
	var found []*apiv1.Price
	for _, p := range c.prices {
		at := p.Timestamp.AsTime()
		if p.AssetId == req.Msg.AssetId && p.BaseAssetId == req.Msg.BaseAssetId &&
			(req.Msg.SourceId == nil || p.SourceId == req.Msg.GetSourceId()) &&
			(req.Msg.From == nil || !at.Before(req.Msg.From.AsTime())) &&
			(req.Msg.To == nil || !at.After(req.Msg.To.AsTime())) {
			found = append(found, p)
		}
	}
	slices.SortStableFunc(found, func(a, b *apiv1.Price) int { return a.Timestamp.AsTime().Compare(b.Timestamp.AsTime()) })
	start := 0
	if token := req.Msg.GetPageToken(); token != "" {
		var err error
		if start, err = strconv.Atoi(token); err != nil {
			return nil, err
		}
	}
	end := min(start+int(req.Msg.GetPageSize()), len(found))
	resp := &apiv1.ListPriceHistoryResponse{Prices: found[start:end]}
	if end < len(found) {
		resp.NextPageToken = strconv.Itoa(end)
	}
	return connect.NewResponse(resp), nil
}

func storedPrice(asset, base, source, last string, decimals uint32, at time.Time) *apiv1.Price {
	return &apiv1.Price{AssetId: asset, BaseAssetId: base, SourceId: source, Last: last, Decimals: decimals, Timestamp: timestamppb.New(at)}
}

func tokenPrice(last string, at time.Time) *apiv1.Price {
	return storedPrice(reportToken, reportQuote, "any", last, 0, at)
}

// reportOn serves a report in reportQuote on one payment of 100 of the asset
// at reportPaid.
func reportOn(t *testing.T, assetID string, prices ...*apiv1.Price) *apiv1.GetIncomeReportResponse {
	t.Helper()
	s := newLedgerStore()
	s.On("GetAccount", mock.Anything, testAccountID).Return(&entity.Account{ID: testAccountID, UserID: testUserID}, nil)
	s.events["paid"] = incomeEvent("paid", reportPaid, entity.IncomeInterest, incomeLeg(assetID, entity.LedgerIn, "100", 2))

	resp, err := newHandler(s).WithMarketDataClient(&historyClient{mockMDClient: &mockMDClient{}, prices: prices}).
		GetIncomeReport(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetIncomeReportRequest{
			AccountId:    new(testAccountID),
			From:         timestamppb.New(reportPaid.AddDate(0, -1, 0)),
			To:           timestamppb.New(reportPaid.AddDate(0, 1, 0)),
			QuoteAssetId: new(reportQuote),
		}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Rows, 1)
	return resp.Msg
}

// A foreign portfolio answers exactly what GetPortfolio answers for it.
func TestGetIncomeReport_ForeignPortfolio(t *testing.T) {
	s := newLedgerStore()
	foreign := testPortfolio(testPortfolioID)
	foreign.UserID = testUserID2
	s.On("GetPortfolio", mock.Anything, testPortfolioID).Return(foreign, nil)
	h := newHandler(s).WithMarketDataClient(&mockMDClient{})

	_, want := h.GetPortfolio(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetPortfolioRequest{Id: testPortfolioID}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(want))

	_, err := h.GetIncomeReport(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetIncomeReportRequest{
		PortfolioId: new(testPortfolioID),
		From:        timestamppb.New(reportPaid), To: timestamppb.New(reportPaid.Add(time.Hour)),
	}))
	require.Error(t, err)
	assert.Equal(t, want.Error(), err.Error())
}

// A currency takes the central bank's rate even when another source priced it
// closer to the payment.
func TestGetIncomeReport_CurrencyTakesTheCentralBankRate(t *testing.T) {
	report := reportOn(t, reportCash,
		storedPrice(reportCash, reportQuote, cbrSource, "125", 4, reportPaid.Add(-12*time.Hour)),
		storedPrice(reportCash, reportQuote, "exchange", "999", 4, reportPaid.Add(-time.Hour)))
	assert.Equal(t, "125", report.NetValue, "100 at 0.0125, in cents")
}

// A central bank quotes others in its own currency, so the rate is the inverse
// pair, on the payment's date and from the central bank alone.
func TestGetIncomeReport_InverseCentralBankRate(t *testing.T) {
	report := reportOn(t, reportCash,
		storedPrice(reportQuote, reportCash, cbrSource, "8000", 2, reportPaid.Add(-12*time.Hour)),
		storedPrice(reportQuote, reportCash, "exchange", "5000", 2, reportPaid.Add(-time.Hour)),
		storedPrice(reportQuote, reportCash, cbrSource, "4000", 2, reportPaid.Add(time.Millisecond)))
	assert.Equal(t, "125", report.NetValue, "100 over 80.00, in cents")
	assert.Empty(t, report.Unvalued)
}

// A price that is no price leaves the date to the next nearest one.
func TestGetIncomeReport_BadPriceIsSkipped(t *testing.T) {
	for name, last := range map[string]string{"zero": "0", "negative": "-7", "malformed": "n/a"} {
		t.Run(name, func(t *testing.T) {
			report := reportOn(t, reportToken,
				tokenPrice("3", reportPaid.Add(-24*time.Hour)),
				tokenPrice(last, reportPaid.Add(-time.Hour)))
			assert.Equal(t, "30000", report.NetValue, "100 at 3, in cents")
		})
	}
}

// The price of the date may lie past the first page of the history.
func TestGetIncomeReport_PriceOnTheSecondPage(t *testing.T) {
	var prices []*apiv1.Price
	for i := range historyPageSize {
		prices = append(prices, tokenPrice("2", reportPaid.Add(-48*time.Hour+time.Duration(i)*time.Minute)))
	}
	prices = append(prices, tokenPrice("3", reportPaid))
	assert.Equal(t, "30000", reportOn(t, reportToken, prices...).NetValue)
}

// The history is read as far as a price can stand for the payment: a price
// exactly on the bound counts, one just past it leaves the payment unvalued.
func TestGetIncomeReport_PriceWindowBounds(t *testing.T) {
	rate := func(at time.Time) *apiv1.Price {
		return storedPrice(reportCash, reportQuote, cbrSource, "3", 0, at)
	}
	tests := map[string]struct {
		asset  string
		price  *apiv1.Price
		valued bool
	}{
		"price on the earlier bound":   {reportToken, tokenPrice("3", reportPaid.Add(-incomePriceWindow)), true},
		"price before the bound":       {reportToken, tokenPrice("3", reportPaid.Add(-incomePriceWindow-1)), false},
		"price on the later bound":     {reportToken, tokenPrice("3", reportPaid.Add(incomePriceWindow)), true},
		"price after the bound":        {reportToken, tokenPrice("3", reportPaid.Add(incomePriceWindow+1)), false},
		"rate on the lookback bound":   {reportCash, rate(reportPaid.Add(-incomeRateLookback)), true},
		"rate older than the lookback": {reportCash, rate(reportPaid.Add(-incomeRateLookback - 1)), false},
		"rate set at the payment":      {reportCash, rate(reportPaid), true},
		"rate set after the payment":   {reportCash, rate(reportPaid.Add(1)), false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			report := reportOn(t, tt.asset, tt.price)
			if tt.valued {
				assert.Equal(t, "30000", report.NetValue)
				assert.Empty(t, report.Unvalued)
				return
			}
			assert.Equal(t, "0", report.NetValue)
			assert.Len(t, report.Unvalued, 1)
		})
	}
}

// The rules hold on their bounds by themselves too: with several payments the
// history read is wider than the window of any one of them.
func TestDatedPriceRules_Bounds(t *testing.T) {
	one := func(offset time.Duration) []datedPrice {
		return []datedPrice{{at: reportPaid.Add(offset), unit: decimal.NewFromInt(3)}}
	}
	for offset, want := range map[time.Duration]bool{
		-incomePriceWindow: true, -incomePriceWindow - 1: false,
		incomePriceWindow: true, incomePriceWindow + 1: false,
	} {
		_, ok := nearestPrice(one(offset), reportPaid, incomePriceWindow)
		assert.Equal(t, want, ok, "nearest price at %s", offset)
	}
	for offset, want := range map[time.Duration]bool{
		-incomeRateLookback: true, -incomeRateLookback - 1: false, 0: true, 1: false,
	} {
		_, ok := rateInForce(one(offset), reportPaid)
		assert.Equal(t, want, ok, "rate at %s", offset)
	}
}
