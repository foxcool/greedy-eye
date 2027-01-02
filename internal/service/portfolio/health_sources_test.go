package portfolio

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/binance"
	"github.com/foxcool/greedy-eye/internal/adapter/cbr"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	"github.com/foxcool/greedy-eye/internal/adapter/moex"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/provider"
	"github.com/foxcool/greedy-eye/internal/service/credentials"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
)

// watchedSource is one real price adapter pointed at a test server, with an
// asset it asks about.
type watchedSource struct {
	provider func(baseURL string) marketdata.PriceProvider
	asset    *entity.Asset
	empty    string // an answer with nothing in it
}

var watchedSources = map[string]watchedSource{
	"moex": {
		provider: func(url string) marketdata.PriceProvider {
			return moex.NewProvider(moex.NewClient(moex.Config{BaseURL: url}))
		},
		asset: &entity.Asset{ID: "a", Symbol: "SBER", Type: entity.AssetTypeBond, Market: moex.MarketName},
		empty: `{}`,
	},
	"cbr": {
		provider: func(url string) marketdata.PriceProvider {
			return cbr.NewProvider(cbr.NewClient(cbr.Config{BaseURL: url}))
		},
		asset: &entity.Asset{ID: "a", Symbol: "RUB", Type: entity.AssetTypeForex, Market: entity.MarketForex},
		empty: `<ValCurs Date="01.01.2027"></ValCurs>`,
	},
	"coingecko": {
		provider: func(url string) marketdata.PriceProvider {
			return coingecko.NewProvider(coingecko.NewClient(coingecko.Config{BaseURL: url}))
		},
		asset: &entity.Asset{ID: "a", Symbol: "BTC", Type: entity.AssetTypeCryptocurrency, Market: entity.MarketCrypto},
		empty: `[]`,
	},
	"binance": {
		provider: func(url string) marketdata.PriceProvider {
			return binance.NewProvider(binance.NewClient(binance.Config{}).WithBaseURL(url))
		},
		asset: &entity.Asset{ID: "a", Symbol: "BTC", Type: entity.AssetTypeCryptocurrency, Market: entity.MarketCrypto,
			ExternalRefs: []entity.AssetExternalRef{{Source: binance.RefSource, Ref: "BTCUSDT"}}},
		empty: `[]`,
	},
}

// reportedHealth reads the health of an instance the way a client does.
func reportedHealth(ctx context.Context, t *testing.T, cfg credentials.Config, accounts ...*entity.Account) *apiv1.GetAccountHealthResponse {
	t.Helper()
	store := newHealthStore()
	store.On("ListAccounts", mock.Anything, mock.Anything).Return(accounts, "", nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return(nil, nil)
	resp, err := newHandler(store).WithPriceSourceHealth(credentials.NewResolver(cfg)).
		GetAccountHealth(ctx, connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)
	return resp.Msg
}

// reportedSource reads the health of an instance with one keyless source.
func reportedSource(t *testing.T, slug string, provider marketdata.PriceProvider) *apiv1.SourceHealth {
	t.Helper()
	resp := reportedHealth(ctxWithAdmin(testUserID), t, credentials.Config{
		Source:                keyAccounts{},
		KeylessPriceProviders: map[string]marketdata.PriceProvider{slug: provider},
	})
	got := bySource(resp)[slug]
	require.NotNil(t, got)
	assert.Equal(t, got.State, resp.SourcesState, "the only source decides the whole")
	return got
}

// TestSourceHealthFollowsTheAnswers: every price source but T-Invest read OK
// because a client for it existed, whatever its requests met.
func TestSourceHealthFollowsTheAnswers(t *testing.T) {
	for slug, src := range watchedSources {
		t.Run(slug, func(t *testing.T) {
			var broken atomic.Bool
			var asked atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				if broken.Load() {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(src.empty))
			}))
			t.Cleanup(srv.Close)
			provider := src.provider(srv.URL)
			state := func() apiv1.HealthState { return reportedSource(t, slug, provider).State }
			fetch := func() { _, _ = provider.FetchPrices(t.Context(), []*entity.Asset{src.asset}) }

			assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNKNOWN, state(), "nobody has asked it yet")
			assert.Zero(t, asked.Load(), "reading health asks the source nothing")

			broken.Store(true)
			fetch()
			fetch()
			failing := reportedSource(t, slug, provider)
			assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, failing.State)
			require.Len(t, failing.Reasons, 1)
			assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_FAILING, failing.Reasons[0].Kind)
			assert.Contains(t, failing.Reasons[0].GetDetail(), "500")

			broken.Store(false)
			for range 3 {
				fetch()
			}
			assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, state(), "three answers end the outage")
		})
	}
}

