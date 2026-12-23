//go:build integration

package postgres

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/tonapi"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

// TestSetAssetVerdict_SourcePrecedence walks every pair of sources: a write
// lands over its own rank or lower, user:* > provider:* > heuristic.
func TestSetAssetVerdict_SourcePrecedence(t *testing.T) {
	pool := getTestPool(t)
	ctx := t.Context()
	s := NewMarketDataStore(pool)

	rank := map[string]int{"heuristic": 0, "provider:tonapi": 1, "user:u1": 2}
	sources := []string{"heuristic", "provider:tonapi", "user:u1"}
	for _, existing := range sources {
		for _, incoming := range sources {
			t.Run(existing+" then "+incoming, func(t *testing.T) {
				a, err := s.CreateAsset(ctx, &entity.Asset{
					Symbol: "P" + strings.NewReplacer(":", "", "-", "").Replace(existing+incoming),
					Name:   "precedence", Type: entity.AssetTypeCryptocurrency, Market: "crypto",
				})
				require.NoError(t, err)
				written, err := s.SetAssetVerdict(ctx, a.ID, "scam", nil, nil, existing)
				require.NoError(t, err)
				require.True(t, written, "an unjudged row takes any source")

				written, err = s.SetAssetVerdict(ctx, a.ID, "legit", nil, nil, incoming)
				require.NoError(t, err)

				want := rank[incoming] >= rank[existing]
				assert.Equal(t, want, written)
				got, err := s.GetAsset(ctx, a.ID)
				require.NoError(t, err)
				if want {
					assert.Equal(t, incoming, got.VerdictSource)
					assert.Equal(t, "legit", got.IdentityVerdict)
				} else {
					assert.Equal(t, existing, got.VerdictSource)
					assert.Equal(t, "scam", got.IdentityVerdict)
				}
			})
		}
	}

	t.Run("a retraction replaces only the named source", func(t *testing.T) {
		for source, want := range map[string]bool{"provider:tonapi": true, "provider:other": false, "user:u1": false, "heuristic": false} {
			a, err := s.CreateAsset(ctx, &entity.Asset{
				Symbol: "R" + strings.NewReplacer(":", "").Replace(source),
				Name:   "retract", Type: entity.AssetTypeCryptocurrency, Market: "crypto",
			})
			require.NoError(t, err)
			_, err = s.SetAssetVerdict(ctx, a.ID, "scam", nil, nil, source)
			require.NoError(t, err)

			written, err := s.RetractAssetVerdict(ctx, a.ID, "provider:tonapi", "legit", nil, nil, "heuristic")
			require.NoError(t, err)
			assert.Equal(t, want, written, source)
		}
	})
}

// TestSetAssetVerdict_ProviderNeedsOneContract: the store re-checks in the
// write that the asset is one contract, so a contract bound by a concurrent
// sync after the handler's own check still keeps the provider verdict off.
func TestSetAssetVerdict_ProviderNeedsOneContract(t *testing.T) {
	pool := getTestPool(t)
	ctx := t.Context()
	s := NewMarketDataStore(pool)

	cases := map[string][]*entity.AssetExternalRef{
		"one contract":           {{Source: "onchain:ton", Ref: "0:a1"}},
		"two contracts":          {{Source: "onchain:ton", Ref: "0:a2"}, {Source: "onchain:eth", Ref: "0xa2"}},
		"contract and a coin id": {{Source: "onchain:ton", Ref: "0:a3"}, {Source: "coingecko", Ref: "a3-coin"}},
	}
	want := map[string]bool{"one contract": true, "two contracts": false, "contract and a coin id": false}
	i := 0
	for name, refs := range cases {
		i++
		a, err := s.CreateAsset(ctx, &entity.Asset{Symbol: "ONE" + string(rune('A'+i)), Name: name,
			Type: entity.AssetTypeCryptocurrency, Market: "crypto"})
		require.NoError(t, err)
		for _, r := range refs {
			r.AssetID = a.ID
			_, err := s.CreateAssetExternalRef(ctx, r)
			require.NoError(t, err)
		}
		written, err := s.SetAssetVerdict(ctx, a.ID, "scam", nil, nil, "provider:tonapi")
		require.NoError(t, err)
		assert.Equal(t, want[name], written, name)

		written, err = s.SetAssetVerdict(ctx, a.ID, "legit", nil, nil, "heuristic")
		require.NoError(t, err)
		assert.Equal(t, !want[name], written, "%s: only a provider write is held to one contract", name)
	}
}

