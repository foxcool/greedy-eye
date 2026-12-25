package subscan

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/entity"
)

// Wallet addresses in this repository's adapter tests are generated, never
// taken from a wallet: the public key is the bytes 0x01, 0x02, ... 0x20 (the
// first 20 of them where a chain uses a 20-byte hash), encoded per chain with a
// valid checksum. Ascending bytes, so a reversed or shifted read is caught.
//
// The storage keys below are derived from that key. The values are invented and
// keep the byte layout a Hydration node answers with: nonce and three reference
// counters (u32), then free, reserved, frozen and flags (u128, little endian).
const (
	controllerAddress = "5C62W7ELLAAfjCQeBU3me9ykaYomD8XTg2B9Hk6ki6Cm3v58"
	controllerKey     = "0x26aa394eea5630e07c48ae0c9558cef7b99d880ec681799c0cf30e8886371da92dccd599abfe1920a1cff8a7358231430102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	controllerAccount = "0x01000000010000000100000000000000010004bfc91b8e0000000000000000000000000000000000000000000000000000803d1a4b8e8a00000000000000000000000000000000000000000000000080"
)

// The controller's Tokens entries: asset 10 holds 150 USDT, asset 670 (stHDX)
// holds nothing. The registry entries are the chain's own.
const (
	controllerUSDTKey  = "0x99971b5749ac43e0235e41b0d37869188ee7418a6531173d60d1f6a82d8f4d512dccd599abfe1920a1cff8a7358231430102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20a6b274250e6753f00a000000"
	controllerUSDT     = "0x80d1f0080000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
	controllerStHDXKey = "0x99971b5749ac43e0235e41b0d37869188ee7418a6531173d60d1f6a82d8f4d512dccd599abfe1920a1cff8a7358231430102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20164e2d6bb3a9ee299e020000"
	controllerStHDX    = "0x000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"

	registryUSDTKey = "0x6e9a9b71050cd23f2d7d1b72e8c1a625682a59d51ab9e48a8c8cc418ff9708d21523c4974e05c5b917b6037dec663b5d0a000000"
	registryHDX     = "0124487964726174696f6e000010a5d4e80000000000000000000000010c484458010c0001"
	registryUSDT    = "01185465746865720010270000000000000000000000000000011055534454010601005039278c040000000000000000000001"
	registryStHDX   = "01147374484458000000000000000000000000000000000001147374484458010c0001"
)

// rpcStub answers the two methods the RPC path calls. storage maps a storage
// key to its value; a key absent from it answers null, as a node does for an
// account it has never seen.
type rpcStub struct {
	storage    map[string]string
	properties string
	requests   []*http.Request
}

func newRPCStub(t *testing.T, storage map[string]string) *httptest.Server {
	t.Helper()
	return newRPCStubWith(t, &rpcStub{storage: storage})
}

