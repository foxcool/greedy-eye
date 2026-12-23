package coingecko

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlanSelectsHostAndAuthHeader: the tier has to pick the host and the auth
// header together. Naming tier "pro" while the client stayed on the free host
// with the demo header earned the paid plan's rate ceiling and a 429 per call.
func TestPlanSelectsHostAndAuthHeader(t *testing.T) {
	tests := []struct {
		name       string
		cfg        Config
		wantHost   string
		wantHeader string
	}{
		{
			name:       "free keyed plan",
			cfg:        Config{APIKey: "CG-demo"},
			wantHost:   "https://api.coingecko.com/api/v3",
			wantHeader: "x-cg-demo-api-key",
		},
		{
			name:       "tier names the paid plan",
			cfg:        Config{APIKey: "CG-paid", Tier: TierPro},
			wantHost:   "https://pro-api.coingecko.com/api/v3",
			wantHeader: "x-cg-pro-api-key",
		},
		{
			name:       "legacy pro flag means the same plan",
			cfg:        Config{APIKey: "CG-paid", Pro: true},
			wantHost:   "https://pro-api.coingecko.com/api/v3",
			wantHeader: "x-cg-pro-api-key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewClient(tt.cfg)
			assert.Equal(t, tt.wantHost, client.baseURL)

			req, err := http.NewRequest(http.MethodGet, tt.wantHost+"/ping", nil)
			require.NoError(t, err)
			client.authenticate(req)

			assert.Equal(t, tt.cfg.APIKey, req.Header.Get(tt.wantHeader))
			assert.Len(t, req.Header, 1, "only the plan's own header may be sent")
		})
	}
}

// TestKeylessSendsNoAuthHeader: the public tier is metered per IP and rejects an
// empty key value, so a keyless client sends no header at all.
func TestKeylessSendsNoAuthHeader(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://api.coingecko.com/api/v3/ping", nil)
	require.NoError(t, err)

	NewClient(Config{}).authenticate(req)

	assert.Empty(t, req.Header)
}

func TestCoinGeckoClient_GetMultiplePrices_EmptyInput(t *testing.T) {
	client := NewClient(Config{APIKey: "test-api-key"})

	t.Run("returns empty map for empty input", func(t *testing.T) {
		prices, err := client.GetMultiplePrices(context.Background(), []string{}, "usd")

		assert.NoError(t, err)
		assert.Empty(t, prices)
	})
}

func TestCoinGeckoClient_GetCurrentPrice_DelegatesToGetMultiplePrices(t *testing.T) {
	// Validate that GetCurrentPrice returns an error for unknown assets
	// without making real HTTP calls (uses short timeout).
	client := NewClient(Config{APIKey: ""})

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Millisecond)
	defer cancel()

	_, err := client.GetCurrentPrice(ctx, "bitcoin", "usd")
	// Should fail (timeout or connection error) but not panic.
	assert.Error(t, err)
}

func TestCoinGeckoClient_GetHistoricalPrices_NotImplemented(t *testing.T) {
	client := NewClient(Config{})

	_, err := client.GetHistoricalPrices(context.Background(), "bitcoin", "usd", time.Now().AddDate(0, 0, -1), time.Now())
	assert.Error(t, err)
}

func TestCoinGeckoClient_SearchAssets_NotImplemented(t *testing.T) {
	client := NewClient(Config{})

	_, err := client.SearchAssets(context.Background(), "bitcoin")
	assert.Error(t, err)
}

func TestCoinGeckoClient_GetTokenPricesByContract_KeylessSingleAddressMode(t *testing.T) {
	goodAddr := "0x" + strings.Repeat("ab", 20)
	badAddr := "0x" + strings.Repeat("cd", 20)

	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addrs := r.URL.Query().Get("contract_addresses")
		calls = append(calls, addrs)
		// The keyless public API rejects multi-address requests outright.
		if strings.Contains(addrs, ",") || strings.Contains(addrs, badAddr) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintf(w, `{"%s": {"usd": 1.23, "usd_market_cap": 4000000, "usd_24h_vol": 125000}}`, goodAddr)
	}))
	defer srv.Close()

	client := NewClient(Config{}) // no API key → one address per request
	client.baseURL = srv.URL
	client.httpClient = srv.Client()

	addresses := []string{
		goodAddr,
		goodAddr,                             // duplicate — must be deduplicated
		badAddr,                              // server rejects this one
		"VISIT [SCAM.XYZ] AND CLAIM REWARDS", // garbage from a poisoned catalog
		"0x1234",                             // truncated
	}

	result, err := client.GetTokenPricesByContract(context.Background(), "ethereum", addresses, "usd")

	// The failed request is reported, but the succeeded one's price survives.
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 400")
	if assert.Contains(t, result, goodAddr) {
		assert.InDelta(t, 1.23, result[goodAddr].Price, 1e-9)
	}

	// One request per unique valid address; malformed ones never reach the API.
	assert.Equal(t, []string{goodAddr, badAddr}, calls)
}

