//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRanking is a ranking source and its only ranker.
type fakeRanking struct {
	coins []entity.RankedCoin
	err   error
	asked []int
}

func (f *fakeRanking) MarketRankersFor(context.Context, string) ([]entity.MarketRanker, error) {
	return []entity.MarketRanker{f}, nil
}

func (f *fakeRanking) TopByMarketCap(_ context.Context, n int) (entity.MarketRanking, error) {
	f.asked = append(f.asked, n)
	return entity.MarketRanking{Source: entity.SourceCoinGecko, Coins: f.coins}, f.err
}

func (f *fakeRanking) RankedCoinID(*entity.Asset) (string, bool) { return "", false }

func ranked(symbol, coinID string) entity.RankedCoin {
	return entity.RankedCoin{Symbol: symbol, CoinID: coinID, Name: "Name of " + coinID}
}

func syncCtx() context.Context { return middleware.WithSyncAuthority(context.Background()) }

func referenceRow(t *testing.T, s *MarketDataStore, symbol, market string, typ entity.AssetType) *entity.Asset {
	t.Helper()
	a, err := s.CreateAsset(context.Background(), &entity.Asset{Symbol: symbol, Name: symbol, Market: market, Type: typ})
	require.NoError(t, err)
	return a
}

// catalogueState is every asset and coin-id ref, timestamps included, so an
// unchanged catalogue compares equal and any write does not.
func catalogueState(t *testing.T) []string {
	t.Helper()
	rows, err := testDB.Pool.Query(context.Background(), `
		SELECT 'asset ' || to_jsonb(a)::text FROM assets a
		UNION ALL SELECT 'ref ' || to_jsonb(r)::text FROM asset_external_refs r
		ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}

// coinOwner is the asset a coin id is bound to, "" when it is bound to none.
func coinOwner(t *testing.T, s *MarketDataStore, coinID string) string {
	t.Helper()
	id, err := s.FindAssetIDByExternalRef(context.Background(), entity.SourceCoinGecko, coinID)
	if errors.Is(err, store.ErrNotFound) {
		return ""
	}
	require.NoError(t, err)
	return id
}

func globalRows(t *testing.T, s *MarketDataStore, symbol string) []*entity.Asset {
	t.Helper()
	rows, err := s.FindAssetsInNamespace(context.Background(), symbol, []string{entity.MarketCrypto})
	require.NoError(t, err)
	return rows
}

func TestReferenceCatalogue_AdoptsCreatesAndReports(t *testing.T) {
	s := NewMarketDataStore(getTestPool(t))
	btc := referenceRow(t, s, "BTC", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	usdt1 := referenceRow(t, s, "USDT", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	usdt2 := referenceRow(t, s, "USDT", entity.MarketCrypto, entity.AssetTypeForex)

	src := &fakeRanking{coins: []entity.RankedCoin{
		ranked("BTC", "bitcoin"), ranked("ETH", "ethereum"), ranked("USDT", "tether"),
	}}
	h := marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).WithReferenceRanking(src)

	report, err := h.SyncReferenceCatalogue(syncCtx())
	require.NoError(t, err)
	assert.Equal(t, []int{100}, src.asked, "one page of the top 100")
	assert.Equal(t, 1, report.Adopted)
	assert.Equal(t, 1, report.Created)
	assert.Equal(t, 1, report.MergeCandidates())
	require.Len(t, report.Conflicts, 1)
	assert.Equal(t, marketdata.ReferenceSeveralRows, report.Conflicts[0].Reason)
	assert.ElementsMatch(t, []string{usdt1.ID, usdt2.ID}, report.Conflicts[0].AssetIDs)

	assert.Equal(t, btc.ID, coinOwner(t, s, "bitcoin"))
	assert.Len(t, globalRows(t, s, "BTC"), 1)
	eth := globalRows(t, s, "ETH")
	require.Len(t, eth, 1)
	assert.Equal(t, eth[0].ID, coinOwner(t, s, "ethereum"))
	assert.Equal(t, "Name of ethereum", eth[0].Name)
	assert.Equal(t, entity.AssetTypeCryptocurrency, eth[0].Type)
	assert.Empty(t, coinOwner(t, s, "tether"))
	assert.Len(t, globalRows(t, s, "USDT"), 2)

	before := catalogueState(t)
	report, err = h.SyncReferenceCatalogue(syncCtx())
	require.NoError(t, err)
	assert.Equal(t, 2, report.Held)
	assert.Zero(t, report.Adopted+report.Created)
	assert.Equal(t, before, catalogueState(t), "a second run changes nothing")

	src.coins = []entity.RankedCoin{ranked("ETH", "ethereum")}
	_, err = h.SyncReferenceCatalogue(syncCtx())
	require.NoError(t, err)
	assert.Equal(t, before, catalogueState(t), "a coin that left the top keeps its row and binding")
}

// Every coin here is left to an admin: the reason is reported with the rows
// involved, and the catalogue stays as it was.
func TestReferenceCatalogue_Conflicts(t *testing.T) {
	const crypto = entity.AssetTypeCryptocurrency
	coin := []entity.RankedCoin{ranked("HYPE", "hyperliquid")}
	row := func(t *testing.T, s *MarketDataStore) *entity.Asset {
		return referenceRow(t, s, "HYPE", entity.MarketCrypto, crypto)
	}
	verdict := func(t *testing.T, s *MarketDataStore, a *entity.Asset, v string) {
		written, err := s.SetAssetVerdict(context.Background(), a.ID, v, nil, nil, "heuristic")
		require.NoError(t, err)
		require.True(t, written)
	}
	quarantinedAs := func(v string) func(*testing.T, *MarketDataStore) []string {
		return func(t *testing.T, s *MarketDataStore) []string {
			a := row(t, s)
			verdict(t, s, a, v)
			return []string{a.ID}
		}
	}

	tests := []struct {
		name    string
		coins   []entity.RankedCoin
		curated map[string]string
		setup   func(*testing.T, *MarketDataStore) (involved []string)
		reason  marketdata.ReferenceConflictReason
		merge   bool
	}{
		{name: "the row is bound to another coin", coins: coin, setup: func(t *testing.T, s *MarketDataStore) []string {
			a := row(t, s)
			bindRef(t, s, a.ID, entity.SourceCoinGecko, "another-hype")
			return []string{a.ID}
		}, reason: marketdata.ReferenceOtherCoinID, merge: true},
		{name: "the row is a scam", coins: coin, setup: quarantinedAs("scam"), reason: marketdata.ReferenceQuarantined},
		{name: "the row is an impersonation", coins: coin, setup: quarantinedAs("impersonation"), reason: marketdata.ReferenceQuarantined},
		{name: "the bound row was judged a scam later", coins: coin, setup: func(t *testing.T, s *MarketDataStore) []string {
			a := row(t, s)
			bindRef(t, s, a.ID, entity.SourceCoinGecko, "hyperliquid")
			verdict(t, s, a, "scam")
			return []string{a.ID}
		}, reason: marketdata.ReferenceQuarantined},
		{name: "a twin appeared beside the bound row", coins: coin, setup: func(t *testing.T, s *MarketDataStore) []string {
			a := row(t, s)
			bindRef(t, s, a.ID, entity.SourceCoinGecko, "hyperliquid")
			return []string{a.ID, referenceRow(t, s, "HYPE", entity.MarketCrypto, entity.AssetTypeForex).ID}
		}, reason: marketdata.ReferenceSeveralRows, merge: true},
		{name: "two ranked coins share the ticker of one row",
			coins: []entity.RankedCoin{ranked("HYPE", "hyperliquid"), ranked("hype", "hype-two")},
			setup: func(t *testing.T, s *MarketDataStore) []string { return []string{row(t, s).ID} }, reason: marketdata.ReferenceSharedTicker},
		{name: "two ranked coins share a ticker nobody has",
			coins: []entity.RankedCoin{ranked("HYPE", "hyperliquid"), ranked("hype", "hype-two")},
			setup: func(*testing.T, *MarketDataStore) []string { return nil }, reason: marketdata.ReferenceSharedTicker},
		{name: "the curated list names another coin", coins: coin, curated: map[string]string{"HYPE": "curated-hype"},
			setup: func(t *testing.T, s *MarketDataStore) []string { return []string{row(t, s).ID} }, reason: marketdata.ReferenceCuratedOther},
		{name: "a currency has the ticker", coins: coin, setup: func(t *testing.T, s *MarketDataStore) []string {
			return []string{referenceRow(t, s, "HYPE", entity.MarketForex, entity.AssetTypeForex).ID}
		}, reason: marketdata.ReferenceCurrency},
		{name: "a currency sits on the crypto market", coins: coin, setup: func(t *testing.T, s *MarketDataStore) []string {
			return []string{referenceRow(t, s, "HYPE", entity.MarketCrypto, entity.AssetTypeForex).ID}
		}, reason: marketdata.ReferenceCurrency},
		{name: "an admin removed the id", coins: coin, setup: func(t *testing.T, s *MarketDataStore) []string {
			a := row(t, s)
			ref := bindRef(t, s, a.ID, entity.SourceCoinGecko, "hyperliquid")
			require.NoError(t, s.DeleteAssetExternalRef(context.Background(), a.ID, ref.ID, "admin-1"))
			return []string{a.ID}
		}, reason: marketdata.ReferenceReleased},
		{name: "a coin without a ticker", coins: []entity.RankedCoin{ranked(" ", "nameless")},
			setup: func(*testing.T, *MarketDataStore) []string { return nil }, reason: marketdata.ReferenceUnnamed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMarketDataStore(getTestPool(t))
			involved := tt.setup(t, s)
			before := catalogueState(t)

			report, err := marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).
				WithCuratedCoinIDs(tt.curated).
				WithReferenceRanking(&fakeRanking{coins: tt.coins}).
				SyncReferenceCatalogue(syncCtx())
			require.NoError(t, err)

			require.Len(t, report.Conflicts, len(tt.coins), "every coin is reported")
			for _, c := range report.Conflicts {
				assert.Equal(t, tt.reason, c.Reason)
				assert.ElementsMatch(t, involved, c.AssetIDs)
				assert.Equal(t, tt.merge, c.MergeCandidate())
			}
			assert.Equal(t, before, catalogueState(t))
		})
	}
}

// Beside a bound row, a row bound to a coin of its own is another coin and a
// quarantined one is already judged: neither is worth a daily report.
func TestReferenceCatalogue_SettledTwinsAreNotReported(t *testing.T) {
	s := NewMarketDataStore(getTestPool(t))
	bound := referenceRow(t, s, "HYPE", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	bindRef(t, s, bound.ID, entity.SourceCoinGecko, "hyperliquid")
	other := referenceRow(t, s, "HYPE", entity.MarketCrypto, entity.AssetTypeForex)
	bindRef(t, s, other.ID, entity.SourceCoinGecko, "another-hype")
	fake := referenceRow(t, s, "HYPE", entity.MarketCrypto, entity.AssetTypeFund)
	_, err := s.SetAssetVerdict(context.Background(), fake.ID, "scam", nil, nil, "heuristic")
	require.NoError(t, err)

	report, err := marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).
		WithReferenceRanking(&fakeRanking{coins: []entity.RankedCoin{ranked("HYPE", "hyperliquid")}}).
		SyncReferenceCatalogue(syncCtx())
	require.NoError(t, err)
	assert.Equal(t, 1, report.Held)
	assert.Empty(t, report.Conflicts)
}

func TestReferenceCatalogue_ProviderDownChangesNothing(t *testing.T) {
	s := NewMarketDataStore(getTestPool(t))
	referenceRow(t, s, "BTC", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	before := catalogueState(t)

	// A ranking beside the error: what a failed read returns is not used.
	src := &fakeRanking{coins: []entity.RankedCoin{ranked("BTC", "bitcoin")}, err: errors.New("provider down")}
	h := marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).WithReferenceRanking(src)
	_, err := h.SyncReferenceCatalogue(syncCtx())
	require.ErrorContains(t, err, "provider down")
	assert.Equal(t, before, catalogueState(t))

	src.err = nil
	report, err := h.SyncReferenceCatalogue(syncCtx())
	require.NoError(t, err)
	assert.Equal(t, 1, report.Adopted, "the next run does the work")
}

func TestReferenceCatalogue_NeedsSyncOrAdmin(t *testing.T) {
	s := NewMarketDataStore(getTestPool(t))
	h := marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).
		WithReferenceRanking(&fakeRanking{coins: []entity.RankedCoin{ranked("BTC", "bitcoin")}})

	_, err := h.SyncReferenceCatalogue(middleware.ContextWithUser(context.Background(), &entity.User{ID: "u1"}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.Empty(t, catalogueState(t))
}

// The whole path against a fake feed: a ranked coin the curated list does not
// know is priced through its binding, a contract row with its ticker is not,
// and a curated coin nobody bound keeps its price.
func TestReferenceCatalogue_PricesByBinding(t *testing.T) {
	require.NotContains(t, coingecko.CuratedCoinIDs(), "HYPE", "the coin must be outside the curated list")

	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/coins/markets" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		ids := strings.Split(r.URL.Query().Get("ids"), ",")
		ranking := ids[0] == ""
		out := []map[string]any{}
		for _, c := range []map[string]any{
			{"id": "hyperliquid", "symbol": "hype", "name": "Hyperliquid", "current_price": 40, "total_volume": 9e8, "market_cap": 1e10, "market_cap_rank": 12},
			{"id": "bitcoin", "symbol": "btc", "name": "Bitcoin", "current_price": 90000, "total_volume": 9e10, "market_cap": 1e12},
		} {
			// Bitcoin is unranked here, so the job never binds it.
			if ranking || slices.Contains(ids, c["id"].(string)) {
				out = append(out, c)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(feed.Close)

	s := NewMarketDataStore(getTestPool(t))
	btc := referenceRow(t, s, "BTC", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	lookalike := referenceRow(t, s, "HYPE", entity.ContractMarket("eth", "0xdead"), entity.AssetTypeCryptocurrency)

	provider := coingecko.NewProvider(coingecko.NewClient(coingecko.Config{BaseURL: feed.URL}))
	h := marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).
		WithProvider(coingecko.ProviderName, provider).
		WithReferenceRanking(providerRanking{provider})

	report, err := h.SyncReferenceCatalogue(syncCtx())
	require.NoError(t, err)
	require.Equal(t, 1, report.Created)
	require.Empty(t, coinOwner(t, s, "bitcoin"))

	resp, err := h.FetchExternalPrices(syncCtx(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(t, err)
	require.Empty(t, resp.Msg.Errors)

	hype, err := s.GetLatestPrice(context.Background(), coinOwner(t, s, "hyperliquid"), "", "")
	require.NoError(t, err)
	assert.Equal(t, "4000000000", hype.Last.String())
	unbound, err := s.GetLatestPrice(context.Background(), btc.ID, "", "")
	require.NoError(t, err, "the curated list still prices what the job has not bound")
	assert.Equal(t, "9000000000000", unbound.Last.String())
	_, err = s.GetLatestPrice(context.Background(), lookalike.ID, "", "")
	assert.ErrorIs(t, err, store.ErrNotFound, "a contract row with the ticker is not the coin")
}

// A ticker does not say which coin a contract is. The row is judged by its
// contracts, against the real adapter's catalogue: one download serves the run,
// a stranger's or an unknown contract leaves the row unbound, a deployment on
// another chain does not, and a catalogue that was down is asked again next run.
func TestReferenceCatalogue_ChecksContracts(t *testing.T) {
	const (
		mainETH  = "0x7Fc66500c84A76Ad7e9c93437bFc5Ac33E2DDaE9"
		mainBase = "0x63706e401c06ac8513145b7687A14804d17f814b"
		small    = "0x59f4f336bf3d0c49dbfba4a74ebd2a6ace40539a"
		unknown  = "0xaf8e0bce56615edf2810fab024c307de352a431f"
	)
	downloads, down := 0, false
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/coins/list" {
			http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
			return
		}
		downloads++
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "hyperliquid", "symbol": "hype", "platforms": map[string]string{"ethereum": strings.ToLower(mainETH), "base": strings.ToLower(mainBase)}},
			{"id": "small-hype", "symbol": "hype", "platforms": map[string]string{"binance-smart-chain": small}},
		})
	}))
	t.Cleanup(feed.Close)

	type contract struct{ chain, address string }
	handler := func(s *MarketDataStore) *marketdata.Handler {
		provider := coingecko.NewProvider(coingecko.NewClient(coingecko.Config{BaseURL: feed.URL}))
		return marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).
			WithProvider(coingecko.ProviderName, provider).
			WithReferenceRanking(&fakeRanking{coins: []entity.RankedCoin{ranked("HYPE", "hyperliquid")}})
	}
	setup := func(t *testing.T, contracts ...contract) (*MarketDataStore, *entity.Asset, *marketdata.Handler) {
		downloads, down = 0, false
		s := NewMarketDataStore(getTestPool(t))
		row := referenceRow(t, s, "HYPE", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
		for _, c := range contracts {
			bindRef(t, s, row.ID, entity.OnchainSource(c.chain), c.address)
		}
		return s, row, handler(s)
	}
	conflict := func(t *testing.T, h *marketdata.Handler, reason marketdata.ReferenceConflictReason, assetID string) {
		t.Helper()
		before := catalogueState(t)
		report, err := h.SyncReferenceCatalogue(syncCtx())
		require.NoError(t, err)
		require.Len(t, report.Conflicts, 1)
		assert.Equal(t, reason, report.Conflicts[0].Reason)
		assert.Equal(t, []string{assetID}, report.Conflicts[0].AssetIDs)
		assert.NotEmpty(t, report.Conflicts[0].Contracts)
		assert.False(t, report.Conflicts[0].MergeCandidate())
		assert.Equal(t, before, catalogueState(t), "nothing is written")
	}

	t.Run("the coin's deployments on two chains", func(t *testing.T) {
		s, row, h := setup(t, contract{"eth", mainETH}, contract{"base", mainBase})
		report, err := h.SyncReferenceCatalogue(syncCtx())
		require.NoError(t, err)
		assert.Equal(t, 1, report.Adopted)
		assert.Equal(t, row.ID, coinOwner(t, s, "hyperliquid"))
		assert.Equal(t, 1, downloads)
	})
	t.Run("another coin's contract", func(t *testing.T) {
		_, row, h := setup(t, contract{"bsc", small})
		conflict(t, h, marketdata.ReferenceContractOther, row.ID)
	})
	t.Run("a contract nobody lists", func(t *testing.T) {
		_, row, h := setup(t, contract{"bsc", unknown})
		conflict(t, h, marketdata.ReferenceContractUnlisted, row.ID)
	})
	t.Run("the catalogue is down, then back", func(t *testing.T) {
		s, row, h := setup(t, contract{"eth", mainETH}, contract{"base", mainBase})
		down = true
		conflict(t, h, marketdata.ReferenceContractUnchecked, row.ID)
		assert.Equal(t, 1, downloads, "asked once, not once per contract")
		down = false
		conflict(t, h, marketdata.ReferenceContractUnchecked, row.ID)
		assert.Equal(t, 1, downloads, "a failure answers for a minute")
		// A new adapter stands in for the minute having passed.
		report, err := handler(s).SyncReferenceCatalogue(syncCtx())
		require.NoError(t, err)
		assert.Equal(t, 1, report.Adopted)
		assert.Equal(t, row.ID, coinOwner(t, s, "hyperliquid"))
	})
	t.Run("a binding made earlier over another coin's contract", func(t *testing.T) {
		s, row, h := setup(t, contract{"bsc", small})
		bindRef(t, s, row.ID, entity.SourceCoinGecko, "hyperliquid")
		conflict(t, h, marketdata.ReferenceBoundContractOther, row.ID)
		assert.Equal(t, row.ID, coinOwner(t, s, "hyperliquid"), "the binding stays")
	})
	t.Run("a binding made earlier over an unknown contract", func(t *testing.T) {
		s, row, h := setup(t, contract{"bsc", unknown})
		bindRef(t, s, row.ID, entity.SourceCoinGecko, "hyperliquid")
		report, err := h.SyncReferenceCatalogue(syncCtx())
		require.NoError(t, err)
		assert.Equal(t, 1, report.Held)
		assert.Empty(t, report.Conflicts)
	})
}

// providerRanking serves the real adapter as the only ranker.
type providerRanking struct{ p *coingecko.Provider }

func (r providerRanking) MarketRankersFor(context.Context, string) ([]entity.MarketRanker, error) {
	return []entity.MarketRanker{r.p}, nil
}
