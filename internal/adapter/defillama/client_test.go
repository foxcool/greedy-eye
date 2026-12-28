package defillama

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serve answers each path with a fixed body; an unlisted path is a 404.
func serve(t *testing.T, bodies map[string]string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewClient(Config{PoolsURL: srv.URL, ProtocolsURL: srv.URL, CoinsURL: srv.URL})
}

func recorded(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return string(b)
}

func byID(pools []entity.YieldPool) map[string]entity.YieldPool {
	out := make(map[string]entity.YieldPool, len(pools))
	for _, p := range pools {
		out[p.ID] = p
	}
	return out
}

const (
	poolLido        = "747c1d2a-c668-4682-b9f9-296708a3dd90"
	poolWBETHOnBSC  = "566c64cb-c1ec-4027-bb67-1e9326d6d48a"
	poolJito        = "0e7d0722-9054-4907-8593-567b353c0900"
	poolEuroFund    = "f639b86e-4b72-56fd-98ee-624444d3b721"
	poolNoRateSplit = "d646f32f-d5af-4e34-a29f-8ebeea6a8520"
)

// TestYieldPools_RecordedAnswer: the testdata is cut from the answers of
// 2026-12-22, rows unchanged.
func TestYieldPools_RecordedAnswer(t *testing.T) {
	c := serve(t, map[string]string{"/pools": recorded(t, "pools.json"), "/protocols": recorded(t, "protocols.json")})
	read, err := c.YieldPools(t.Context())
	require.NoError(t, err)
	pools := read.Pools

	kinds := map[entity.YieldKind]int{}
	for _, p := range pools {
		kinds[p.Kind]++
		// These hold the same tokens and are not staking: lending markets with
		// wstETH and WETH in them, and an exchange pool of staking tokens.
		if p.Kind == entity.YieldKindLiquidStaking {
			assert.NotContains(t, []string{"aave-v3", "sanctum-infinity", "curve-dex"}, p.Protocol)
		}
	}
	assert.Equal(t, map[entity.YieldKind]int{entity.YieldKindStablecoin: 14, entity.YieldKindLiquidStaking: 7}, kinds,
		"liquidity pools and lending markets are out")

	got := byID(pools)
	lido := got[poolLido]
	assert.Equal(t, entity.YieldKindLiquidStaking, lido.Kind, "the pools and the protocol list name it differently")
	assert.Equal(t, "13943898209", lido.SizeUSD.String())
	assert.Equal(t, "2.29883", lido.Rate.String())
	assert.Equal(t, "2.79154", lido.MeanRate30d.String())
	assert.Nil(t, lido.RewardRate, "null is missing, not zero")
	assert.Equal(t, "coingecko:ethereum", lido.Coin)
	assert.Empty(t, lido.Currency, "staking is paid in the coin")

	assert.Equal(t, "coingecko:ethereum", got[poolWBETHOnBSC].Coin, "staked ETH on another chain is still ETH")
	assert.Equal(t, "solana:So11111111111111111111111111111111111111112", got[poolJito].Coin)
	assert.Equal(t, "EUR", got[poolEuroFund].Currency)
	assert.Equal(t, "Secured Assets Fund (EUR)", got[poolEuroFund].Note)

	for _, p := range pools {
		if p.Protocol == "spark-savings" && p.Symbol == "USDT" {
			assert.Equal(t, "ethereum:0xdAC17F958D2ee523a2206206994597C13D831ec7", p.Coin)
		}
	}

	unsplit := got[poolNoRateSplit]
	assert.Equal(t, "6.00423", unsplit.Rate.String())
	assert.Nil(t, unsplit.BaseRate)
	assert.Equal(t, "USD", unsplit.Currency)
}

// TestYieldTokens_EachFindsItsPool: the testdata holds the token pools of the
// answers of 2026-12-26, rows unchanged. An entry that names no pool would show its
// asset as earning at an unknown rate for good.
func TestYieldTokens_EachFindsItsPool(t *testing.T) {
	c := serve(t, map[string]string{"/pools": recorded(t, "token_pools.json"), "/protocols": recorded(t, "token_protocols.json")})
	read, err := c.YieldPools(t.Context())
	require.NoError(t, err)
	pools := read.Pools
	for _, token := range entity.YieldTokens {
		assert.True(t, slices.ContainsFunc(pools, func(p entity.YieldPool) bool {
			return token.EarnsFrom(p) && p.Kind != entity.YieldKindUnknown && p.Rate != nil
		}), token.CoinID)
		assert.NotEmpty(t, token.Contracts, token.CoinID)
	}
}

