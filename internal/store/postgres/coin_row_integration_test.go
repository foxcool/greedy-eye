//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	hypeOnEth   = "0x7fc66500c84a76ad7e9c93437bfc5ac33e2ddae9"
	hypeOnBSC   = "0x63706e401c06ac8513145b7687a14804d17f814b"
	smallHype   = "0x59f4f336bf3d0c49dbfba4a74ebd2a6ace40539a"
	usdtOnEth   = "0xdac17f958d2ee523a2206206994597c13d831ec7"
	bridgedUSDT = "0xfde4c96c8593536e31f229ea8f37b2ada2699bb2"
)

// coinFeed is the provider: HYPE is 40 and a small coin with its ticker 0.5,
// Tether is 1 and its bridge on Base 0.9. The prices differ so that a price
// that went to the wrong row shows in the total.
func coinFeed(t *testing.T) *httptest.Server {
	byID := map[string]float64{"hyperliquid": 40, "tether": 1}
	byAddress := map[string]float64{hypeOnEth: 40, hypeOnBSC: 40, smallHype: 0.5, usdtOnEth: 1, bridgedUSDT: 0.9}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		switch {
		case r.URL.Path == "/coins/list":
			out = []map[string]any{
				{"id": "hyperliquid", "symbol": "hype", "platforms": map[string]string{"ethereum": hypeOnEth, "binance-smart-chain": hypeOnBSC}},
				{"id": "small-hype", "symbol": "hype", "platforms": map[string]string{"binance-smart-chain": smallHype}},
				{"id": "tether", "symbol": "usdt", "platforms": map[string]string{"ethereum": usdtOnEth}},
				{"id": "l2-standard-bridged-usdt-base", "symbol": "usdt", "platforms": map[string]string{"base": bridgedUSDT}},
			}
		case r.URL.Path == "/coins/markets":
			coins := []map[string]any{}
			for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
				if p, ok := byID[id]; ok {
					coins = append(coins, map[string]any{"id": id, "current_price": p, "total_volume": 9e8, "market_cap": 1e10})
				}
			}
			out = coins
		case strings.HasPrefix(r.URL.Path, "/simple/token_price/"):
			prices := map[string]any{}
			for _, a := range strings.Split(r.URL.Query().Get("contract_addresses"), ",") {
				if p, ok := byAddress[strings.ToLower(a)]; ok {
					prices[strings.ToLower(a)] = map[string]any{"usd": p, "usd_24h_vol": 9e8, "usd_market_cap": 1e10}
				}
			}
			out = prices
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// coinFixture is one wallet synced, priced and valued by the real handlers.
type coinFixture struct {
	t       *testing.T
	mds     *MarketDataStore
	md      *marketdata.Handler
	ph      *portfolio.Handler
	wallet  *liquidSyncer
	user    context.Context
	account *entity.Account
}

func newCoinFixture(t *testing.T) *coinFixture {
	t.Helper()
	pool := getTestPool(t)
	ctx := context.Background()
	ps := NewPortfolioStore(pool)
	user := createTestUser(t, NewUserStore(pool))
	p, err := ps.CreatePortfolio(ctx, &entity.Portfolio{UserID: user.ID, Name: "coins"})
	require.NoError(t, err)
	account, err := ps.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "hot", Type: entity.AccountTypeWallet, PortfolioID: p.ID,
		Data:         map[string]string{"address": "0xabc", "chain": "eth,bsc,base"},
		Capabilities: []entity.AccountCapability{entity.CapabilityPortfolioSync},
	})
	require.NoError(t, err)

	f := &coinFixture{t: t, mds: NewMarketDataStore(pool), wallet: &liquidSyncer{}, account: account,
		user: middleware.ContextWithUser(ctx, user)}
	provider := coingecko.NewProvider(coingecko.NewClient(coingecko.Config{BaseURL: coinFeed(t).URL}))
	f.md = marketdata.NewHandler(f.mds, slog.New(slog.DiscardHandler)).
		WithProvider(coingecko.ProviderName, provider).
		WithCuratedCoinIDs(coingecko.CuratedCoinIDs()).
		WithReferenceRanking(&fakeRanking{coins: []entity.RankedCoin{ranked("HYPE", "hyperliquid"), ranked("USDT", "tether")}})
	f.ph = portfolio.NewHandler(ps, slog.New(slog.DiscardHandler)).WithMarketDataClient(f.md).WithWalletSyncer(f.wallet)
	return f
}