// TestRescoreAssets_LeavesAProviderVerdict: the nightly pass writes the
// heuristic and must not bring a provider's explicit word down.
func TestRescoreAssets_LeavesAProviderVerdict(t *testing.T) {
	pool := getTestPool(t)
	ctx := t.Context()
	s := NewMarketDataStore(pool)
	a, err := s.CreateAsset(ctx, &entity.Asset{Symbol: "BTC", Name: "Bitcoin", Type: entity.AssetTypeCryptocurrency, Market: "crypto"})
	require.NoError(t, err)
	_, err = s.SetAssetVerdict(ctx, a.ID, "scam", nil, nil, "provider:tonapi")
	require.NoError(t, err)

	_, err = marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).RescoreAssets(ctx)
	require.NoError(t, err)

	got, err := s.GetAsset(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "scam", got.IdentityVerdict)
	assert.Equal(t, "provider:tonapi", got.VerdictSource)
}

const tonTestAddress = "EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N"

// tonFixture is a wallet account synced through the real TonAPI adapter
// against a stub serving whatever jettons body the test sets.
type tonFixture struct {
	t       *testing.T
	store   *PortfolioStore
	md      *marketdata.Handler
	mdStore *MarketDataStore
	h       *portfolio.Handler
	account *entity.Account
	user    *entity.User
	jettons atomic.Value // string
	logs    *syncBuffer
}

// syncBuffer is a log sink safe for the handler's concurrent writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// rewriteTo sends every request to the stub, keeping the path.
type rewriteTo struct{ base *url.URL }

func (r rewriteTo) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.base.Scheme, r.base.Host
	return http.DefaultTransport.RoundTrip(req)
}