// TestIssuedStablecoins_EachFindsItsPool: the testdata holds the largest pool of each
// listed contract in the answer of 2026-12-27, rows unchanged. An entry nothing takes
// is a typo or a chain spelt in another way.
func TestIssuedStablecoins_EachFindsItsPool(t *testing.T) {
	c := serve(t, map[string]string{"/pools": recorded(t, "stable_pools.json"), "/protocols": recorded(t, "token_protocols.json")})
	read, err := c.YieldPools(t.Context())
	require.NoError(t, err)
	pools := read.Pools
	found := map[string]string{} // coin id by source and lower-cased ref
	key := func(ref entity.AssetRef) string { return ref.Source + " " + strings.ToLower(ref.Ref) }
	for _, p := range pools {
		if ref, ok := c.CoinRef(p.Coin); ok && p.OnlyCoin {
			if id, ok := entity.IssuedStablecoin(ref); ok {
				found[key(ref)] = id
			}
		}
	}
	entries := 0
	for _, coin := range entity.IssuedStablecoins {
		for chain, contract := range coin.Contracts {
			entries++
			assert.Equal(t, coin.CoinID, found[key(entity.AssetRef{Source: entity.OnchainSource(chain), Ref: contract})], "%s on %s", coin.CoinID, chain)
		}
	}
	assert.Len(t, found, entries, "a contract is listed twice")
}

// TestYieldPools_TONJetton: the publisher writes one jetton in both forms.
func TestYieldPools_TONJetton(t *testing.T) {
	c := serve(t, map[string]string{"/pools": recorded(t, "stable_pools.json"), "/protocols": recorded(t, "token_protocols.json")})
	read, err := c.YieldPools(t.Context())
	require.NoError(t, err)
	pools := read.Pools
	var written []string
	for _, p := range pools {
		if p.Chain != "TON" {
			continue
		}
		written = append(written, p.Coin)
		ref, ok := c.CoinRef(p.Coin)
		require.True(t, ok, p.Coin)
		assert.Equal(t, entity.AssetRef{Source: "onchain:ton", Ref: "0:b113a994b5024a16719f69139328eb759596c38a25f59028b146fecdc3621dfe"}, ref)
	}
	assert.ElementsMatch(t, []string{
		"ton:EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs",
		"ton:0:b113a994b5024a16719f69139328eb759596c38a25f59028b146fecdc3621dfe",
	}, written)
}

// TestYieldPools_OneCoinOfSeveral: the first of several coins still prices a staking
// pool, and is not the coin the pool takes.
func TestYieldPools_OneCoinOfSeveral(t *testing.T) {
	c := serve(t, map[string]string{"/protocols": minimalProtocols, "/pools": answer(
		pool("staking", "staker", "false", `,"underlyingTokens":["0xa1","0xa2"]`),
		pool("staking-one", "staker", "false", `,"underlyingTokens":["0xa1"]`),
		pool("stable", "lender", "true", `,"underlyingTokens":["0xb1","0xb2"]`),
		pool("stable-one", "lender", "true", `,"underlyingTokens":["0xb1"]`),
		pool("stable-none", "lender", "true", ""),
	)})
	read, err := c.YieldPools(t.Context())
	require.NoError(t, err)
	pools := read.Pools
	got := byID(pools)
	assert.Equal(t, "ethereum:0xa1", got["staking"].Coin)
	assert.False(t, got["staking"].OnlyCoin)
	assert.True(t, got["staking-one"].OnlyCoin)
	assert.Empty(t, got["stable"].Coin, "the record could not tell it from the only one")
	assert.False(t, got["stable"].OnlyCoin)
	assert.Equal(t, "ethereum:0xb1", got["stable-one"].Coin)
	assert.True(t, got["stable-one"].OnlyCoin)
	assert.False(t, got["stable-none"].OnlyCoin)
}