func TestCoinGeckoClient_GetTokenPricesByContract_KeyedBatchMode(t *testing.T) {
	addrA := "0x" + strings.Repeat("ab", 20)
	addrB := "0x" + strings.Repeat("cd", 20)

	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Query().Get("contract_addresses"))
		_, _ = fmt.Fprintf(w, `{"%s": {"usd": 1.0}, "%s": {"usd": 2.0}}`, addrA, addrB)
	}))
	defer srv.Close()

	client := NewClient(Config{APIKey: "demo-key"}) // keyed → comma-separated batch
	client.baseURL = srv.URL
	client.httpClient = srv.Client()

	result, err := client.GetTokenPricesByContract(context.Background(), "ethereum",
		[]string{addrA, addrB}, "usd")

	assert.NoError(t, err)
	assert.Len(t, result, 2)
	assert.Equal(t, []string{addrA + "," + addrB}, calls)
}

func TestCoinGeckoClient_GetTokenPricesByContract_AllInvalid(t *testing.T) {
	client := NewClient(Config{})

	result, err := client.GetTokenPricesByContract(context.Background(), "ethereum",
		[]string{"not-an-address", "0xZZ"}, "usd")

	assert.NoError(t, err)
	assert.Empty(t, result)
}

// TestGetTokenPricesByContract_BackoffAbortsRemainingBatches: a 429 means the
// credential's budget is already spent and the transport has frozen it. Every
// remaining batch would sit out that freeze only to earn another 429, and a
// dozen of them outlast the job timeout — so the loop stops instead.
func TestGetTokenPricesByContract_BackoffAbortsRemainingBatches(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			_, _ = fmt.Fprint(w, `{}`)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	client := NewClient(Config{APIKey: "demo-key"}) // batches of 30
	client.baseURL = srv.URL
	client.httpClient = srv.Client()

	// Four batches' worth of addresses; the second answers 429.
	addresses := make([]string, 0, 4*keyedContractBatch)
	for i := range 4 * keyedContractBatch {
		addresses = append(addresses, fmt.Sprintf("0x%040x", i+1))
	}

	_, err := client.GetTokenPricesByContract(context.Background(), "ethereum", addresses, "usd")
	require.Error(t, err)
	assert.Equal(t, 2, calls, "the sweep must stop at the back-off, not spend the rest of the batches")
}

// TestGetMultiplePrices_ChunksBeyondPageSize: /coins/markets returns at most
// per_page items, so a longer id list has to be split rather than silently
// truncated.
func TestGetMultiplePrices_ChunksBeyondPageSize(t *testing.T) {
	var pages int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		id := strings.Split(r.URL.Query().Get("ids"), ",")[0]
		_, _ = fmt.Fprintf(w, `[{"id": %q, "symbol": "x", "current_price": 1}]`, id)
	}))
	defer srv.Close()

	client := NewClient(Config{APIKey: "demo-key"})
	client.baseURL = srv.URL
	client.httpClient = srv.Client()

	ids := make([]string, 0, marketsPageSize+1)
	for i := range marketsPageSize + 1 {
		ids = append(ids, fmt.Sprintf("coin-%d", i))
	}

	got, err := client.GetMultiplePrices(context.Background(), ids, "usd")
	require.NoError(t, err)
	assert.Equal(t, 2, pages, "the tail past per_page needs its own request")
	assert.Len(t, got, 2, "both pages contribute")
}

