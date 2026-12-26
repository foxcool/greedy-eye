package coingecko

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// catalogServer serves one /coins/list snapshot and counts how often it is hit.
func catalogServer(t *testing.T, calls *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		assert.Equal(t, "/coins/list", r.URL.Path)
		assert.Equal(t, "true", r.URL.Query().Get("include_platform"))
		_, _ = w.Write([]byte(`[
			{"id":"tether","symbol":"usdt","platforms":{
				"ethereum":"0xdAC17F958D2ee523a2206206994597C13D831ec7",
				"binance-smart-chain":"0x55d398326f99059fF775485246999027B3197955"}},
			{"id":"usd-coin","symbol":"usdc","platforms":{"ethereum":"0xA0b8...","":""}},
			{"id":"catcoin-cash","symbol":"cat","platforms":{
				"binance-smart-chain":"0x59f4f336bf3D0C49dBfbA4A74eBD2A6aCE40539A"}},
			{"id":"cat-inu","symbol":"cat","platforms":{
				"binance-smart-chain":"0xaf8E0Bce56615eDf2810Fab024C307dE352a431F"}}
		]`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func indexAgainst(srv *httptest.Server) *contractIndex {
	client := NewClient(Config{APIKey: "demo-key"})
	client.baseURL = srv.URL
	client.httpClient = srv.Client()
	return newContractIndex(client)
}

// TestContractIndex_ConfirmsAndRejects covers the decision the asset resolver
// depends on: the genuine BSC-USD contract is listed under USDT, an address
// nobody listed is not, and a chain outside the platform map cannot confirm
// anything.
func TestContractIndex_ConfirmsAndRejects(t *testing.T) {
	calls := 0
	idx := indexAgainst(catalogServer(t, &calls))

	coin, found, err := idx.lookup(context.Background(), "bsc", "0x55D398326f99059fF775485246999027B3197955")
	require.NoError(t, err)
	assert.True(t, found, "the real BSC-USD contract is listed")
	assert.Equal(t, coinRef{id: "tether", symbol: "USDT"}, coin,
		"lookup is case-insensitive on the address and carries the coin id")

	_, found, err = idx.lookup(context.Background(), "bsc", "0x1280d5752daf7d2ff4f14b31e5c3b2d02cbc0e1f")
	require.NoError(t, err)
	assert.False(t, found, "a counterfeit contract is listed nowhere")

	_, found, err = idx.lookup(context.Background(), "kusama", "0x55d398326f99059ff775485246999027b3197955")
	require.NoError(t, err)
	assert.False(t, found, "a chain with no CoinGecko platform confirms nothing")

	assert.Equal(t, 1, calls, "the catalog is downloaded once and reused")
}

// TestContractIndex_OneTickerTwoCoinsOnOneChain is the measurement personal-dvgm
// was opened on, kept as a fixture: CoinGecko lists catcoin-cash and cat-inu
// both as "CAT" on bsc. The ticker cannot tell them apart and the id can, which
// is the whole reason the index carries the id.
func TestContractIndex_OneTickerTwoCoinsOnOneChain(t *testing.T) {
	calls := 0
	idx := indexAgainst(catalogServer(t, &calls))

	first, found, err := idx.lookup(context.Background(), "bsc", "0x59f4f336bf3d0c49dbfba4a74ebd2a6ace40539a")
	require.NoError(t, err)
	require.True(t, found)

	second, found, err := idx.lookup(context.Background(), "bsc", "0xaf8e0bce56615edf2810fab024c307de352a431f")
	require.NoError(t, err)
	require.True(t, found)

	assert.Equal(t, first.symbol, second.symbol, "both are published under the same ticker")
	assert.NotEqual(t, first.id, second.id, "and they are different coins")
	assert.Equal(t, "catcoin-cash", first.id)
	assert.Equal(t, "cat-inu", second.id)
}

// TestContractIndex_PropagatesFetchError: an unreachable catalog must surface as
// an error, never as a silent "not listed" — the caller treats the two very
// differently.
func TestContractIndex_PropagatesFetchError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	_, found, err := indexAgainst(srv).lookup(context.Background(), "eth", "0xdac17f958d2ee523a2206206994597c13d831ec7")
	require.Error(t, err)
	assert.False(t, found)
}

// TestContractIndex_FailedLoadIsNotRepeatedPerContract: every new contract of a
// sync asks the index, and a failed load must not cost a request for each.
func TestContractIndex_FailedLoadIsNotRepeatedPerContract(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized} {
		for _, concurrent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d, concurrent %v", status, concurrent), func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.WriteHeader(status)
				}))
				defer srv.Close()
				idx := indexAgainst(srv)

				errs := make([]error, 40)
				var wg sync.WaitGroup
				for i := range errs {
					ask := func() { _, _, errs[i] = idx.lookup(context.Background(), "bsc", fmt.Sprintf("0x%040x", i)) }
					if concurrent {
						wg.Go(ask)
					} else {
						ask()
					}
				}
				wg.Wait()

				for _, err := range errs {
					require.ErrorContains(t, err, fmt.Sprintf("unexpected status %d", status), "a failure is never read as not listed")
					assert.Equal(t, status == http.StatusUnauthorized, errors.Is(err, spend.ErrCredentialRejected))
				}
				assert.EqualValues(t, 1, calls.Load())
			})
		}
	}
}