func TestCoinRef(t *testing.T) {
	c := NewClient(Config{})
	for coin, want := range map[string]entity.AssetRef{
		coinOf(poolRow{Chain: "ZKsync Era", Underlying: []string{"0xaa"}}): {Source: "onchain:zksync", Ref: "0xaa"},
		"ethereum:0x00000000000000000000000000000000000000aa":              {Source: "onchain:eth", Ref: "0x00000000000000000000000000000000000000aa"},
		"avax:0x00000000000000000000000000000000000000aa":                  {Source: "onchain:avalanche", Ref: "0x00000000000000000000000000000000000000aa"},
		"arbitrum:0x00000000000000000000000000000000000000aa":              {Source: "onchain:arbitrum", Ref: "0x00000000000000000000000000000000000000aa"},
		"coingecko:ethereum": {Source: "coingecko", Ref: "ethereum"},
		"solana:So11111111111111111111111111111111111111112":   {Source: "coingecko", Ref: "solana"},
		"ton:EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c": {Source: "coingecko", Ref: "the-open-network"},
	} {
		got, ok := c.CoinRef(coin)
		assert.True(t, ok, coin)
		assert.Equal(t, want, got, coin)
	}
	for _, coin := range []string{"", "ethereum", "ethereum:", "base:" + nativeCoin,
		"ton:EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDt"} {
		_, ok := c.CoinRef(coin)
		assert.False(t, ok, "%q names no coin", coin)
	}
}

const minimalProtocols = `[{"slug":"staker","category":"Liquid Staking"},{"slug":"lender","category":"Lending"}]`

func pool(id, project, stable, extra string) string {
	return fmt.Sprintf(`{"pool":%q,"project":%q,"stablecoin":%s,"exposure":"single","chain":"Ethereum","symbol":"X","tvlUsd":1%s}`,
		id, project, stable, extra)
}

func answer(rows ...string) string {
	return `{"status":"success","data":[` + strings.Join(rows, ",") + `]}`
}

func TestYieldPools_BadFieldsAreMissing(t *testing.T) {
	c := serve(t, map[string]string{"/protocols": minimalProtocols, "/pools": answer(
		pool("s", "lender", "true", `,"apy":-3.5,"apyBase":1e999999999,"apyReward":"NaN","apyMean30d":`+strings.Repeat("9", 100)),
		pool("l", "staker", "false", `,"apy":0,"poolMeta":null,"underlyingTokens":[null]`),
		`{"pool":"no-size","project":"lender","stablecoin":true,"exposure":"single","tvlUsd":null}`,
		`{"pool":"minus","project":"lender","stablecoin":true,"exposure":"single","tvlUsd":-5}`,
		pool("e", "staker", "false", `,"apy":3.5e-2`),
	)})
	read, err := c.YieldPools(t.Context())
	require.NoError(t, err)
	pools := read.Pools
	require.Len(t, pools, 3, "a pool with no size cannot be ordered or filtered")
	got := byID(pools)
	assert.Equal(t, "-3.5", got["s"].Rate.String(), "a negative rate is a rate")
	assert.Nil(t, got["s"].BaseRate)
	assert.Nil(t, got["s"].RewardRate)
	assert.Nil(t, got["s"].MeanRate30d)
	require.NotNil(t, got["l"].Rate)
	assert.True(t, got["l"].Rate.IsZero(), "zero is stated, not missing")
	assert.Empty(t, got["l"].Coin)
	assert.Equal(t, "0.035", got["e"].Rate.String(), "a small exponent is a number")
}

// TestYieldPools_UndescribedProtocolIsReported: it must not be dropped in
// silence, nor be called staking.
func TestYieldPools_UndescribedProtocolIsReported(t *testing.T) {
	c := serve(t, map[string]string{"/protocols": minimalProtocols, "/pools": answer(
		pool("s", "lender", "true", ""), pool("l", "staker", "false", ""),
		pool("lending", "lender", "false", ""), pool("renamed", "staker-v2", "false", ""),
	)})
	read, err := c.YieldPools(t.Context())
	require.NoError(t, err)
	pools := read.Pools
	require.Len(t, pools, 3)
	assert.Equal(t, entity.YieldKindUnknown, byID(pools)["renamed"].Kind)
}