func newRPCStubWith(t *testing.T, stub *rpcStub) *httptest.Server {
	t.Helper()
	if stub.properties == "" {
		stub.properties = `{"tokenDecimals":12,"tokenSymbol":"HDX"}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.requests = append(stub.requests, r)
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		str := func(i int) string {
			var v string
			_ = json.Unmarshal(req.Params[i], &v)
			return v
		}
		result := "null"
		switch req.Method {
		case "system_properties":
			result = stub.properties
		case "state_getStorage":
			if v, ok := stub.storage[str(0)]; ok {
				result = `"` + v + `"`
			}
		case "state_getKeysPaged":
			var count int
			_ = json.Unmarshal(req.Params[1], &count)
			keys := []string{}
			for k := range stub.storage {
				if strings.HasPrefix(k, str(0)) && k > str(2) {
					keys = append(keys, k)
				}
			}
			slices.Sort(keys)
			keys = keys[:min(count, len(keys))]
			b, _ := json.Marshal(keys)
			result = string(b)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newRPCSyncer(t *testing.T, stub *rpcStub) *WalletSyncerAdapter {
	t.Helper()
	client := NewClient(Config{APIKey: "test-key"})
	client.baseURLOverride = "http://subscan.invalid" // any Subscan call fails the test
	client.rpcURLOverride = newRPCStubWith(t, stub).URL
	return NewWalletSyncer(client)
}

// TestSS58PublicKeyBuildsTheStorageKey: the storage key is derived from the
// address, and a wrong derivation reads somebody else's empty account as this
// one's — a zero, not an error. Pinned against a key derived independently.
func TestSS58PublicKeyBuildsTheStorageKey(t *testing.T) {
	pub, err := ss58PublicKey(controllerAddress)
	require.NoError(t, err)
	assert.Equal(t, "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20", hex.EncodeToString(pub))
	assert.Equal(t, controllerKey, "0x"+systemAccountPrefix+blake2128Concat(pub))
}

// TestSyncWallet_HydrationFromChainState: 40000.000000000001 HDX, 39000 of it
// frozen by one lock. The last digit does not survive a float64.
func TestSyncWallet_HydrationFromChainState(t *testing.T) {
	syncer := newRPCSyncer(t, &rpcStub{storage: map[string]string{controllerKey: controllerAccount}})

	balances, err := syncer.SyncWallet(context.Background(), controllerAddress, []string{"hydration"})
	require.NoError(t, err)
	require.Len(t, balances, 2)

	assert.Equal(t, "40000000000000001", sumAmounts(t, balances), "free + reserved, reserved being zero")
	for _, b := range balances {
		assert.Equal(t, "HDX", b.Symbol)
		assert.Equal(t, 12, b.Decimals)
		assert.Equal(t, "hydration", b.Chain)
	}
	assert.Equal(t, entity.LiquidityLiquid, balances[0].Liquidity)
	assert.Equal(t, "1000000000000001", balances[0].Amount, "free - frozen")
	assert.Equal(t, entity.LiquidityLocked, balances[1].Liquidity,
		"a frozen pool is locked, a state with no counterpart, not an unpartitioned balance")
	assert.Equal(t, "39000000000000000", balances[1].Amount)
}

// TestSyncWallet_HydrationUnknownAccount: a node answers null for an address it
// has never seen. That is an empty wallet, not a failure and not a zero row.
func TestSyncWallet_HydrationUnknownAccount(t *testing.T) {
	balances, err := newRPCSyncer(t, &rpcStub{}).SyncWallet(context.Background(), controllerAddress, []string{"hydration"})
	require.NoError(t, err)
	assert.Empty(t, balances)
}

// TestSyncWallet_HydrationDecimalsComeFromTheChain: the table's 12 is a
// fallback the RPC path never uses. A chain stating another precision wins,
// in either of the two shapes system_properties comes in.
func TestSyncWallet_HydrationDecimalsComeFromTheChain(t *testing.T) {
	for name, props := range map[string]string{
		"scalar": `{"tokenDecimals":10,"tokenSymbol":"HDX"}`,
		"array":  `{"tokenDecimals":[10,6],"tokenSymbol":["HDX","USDT"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			syncer := newRPCSyncer(t, &rpcStub{storage: map[string]string{controllerKey: controllerAccount}, properties: props})
			balances, err := syncer.SyncWallet(context.Background(), controllerAddress, []string{"hydration"})
			require.NoError(t, err)
			require.NotEmpty(t, balances)
			assert.Equal(t, 10, balances[0].Decimals)
			assert.Equal(t, "HDX", balances[0].Symbol)
		})
	}
}

