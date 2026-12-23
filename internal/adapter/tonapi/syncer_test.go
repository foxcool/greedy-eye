package tonapi

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestSyncer points a syncer at a stub serving the account and jettons
// endpoints. Either body may be empty to make that endpoint fail.
func newTestSyncer(t *testing.T, accountBody, jettonsBody string) *WalletSyncerAdapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := accountBody
		if strings.HasSuffix(r.URL.Path, "/jettons") {
			body = jettonsBody
		}
		if body == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	client := NewClient(Config{})
	client.baseURL = srv.URL
	return NewWalletSyncer(client)
}

// TestSyncWallet_NativeAndJettons covers the happy path. Balances arrive as
// raw integers already, so they pass through untouched — the failure mode to
// guard against is a large nanoton balance losing precision via float64.
func TestSyncWallet_NativeAndJettons(t *testing.T) {
	syncer := newTestSyncer(t,
		`{"balance":1592537944127325,"status":"active"}`,
		`{"balances":[
			{"balance":"4280000000000","wallet_address":{"is_scam":false},
			 "jetton":{"address":"0:e968","name":"Tether USD","symbol":"USDT","decimals":6,"verification":"whitelist"}},
			{"balance":"91000000000","wallet_address":{"is_scam":false},
			 "jetton":{"address":"0:aaaa","name":"Tonstakers TON","symbol":"tsTON","decimals":9,"verification":"whitelist"}}
		]}`)

	balances, err := syncer.SyncWallet(context.Background(), "EQCD39", []string{"ton"})
	require.NoError(t, err)
	require.Len(t, balances, 3)

	assert.Equal(t, "TON", balances[0].Symbol)
	assert.Equal(t, "1592537944127325", balances[0].Amount, "nanoton balance must survive exactly")
	assert.Equal(t, 9, balances[0].Decimals)

	assert.Equal(t, "USDT", balances[1].Symbol)
	assert.Equal(t, 6, balances[1].Decimals)
	assert.Equal(t, "0:e968", balances[1].ContractAddress)

	// Liquid staking needs no special handling: tsTON is an ordinary jetton.
	assert.Equal(t, "tsTON", balances[2].Symbol)
}

// TestSyncWallet_ReturnsFlaggedJettons: what tonapi flags is returned with its
// flags, not dropped. A dropped balance vanished from the total and from
// quarantine alike, and a provider false positive could not be disputed. The
// third fixture is copied from a live response: airdrop spam carrying a phishing
// domain in the ticker that tonapi flags neither way, so it carries no flag.
func TestSyncWallet_ReturnsFlaggedJettons(t *testing.T) {
	syncer := newTestSyncer(t,
		`{"balance":0}`,
		`{"balances":[
			{"balance":"1","wallet_address":{"is_scam":false},
			 "jetton":{"address":"0:b1","symbol":"GRAM Unlock at gramunlock.org","decimals":9,"verification":"blacklist"}},
			{"balance":"2","wallet_address":{"is_scam":true},
			 "jetton":{"address":"0:f2","symbol":"FAKE","decimals":9,"verification":"none"}},
			{"balance":"3","wallet_address":{"is_scam":false},
			 "jetton":{"address":"0:c3","symbol":"TONNEL 💎 Unlock at TONNEL.ME","decimals":9,"verification":"none"}},
			{"balance":"4","wallet_address":{"is_scam":false},
			 "jetton":{"address":"0:e968","symbol":"USDT","decimals":6,"verification":"whitelist"}}
		]}`)

	balances, err := syncer.SyncWallet(context.Background(), "EQCD39", []string{"ton"})
	require.NoError(t, err)
	require.Len(t, balances, 4, "flagged jettons are returned, not dropped")

	byContract := map[string]int{}
	for i, b := range balances {
		byContract[b.ContractAddress] = i
		assert.Equal(t, ProviderName, b.VerdictProvider,
			"every jetton names the provider, so its silence can retract an earlier flag")
	}

	blacklisted := balances[byContract["0:b1"]]
	assert.True(t, blacklisted.Blacklisted)
	assert.False(t, blacklisted.HolderFlagged)
	assert.Equal(t, "1", blacklisted.Amount)

	holderFlagged := balances[byContract["0:f2"]]
	assert.True(t, holderFlagged.HolderFlagged, "is_scam flags the holder's jetton wallet")
	assert.False(t, holderFlagged.Blacklisted, "and says nothing about the jetton")

	unflagged := balances[byContract["0:c3"]]
	assert.False(t, unflagged.Blacklisted)
	assert.False(t, unflagged.HolderFlagged)

	whitelisted := balances[byContract["0:e968"]]
	assert.False(t, whitelisted.Blacklisted, "whitelist is not a flag either way")
	assert.Nil(t, whitelisted.ProviderSpam)
	assert.Nil(t, whitelisted.ContractVerified)
}

