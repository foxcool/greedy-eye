package provider

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	cbradapter "github.com/foxcool/greedy-eye/internal/adapter/cbr"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	moexadapter "github.com/foxcool/greedy-eye/internal/adapter/moex"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	tinvestadapter "github.com/foxcool/greedy-eye/internal/adapter/tinvest"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/provider/catalog"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRegistry() *Registry {
	return New(ratelimit.NewRegistry())
}

// registeredSlugs is every slug this build can construct a client for.
func registeredSlugs(r *Registry) map[string]bool {
	slugs := map[string]bool{}
	for slug := range r.WalletSyncers() {
		slugs[slug] = true
	}
	for slug := range r.KeylessWalletSyncers() {
		slugs[slug] = true
	}
	for slug := range r.ExchangeSyncers() {
		slugs[slug] = true
	}
	for slug := range r.BrokerSyncers() {
		slugs[slug] = true
	}
	for slug := range r.BrokerAccountListers() {
		slugs[slug] = true
	}
	for slug := range r.PriceProviders() {
		slugs[slug] = true
	}
	for slug := range r.KeylessPriceProviders() {
		slugs[slug] = true
	}
	for slug := range r.MacroReaders() {
		slugs[slug] = true
	}
	for slug := range r.KeylessMacroReaders() {
		slugs[slug] = true
	}
	return slugs
}

// TestCatalogueCoversTheRegistry is the guard that makes a served catalogue
// safe to trust.
//
// The catalogue exists so a form stops carrying its own copy of the provider
// list. That only helps while the copy that remains is complete: a registered
// adapter missing from the catalogue is one nobody can configure, and a
// described provider with no factory is a choice that silently does nothing
// once saved.
func TestCatalogueCoversTheRegistry(t *testing.T) {
	r := testRegistry()
	registered := registeredSlugs(r)

	described := map[string]bool{}
	for _, d := range r.Descriptors() {
		assert.False(t, described[d.Slug], "provider %q described twice", d.Slug)
		described[d.Slug] = true
		assert.True(t, registered[d.Slug], "provider %q is described but nothing can build it", d.Slug)
	}

	for slug := range registered {
		assert.True(t, described[slug], "provider %q is registered but not described", slug)
	}
}

// TestDescriptorsAreOrdered: a form that renders a different order on every
// request is a form nobody can point at over someone's shoulder.
func TestDescriptorsAreOrdered(t *testing.T) {
	first := testRegistry().Descriptors()
	second := testRegistry().Descriptors()
	require.Equal(t, first, second)

	for i := 1; i < len(first); i++ {
		assert.Less(t, first[i-1].Slug, first[i].Slug, "descriptors are not sorted by slug")
	}
}

// TestTiersComeFromTheLimiter: a tier offered in a form has to be one the rate
// limiter can look up. A tier only the form knows about would quietly fall back
// to the free plan's numbers, so the person picking it would be told they are
// on a paid plan while being metered as if they were not.
func TestTiersComeFromTheLimiter(t *testing.T) {
	var cg catalog.Descriptor
	for _, d := range testRegistry().Descriptors() {
		if d.Slug == coingecko.ProviderName {
			cg = d
		}
	}
	require.NotEmpty(t, cg.Tiers, "CoinGecko is metered, so it has plans to offer")

	names := make([]string, 0, len(cg.Tiers))
	byName := map[string]catalog.Tier{}
	for _, tier := range cg.Tiers {
		names = append(names, tier.Name)
		byName[tier.Name] = tier
	}
	assert.Equal(t, "", names[0], "the free keyed plan reads as the default, so it comes first")
	assert.Contains(t, byName, "pro")

	// The numbers are the limiter's own, not a second copy.
	plans := ratelimit.Plans(coingecko.ProviderName)
	assert.Equal(t, plans["pro"], byName["pro"].Limit)
	assert.Positive(t, byName["pro"].Limit.Quota, "a volume-metered plan carries its allowance")
}

// TestUnmeteredProviderOffersNoTier: a provider absent from the limits table is
// metered by the fallback. Offering "" as a plan would suggest a published free
// tier that nobody wrote down.
func TestUnmeteredProviderOffersNoTier(t *testing.T) {
	assert.Empty(t, ratelimit.Plans("no-such-provider"))
}

