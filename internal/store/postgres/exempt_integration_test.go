//go:build integration

package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// brokeProvider is the real adapter with no allowance left to share out.
type brokeProvider struct{ *coingecko.Provider }

func (brokeProvider) AssetBudget(time.Time, time.Duration) (int, bool) { return 0, true }

// A sweep with no budget prices every coin its one by-id request carries, bound
// ones outside the curated list included, and pays for nothing else.
func TestZeroBudgetSweepPricesBoundCoins(t *testing.T) {
	pool := getTestPool(t)
	s := NewMarketDataStore(pool)
	ctx := context.Background()

	bound := referenceRow(t, s, "HYPE", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	bindRef(t, s, bound.ID, entity.SourceCoinGecko, "hyperliquid")
	curated := referenceRow(t, s, "BTC", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	unbound := referenceRow(t, s, "NOID", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	released := referenceRow(t, s, "GONE", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	bindRef(t, s, released.ID, entity.SourceCoinGecko, "gone-coin")
	_, err := pool.Exec(ctx, `UPDATE asset_external_refs SET released_at = NOW(), released_by = 'admin' WHERE asset_id = $1`, released.ID)
	require.NoError(t, err)
	// Priced by its address, whatever id or famous ticker it carries, so it costs a request.
	address := "0x" + strings.Repeat("a1", 20)
	contract := referenceRow(t, s, "USDT", entity.ContractMarket("eth", address), entity.AssetTypeCryptocurrency)
	bindRef(t, s, contract.ID, entity.SourceCoinGecko, "fake-coin")

	var asked []string
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+" "+r.URL.Query().Get("ids"))
		_, _ = fmt.Fprint(w, `[{"id":"hyperliquid","current_price":30},{"id":"bitcoin","current_price":90000}]`)
	}))
	t.Cleanup(feed.Close)
	p := brokeProvider{coingecko.NewProvider(coingecko.NewClient(coingecko.Config{BaseURL: feed.URL}))}
	h := marketdata.NewHandler(s, slog.New(slog.DiscardHandler)).
		WithProvider(coingecko.ProviderName, p).WithRefreshWindow(time.Hour)

	resp, err := h.FetchExternalPrices(syncCtx(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Errors)
	require.Len(t, asked, 1, "one request carries every coin id")
	path, ids, _ := strings.Cut(asked[0], " ")
	assert.Equal(t, "/coins/markets", path)
	assert.ElementsMatch(t, []string{"hyperliquid", "bitcoin"}, strings.Split(ids, ","))

	for _, a := range []*entity.Asset{bound, curated} {
		price, err := s.GetLatestPrice(ctx, a.ID, "", coingecko.ProviderName)
		require.NoError(t, err, a.Symbol)
		assert.True(t, price.Last.IsPositive())
	}

	// The two tiers split the population: nothing in both, nothing in neither.
	refSource, _ := p.BudgetExemptCoinIDs()
	set := &marketdata.BudgetExemptSet{Symbols: p.BudgetExemptSymbols(), CoinIDSource: refSource}
	all := []string{bound.ID, curated.ID, unbound.ID, released.ID, contract.ID}
	free, err := s.ListStalePricingTargets(ctx, marketdata.StalePricingOpts{SourceID: "fresh-source", IDs: all, Exempt: set})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{bound.ID, curated.ID}, assetIDs(free))
	paid, err := s.ListStalePricingTargets(ctx, marketdata.StalePricingOpts{SourceID: "fresh-source", IDs: all, ExcludeExempt: set})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{unbound.ID, released.ID, contract.ID}, assetIDs(paid))
}

// pageStand is a sweep over the real store and adapter with no budget. It
// records the coin ids of each request.
type pageStand struct {
	s     *MarketDataStore
	h     *marketdata.Handler
	pages [][]string
	paths []string
	limit int
}