// TestSyncWallet_JettonFailureKeepsNative: the native balance is the largest
// position on most accounts, so a jetton listing error must not discard it.
func TestSyncWallet_JettonFailureKeepsNative(t *testing.T) {
	syncer := newTestSyncer(t, `{"balance":5000000000}`, "")

	balances, err := syncer.SyncWallet(context.Background(), "EQCD39", []string{"ton"})
	require.Error(t, err)
	require.Len(t, balances, 1)
	assert.Equal(t, "TON", balances[0].Symbol)
	assert.Equal(t, "5000000000", balances[0].Amount)
}

// TestSyncWallet_EmptyAccount: an unused address yields no position rather
// than a zero one.
func TestSyncWallet_EmptyAccount(t *testing.T) {
	syncer := newTestSyncer(t, `{"balance":0,"status":"nonexist"}`, `{"balances":[]}`)

	balances, err := syncer.SyncWallet(context.Background(), "EQCD39", []string{"ton"})
	require.NoError(t, err)
	assert.Empty(t, balances)
}

// TestHandlesAddress routes auto-discovery. TON's user-facing form is
// base64url, which admits characters SS58 forbids — that is what keeps the
// two ecosystems from claiming each other's accounts.
func TestHandlesAddress(t *testing.T) {
	tests := []struct {
		address string
		want    bool
	}{
		{"EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N", true},                   // bounceable
		{"UQAoM6ZQhF_1uK7zhbzs9uAcYcnJT10QMKrsFI04l3jL0iQb", true},                   // non-bounceable, has _
		{"0:83dfd552e63729b472fcbcc8c45ebcc6691702558b68ec7527e1ba403a0f31a8", true}, // raw
		{"5DsvsaNbaA4JPXPRJHA2wWDMv4oJaWKQDbrUKEeELRfrto7Q", false},                  // SS58
		{"0x75304308839f839a553b60b5671bb2f043420167", false},                        // EVM
		{"", false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, HandlesAddress(tt.address), tt.address)
	}
}

func TestSyncWallet_RejectsForeignChain(t *testing.T) {
	syncer := newTestSyncer(t, `{"balance":1}`, `{"balances":[]}`)

	_, err := syncer.SyncWallet(context.Background(), "EQCD39", []string{"polkadot"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "polkadot")
}

// TestSyncWallet_UnreadableDecimalsCostOneToken: failing the decode over one
// token would refuse every other balance on the page.
func TestSyncWallet_UnreadableDecimalsCostOneToken(t *testing.T) {
	balances, err := newTestSyncer(t, `{"balance":0}`, `{"balances":[
		{"balance":"1","jetton":{"address":"0:bad","symbol":"BAD","decimals":1e30}},
		{"balance":"100","jetton":{"address":"0:900d","symbol":"GOOD","decimals":8}}
	]}`).SyncWallet(t.Context(), "EQCD39", []string{"ton"})
	require.NoError(t, err)
	require.Len(t, balances, 2)
	assert.Equal(t, math.MaxInt32, balances[0].Decimals, "out of every bound, for the sync to refuse")
	assert.Equal(t, 8, balances[1].Decimals)
}