// TestSourceHealthNamesTheMissingRoot: with no account the exchange's
// certificate is not trusted and every request fails inside TLS. The owner is
// told what to add, admin or not.
func TestSourceHealthNamesTheMissingRoot(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	src := watchedSources["moex"]
	provider := src.provider(srv.URL)
	for range 2 {
		_, _ = provider.FetchPrices(t.Context(), []*entity.Asset{src.asset})
	}
	got := reportedSource(t, "moex", provider)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, got.State)
	require.Len(t, got.Reasons, 1)
	assert.Contains(t, got.Reasons[0].Message, "root_ca")
	assert.NotContains(t, got.Reasons[0].GetDetail(), srv.URL, "the address is not part of the reason")

	resp := reportedHealth(ctxWithUser(testUserID), t, credentials.Config{
		Source:                keyAccounts{},
		KeylessPriceProviders: map[string]marketdata.PriceProvider{"moex": provider},
	})
	seen := bySource(resp)["moex"].Reasons[0]
	assert.Contains(t, seen.Message, "root_ca", "who can add the account need not be an admin")
	assert.Nil(t, seen.Detail)
}

// answerWith makes every provider client built during the test get one status.
func answerWith(t *testing.T, status *atomic.Int32) {
	t.Helper()
	before := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: int(status.Load()), Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = before })
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestSourceHealthShowsALimiterPause: a banned host sends nothing until the
// pause ends, and its earlier answers must not read as health meanwhile. The
// sweep still tries the source: only health reads the pause.
func TestSourceHealthShowsALimiterPause(t *testing.T) {
	for _, slug := range []string{"binance", "moex", "cbr"} {
		t.Run(slug, func(t *testing.T) {
			var status atomic.Int32
			answerWith(t, &status)
			build := provider.New(ratelimit.NewRegistry()).PriceProviders()[slug]
			p, err := build(&entity.Account{ID: "a", Data: map[string]string{"api_key": "k", "rps": "1000", "burst": "100"}})
			require.NoError(t, err)
			fetch := func() { _, _ = p.FetchPrices(t.Context(), []*entity.Asset{watchedSources[slug].asset}) }

			status.Store(http.StatusOK)
			fetch()
			require.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, reportedSource(t, slug, p).State)

			status.Store(http.StatusTeapot)
			fetch()
			got := reportedSource(t, slug, p)
			assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, got.State)
			require.Len(t, got.Reasons, 1)
			assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_PAUSED, got.Reasons[0].Kind)
			assert.True(t, got.Reasons[0].Until.AsTime().After(time.Now()))
			_, skipped := p.(marketdata.HealthReportingProvider)
			assert.False(t, skipped, "the sweep's order is unchanged")
		})
	}
}

// TestSourceHealthShowsAPauseWithoutAnAccount: the client nobody made an account
// for reads the same limiter.
func TestSourceHealthShowsAPauseWithoutAnAccount(t *testing.T) {
	for _, slug := range []string{"moex", "cbr"} {
		t.Run(slug, func(t *testing.T) {
			var status atomic.Int32
			status.Store(http.StatusTeapot)
			answerWith(t, &status)
			p := provider.New(ratelimit.NewRegistry()).KeylessPriceProviders()[slug]
			_, _ = p.FetchPrices(t.Context(), []*entity.Asset{watchedSources[slug].asset})
			got := reportedSource(t, slug, p)
			assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, got.State)
			require.Len(t, got.Reasons, 1)
			assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_PAUSED, got.Reasons[0].Kind)
		})
	}
}

// TestAccountHealthShowsALimiterPause: the account whose key is paused says so
// itself, with when the pause ends.
func TestAccountHealthShowsALimiterPause(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusTeapot)
	answerWith(t, &status)
	account := healthAccount("paused", entity.AccountTypeService)
	account.Capabilities = []entity.AccountCapability{entity.CapabilityMarketData}
	account.Data = map[string]string{credentials.DataProviderKey: "binance", "api_key": "k"}
	build := provider.New(ratelimit.NewRegistry()).PriceProviders()
	p, err := build["binance"](account)
	require.NoError(t, err)
	_, _ = p.FetchPrices(t.Context(), []*entity.Asset{watchedSources["binance"].asset})

	got := byAccount(reportedHealth(ctxWithUser(testUserID), t, credentials.Config{
		Source: keyAccounts{account}, PriceProviders: build,
	}, account))["paused"]
	require.NotNil(t, got)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, got.State)
	require.Len(t, got.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_PAUSED, got.Reasons[0].Kind)
	assert.True(t, got.Reasons[0].Until.AsTime().After(time.Now()))
}