// TestTInvestDeclaresItsTrustAnchor: "credential" is not always an API key.
// Reaching this API means an operator deciding to trust an authority no
// standard store carries, and a form that only offers a key field leaves the
// account unusable in a way that surfaces hours later, inside a sweep.
func TestTInvestDeclaresItsTrustAnchor(t *testing.T) {
	var ti catalog.Descriptor
	for _, d := range testRegistry().Descriptors() {
		if d.Slug == tinvestadapter.ProviderName {
			ti = d
		}
	}
	fields := map[string]catalog.Field{}
	for _, f := range ti.Fields {
		fields[f.Key] = f
	}

	anchor, ok := fields["root_ca"]
	require.True(t, ok, "the trust anchor must be offered by the form")
	assert.True(t, anchor.Required)
	assert.True(t, anchor.Multiline, "a PEM block is not a line")
	assert.True(t, ti.NeedsAPIKey)

	// The base URL is optional and stays optional: empty means the live
	// gateway, so a form that demanded it would make every existing account
	// invalid to save.
	base, ok := fields["base_url"]
	require.True(t, ok, "an instance must be able to point an account elsewhere")
	assert.False(t, base.Required, "empty means the production gateway")
	assert.False(t, base.Multiline)
}

// TestCapabilitiesFollowTheKind: the resolver reaches a provider through the
// capability on its account, and which capability that is follows from what the
// provider does. A person filling in a form should not have to know that a
// price feed is reached through "market_data".
func TestCapabilitiesFollowTheKind(t *testing.T) {
	for _, d := range testRegistry().Descriptors() {
		require.NotEmpty(t, d.Capabilities, "provider %q reaches nothing", d.Slug)
		for _, kind := range d.Kinds {
			switch kind {
			case catalog.KindPrice:
				assert.Contains(t, d.Capabilities, string(entity.CapabilityMarketData), d.Slug)
			case catalog.KindWallet:
				assert.Contains(t, d.Capabilities, string(entity.CapabilityOnchainLookup), d.Slug)
			case catalog.KindExchange:
				assert.Contains(t, d.Capabilities, string(entity.CapabilityPortfolioSync), d.Slug)
			case catalog.KindMacro:
				assert.Contains(t, d.Capabilities, string(entity.CapabilityMarketData), d.Slug)
			}
		}
	}
}

// TestKeylessProvidersBuildWithoutAnAccount: these are what a fresh instance
// reads chains with before anybody has entered a key. Handing them a nil
// account is exactly what the resolver does.
func TestKeylessProvidersBuildWithoutAnAccount(t *testing.T) {
	r := testRegistry()
	for slug, wallet := range r.KeylessWalletSyncers() {
		require.NotNil(t, wallet.Factory, "keyless wallet %q has no factory", slug)
		syncer, err := wallet.Factory(nil)
		require.NoError(t, err, "keyless wallet %q needs an account after all", slug)
		assert.NotNil(t, syncer)
		assert.NotEmpty(t, wallet.Chains, "a keyless reader still has to say what it reads")
	}
	assert.NotEmpty(t, r.KeylessPriceProviders())
}

// TestKeylessMeansRegisteredByDefault: the catalogue tells a form "no account
// needed" through Keyless. A provider marked so but not registered keyless
// reads nothing on a fresh instance while the form says it should.
func TestKeylessMeansRegisteredByDefault(t *testing.T) {
	r := testRegistry()
	wallets, prices, macros := r.KeylessWalletSyncers(), r.KeylessPriceProviders(), r.KeylessMacroReaders()

	for _, d := range r.Descriptors() {
		for _, k := range d.Kinds {
			var registered bool
			switch k {
			case catalog.KindWallet:
				_, registered = wallets[d.Slug]
			case catalog.KindPrice:
				_, registered = prices[d.Slug]
			case catalog.KindMacro:
				_, registered = macros[d.Slug]
			default:
				continue // an exchange always reads the synced account's own key
			}
			assert.Equal(t, d.Keyless, registered,
				"provider %q: catalogue says keyless=%v, %s registered by default=%v", d.Slug, d.Keyless, k, registered)
		}
	}
}