// TestGetTokenPricesByContract_AsksForMarketContext: /simple/token_price
// silently ignores include_24hr_high/low — it never supported them — so asking
// bought nothing and the response carried no market context at all. The
// parameters this endpoint does honour are market cap, 24h volume and change.
func TestGetTokenPricesByContract_AsksForMarketContext(t *testing.T) {
	addr := "0x" + strings.Repeat("ab", 20)

	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		_, _ = fmt.Fprintf(w, `{"%s": {"usd": 1.5, "usd_market_cap": 3000000, `+
			`"usd_24h_vol": 90000, "usd_24h_change": -4.25}}`, addr)
	}))
	defer srv.Close()

	client := NewClient(Config{APIKey: "demo-key"})
	client.baseURL = srv.URL
	client.httpClient = srv.Client()

	result, err := client.GetTokenPricesByContract(context.Background(), "ethereum", []string{addr}, "usd")
	require.NoError(t, err)

	assert.Equal(t, "true", query.Get("include_market_cap"))
	assert.Equal(t, "true", query.Get("include_24hr_vol"))
	assert.Equal(t, "true", query.Get("include_24hr_change"))
	assert.Empty(t, query.Get("include_24hr_high"), "the endpoint ignores it; asking only misleads the reader")
	assert.Empty(t, query.Get("include_24hr_low"))

	pd := result[addr]
	require.NotNil(t, pd)
	assert.InDelta(t, 1.5, pd.Price, 1e-9)
	assert.InDelta(t, 3000000.0, pd.MarketCap, 1e-9)
	assert.InDelta(t, 90000.0, pd.Volume24h, 1e-9)
	assert.InDelta(t, -4.25, pd.ChangePercent, 1e-9)
}

// hostileValues carry the characters that split or end a query string. Each
// must reach the server as one literal value, never as extra parameters.
var hostileValues = map[string]string{
	"query syntax": "0xabc&vs_currencies=eur#frag+x=1",
	"space":        "0xabc def",
}

func newQueryRecorder(t *testing.T) (*Client, *[]*url.URL) {
	t.Helper()
	var seen []*url.URL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL)
		_, _ = fmt.Fprint(w, `[]`)
	}))
	t.Cleanup(srv.Close)

	client := NewClient(Config{APIKey: "demo-key"})
	client.baseURL = srv.URL
	client.httpClient = srv.Client()
	return client, &seen
}

// TestTokenPriceURL_EscapesEveryValue: the URL is assembled from caller data,
// so a value with query syntax in it must not add parameters or change the path.
func TestTokenPriceURL_EscapesEveryValue(t *testing.T) {
	for name, hostile := range hostileValues {
		t.Run(name, func(t *testing.T) {
			client, seen := newQueryRecorder(t)
			platform := "ethereum/../coins?x=1"

			resp, err := client.httpClient.Get(client.tokenPriceURL(platform, []string{hostile, "0x01"}, "usd"))
			require.NoError(t, err)
			_ = resp.Body.Close()

			require.Len(t, *seen, 1)
			got := (*seen)[0]
			assert.Equal(t, "/simple/token_price/"+platform, got.Path)
			assert.Equal(t, url.Values{
				"contract_addresses":  {hostile + ",0x01"},
				"vs_currencies":       {"usd"},
				"include_market_cap":  {"true"},
				"include_24hr_vol":    {"true"},
				"include_24hr_change": {"true"},
			}, got.Query())
		})
	}
}

// TestGetMultiplePrices_EscapesIDs: coin ids are not validated anywhere on the
// way in, so the request itself has to keep them inside the ids parameter.
func TestGetMultiplePrices_EscapesIDs(t *testing.T) {
	for name, hostile := range hostileValues {
		t.Run(name, func(t *testing.T) {
			client, seen := newQueryRecorder(t)

			_, err := client.GetMultiplePrices(context.Background(), []string{"bitcoin", hostile}, "usd")
			require.NoError(t, err)

			require.Len(t, *seen, 1)
			got := (*seen)[0]
			assert.Equal(t, "/coins/markets", got.Path)
			assert.Equal(t, url.Values{
				"vs_currency":             {"usd"},
				"ids":                     {"bitcoin," + hostile},
				"order":                   {"market_cap_desc"},
				"per_page":                {"250"},
				"page":                    {"1"},
				"price_change_percentage": {"24h,7d,30d"},
				"sparkline":               {"false"},
			}, got.Query())
		})
	}
}