// TestSourceHealthAskedAndUnansweredIsNotOK: one failure is too few to call the
// source failing, and a 404 is no failure at all. Neither shows that it works, and
// neither means that nobody asked.
func TestSourceHealthAskedAndUnansweredIsNotOK(t *testing.T) {
	for name, tc := range map[string]struct{ status, requests int }{
		"its only request failed": {http.StatusInternalServerError, 1},
		"it answers 404 alone":    {http.StatusNotFound, 3},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
			t.Cleanup(srv.Close)
			src := watchedSources["cbr"]
			p := src.provider(srv.URL)
			for range tc.requests {
				_, _ = p.FetchPrices(t.Context(), []*entity.Asset{src.asset})
			}
			got := reportedSource(t, "cbr", p)
			assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNKNOWN, got.State)
			require.Len(t, got.Reasons, 1)
			assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_NO_RECENT_ANSWER, got.Reasons[0].Kind)
		})
	}
}

// TestSourcesStateLeavesOutWhatNobodyAsks: an instance holding crypto alone never
// asks for shares or roubles, and that is no news about the sources it uses.
func TestSourcesStateLeavesOutWhatNobodyAsks(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	used := watchedSources["coingecko"]
	crypto := used.provider(srv.URL)
	health := func() *apiv1.GetAccountHealthResponse {
		return reportedHealth(ctxWithUser(testUserID), t, credentials.Config{
			Source: keyAccounts{},
			KeylessPriceProviders: map[string]marketdata.PriceProvider{
				"coingecko": crypto,
				"cbr":       watchedSources["cbr"].provider(srv.URL),
				"moex":      watchedSources["moex"].provider(srv.URL),
			},
		})
	}
	fetch := func() { _, _ = crypto.FetchPrices(t.Context(), []*entity.Asset{used.asset}) }

	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNKNOWN, health().SourcesState, "no source has been heard from")
	fetch()
	got := health()
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, got.SourcesState)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNKNOWN, bySource(got)["cbr"].State)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNKNOWN, bySource(got)["moex"].State)
	status.Store(http.StatusInternalServerError)
	fetch()
	fetch()
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, health().SourcesState)
}

// TestSourceHealthReadsTheKeyInUse: a user's own key comes first in their list,
// and scheduled prices go by the shared one behind it. Its state is the source's;
// whose it is and what it was told stay with the admins.
func TestSourceHealthReadsTheKeyInUse(t *testing.T) {
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	const operator = "0190a3a0-0000-7000-8000-00000000000a"
	key := func(id, owner string, scopes ...entity.AccountCapability) *entity.Account {
		a := healthAccount(id, entity.AccountTypeService)
		a.UserID, a.SystemScopes = owner, scopes
		a.Data = map[string]string{credentials.DataProviderKey: "binance", "api_key": "k-" + id}
		return a
	}
	src := watchedSources["binance"]
	own, shared := src.provider(srv.URL), src.provider(srv.URL)
	source := func(ctx context.Context) *apiv1.SourceHealth {
		return bySource(reportedHealth(ctx, t, credentials.Config{
			Source: twoHolders{operator: operator, accounts: []*entity.Account{
				key("own", testUserID), key("shared", operator, entity.CapabilityMarketData),
			}},
			PriceProviders: map[string]credentials.PriceProviderFactory{
				"binance": func(a *entity.Account) (marketdata.PriceProvider, error) {
					if a.ID == "own" {
						return own, nil
					}
					return shared, nil
				},
			},
		}))["binance"]
	}
	fetch := func(p marketdata.PriceProvider) { _, _ = p.FetchPrices(t.Context(), []*entity.Asset{src.asset}) }

	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNKNOWN, source(ctxWithUser(testUserID)).State)
	status.Store(http.StatusOK)
	fetch(shared)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, source(ctxWithUser(testUserID)).State)

	status.Store(http.StatusInternalServerError)
	fetch(shared)
	fetch(shared)
	got := source(ctxWithUser(testUserID))
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, got.State)
	require.Len(t, got.Reasons, 1)
	assert.Nil(t, got.Reasons[0].Detail)
	for _, private := range []string{"500", "shared", operator, srv.URL} {
		assert.NotContains(t, got.Reasons[0].Message, private)
	}
	assert.Contains(t, source(ctxWithAdmin(testUserID)).Reasons[0].GetDetail(), "500")

	status.Store(http.StatusOK)
	fetch(own)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, source(ctxWithUser(testUserID)).State, "once asked, the first key speaks")
}