// TestCoinGeckoIsKeylessByDefault: see KeylessPriceProviders for why; the key
// stays optional.
func TestCoinGeckoIsKeylessByDefault(t *testing.T) {
	r := testRegistry()

	assert.Contains(t, r.KeylessPriceProviders(), coingecko.ProviderName)
	var found bool
	for _, d := range r.Descriptors() {
		if d.Slug == coingecko.ProviderName {
			found = true
			assert.True(t, d.Keyless)
			assert.False(t, d.NeedsAPIKey, "a key raises the limits; it is not required")
		}
	}
	assert.True(t, found)
}

// TestAccountBackedFactoriesReadTheirCredentials guards the wiring the move
// could have broken silently: a factory that ignores the account it is handed
// builds a client with no key, and the provider answers as if the account had
// never been created.
func TestAccountBackedFactoriesReadTheirCredentials(t *testing.T) {
	r := testRegistry()
	account := &entity.Account{ID: "acc-1", Data: map[string]string{
		"provider": coingecko.ProviderName, "api_key": "CG-x", "tier": "pro",
	}}

	factory, ok := r.PriceProviders()[coingecko.ProviderName]
	require.True(t, ok)
	client, err := factory(account)
	require.NoError(t, err)
	require.NotNil(t, client)

	// T-Invest refuses rather than falling back to the system trust store: a
	// connection that silently trusts the wrong roots is worse than no price.
	tinvest := r.PriceProviders()[tinvestadapter.ProviderName]
	require.NotNil(t, tinvest)
	_, err = tinvest(&entity.Account{ID: "acc-2", Data: map[string]string{"api_key": "t"}})
	assert.Error(t, err, "no root CA means no client")
}

// TestTInvestReachesTheAccountsHost is the one that pins the feature rather
// than its guards: the account's base_url must be where the requests actually
// go. Without it, dropping `BaseURL: baseURL` from the Config passes every
// other test in this file — the errors still behave, and the client quietly
// talks to the live broker instead of the replay server.
func TestTInvestReachesTheAccountsHost(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	tinvest := testRegistry().PriceProviders()[tinvestadapter.ProviderName]
	require.NotNil(t, tinvest)

	p, err := tinvest(&entity.Account{ID: "acc-replay", Data: map[string]string{
		"api_key": "t", "base_url": srv.URL,
	}})
	require.NoError(t, err, "an http replay host needs no trust anchor")

	// Any call that leaves the process will do: the claim under test is where
	// it lands, not what comes back.
	_, _ = p.FetchPrices(context.Background(), []*entity.Asset{{
		ID: "a1", Symbol: "SBER", Market: "moex", Type: entity.AssetTypeStock,
		ExternalRefs: []entity.AssetExternalRef{{
			Source: tinvestadapter.RefSource, Ref: "BBG004730N88", Origin: entity.RefOriginAuto,
		}},
	}})

	assert.NotEmpty(t, got, "the account's base_url never received a request")
}

// TestTInvestBaseURLComesFromTheAccount pins the whole point of data[base_url]:
// an instance can be sent to a local replay of captured responses instead of
// the live broker. The vendor's sandbox is not that — it answers different
// methods — so this field is the only way to exercise the path offline.
func TestTInvestBaseURLComesFromTheAccount(t *testing.T) {
	tinvest := testRegistry().PriceProviders()[tinvestadapter.ProviderName]
	require.NotNil(t, tinvest)

	build := func(data map[string]string) error {
		data["api_key"] = "t"
		_, err := tinvest(&entity.Account{ID: "acc-base", Data: data})
		return err
	}

	// A plaintext replay server presents no certificate, so demanding a trust
	// anchor for it would refuse the one configuration this field exists for.
	assert.NoError(t, build(map[string]string{"base_url": "http://127.0.0.1:8081/rest"}),
		"an http base URL has no certificate to anchor")

	// https keeps the existing rule exactly: the anchor is about TLS, and
	// pointing elsewhere over TLS still needs one.
	assert.ErrorIs(t, build(map[string]string{"base_url": "https://example.invalid/rest"}),
		tinvestadapter.ErrNoRootCA, "https elsewhere still needs an anchor")

	// A malformed value must read as configuration. Without this it is
	// concatenated onto a service path and fails later as something that looks
	// like the broker being down.
	for _, bad := range []string{
		"invest-public-api.tbank.ru/rest", // no scheme
		"ftp://example.invalid",           // wrong scheme
		"https://",                        // no host
		"http://127.0.0.1:8081?x=1",       // a service path cannot follow a query
	} {
		assert.ErrorIs(t, build(map[string]string{"base_url": bad}),
			tinvestadapter.ErrBadBaseURL, "base_url %q must fail as configuration", bad)
	}
}

