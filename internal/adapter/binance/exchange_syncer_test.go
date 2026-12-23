package binance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/entity"
)

func TestExchangeSyncer_SyncExchange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"balances":[
			{"asset":"BTC","free":"0.50000000","locked":"0.10000000"},
			{"asset":"DOGE","free":"1234.56789012","locked":"0"},
			{"asset":"USDT","free":"0","locked":"0"}
		]}`))
	}))
	defer srv.Close()

	syncer := NewExchangeSyncer(NewClient(Config{APIKey: "k", APISecret: "s"}).WithBaseURL(srv.URL))
	balances, err := syncer.SyncExchange(context.Background())
	require.NoError(t, err)
	require.Len(t, balances, 2) // zero-balance USDT dropped

	bySymbol := map[string]string{}
	for _, b := range balances {
		assert.Equal(t, balanceDecimals, b.Decimals)
		assert.Equal(t, entity.LiquidityLiquid, b.Liquidity, "locked is open orders, which can be cancelled")
		bySymbol[b.Symbol] = b.Amount
	}
	// BTC = (0.5 + 0.1) * 10^8 = 60000000
	assert.Equal(t, "60000000", bySymbol["BTC"])
	// DOGE = 1234.56789012 * 10^8 = 123456789012
	assert.Equal(t, "123456789012", bySymbol["DOGE"])
}

func TestExchangeSyncer_PropagatesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":-1022,"msg":"Signature for this request is not valid."}`))
	}))
	defer srv.Close()

	syncer := NewExchangeSyncer(NewClient(Config{APIKey: "k", APISecret: "s"}).WithBaseURL(srv.URL))
	_, err := syncer.SyncExchange(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "-1022")
}

// TestExchangeSyncer_BoundsTheExponent: the refused exponent is far smaller than an attack would use, so that a
// regression fails this test instead of exhausting the machine.
func TestExchangeSyncer_BoundsTheExponent(t *testing.T) {
	sync := func(free, locked string) ([]entity.ExchangeBalance, error) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"balances":[{"asset":"BTC","free":"` + free + `","locked":"` + locked + `"}]}`))
		}))
		defer srv.Close()
		return NewExchangeSyncer(NewClient(Config{APIKey: "k", APISecret: "s"}).WithBaseURL(srv.URL)).SyncExchange(t.Context())
	}
	_, err := sync("1e100000", "0")
	require.ErrorContains(t, err, "free balance for BTC")
	_, err = sync("0", "1e100000")
	require.ErrorContains(t, err, "locked balance for BTC")

	balances, err := sync("1e-7", "0")
	require.NoError(t, err)
	require.Len(t, balances, 1)
	assert.Equal(t, "10", balances[0].Amount)
}