func newTonFixture(t *testing.T) *tonFixture {
	t.Helper()
	pool := getTestPool(t)
	f := &tonFixture{t: t, store: NewPortfolioStore(pool), mdStore: NewMarketDataStore(pool), logs: &syncBuffer{}}
	f.jettons.Store(`{"balances":[]}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/jettons") {
			_, _ = w.Write([]byte(f.jettons.Load().(string)))
			return
		}
		_, _ = w.Write([]byte(`{"balance":0,"status":"active"}`))
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	require.NoError(t, err)

	f.md = marketdata.NewHandler(f.mdStore, slog.New(slog.NewTextHandler(f.logs, nil)))
	f.user = createTestUser(t, NewUserStore(pool))
	f.account, err = f.store.CreateAccount(t.Context(), &entity.Account{
		UserID: f.user.ID, Name: "ton", Type: entity.AccountTypeWallet,
		Data: map[string]string{"address": tonTestAddress, "chain": "ton"},
	})
	require.NoError(t, err)

	client := tonapi.NewClient(tonapi.Config{Transport: rewriteTo{base: base}})
	f.h = portfolio.NewHandler(f.store, slog.New(slog.DiscardHandler)).
		WithMarketDataClient(f.md).
		WithWalletSyncer(tonapi.NewWalletSyncer(client))
	return f
}

// jetton renders one balance of the tonapi jettons response.
func jetton(address, symbol, verification string, isScam bool) string {
	scam := "false"
	if isScam {
		scam = "true"
	}
	return `{"balance":"1000000000","wallet_address":{"is_scam":` + scam + `},` +
		`"jetton":{"address":"` + address + `","name":"` + symbol + `","symbol":"` + symbol +
		`","decimals":9,"verification":"` + verification + `"}}`
}

func (f *tonFixture) sync(jettons ...string) {
	f.t.Helper()
	f.jettons.Store(`{"balances":[` + strings.Join(jettons, ",") + `]}`)
	resp, err := f.h.SyncAccount(middleware.ContextWithUser(f.t.Context(), f.user),
		connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: f.account.ID}))
	require.NoError(f.t, err)
	require.Empty(f.t, resp.Msg.Errors)
}

type tonState struct {
	assetID        string
	verdict        string
	verdictSource  string
	excluded       bool
	excludedSource string
}

// state reads the asset bound to a jetton and this account's holding of it.
func (f *tonFixture) state(address string) tonState {
	f.t.Helper()
	var st tonState
	var source *string
	require.NoError(f.t, f.store.pool.QueryRow(f.t.Context(), `
		SELECT a.id, a.identity_verdict, a.verdict_source, h.excluded, h.excluded_source
		FROM asset_external_refs r
		JOIN assets a ON a.id = r.asset_id
		JOIN holdings h ON h.asset_id = a.id AND h.account_id = $2
		WHERE r.source = 'onchain:ton' AND r.ref = $1 AND r.released_at IS NULL`,
		address, f.account.ID).Scan(&st.assetID, &st.verdict, &source, &st.excluded, &st.excludedSource))
	if source != nil {
		st.verdictSource = *source
	}
	return st
}

// TestTonSync_BlacklistIsAProviderVerdict: a blacklisted jetton is no longer
// dropped. It lands in the catalogue with the provider's verdict and stays
// visible in quarantine; the next sync without the flag hands the verdict back
// to the scorer and the holding returns to the sum.
func TestTonSync_BlacklistIsAProviderVerdict(t *testing.T) {
	f := newTonFixture(t)

	f.sync(jetton("0:b1", "GRAM", "blacklist", false))
	st := f.state("0:b1")
	assert.Equal(t, "scam", st.verdict)
	assert.Equal(t, "provider:tonapi", st.verdictSource)
	assert.True(t, st.excluded, "a blacklisted position is quarantined, not dropped")
	assert.Equal(t, "quarantine", st.excludedSource)

	f.sync(jetton("0:b1", "GRAM", "none", false))
	st = f.state("0:b1")
	assert.Equal(t, "heuristic", st.verdictSource, "the provider's silence retracts its verdict")
	assert.NotEqual(t, "scam", st.verdict)
	assert.False(t, st.excluded)
}

// TestTonSync_BlacklistDowngradedOnAMultiContractAsset: a jetton bound to an
// asset that spans more than one contract cannot condemn the asset; the flag
// is weighed by the scorer instead, and the log names the downgrade.
func TestTonSync_BlacklistDowngradedOnAMultiContractAsset(t *testing.T) {
	f := newTonFixture(t)
	ctx := t.Context()

	shared, err := f.mdStore.CreateAsset(ctx, &entity.Asset{Symbol: "USDT", Name: "Tether", Type: entity.AssetTypeCryptocurrency, Market: "crypto"})
	require.NoError(t, err)
	for source, ref := range map[string]string{"onchain:ton": "0:e968", "onchain:eth": "0xdac17f958d2ee523a2206206994597c13d831ec7"} {
		_, err := f.mdStore.CreateAssetExternalRef(ctx, &entity.AssetExternalRef{AssetID: shared.ID, Source: source, Ref: ref})
		require.NoError(t, err)
	}

	f.sync(jetton("0:e968", "USDT", "blacklist", false))
	st := f.state("0:e968")
	assert.Equal(t, shared.ID, st.assetID)
	assert.NotContains(t, st.verdictSource, "provider:")
	assert.Contains(t, f.logs.String(), "provider flag downgraded")
}

// TestRescore_RetractsAProviderVerdictThatLostItsContract: a second contract
// bound to a blacklisted asset takes the ground from under the provider's
// verdict. The rescore retracts it, and the holding is back in the list at
// once, with no sync of that provider in between.
func TestRescore_RetractsAProviderVerdictThatLostItsContract(t *testing.T) {
	f := newTonFixture(t)
	ctx := t.Context()
	f.sync(jetton("0:b7", "GRAM", "blacklist", false))
	st := f.state("0:b7")
	require.Equal(t, "provider:tonapi", st.verdictSource)

	listed := func() bool {
		resp, err := f.h.ListHoldings(middleware.ContextWithUser(ctx, f.user),
			connect.NewRequest(&apiv1.ListHoldingsRequest{AssetId: &st.assetID}))
		require.NoError(t, err)
		require.Len(t, resp.Msg.Holdings, 1)
		return resp.Msg.Holdings[0].Excluded
	}

	_, err := f.md.RescoreAssets(ctx)
	require.NoError(t, err)
	require.Equal(t, "provider:tonapi", f.state("0:b7").verdictSource, "still one contract: the verdict stands")
	require.True(t, listed())

	_, err = f.mdStore.CreateAssetExternalRef(ctx, &entity.AssetExternalRef{AssetID: st.assetID, Source: "onchain:eth", Ref: "0xb7"})
	require.NoError(t, err)
	_, err = f.md.RescoreAssets(ctx)
	require.NoError(t, err)

	after := f.state("0:b7")
	assert.Equal(t, "heuristic", after.verdictSource)
	assert.NotEqual(t, "scam", after.verdict)
	assert.True(t, after.excluded, "the stored flag waits for the next sync")
	assert.False(t, listed(), "the list does not")
}

// TestTonSync_HolderFlagExcludesOnlyThatHolding: is_scam flags the holder's
// jetton wallet, not the jetton. The holding is excluded under the provider's
// name, and the asset's verdict is what the scorer alone made of it.
func TestTonSync_HolderFlagExcludesOnlyThatHolding(t *testing.T) {
	f := newTonFixture(t)

	f.sync(jetton("0:f2", "FAKE", "none", false))
	before := f.state("0:f2")
	require.False(t, before.excluded)

	f.sync(jetton("0:f2", "FAKE", "none", true))
	st := f.state("0:f2")
	assert.True(t, st.excluded)
	assert.Equal(t, "provider", st.excludedSource)
	assert.Equal(t, before.verdict, st.verdict, "the jetton's verdict is untouched")
	assert.Equal(t, before.verdictSource, st.verdictSource)

	f.sync(jetton("0:f2", "FAKE", "none", false))
	assert.False(t, f.state("0:f2").excluded, "the flag gone, the exclusion goes with it")
}