// TestBrokerSyncerNamesOneBrokerAccount: one token reaches several accounts at
// the broker, and which of them this syncer speaks for is the account's own
// statement. Defaulting to "the first one" would write somebody's other
// portfolio into this account and report success.
func TestBrokerSyncerNamesOneBrokerAccount(t *testing.T) {
	broker := testRegistry().BrokerSyncers()[tinvestadapter.ProviderName]
	require.NotNil(t, broker, "a provider that can read positions must be registered to sync them")

	_, err := broker(&entity.Account{ID: "acc-no-id", Data: map[string]string{
		"api_key": "t", "base_url": "http://127.0.0.1:8081/rest",
	}})
	assert.Error(t, err, "an account naming no broker account must refuse, not pick one")

	syncer, err := broker(&entity.Account{ID: "acc-ok", Data: map[string]string{
		"api_key": "t", "base_url": "http://127.0.0.1:8081/rest", "broker_account_id": "2000123456",
	}})
	require.NoError(t, err)
	require.NotNil(t, syncer)
}

// TestBrokerSyncerHonoursTheAccountsTransport: positions and quotes travel the
// same token to the same host, so the syncer must inherit the base URL and the
// trust anchor the price path already enforces. A second copy of that logic is
// where an anchor silently stops applying to half the calls.
func TestBrokerSyncerHonoursTheAccountsTransport(t *testing.T) {
	broker := testRegistry().BrokerSyncers()[tinvestadapter.ProviderName]
	require.NotNil(t, broker)

	_, err := broker(&entity.Account{ID: "acc-tls", Data: map[string]string{
		"api_key": "t", "broker_account_id": "2000123456",
	}})
	assert.ErrorIs(t, err, tinvestadapter.ErrNoRootCA, "the live gateway still needs its anchor")

	_, err = broker(&entity.Account{ID: "acc-bad-url", Data: map[string]string{
		"api_key": "t", "broker_account_id": "2000123456", "base_url": "ftp://example.invalid",
	}})
	assert.ErrorIs(t, err, tinvestadapter.ErrBadBaseURL, "a malformed host must read as configuration")
}

// TestBrokerAccountListerNeedsNoAccountID is the property that breaks the
// chicken-and-egg: the reader that tells the system which broker accounts exist
// cannot itself require one to be named.
func TestBrokerAccountListerNeedsNoAccountID(t *testing.T) {
	lister := testRegistry().BrokerAccountListers()[tinvestadapter.ProviderName]
	require.NotNil(t, lister, "a provider whose accounts can be discovered must register a lister")

	built, err := lister(&entity.Account{ID: "acc-token", Data: map[string]string{
		"api_key": "t", "base_url": "http://127.0.0.1:8081/rest",
	}})
	require.NoError(t, err, "no broker_account_id, and that is the point")
	require.NotNil(t, built)

	// The transport rules still hold: same host, same token, same anchor as the
	// quotes and the positions.
	_, err = lister(&entity.Account{ID: "acc-tls", Data: map[string]string{"api_key": "t"}})
	assert.ErrorIs(t, err, tinvestadapter.ErrNoRootCA)
}