// TestYieldPools_IncompleteAnswerIsAnError: such a list would read as pools that
// disappeared.
func TestYieldPools_IncompleteAnswerIsAnError(t *testing.T) {
	stable, staking := pool("s", "lender", "true", ""), pool("l", "staker", "false", "")
	for name, tc := range map[string]struct {
		pools, protocols, want string
	}{
		"no pools at all":            {answer(), minimalProtocols, "no stablecoin pool"},
		"no staking":                 {answer(stable), minimalProtocols, "no liquid_staking pool"},
		"source error":               {`{"status":"error","data":[]}`, minimalProtocols, `status "error"`},
		"cut short":                  {answer(stable, staking)[:60], minimalProtocols, "decode"},
		"no protocols and no stable": {answer(staking), "", "no stablecoin pool"},
	} {
		t.Run(name, func(t *testing.T) {
			c := serve(t, map[string]string{"/pools": tc.pools, "/protocols": tc.protocols})
			_, err := c.YieldPools(t.Context())
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

// TestYieldPools_WithoutProtocols: the list only tells staking pools from others. It
// costs the stablecoins nothing, and once read it serves until the next.
func TestYieldPools_WithoutProtocols(t *testing.T) {
	pools := answer(pool("s", "lender", "true", ""), pool("l", "staker", "false", ""), pool("lending", "lender", "false", ""))
	many := strings.TrimSuffix(minimalProtocols, "]") + strings.Repeat(`,{"slug":1}`, maxBadRows+1) + "]"
	for name, tc := range map[string]struct {
		protocols func(http.ResponseWriter, *http.Request)
		want      string
	}{
		"hangs":    {func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, "deadline"},
		"refuses":  {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, "429"},
		"is empty": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }, "no staking protocol"},
		"renames category": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[{"slug":"staker","category":"LST"}]`))
		}, "no staking protocol"},
		"changes format": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(many)) }, "21 rows are malformed"},
	} {
		t.Run(name, func(t *testing.T) {
			var healthy atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/pools":
					_, _ = w.Write([]byte(pools))
				case healthy.Load():
					_, _ = w.Write([]byte(minimalProtocols))
				default:
					tc.protocols(w, r)
				}
			}))
			defer srv.Close()
			// The shared budget as in production: a refused list must not freeze the pools.
			c := NewClient(Config{PoolsURL: srv.URL, ProtocolsURL: srv.URL,
				Transport: ratelimit.NewRegistry().Transport(ratelimit.Credential{Provider: ProviderName, APIKey: "test", Limit: ratelimit.Limit{RPS: 1000, Burst: 10}}, nil)})
			c.protocolsTimeout = 200 * time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			read, err := c.YieldPools(ctx)
			require.NoError(t, err)
			assert.True(t, read.StakingUnread)
			assert.Contains(t, read.ProtocolsError, tc.want)
			got := byID(read.Pools)
			assert.Equal(t, entity.YieldKindStablecoin, got["s"].Kind)
			assert.Equal(t, entity.YieldKindUnknown, got["l"].Kind, "not guessed")
			assert.Equal(t, entity.YieldKindUnknown, got["lending"].Kind)

			c.protocolsTimeout = protocolsTimeout
			healthy.Store(true)
			read, err = c.YieldPools(ctx)
			require.NoError(t, err)
			assert.Empty(t, read.ProtocolsError)

			c.protocolsTimeout = 200 * time.Millisecond
			healthy.Store(false)
			read, err = c.YieldPools(ctx)
			require.NoError(t, err)
			assert.False(t, read.StakingUnread)
			assert.Contains(t, read.ProtocolsError, tc.want)
			got = byID(read.Pools)
			assert.Equal(t, entity.YieldKindLiquidStaking, got["l"].Kind)
			assert.NotContains(t, got, "lending")
		})
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestYieldPools_ProtocolsHaveSeconds: the list that hangs costs 15 seconds.
func TestYieldPools_ProtocolsHaveSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewClient(Config{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/protocols" {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(answer(pool("s", "lender", "true", ""))))}, nil
		})})
		start := time.Now()
		read, err := c.YieldPools(t.Context())
		require.NoError(t, err)
		assert.True(t, read.StakingUnread)
		assert.Equal(t, 15*time.Second, time.Since(start))
	})
}

// TestYieldPools_MalformedRows: a few are passed over and named, many are a failure.
func TestYieldPools_MalformedRows(t *testing.T) {
	good := []string{pool("s", "lender", "true", ""), pool("l", "staker", "false", "")}
	read := func(rows ...string) (entity.YieldAnswer, error) {
		protocols := strings.TrimSuffix(minimalProtocols, "]") + `,{"slug":1}]`
		return serve(t, map[string]string{"/protocols": protocols, "/pools": answer(append(rows, good...)...)}).YieldPools(t.Context())
	}
	for field, value := range map[string]string{"symbol": "1", "poolMeta": "1", "project": "{}", "chain": "[]", "stablecoin": `"x"`,
		"exposure": "1", "underlyingTokens": `"x"`, "tvlUsd": "null"} {
		row := map[string]json.RawMessage{}
		require.NoError(t, json.Unmarshal([]byte(pool("bad", "lender", "true", "")), &row))
		row[field] = json.RawMessage(value)
		b, err := json.Marshal(row)
		require.NoError(t, err)
		got, err := read(string(b))
		require.NoError(t, err, field)
		assert.Len(t, got.Pools, 2, field)
		assert.Equal(t, []string{"bad"}, got.Unreadable, field)
		assert.Equal(t, 1, got.UnreadableProtocols)
		assert.True(t, got.MayHold("bad"))
		assert.False(t, got.MayHold("gone"))
	}

	got, err := read(`{"pool":5,"exposure":"single"}`, `7`, `{"pool":"lp","exposure":"multi","symbol":1}`)
	require.NoError(t, err)
	assert.Equal(t, []string{"", ""}, got.Unreadable, "a liquidity pool is out of scope, malformed or not")
	assert.True(t, got.MayHold("any"), "a row that names no pool may be anyone's")

	// Rows in the right format without a size: gaps of the publisher, until most have one.
	var gaps []string
	for i := range 2 * maxBadRows {
		gaps = append(gaps, fmt.Sprintf(`{"pool":"gap%d","project":"lender","stablecoin":true,"exposure":"single","tvlUsd":%s}`, i, []string{"null", "-1"}[i%2]),
			pool(fmt.Sprintf("ok%d", i), "lender", "true", ""))
	}
	got, err = read(gaps...)
	require.NoError(t, err)
	assert.Len(t, got.Unreadable, 2*maxBadRows)
	assert.True(t, got.MayHold("gap0"))
	assert.Len(t, got.Pools, 2*maxBadRows+2)
	_, err = read(append(gaps, gaps[0], gaps[0], gaps[0])...)
	assert.ErrorContains(t, err, "43 of 85 rows have no id or size")

	_, err = read(slices.Repeat([]string{`7`}, maxBadRows)...)
	require.NoError(t, err)
	_, err = read(slices.Repeat([]string{`7`}, maxBadRows+1)...)
	assert.ErrorContains(t, err, "21 rows are malformed")
}

func TestYieldPools_AnswerIsBounded(t *testing.T) {
	c := serve(t, map[string]string{"/pools": recorded(t, "pools.json"), "/protocols": minimalProtocols})
	c.maxBytes = 1000
	_, err := c.YieldPools(t.Context())
	assert.ErrorContains(t, err, "larger than 1000 bytes")
}

func TestYieldPools_HTTPFailure(t *testing.T) {
	_, err := serve(t, nil).YieldPools(t.Context())
	assert.ErrorContains(t, err, "status 404")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = serve(t, nil).YieldPools(ctx)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestLoans_RecordedAnswer: the testdata is cut from the answer of 2026-12-23.
func TestLoans_RecordedAnswer(t *testing.T) {
	loans, err := serve(t, map[string]string{"/lendBorrow": recorded(t, "lend_borrow.json")}).Loans(t.Context())
	require.NoError(t, err)
	aave := loans["f981a304-bb6c-45b8-b0c5-fd2f515ad23a"]
	assert.Equal(t, "2455095142", aave.Deposits.String())
	assert.Equal(t, "1930249425", aave.Loans.String())
	assert.NotContains(t, loans, poolLido)
}

func TestLoans_BadRowsAndAnswers(t *testing.T) {
	row := func(id, deposits, loans string) string {
		return fmt.Sprintf(`{"pool":%q,"totalSupplyUsd":%s,"totalBorrowUsd":%s}`, id, deposits, loans)
	}
	good := row("good", "300", "200")
	loans, err := serve(t, map[string]string{"/lendBorrow": "[" + strings.Join([]string{
		good, row("idle", "5", "0"), row("no loans", "300", "null"), row("no deposits", "null", "200"),
		row("empty", "0", "0"), row("minus", "300", "-1"), row("", "300", "200"),
	}, ",") + "]"}).Loans(t.Context())
	require.NoError(t, err)
	assert.Len(t, loans, 2)
	assert.Contains(t, loans, "good")
	assert.Contains(t, loans, "idle", "a market nobody borrows from is still one")

	for name, tc := range map[string]struct{ body, want string }{
		"empty":         {`[]`, "no pool with loans"},
		"nobody lends":  {"[" + row("idle", "5", "0") + "]", "no pool with loans"},
		"fields gone":   {`[{"pool":"good","supply":300,"borrow":200}]`, "no pool with loans"},
		"another shape": {`{"status":"success","data":[]}`, "decode"},
	} {
		_, err := serve(t, map[string]string{"/lendBorrow": tc.body}).Loans(t.Context())
		assert.ErrorContains(t, err, tc.want, name)
	}
	_, err = serve(t, nil).Loans(t.Context())
	assert.ErrorContains(t, err, "404")
}

func TestCoinPrices(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path
		coin := func(price string, age time.Duration) map[string]any {
			return map[string]any{"price": json.Number(price), "timestamp": now.Add(-age).Unix()}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"coins": map[string]any{
			"coingecko:ethereum": coin("1470.9465125", time.Minute),
			"solana:So1":         coin("57.36", maxCoinPriceAge+time.Minute),
			"bsc:0x1":            coin("0", time.Minute),
		}})
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{CoinsURL: srv.URL})
	c.now = func() time.Time { return now }

	got, err := c.CoinPrices(t.Context(), []string{"coingecko:ethereum", "solana:So1", "bsc:0x1", "near:unlisted"})
	require.NoError(t, err)
	assert.Equal(t, "/prices/current/coingecko:ethereum,solana:So1,bsc:0x1,near:unlisted", asked)
	assert.Equal(t, map[string]decimal.Decimal{"coingecko:ethereum": decimal.RequireFromString("1470.9465125")}, got,
		"an old price, a zero one and an unlisted coin are all missing")

	asked = ""
	got, err = c.CoinPrices(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, asked, "nothing to ask")
}

func TestStakedCoin(t *testing.T) {
	for _, tc := range []struct{ chain, symbol, token, want string }{
		{"Ethereum", "STETH", nativeCoin, "coingecko:ethereum"},
		{"BSC", "WBETH", nativeCoin, "coingecko:ethereum"},
		{"BSC", "SBNB", nativeCoin, "bsc:" + nativeCoin},
		{"Avalanche", "SAVAX", "0xb3", "avax:0xb3"},
		{"Hyperliquid L1", "KHYPE", "0x55", "hyperliquid:0x55"},
		{"Polkadot", "VDOT", "coingecko:polkadot", "coingecko:polkadot"},
		{"Some New Chain", "X", "0x1", ""},
		{"Ethereum", "X", "0x1,0x2", ""},
		{"Ethereum", "X", "", ""},
	} {
		got := coinOf(poolRow{Chain: tc.chain, Symbol: tc.symbol, Underlying: []string{tc.token}})
		assert.Equal(t, tc.want, got, "%s on %s", tc.symbol, tc.chain)
	}
}

func TestPegCurrency(t *testing.T) {
	for symbol, want := range map[string]string{
		"USDC": "USD", "sUSDe": "USD", "DAI": "USD", "OUSG": "USD",
		"EURSAFO": "EUR", "STEAKEURCV": "EUR",
		"WITRY": "", "ZCHF": "", "EURUSD": "", "": "",
	} {
		assert.Equal(t, want, pegCurrency(symbol), symbol)
	}
}

// TestRateHistory_RecordedAnswer: the testdata is the last 40 rows of the answer of
// 2026-12-23, unchanged. Its last row is of the day under way.
func TestRateHistory_RecordedAnswer(t *testing.T) {
	c := serve(t, map[string]string{"/chart/p": recorded(t, "chart_gpyusdse.json")})
	c.now = func() time.Time { return time.Date(2026, 12, 23, 12, 45, 0, 0, time.UTC) }
	got, err := c.RateHistory(t.Context(), "p")
	require.NoError(t, err)
	require.Len(t, got, 39)
	last := got[len(got)-1]
	assert.Equal(t, time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), last.Day)
	assert.Equal(t, "3.18782", last.BaseRate.String())
	assert.Equal(t, "3.24033", got[len(got)-3].BaseRate.String(), "without the rewards of that day")
}

func TestRateHistory_BadRowsAndAnswers(t *testing.T) {
	ask := func(body string) ([]entity.DailyRate, error) {
		return serve(t, map[string]string{"/chart/p": body}).RateHistory(t.Context(), "p")
	}
	got, err := ask(`{"status":"success","data":[
		{"timestamp":"2026-12-02T01:00:00Z","apyBase":2},{"timestamp":"2026-12-02T23:00:00Z","apyBase":3},
		{"timestamp":"2026-12-02T09:00:00Z","apyBase":7},{"timestamp":"","apyBase":8},{"timestamp":null,"apyBase":8},{"apyBase":8},
		{"timestamp":1764633600,"apyBase":8},{"timestamp":"2026-12-01T23:00:00Z","apyBase":null},{"timestamp":"2026-11-30T23:00:00Z","apyBase":0}]}`)
	require.NoError(t, err)
	require.Len(t, got, 2, "a missing rate is no row, and a zero is one")
	assert.Equal(t, "0", got[0].BaseRate.String())
	assert.Equal(t, "3", got[1].BaseRate.String(), "the latest of the day, wherever it stands")

	for _, body := range []string{`{"status":"success","data":[{"timestamp":"soon","apyBase":1}]}`, `{"status":"error","data":[{"timestamp":"2026-12-02T01:00:00Z"}]}`, `{`} {
		_, err := ask(body)
		assert.Error(t, err, body)
		assert.NotErrorIs(t, err, entity.ErrNoRateHistory, body)
	}
	_, err = ask(`{"status":"success","data":[]}`)
	assert.ErrorIs(t, err, entity.ErrNoRateHistory)
	_, err = serve(t, nil).RateHistory(t.Context(), "p")
	assert.ErrorIs(t, err, entity.ErrNoRateHistory, "404")
}

// TestRateHistory_RefusalLeavesThePoolsAlone runs on the real request budget: a
// refused history does not stop the daily record, while a refusal of the record
// stops the history too, and all of them share one pace.
func TestRateHistory_RefusalLeavesThePoolsAlone(t *testing.T) {
	var refusePools atomic.Bool
	var charts atomic.Int32
	refuse := func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "900")
		w.WriteHeader(http.StatusTooManyRequests)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/chart/"):
			charts.Add(1)
			refuse(w)
		case refusePools.Load():
			refuse(w)
		case r.URL.Path == "/pools":
			_, _ = w.Write([]byte(recorded(t, "pools.json")))
		case r.URL.Path == "/protocols":
			_, _ = w.Write([]byte(recorded(t, "protocols.json")))
		default:
			_, _ = w.Write([]byte(recorded(t, "lend_borrow.json")))
		}
	}))
	defer srv.Close()
	limits := ratelimit.NewRegistry()
	c := NewClient(Config{PoolsURL: srv.URL, ProtocolsURL: srv.URL, CoinsURL: srv.URL,
		Transport: limits.Transport(ratelimit.Credential{Provider: ProviderName}, nil)})

	start := time.Now()
	_, err := c.RateHistory(t.Context(), "p")
	require.ErrorContains(t, err, "status 429")
	_, err = c.YieldPools(t.Context())
	require.NoError(t, err)
	_, err = c.Loans(t.Context())
	require.NoError(t, err)
	assert.Greater(t, time.Since(start), 500*time.Millisecond, "the fourth request waited: the history took its share of the burst")
	usage := limits.Snapshot()
	require.Len(t, usage, 1, "one budget")
	assert.EqualValues(t, 1, usage[0].Backoffs, "the refusal is counted")

	refusePools.Store(true)
	_, err = c.Loans(t.Context())
	require.ErrorContains(t, err, "status 429")
	_, err = c.RateHistory(t.Context(), "p")
	require.ErrorIs(t, err, ratelimit.ErrFrozen)
	assert.EqualValues(t, 1, charts.Load(), "not sent")
}