// TestSyncWallet_HydrationRefusesWhatItCannotRead: no stated precision, or a
// value shorter than the layout, is a chain error. Either would otherwise be
// read as a number, and a wrong one.
func TestSyncWallet_HydrationRefusesWhatItCannotRead(t *testing.T) {
	for name, stub := range map[string]*rpcStub{
		"no decimals":   {storage: map[string]string{controllerKey: controllerAccount}, properties: `{"tokenSymbol":"HDX"}`},
		"short account": {storage: map[string]string{controllerKey: controllerAccount[:66]}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newRPCSyncer(t, stub).SyncWallet(context.Background(), controllerAddress, []string{"hydration"})
			require.Error(t, err)
			assert.Contains(t, entity.FailedChains(err), "hydration")
		})
	}
}

// TestRPCRequestsCarryNoSubscanKey: the node is a third party's. The Subscan
// key must not travel there, and the request must go through the RPC budget,
// not Subscan's.
func TestRPCRequestsCarryNoSubscanKey(t *testing.T) {
	stub := &rpcStub{storage: map[string]string{controllerKey: controllerAccount}}
	srv := newRPCStubWith(t, stub)

	subscanTr := &countingTransport{base: http.DefaultTransport}
	rpcTr := &countingTransport{base: http.DefaultTransport}
	client := NewClient(Config{APIKey: "test-key", Transport: subscanTr, RPCTransport: rpcTr})
	client.rpcURLOverride = srv.URL

	_, err := NewWalletSyncer(client).SyncWallet(context.Background(), controllerAddress, []string{"hydration"})
	require.NoError(t, err)

	assert.Zero(t, subscanTr.calls, "Subscan's budget pays nothing for a chain node")
	assert.Equal(t, 3, rpcTr.calls, "properties, native account, token keys")
	for _, r := range stub.requests {
		assert.Empty(t, r.Header.Get("X-API-Key"))
		assert.NotEmpty(t, r.Header.Get("User-Agent"), "the public node answers 403 without one")
	}
}

// TestStateBalances_AReserveIsNotGuessedAt: with anything reserved, or a floor
// above free, the position stays whole and unpartitioned.
func TestStateBalances_AReserveIsNotGuessedAt(t *testing.T) {
	net := networks["hydration"]
	whole := func(s NativeState) []entity.WalletBalance { return stateBalances("hydration", net, s) }

	got := whole(NativeState{Free: d(t, "100"), Reserved: d(t, "5"), Frozen: d(t, "10"), Decimals: 12, Symbol: "HDX"})
	require.Len(t, got, 1)
	assert.Equal(t, entity.LiquidityUnknown, got[0].Liquidity)
	assert.Equal(t, "105", got[0].Amount)

	got = whole(NativeState{Free: d(t, "100"), Reserved: d(t, "0"), Frozen: d(t, "150"), Decimals: 12, Symbol: "HDX"})
	require.Len(t, got, 1)
	assert.Equal(t, "100", got[0].Amount)

	got = whole(NativeState{Free: d(t, "100"), Reserved: d(t, "0"), Frozen: d(t, "0"), Decimals: 12, Symbol: "HDX"})
	require.Len(t, got, 1)
	assert.Equal(t, entity.LiquidityLiquid, got[0].Liquidity, "nothing frozen is exactly liquid")
}

// TestStateBalances_FrozenPoolIsLocked: a reconciled balance splits into the
// spendable part and a locked pool. The frozen part is a state of its own with
// no counterpart, so a later snapshot missing it zeroes it rather than treating
// it as the other stamp of the liquid balance.
func TestStateBalances_FrozenPoolIsLocked(t *testing.T) {
	net := networks["hydration"]
	got := stateBalances("hydration", net, NativeState{
		Free: d(t, "100"), Reserved: d(t, "0"), Frozen: d(t, "20"), Decimals: 12, Symbol: "HDX",
	})
	require.Len(t, got, 2)
	assert.Equal(t, entity.LiquidityLiquid, got[0].Liquidity)
	assert.Equal(t, "80", got[0].Amount)
	assert.Equal(t, entity.LiquidityLocked, got[1].Liquidity)
	assert.Equal(t, "20", got[1].Amount)
}