// held is a wallet balance of one whole token.
func held(symbol, chain, contract string) entity.WalletBalance {
	return entity.WalletBalance{Symbol: symbol, Name: symbol, Amount: "1000000", Decimals: 6, ContractAddress: contract, Chain: chain}
}

func (f *coinFixture) sync(balances ...entity.WalletBalance) {
	f.t.Helper()
	f.wallet.balances = balances
	resp, err := f.ph.SyncAccount(f.user, connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: f.account.ID}))
	require.NoError(f.t, err)
	require.Empty(f.t, resp.Msg.Errors)
}

func (f *coinFixture) reference() marketdata.ReferenceReport {
	f.t.Helper()
	report, err := f.md.SyncReferenceCatalogue(syncCtx())
	require.NoError(f.t, err)
	return report
}

// value prices what is due and returns the portfolio's total and how many
// positions quarantine keeps out of it.
func (f *coinFixture) value() (total string, excluded uint32) {
	f.t.Helper()
	prices, err := f.md.FetchExternalPrices(syncCtx(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(f.t, err)
	require.Empty(f.t, prices.Msg.Errors)
	resp, err := f.ph.CalculatePortfolioValue(f.user, connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: f.account.PortfolioID}))
	require.NoError(f.t, err)
	amount, err := decimal.NewFromString(resp.Msg.TotalValueAmount)
	require.NoError(f.t, err)
	return amount.Shift(-int32(resp.Msg.Decimals)).String(), resp.Msg.ExcludedCount
}

func (f *coinFixture) row(chain, contract string) *entity.Asset {
	f.t.Helper()
	id, err := f.mds.FindAssetIDByExternalRef(context.Background(), entity.OnchainSource(chain), contract)
	require.NoError(f.t, err)
	a, err := f.mds.GetAsset(context.Background(), id)
	require.NoError(f.t, err)
	return a
}