// TestTransferReadersRideOnWalletAccounts: a transfer reader is chosen from
// the same onchain_lookup accounts as a wallet syncer, so its slug must be one
// an account can name for a wallet, over chains that slug syncs.
func TestTransferReadersRideOnWalletAccounts(t *testing.T) {
	r := testRegistry()
	wallets := r.WalletSyncers()
	require.NotEmpty(t, r.TransferReaders())
	for slug, tp := range r.TransferReaders() {
		wallet, ok := wallets[slug]
		require.True(t, ok, "transfer reader %q has no wallet syncer an account could name", slug)
		assert.Subset(t, wallet.Chains, tp.Chains, slug)
		reader, err := tp.Factory(&entity.Account{Data: map[string]string{"api_key": "k"}})
		require.NoError(t, err)
		assert.NotNil(t, reader)
	}
}

// TestRecordedTransfersCoverTheReaders: a provider that writes transfer events
// must also read them back, or its events are never backfilled.
func TestRecordedTransfersCoverTheReaders(t *testing.T) {
	r := testRegistry()
	recorded := r.RecordedTransfers()
	for slug := range r.TransferReaders() {
		assert.NotNil(t, recorded[slug], slug)
	}
}

// TestMOEXRootBelongsToTheAccount: the exchange's root is optional on the
// account, checked when given, and trusted for that account's client only.
func TestMOEXRootBelongsToTheAccount(t *testing.T) {
	var asked int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	root := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	moex := testRegistry().PriceProviders()[moexadapter.ProviderName]

	_, err := moex(&entity.Account{ID: "plain", Data: map[string]string{}})
	assert.NoError(t, err, "an account may only throttle the feed")
	_, err = moex(&entity.Account{ID: "bad", Data: map[string]string{"root_ca": "not a certificate"}})
	assert.ErrorContains(t, err, "no usable certificate")
	_, err = moex(&entity.Account{ID: "good", Data: map[string]string{"root_ca": root}})
	assert.NoError(t, err)

	rt, err := moexadapter.TLSTransport([]byte(root))
	require.NoError(t, err)
	_, err = moexadapter.NewClient(moexadapter.Config{BaseURL: srv.URL, Transport: rt}).Quotes(t.Context(), moexadapter.VenueStockShares, []string{"SBER"})
	assert.NoError(t, err, "the host was verified and answered")
	_, err = moexadapter.NewClient(moexadapter.Config{BaseURL: srv.URL}).Quotes(t.Context(), moexadapter.VenueStockShares, []string{"SBER"})
	var untrusted *tls.CertificateVerificationError
	assert.ErrorAs(t, err, &untrusted, "no other client trusts it")
	assert.Equal(t, 1, asked)
}

// TestBondReadersAreRegistered: the yields service finds them by interface on
// the price providers, where a changed signature would only make them vanish.
func TestBondReadersAreRegistered(t *testing.T) {
	r := testRegistry()
	broker, err := r.PriceProviders()[tinvestadapter.ProviderName](&entity.Account{ID: "a", Data: map[string]string{
		"api_key": "t", "base_url": "http://127.0.0.1:1",
	}})
	require.NoError(t, err)
	assert.Implements(t, (*marketdata.BondYieldReader)(nil), broker)
	exchange := r.KeylessPriceProviders()[moexadapter.ProviderName]
	assert.Implements(t, (*marketdata.BondYieldReader)(nil), exchange)
	assert.Implements(t, (*marketdata.BondTermReader)(nil), exchange)
}

// TestEveryPriceSourceWatchesItsRequests: health reads a source that keeps no
// record as unknown for good, so a new adapter must keep one.
func TestEveryPriceSourceWatchesItsRequests(t *testing.T) {
	r := testRegistry()
	for slug, p := range r.KeylessPriceProviders() {
		assert.Implements(t, (*entity.TroubleReporter)(nil), p, slug)
	}
	for slug, build := range r.PriceProviders() {
		p, err := build(&entity.Account{ID: "a", Data: map[string]string{"api_key": "k", "base_url": "http://127.0.0.1:1"}})
		require.NoError(t, err, slug)
		assert.Implements(t, (*entity.TroubleReporter)(nil), p, slug)
	}
}