func d(t *testing.T, s string) decimal.Decimal {
	t.Helper()
	v, err := decimal.NewFromString(s)
	require.NoError(t, err)
	return v
}

// TestSyncWalletAnswered_AnEmptyChainAnswered: a chain that answered with
// nothing held is reported as answered — the only evidence that ends a run of
// failures on an address holding nothing there (personal-uvbn). A chain that
// failed is not.
func TestSyncWalletAnswered_AnEmptyChainAnswered(t *testing.T) {
	client := NewClient(Config{APIKey: "test-key"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "too many", http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	client.baseURLOverride = srv.URL
	client.rpcURLOverride = newRPCStub(t, nil).URL

	balances, answered, err := NewWalletSyncer(client).SyncWalletAnswered(
		context.Background(), controllerAddress, []string{"hydration", "polkadot"})
	assert.Empty(t, balances)
	assert.Equal(t, []string{"hydration"}, answered, "empty hydration answered; polkadot refused")
	assert.Contains(t, entity.FailedChains(err), "polkadot")
}

// TestSyncWallet_HydrationTokens: USDT in the Tokens pallet is read beside
// native HDX. stHDX at zero is a spent entry, not a position.
func TestSyncWallet_HydrationTokens(t *testing.T) {
	syncer := newRPCSyncer(t, &rpcStub{storage: map[string]string{
		controllerKey:      controllerAccount,
		controllerUSDTKey:  controllerUSDT,
		controllerStHDXKey: controllerStHDX,
		registryUSDTKey:    "0x" + registryUSDT,
	}})

	balances, err := syncer.SyncWallet(context.Background(), controllerAddress, []string{"hydration"})
	require.NoError(t, err)
	require.Len(t, balances, 3, "two HDX rows and USDT")

	usdt := balances[2]
	assert.Equal(t, "USDT", usdt.Symbol)
	assert.Equal(t, "USDT on Hydration", usdt.Name)
	assert.Equal(t, "150000000", usdt.Amount)
	assert.Equal(t, 6, usdt.Decimals)
	assert.Equal(t, "asset_registry/10", usdt.ContractAddress, "the registry id is the identity, not the ticker")
	assert.Equal(t, "hydration", usdt.Chain)
	assert.Equal(t, entity.LiquidityLiquid, usdt.Liquidity)
}

// TestSyncWallet_HydrationTokenWithoutRegistryEntry: a held token the registry
// cannot describe is named, and the rest of the chain still answers.
func TestSyncWallet_HydrationTokenWithoutRegistryEntry(t *testing.T) {
	balances, answered, err := newRPCSyncer(t, &rpcStub{storage: map[string]string{
		controllerKey:     controllerAccount,
		controllerUSDTKey: controllerUSDT,
	}}).SyncWalletAnswered(context.Background(), controllerAddress, []string{"hydration"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "token 10 is not in the asset registry")
	assert.Empty(t, entity.FailedChains(err))
	assert.Equal(t, []string{"hydration"}, answered)
	assert.Len(t, balances, 2, "native HDX still read")
}

// TestSyncWallet_HydrationTokenReadFailsTheChain: a token entry that cannot be
// read fails the whole chain. Answering without it would let reconciliation
// zero the position as spent.
func TestSyncWallet_HydrationTokenReadFailsTheChain(t *testing.T) {
	balances, answered, err := newRPCSyncer(t, &rpcStub{storage: map[string]string{
		controllerKey:     controllerAccount,
		controllerUSDTKey: controllerUSDT[:34],
	}}).SyncWalletAnswered(context.Background(), controllerAddress, []string{"hydration"})

	require.Error(t, err)
	assert.Contains(t, entity.FailedChains(err), "hydration")
	assert.Empty(t, answered)
	assert.Empty(t, balances)
}

// TestGetTokenStates_PagesThroughKeys: an address with more entries than one
// page holds is read to the end, not cut at the page size.
func TestGetTokenStates_PagesThroughKeys(t *testing.T) {
	pub, err := ss58PublicKey(controllerAddress)
	require.NoError(t, err)
	prefix := "0x" + tokensAccountsPrefix + blake2128Concat(pub)

	storage := map[string]string{}
	for id := range uint32(keysPageSize + 50) {
		// The twox64 half of the key does not matter to the reader; a fixed
		// hash keeps the stub's ordering the id's.
		key := prefix + "000000000000" + hex.EncodeToString(binary.BigEndian.AppendUint16(nil, uint16(id))) + hex.EncodeToString(binary.LittleEndian.AppendUint32(nil, id))
		storage[key] = controllerStHDX
	}
	client := NewClient(Config{APIKey: "test-key"})
	stub := &rpcStub{storage: storage}
	client.rpcURLOverride = newRPCStubWith(t, stub).URL

	tokens, skipped, err := client.GetTokenStates(context.Background(), "hydration", controllerAddress)
	require.NoError(t, err)
	assert.Empty(t, tokens, "all held at zero")
	assert.Empty(t, skipped)
	assert.Len(t, stub.requests, 2+keysPageSize+50, "two key pages, then one read per key")
}

func TestDecodeAssetDetails(t *testing.T) {
	for name, tc := range map[string]struct {
		hex      string
		symbol   string
		decimals int32
	}{
		"HDX, no rate limit":    {registryHDX, "HDX", 12},
		"USDT, with rate limit": {registryUSDT, "USDT", 6},
		"stHDX, zero deposit":   {registryStHDX, "stHDX", 12},
	} {
		t.Run(name, func(t *testing.T) {
			b, err := hex.DecodeString(tc.hex)
			require.NoError(t, err)
			symbol, decimals, err := decodeAssetDetails(b)
			require.NoError(t, err)
			assert.Equal(t, tc.symbol, symbol)
			assert.Equal(t, tc.decimals, decimals)
		})
	}

	// USDT with decimals cut to None: a refusal, never whole units.
	noDecimals, err := hex.DecodeString(strings.Replace(registryUSDT, "010601", "0001", 1))
	require.NoError(t, err)
	_, _, err = decodeAssetDetails(noDecimals)
	assert.ErrorContains(t, err, "no decimals")

	// A trailing byte the layout does not have: the fields before it are not
	// trusted either.
	longer, err := hex.DecodeString(registryUSDT + "00")
	require.NoError(t, err)
	_, _, err = decodeAssetDetails(longer)
	assert.ErrorContains(t, err, "unexpected layout")

	_, _, err = decodeAssetDetails([]byte{1, 0x18, 'T'})
	assert.ErrorContains(t, err, "truncated")
}

// TestGetTokenStates_RefusesAMisbehavingPager: a node that ignores the cursor
// and answers the same full page forever is an error, not a three-minute spin
// to the sync deadline. A key outside the account's prefix is refused too.
func TestGetTokenStates_RefusesAMisbehavingPager(t *testing.T) {
	pub, err := ss58PublicKey(controllerAddress)
	require.NoError(t, err)
	prefix := "0x" + tokensAccountsPrefix + blake2128Concat(pub)

	for name, page := range map[string]func() []string{
		"repeats a page": func() []string {
			keys := make([]string, keysPageSize)
			for i := range keys {
				keys[i] = prefix + fmt.Sprintf("%024x", i)
			}
			return keys
		},
		"strays outside": func() []string { return []string{controllerKey} },
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				b, _ := json.Marshal(page())
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(b) + `}`))
			}))
			t.Cleanup(srv.Close)
			client := NewClient(Config{APIKey: "test-key"})
			client.rpcURLOverride = srv.URL

			_, _, err := client.GetTokenStates(context.Background(), "hydration", controllerAddress)
			require.ErrorContains(t, err, "out of order or outside the account")
			assert.LessOrEqual(t, calls, 2, "stops at the first page that does not advance")
		})
	}
}