// positions is every holding with its asset, chain and amount.
func (f *coinFixture) positions() []string {
	f.t.Helper()
	rows, err := testDB.Pool.Query(context.Background(),
		`SELECT id::text || ' ' || asset_id::text || ' ' || chain || ' ' || amount::text || ' ' || excluded::text FROM holdings ORDER BY 1`)
	require.NoError(f.t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(f.t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(f.t, rows.Err())
	return out
}

// A small coin and the large one share a ticker. Whichever of the binding and
// the two contracts comes first, each amount is valued at its own coin's price.
func TestCoinRow_OrderDoesNotChangeTheTotal(t *testing.T) {
	small, large := held("HYPE", "bsc", smallHype), held("HYPE", "eth", hypeOnEth)
	orders := map[string]func(f *coinFixture){
		"binding, small, large": func(f *coinFixture) { f.reference(); f.sync(small); f.sync(small, large) },
		"binding, large, small": func(f *coinFixture) { f.reference(); f.sync(large); f.sync(large, small) },
		"small, binding, large": func(f *coinFixture) { f.sync(small); f.reference(); f.sync(small, large) },
		"small, large, binding": func(f *coinFixture) { f.sync(small); f.sync(small, large); f.reference() },
		"large, small, binding": func(f *coinFixture) { f.sync(large); f.sync(large, small); f.reference() },
	}
	for name, run := range orders {
		t.Run(name, func(t *testing.T) {
			f := newCoinFixture(t)
			run(f)
			assert.NotEqual(t, f.row("bsc", smallHype).ID, f.row("eth", hypeOnEth).ID)
			total, excluded := f.value()
			assert.Equal(t, "40.5", total)
			assert.Zero(t, excluded)
		})
	}
}

// The curated list names the coin of its tickers before anything is bound, so
// a bridge that arrives first does not take Tether's row either.
func TestCoinRow_BridgedDeployment(t *testing.T) {
	bridged, tether := held("USDT", "base", bridgedUSDT), held("USDT", "eth", usdtOnEth)
	orders := map[string]func(f *coinFixture){
		"bridge first":  func(f *coinFixture) { f.sync(bridged); f.sync(bridged, tether); f.reference() },
		"binding first": func(f *coinFixture) { f.reference(); f.sync(tether, bridged) },
	}
	for name, run := range orders {
		t.Run(name, func(t *testing.T) {
			f := newCoinFixture(t)
			run(f)
			assert.Equal(t, entity.MarketCrypto, f.row("eth", usdtOnEth).Market)
			assert.Equal(t, entity.ContractMarket("base", bridgedUSDT), f.row("base", bridgedUSDT).Market)
			assert.Equal(t, f.row("eth", usdtOnEth).ID, coinOwner(t, f.mds, "tether"))
			total, excluded := f.value()
			assert.Equal(t, "1.9", total)
			assert.Zero(t, excluded)
		})
	}
}

// Beside the large coin's own contract on that chain the new row is scored as
// an impersonation: it stays out of the total and is disclosed, and the large
// coin's price does not reach it.
func TestCoinRow_QuarantinedRowKeepsItsOwnPrice(t *testing.T) {
	f := newCoinFixture(t)
	f.reference()
	f.sync(held("HYPE", "bsc", hypeOnBSC))
	total, _ := f.value()
	require.Equal(t, "40", total)

	f.sync(held("HYPE", "bsc", hypeOnBSC), held("HYPE", "bsc", smallHype))
	total, excluded := f.value()
	assert.Equal(t, "40", total)
	assert.Equal(t, uint32(1), excluded)
	row := f.row("bsc", smallHype)
	assert.Equal(t, "impersonation", row.IdentityVerdict)
	price, err := f.mds.GetLatestPrice(context.Background(), row.ID, "", "")
	require.NoError(t, err, "a sync asks for the price of a position it just met")
	assert.Equal(t, "50000000", price.Last.String(), "its own contract's price")
}

// A bridge that joined the shared row before the rule stays there: the next
// syncs move nothing, make no second row and leave the total alone. The job
// keeps naming the row.
func TestCoinRow_ExistingPositionStays(t *testing.T) {
	f := newCoinFixture(t)
	shared := referenceRow(t, f.mds, "USDT", entity.MarketCrypto, entity.AssetTypeCryptocurrency)
	bindRef(t, f.mds, shared.ID, entity.SourceCoinGecko, "tether")
	bindRef(t, f.mds, shared.ID, entity.OnchainSource("eth"), usdtOnEth)
	bindRef(t, f.mds, shared.ID, entity.OnchainSource("base"), bridgedUSDT)
	tether, bridged := held("USDT", "eth", usdtOnEth), held("USDT", "base", bridgedUSDT)
	f.sync(tether, bridged)
	total, _ := f.value()
	require.Equal(t, "2", total)
	before := f.positions()
	require.Len(t, before, 2)

	respelled := held("USDT", "base", "0x"+strings.ToUpper(bridgedUSDT[2:]))
	for name, balances := range map[string][]entity.WalletBalance{
		"the same report": {tether, bridged}, "the address in another spelling": {tether, respelled},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			f.sync(balances...)
			assert.Equal(t, before, f.positions())
			assert.Len(t, globalRows(t, f.mds, "USDT"), 1)
			again, _ := f.value()
			assert.Equal(t, total, again)
		})
	}
	f.t = t
	report := f.reference()
	require.Len(t, report.Conflicts, 1)
	assert.Equal(t, marketdata.ReferenceBoundContractOther, report.Conflicts[0].Reason)
	assert.Equal(t, before, f.positions())
}