// TestRequestLogFollowsTheCredential: an edit that changes neither key nor root
// keeps the record, and a new root starts one the old failures are not in.
func TestRequestLogFollowsTheCredential(t *testing.T) {
	r := testRegistry()
	account := func(name, root string) *entity.Account {
		return &entity.Account{ID: "a", Name: name, Data: map[string]string{"root_ca": root}}
	}
	slug := moexadapter.ProviderName
	assert.Same(t, r.requestLog(slug, account("old", "")), r.requestLog(slug, account("new", "")))
	assert.Same(t, r.requestLog(slug, nil), r.requestLog(slug, account("no root", "")))
	assert.NotSame(t, r.requestLog(slug, nil), r.requestLog(slug, account("old", "root")))
	assert.NotSame(t, r.requestLog(slug, nil), r.requestLog(cbradapter.ProviderName, nil))
}

// TestWhatAKeyMetStaysWithTheKey: every price source writes to the record of its
// credential, which outlives the client and is not another key's.
func TestWhatAKeyMetStaysWithTheKey(t *testing.T) {
	before := http.DefaultTransport
	http.DefaultTransport = brokenHost{}
	t.Cleanup(func() { http.DefaultTransport = before })
	r := testRegistry()
	for slug, asset := range map[string]*entity.Asset{
		"moex":      {ID: "a", Symbol: "SBER", Type: entity.AssetTypeBond, Market: moexadapter.MarketName},
		"cbr":       {ID: "a", Symbol: "RUB", Type: entity.AssetTypeForex, Market: entity.MarketForex},
		"coingecko": {ID: "a", Symbol: "BTC", Type: entity.AssetTypeCryptocurrency, Market: entity.MarketCrypto},
		"binance": {ID: "a", Symbol: "BTC", Type: entity.AssetTypeCryptocurrency, Market: entity.MarketCrypto,
			ExternalRefs: []entity.AssetExternalRef{{Source: "binance", Ref: "BTCUSDT"}}},
	} {
		t.Run(slug, func(t *testing.T) {
			client := func(key string) marketdata.PriceProvider {
				p, err := r.PriceProviders()[slug](&entity.Account{ID: "a", Data: map[string]string{
					"api_key": key, "rps": "1000", "burst": "100",
				}})
				require.NoError(t, err)
				return p
			}
			failing := func(key string) bool {
				_, failing := client(key).(entity.TroubleReporter).Trouble()
				return failing
			}
			for range 2 {
				_, _ = client("one").FetchPrices(t.Context(), []*entity.Asset{asset})
			}
			assert.True(t, failing("one"), "a client built later knows")
			assert.False(t, failing("two"), "another key does not")
		})
	}
}

type brokenHost struct{}

func (brokenHost) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
}

// TestTInvestRetriesAreTheTokens: the accounts one token reaches, and the price
// role beside them, share one hourly allowance. Retries are requests like any
// other to the token's budget.
func TestTInvestRetriesAreTheTokens(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	t.Cleanup(srv.Close)

	limits := ratelimit.NewRegistry()
	r := New(limits).WithTInvestRetries(1, 2)
	account := func(id, token string) *entity.Account {
		return &entity.Account{ID: id, Data: map[string]string{
			"api_key": token, "base_url": srv.URL, "rps": "1000", "burst": "100", entity.BrokerAccountDataKey: id,
		}}
	}
	for _, a := range []*entity.Account{account("one", "t"), account("two", "t"), account("three", "t")} {
		syncer, err := r.BrokerSyncers()[tinvestadapter.ProviderName](a)
		require.NoError(t, err)
		_, _, err = syncer.SyncBroker(t.Context())
		require.Error(t, err)
	}
	assert.EqualValues(t, 3+2, requests.Load(), "three requests, and two retries for the token")
	var counted int64
	for _, u := range limits.Snapshot() {
		counted += u.Requests
	}
	assert.EqualValues(t, 5, counted, "retries are in the usage record")

	provider, err := r.PriceProviders()[tinvestadapter.ProviderName](account("four", "t"))
	require.NoError(t, err)
	trouble, failing := provider.(entity.TroubleReporter).Trouble()
	assert.True(t, failing, "the price source knows what the broker syncs met")
	assert.Equal(t, 5, trouble.Failed)

	other, err := r.BrokerSyncers()[tinvestadapter.ProviderName](account("other", "u"))
	require.NoError(t, err)
	_, failing = other.(entity.TroubleReporter).Trouble()
	assert.False(t, failing, "another token has its own record")
}