func newPageStand(t *testing.T) *pageStand {
	t.Helper()
	pool := getTestPool(t)
	st := &pageStand{s: NewMarketDataStore(pool)}
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(r.URL.Query().Get("ids"), ",")
		st.pages, st.paths = append(st.pages, ids), append(st.paths, r.URL.Path)
		items := make([]string, len(ids))
		for i, id := range ids {
			items[i] = fmt.Sprintf(`{"id":%q,"current_price":1}`, id)
		}
		_, _ = fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
	}))
	t.Cleanup(feed.Close)
	p := coingecko.NewProvider(coingecko.NewClient(coingecko.Config{BaseURL: feed.URL}))
	_, st.limit = p.BudgetExemptCoinIDs()
	st.h = marketdata.NewHandler(st.s, slog.New(slog.DiscardHandler)).WithRefreshWindow(time.Hour).
		WithHoldingProvenance(NewPortfolioStore(pool)).
		WithProvider(coingecko.ProviderName, brokeProvider{p})
	return st
}

// bound adds n never-asked rows, each bound to a coin of its own.
func (st *pageStand) bound(t *testing.T, name string, n int) []*entity.Asset {
	t.Helper()
	rows := make([]*entity.Asset, n)
	for i := range rows {
		rows[i] = referenceRow(t, st.s, fmt.Sprintf("%s%d", strings.ToUpper(name), i), entity.MarketCrypto, entity.AssetTypeCryptocurrency)
		bindRef(t, st.s, rows[i].ID, entity.SourceCoinGecko, fmt.Sprintf("%s-%d", name, i))
	}
	return rows
}

func (st *pageStand) sweep(t *testing.T) {
	t.Helper()
	_, err := st.h.FetchExternalPrices(syncCtx(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(t, err)
}

// overdue makes the rows due by their deadline, behind every never-asked row.
func (st *pageStand) overdue(t *testing.T, rows ...*entity.Asset) {
	t.Helper()
	require.NoError(t, st.s.RecordPriceAttempts(context.Background(), marketdata.RecordAttemptsOpts{
		SourceID: coingecko.ProviderName, At: time.Now().Add(-2 * time.Hour), Priced: assetIDs(rows), TTL: time.Hour,
	}))
}

// A full page of new reference rows does not push a curated coin out, and what
// does not fit waits for the next sweep instead of costing a second request.
func TestSweepAsksForOnePage_CuratedBeforeNewRows(t *testing.T) {
	st := newPageStand(t)
	btc := referenceRow(t, st.s, "BTC", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	st.overdue(t, btc)
	st.bound(t, "new", st.limit)
	// Curated tickers on contract markets are not in this request and take no
	// place in it.
	for i := range 5 {
		referenceRow(t, st.s, "ETH", entity.ContractMarket("eth", fmt.Sprintf("0x%040d", i)), entity.AssetTypeCryptocurrency)
	}

	st.sweep(t)
	require.Len(t, st.pages, 1)
	assert.Len(t, st.pages[0], st.limit)
	assert.Contains(t, st.pages[0], "bitcoin")
	st.sweep(t)
	require.Len(t, st.pages, 2, "one request a sweep")
	assert.Len(t, st.pages[1], 1, "the one that did not fit")
	assert.Equal(t, []string{"/coins/markets", "/coins/markets"}, st.paths)
}

// Holdings outside the curated list go ahead of curated coins and new rows,
// although their deadline puts them last.
func TestSweepAsksForOnePage_HoldingsFirst(t *testing.T) {
	st := newPageStand(t)
	ctx := context.Background()
	const holdings = 40
	held := st.bound(t, "held", holdings)
	btc := referenceRow(t, st.s, "BTC", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	st.overdue(t, append([]*entity.Asset{btc}, held...)...)
	st.bound(t, "new", st.limit)

	pf := NewPortfolioStore(testDB.Pool)
	user := createTestUser(t, NewUserStore(testDB.Pool))
	account, err := pf.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: "cold", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	for _, a := range held {
		_, err = pf.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID: a.ID, AccountID: account.ID, Amount: decimal.NewFromInt(1),
		}, entitytest.HoldingState{Source: entity.SourceManual}))
		require.NoError(t, err)
	}

	st.sweep(t)
	require.Len(t, st.pages, 1)
	page := st.pages[0]
	require.Len(t, page, st.limit)
	for i := range held {
		assert.Contains(t, page[:holdings], fmt.Sprintf("held-%d", i))
	}
	assert.Equal(t, "bitcoin", page[holdings], "then the curated")
}
