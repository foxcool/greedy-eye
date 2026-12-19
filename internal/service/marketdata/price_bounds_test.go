package marketdata

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestCreatePrice_RefusesNonPlainOrOversizedAmounts(t *testing.T) {
	s := &mockStore{}
	s.On("CreatePrice", mock.Anything, mock.Anything).Return(&entity.StoredPrice{ID: "p-1"}, nil)
	h := newHandler(s)

	fields := []struct {
		name string
		set  func(*apiv1.Price, string)
	}{
		{"last", func(p *apiv1.Price, v string) { p.Last = v }},
		{"open", func(p *apiv1.Price, v string) { p.Open = &v }},
		{"high", func(p *apiv1.Price, v string) { p.High = &v }},
		{"low", func(p *apiv1.Price, v string) { p.Low = &v }},
		{"close", func(p *apiv1.Price, v string) { p.Close = &v }},
		{"volume", func(p *apiv1.Price, v string) { p.Volume = &v }},
		{"market_cap", func(p *apiv1.Price, v string) { p.MarketCap = &v }},
	}
	refused := []string{
		strings.Repeat("1", 200),
		strings.Repeat("1", 51),
		"0." + strings.Repeat("1", 37),
		"+5",
		"1.5E-5",
		"1E5",
		"1e-2000000000",
		"1e2000000000",
	}
	for _, field := range fields {
		for _, value := range refused {
			price := &apiv1.Price{AssetId: "a-1", BaseAssetId: "usd", Last: "1"}
			field.set(price, value)
			_, err := h.CreatePrice(adminContext(), connect.NewRequest(&apiv1.CreatePriceRequest{Price: price}))
			require.Error(t, err, "%s %q must be refused", field.name, value)
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%s %q", field.name, value)
			assert.Contains(t, err.Error(), "not a plain decimal", "%s %q", field.name, value)
		}
	}
}

func TestCreatePrice_DecimalsBoundary(t *testing.T) {
	s := &mockStore{}
	s.On("CreatePrice", mock.Anything, mock.Anything).Return(&entity.StoredPrice{ID: "p-1"}, nil)
	h := newHandler(s)

	_, err := h.CreatePrice(adminContext(), connect.NewRequest(&apiv1.CreatePriceRequest{
		Price: &apiv1.Price{AssetId: "a-1", BaseAssetId: "usd", Last: "1", Decimals: 36},
	}))
	require.NoError(t, err, "36 is the maximum scale")

	_, err = h.CreatePrice(adminContext(), connect.NewRequest(&apiv1.CreatePriceRequest{
		Price: &apiv1.Price{AssetId: "a-1", BaseAssetId: "usd", Last: "1", Decimals: 36 + 1},
	}))
	require.Error(t, err, "37 decimals must be refused")
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "above the maximum")
}

func TestCreatePrices_ValidatesEachPrice(t *testing.T) {
	s := &mockStore{}
	s.On("CreatePrices", mock.Anything, mock.Anything).Return(1, 0, nil)
	h := newHandler(s)
	valid := &apiv1.Price{AssetId: "a-1", BaseAssetId: "usd", Last: "1"}

	refused := []*apiv1.Price{
		{AssetId: "a-2", BaseAssetId: "usd", Last: strings.Repeat("1", 51)},
		{AssetId: "a-2", BaseAssetId: "usd", Last: "1", Open: strPtr("1e2000000000")},
		{AssetId: "a-2", BaseAssetId: "usd", Last: "1", Decimals: 36 + 1},
	}
	for _, bad := range refused {
		_, err := h.CreatePrices(adminContext(), connect.NewRequest(&apiv1.CreatePricesRequest{
			Prices: []*apiv1.Price{valid, bad},
		}))
		require.Error(t, err, "price %+v must be refused", bad)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}

	_, err := h.CreatePrices(adminContext(), connect.NewRequest(&apiv1.CreatePricesRequest{
		Prices: []*apiv1.Price{{
			AssetId: "a-1", BaseAssetId: "usd",
			Last:     strings.Repeat("1", 50) + "." + strings.Repeat("2", 36),
			Decimals: 36,
		}},
	}))
	require.NoError(t, err, "the boundary amount and scale are accepted")
}

func strPtr(s string) *string { return &s }