// TestContractIndex_EmptyListIsAFailure: accepted, it would call every contract
// unlisted for a day, and each would get a market of its own for good.
func TestContractIndex_EmptyListIsAFailure(t *testing.T) {
	for _, body := range []string{`[]`, `null`} {
		t.Run(body, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			idx := indexAgainst(srv)
			for i := range 40 {
				_, _, err := idx.lookup(context.Background(), "bsc", fmt.Sprintf("0x%040x", i))
				require.ErrorContains(t, err, "empty coin list")
			}
			assert.Equal(t, 1, calls)
		})
	}
}

// TestContractIndex_AsksAgainAfterAMinute: a remembered failure ends.
func TestContractIndex_AsksAgainAfterAMinute(t *testing.T) {
	calls := 0
	idx := indexAgainst(catalogServer(t, &calls))
	const listed = "0x55d398326f99059ff775485246999027b3197955"

	idx.failure, idx.failedAt = errors.New("unexpected status 503"), time.Now().Add(-59*time.Second)
	_, _, err := idx.lookup(context.Background(), "bsc", listed)
	require.Error(t, err)
	assert.Zero(t, calls)

	idx.failedAt = time.Now().Add(-61 * time.Second)
	_, found, err := idx.lookup(context.Background(), "bsc", listed)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, 1, calls)
}

// TestContractIndex_CallersOwnFailureIsNotRemembered: a caller that gave up, or
// a request the budget did not let out, says nothing about the provider.
func TestContractIndex_CallersOwnFailureIsNotRemembered(t *testing.T) {
	const listed = "0x55d398326f99059ff775485246999027b3197955"

	t.Run("cancelled mid-request", func(t *testing.T) {
		calls := 0
		catalog := catalogServer(t, &calls)
		ctx, cancel := context.WithCancel(context.Background())
		var asked atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if asked.Add(1) == 1 {
				cancel()
				<-r.Context().Done()
				return
			}
			catalog.Config.Handler.ServeHTTP(w, r)
		}))
		defer srv.Close()
		idx := indexAgainst(srv)

		_, _, err := idx.lookup(ctx, "bsc", listed)
		require.ErrorIs(t, err, context.Canceled)
		_, found, err := idx.lookup(context.Background(), "bsc", listed)
		require.NoError(t, err)
		assert.True(t, found)
	})

	t.Run("held back by the budget", func(t *testing.T) {
		calls := 0
		idx := indexAgainst(catalogServer(t, &calls))
		open := idx.client.httpClient.Transport
		idx.client.httpClient.Transport = refusing{ratelimit.ErrFrozen}

		_, _, err := idx.lookup(context.Background(), "bsc", listed)
		require.ErrorIs(t, err, ratelimit.ErrFrozen)
		idx.client.httpClient.Transport = open
		_, found, err := idx.lookup(context.Background(), "bsc", listed)
		require.NoError(t, err)
		assert.True(t, found)
	})
}

// refusing is a rate budget that lets nothing out.
type refusing struct{ err error }

func (r refusing) RoundTrip(*http.Request) (*http.Response, error) { return nil, r.err }

// TestFetchPrices_CuratedMapSkipsPerContractMarket: a per-contract row carries a
// well-known ticker but is not the global asset, so the curated symbol map must
// not price it — that is how a counterfeit USDT was valued as real USDT
// (personal-c3b).
func TestFetchPrices_CuratedMapSkipsPerContractMarket(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	client := NewClient(Config{APIKey: "demo-key"})
	client.baseURL = srv.URL
	client.httpClient = srv.Client()
	p := NewProvider(client)

	fake := &entity.Asset{
		ID:     "id-fake",
		Symbol: "USDT",
		Market: entity.ContractMarket("bsc", "0x1280d5752daf7d2ff4f14b31e5c3b2d02cbc0e1f"),
		Type:   entity.AssetTypeCryptocurrency,
	}
	prices, err := p.FetchPrices(context.Background(), []*entity.Asset{fake})
	require.NoError(t, err)
	assert.Empty(t, prices)
	assert.Zero(t, calls, "no coin-ID lookup may be issued for a per-contract row")
}

// TestPlatformAddress: one predicate decides both whether an asset is asked
// about and what is sent, so the two cannot disagree again.
func TestPlatformAddress(t *testing.T) {
	evm := "0x" + strings.Repeat("Ab", 20)
	cases := []struct {
		name, platform, in, want string
		ok                       bool
	}{
		{"evm as is", "ethereum", evm, evm, true},
		{"evm rejects base58", "base", "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", "", false},
		{"evm rejects garbage", "ethereum", "0xZZ", "", false},
		{"solana mint as is, case kept", "solana", "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", true},
		{"solana rejects evm", "solana", evm, "", false},
		{"solana rejects non-base58", "solana", "0OIl" + strings.Repeat("1", 40), "", false},
		{"ton raw to bounceable", "the-open-network", "0:b113a994b5024a16719f69139328eb759596c38a25f59028b146fecdc3621dfe", "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs", true},
		{"ton raw upper hex", "the-open-network", "0:B113A994B5024A16719F69139328EB759596C38A25F59028B146FECDC3621DFE", "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs", true},
		{"ton friendly as is", "the-open-network", "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs", "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs", true},
		{"ton rejects short hash", "the-open-network", "0:b113", "", false},
		{"ton rejects garbage", "the-open-network", "not-a-ton-address", "", false},
		{"unknown platform", "kusama", evm, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := platformAddress(c.platform, c.in)
			assert.Equal(t, c.ok, ok)
			assert.Equal(t, c.want, got)
		})
	}
}
