package credentials

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSource struct {
	user   map[string][]*entity.Account // userID → accounts
	system []*entity.Account
	// operator is the user chosen for unattended work; empty is nobody.
	operator string
	err      error
}

func (f *fakeSource) ListUserAccountsByCapability(_ context.Context, userID string, _ entity.AccountCapability) ([]*entity.Account, error) {
	return f.user[userID], f.err
}

func (f *fakeSource) ListSystemAccountsByCapability(_ context.Context, _ entity.AccountCapability) ([]*entity.Account, error) {
	return f.system, f.err
}

func (f *fakeSource) UnattendedOperator(context.Context) (string, time.Time, error) {
	return f.operator, time.Time{}, f.err
}

// ListCapabilityOwners answers from the same map the accounts come from, so a
// fixture cannot describe an owner who holds nothing.
func (f *fakeSource) ListCapabilityOwners(_ context.Context, _ entity.AccountCapability) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	owners := make([]string, 0, len(f.user))
	for userID, accounts := range f.user {
		if len(accounts) > 0 {
			owners = append(owners, userID)
		}
	}
	sort.Strings(owners)
	return owners, nil
}

type fakeSyncer struct{ name string }

func (f *fakeSyncer) SyncWallet(_ context.Context, _ string, _ []string) ([]entity.WalletBalance, error) {
	return nil, nil
}

type fakeProvider struct{ name string }

func (f *fakeProvider) FetchPrices(_ context.Context, _ []*entity.Asset) ([]entity.StoredPrice, error) {
	return nil, nil
}
func (f *fakeProvider) BaseAssetSymbol() string         { return "USD" }
func (f *fakeProvider) BaseAssetType() entity.AssetType { return entity.AssetTypeForex }
func (f *fakeProvider) Binding() entity.PriceBinding    { return entity.PriceBinding{} }

// served names a provider's keys in the order a fetch tries them.
func served(providers map[string][]marketdata.PriceProvider, slug string) []string {
	var out []string
	for _, p := range providers[slug] {
		out = append(out, p.(*fakeProvider).name)
	}
	return out
}

// keyIDs names the accounts behind a provider's keys, in order.
func keyIDs(inv PriceInventory, slug string) []string {
	var out []string
	for _, k := range inv.Keys[slug] {
		out = append(out, k.AccountID)
	}
	return out
}

func account(id, provider string, updatedAt time.Time) *entity.Account {
	return &entity.Account{
		ID:        id,
		Data:      map[string]string{DataProviderKey: provider, "api_key": "k-" + id},
		UpdatedAt: updatedAt,
	}
}

func syncerFactory(builds *int) WalletSyncerFactory {
	return func(a *entity.Account) (entity.WalletSyncer, error) {
		*builds++
		return &fakeSyncer{name: a.ID}, nil
	}
}

func TestWalletSyncerForPrefersUserAccount(t *testing.T) {
	now := time.Now()
	var builds int
	r := NewResolver(Config{
		Source: &fakeSource{
			user:   map[string][]*entity.Account{"u1": {account("own", "moralis", now)}},
			system: []*entity.Account{account("shared", "moralis", now)},
		},
		WalletSyncers: map[string]WalletProvider{"moralis": {Factory: syncerFactory(&builds)}},
	})

	s, err := r.WalletSyncerFor(context.Background(), "u1", "0xabc", nil)
	require.NoError(t, err)
	assert.Equal(t, "own", s.(*fakeSyncer).name)
}

func TestWalletSyncerForFallsBackToSystem(t *testing.T) {
	now := time.Now()
	var builds int
	r := NewResolver(Config{
		Source:        &fakeSource{system: []*entity.Account{account("shared", "moralis", now)}},
		WalletSyncers: map[string]WalletProvider{"moralis": {Factory: syncerFactory(&builds)}},
	})

	s, err := r.WalletSyncerFor(context.Background(), "u1", "0xabc", nil)
	require.NoError(t, err)
	assert.Equal(t, "shared", s.(*fakeSyncer).name)

	// No candidates at all resolves to nothing. There is no catch-all to fall
	// back on: one would answer for chains it cannot reach.
	r = NewResolver(Config{
		Source:        &fakeSource{},
		WalletSyncers: map[string]WalletProvider{"moralis": {Factory: syncerFactory(&builds)}},
	})
	s, err = r.WalletSyncerFor(context.Background(), "u1", "0xabc", nil)
	require.NoError(t, err)
	assert.Nil(t, s)
}

func TestWalletSyncerForSkipsUnknownProviderSlug(t *testing.T) {
	now := time.Now()
	var builds int
	r := NewResolver(Config{
		Source: &fakeSource{
			user: map[string][]*entity.Account{"u1": {
				account("etherscan-key", "etherscan", now), // no factory registered
			}},
		},
		WalletSyncers: map[string]WalletProvider{"moralis": {Factory: syncerFactory(&builds)}},
	})

	s, err := r.WalletSyncerFor(context.Background(), "u1", "0xabc", nil)
	require.NoError(t, err)
	assert.Nil(t, s)
	assert.Zero(t, builds)
}

// TestWalletSyncerForRoutesByChain is the core of non-EVM support: each
// provider serves its own ecosystem, and an account must reach exactly the
// syncer that covers its chains — never a foreign one, which would report an
// empty wallet instead of failing.
func TestWalletSyncerForRoutesByChain(t *testing.T) {
	now := time.Now()
	var evmBuilds, dotBuilds int
	source := &fakeSource{user: map[string][]*entity.Account{"u1": {
		account("moralis-key", "moralis", now),
		account("subscan-key", "subscan", now),
	}}}
	cfg := Config{
		Source: source,
		WalletSyncers: map[string]WalletProvider{
			"moralis": {Factory: syncerFactory(&evmBuilds), Chains: []string{"eth", "base", "polygon"}},
			"subscan": {Factory: syncerFactory(&dotBuilds), Chains: []string{"polkadot", "kusama"}},
		},
	}

	tests := []struct {
		name   string
		chains []string
		want   string // resolved account ID, "" when nothing must match
	}{
		{"single evm chain", []string{"eth"}, "moralis-key"},
		{"several evm chains", []string{"eth", "polygon"}, "moralis-key"},
		{"substrate chain", []string{"polkadot"}, "subscan-key"},
		{"substrate multi-network", []string{"polkadot", "kusama"}, "subscan-key"},
		{"unknown chain resolves nothing", []string{"ton"}, ""},
		// A provider must cover every requested chain: partial coverage would
		// silently drop the balances of the chain it cannot reach.
		{"chains split across providers", []string{"eth", "polkadot"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewResolver(cfg).WalletSyncerFor(context.Background(), "u1", "0xabc", tt.chains)
			require.NoError(t, err)
			if tt.want == "" {
				assert.Nil(t, s)
				return
			}
			require.NotNil(t, s)
			assert.Equal(t, tt.want, s.(*fakeSyncer).name)
		})
	}
}

// TestWalletSyncerForAutoDiscoveryRoutesByAddress covers accounts that name no
// chain — the common case, since the UI does not require one. There is nothing
// but the address to route on, so each provider claims its own address shape
// and then sweeps its own chains.
//
// This is also the regression guard for EVM accounts created before chain
// routing existed: they carry an address and nothing else.
func TestWalletSyncerForAutoDiscoveryRoutesByAddress(t *testing.T) {
	now := time.Now()
	var evmBuilds, dotBuilds int
	cfg := Config{
		Source: &fakeSource{user: map[string][]*entity.Account{"u1": {
			account("moralis-key", "moralis", now),
			account("subscan-key", "subscan", now),
		}}},
		WalletSyncers: map[string]WalletProvider{
			"moralis": {
				Factory:        syncerFactory(&evmBuilds),
				Chains:         []string{"eth", "base"},
				HandlesAddress: func(a string) bool { return strings.HasPrefix(a, "0x") },
			},
			"subscan": {
				Factory:        syncerFactory(&dotBuilds),
				Chains:         []string{"polkadot", "kusama"},
				HandlesAddress: func(a string) bool { return !strings.HasPrefix(a, "0x") },
			},
		},
	}

	tests := []struct {
		name    string
		address string
		want    string
	}{
		{"evm address", "0x0102030405060708090a0b0c0d0e0f1011121314", "moralis-key"},
		{"ss58 address", "5C62W7ELLAAfjCQeBU3me9ykaYomD8XTg2B9Hk6ki6Cm3v58", "subscan-key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewResolver(cfg).WalletSyncerFor(context.Background(), "u1", tt.address, nil)
			require.NoError(t, err)
			require.NotNil(t, s)
			assert.Equal(t, tt.want, s.(*fakeSyncer).name)
		})
	}
}

// TestWalletSyncerForAutoDiscoveryNeedsAnAddressClaim: a provider that does not
// claim address shapes stays out of auto-discovery rather than being tried
// blindly, which would sync the wrong ecosystem and report an empty wallet.
func TestWalletSyncerForAutoDiscoveryNeedsAnAddressClaim(t *testing.T) {
	now := time.Now()
	var builds int
	cfg := Config{
		Source:        &fakeSource{user: map[string][]*entity.Account{"u1": {account("subscan-key", "subscan", now)}}},
		WalletSyncers: map[string]WalletProvider{"subscan": {Factory: syncerFactory(&builds), Chains: []string{"polkadot"}}},
	}
	s, err := NewResolver(cfg).WalletSyncerFor(context.Background(), "u1", "0xabc", nil)
	require.NoError(t, err)
	assert.Nil(t, s)

	// A provider declaring no chains stays catch-all for any chain.
	cfg.WalletSyncers = map[string]WalletProvider{"subscan": {Factory: syncerFactory(&builds)}}
	s, err = NewResolver(cfg).WalletSyncerFor(context.Background(), "u1", "0xabc", []string{"anything"})
	require.NoError(t, err)
	assert.Equal(t, "subscan-key", s.(*fakeSyncer).name)
}

func TestResolverPropagatesSourceErrors(t *testing.T) {
	r := NewResolver(Config{Source: &fakeSource{err: errors.New("db down")}})

	_, err := r.WalletSyncerFor(context.Background(), "u1", "0xabc", nil)
	assert.ErrorContains(t, err, "db down")
	_, err = r.PriceProvidersFor(context.Background(), "u1")
	assert.ErrorContains(t, err, "db down")
}

// PriceProviderFactory alias sanity: keep marketdata import used even if tests change.
var _ marketdata.PriceProvider = (*fakeProvider)(nil)
var _ entity.WalletSyncer = (*fakeSyncer)(nil)

// TestNoSyncerRatherThanTheWrongOne: with no account routing to this address
// there is no fallback. A catch-all would reach for an EVM syncer on a
// Substrate address and report an empty wallet — which reads as "you hold
// nothing" rather than as an error, and is worse than having no syncer at all.
func TestNoSyncerRatherThanTheWrongOne(t *testing.T) {
	r := NewResolver(Config{Source: &fakeSource{}})

	s, err := r.WalletSyncerFor(context.Background(), "u1", "0xabc", nil)
	require.NoError(t, err)
	assert.Nil(t, s)
}

// TestAccountOverridesAKeylessDefault: a public feed is registered by default,
// and an account naming the same slug replaces it. That is how a free source
// gets throttled after an enforcement notice, or given one deployment a smaller
// share — without the service growing a setting for it.
func TestAccountOverridesAKeylessDefault(t *testing.T) {
	now := time.Now()
	r := NewResolver(Config{
		Source: &fakeSource{system: []*entity.Account{account("sys-cbr", "cbr", now)}},
		PriceProviders: map[string]PriceProviderFactory{
			"cbr": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
		KeylessPriceProviders: map[string]marketdata.PriceProvider{
			"cbr": &fakeProvider{name: "default-cbr"},
		},
	})

	got, err := r.PriceProvidersFor(context.Background(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"sys-cbr"}, served(got, "cbr"), "the account replaces the default rather than queueing in front of it")
}

// TestKeylessDefaultStaysOutOfAKeyedFailoverChain: the default stands in for a
// slug nobody serves. Behind a keyed account it would be a way round that
// account's spent plan, and the inventory would count it as one of its keys.
func TestKeylessDefaultStaysOutOfAKeyedFailoverChain(t *testing.T) {
	now := time.Now()
	cfg := Config{
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
		KeylessPriceProviders: map[string]marketdata.PriceProvider{
			"coingecko": &fakeProvider{name: "keyless"},
		},
	}

	cfg.Source = &fakeSource{}
	r := NewResolver(cfg)
	inv, err := r.PriceInventoryFor(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, inv.Keys["coingecko"], 1)
	assert.Equal(t, "keyless", inv.Keys["coingecko"][0].Provider.(*fakeProvider).name)
	assert.Empty(t, inv.Keys["coingecko"][0].AccountID, "the default is no account's key")

	cfg.Source = &fakeSource{system: []*entity.Account{
		account("cg-1", "coingecko", now),
		account("cg-2", "coingecko", now.Add(-time.Hour)),
	}}
	r = NewResolver(cfg)
	got, err := r.PriceProvidersFor(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []string{"cg-1", "cg-2"}, served(got, "coingecko"),
		"two keys fail over between themselves and the default is not a third")
}

// TestKeylessDefaultCoversAnAccountThatCannotBeBuilt pins the current meaning
// of "no account serves the slug": a keyed account whose client cannot be built
// serves nothing, so the default stands in while the skip is still reported.
func TestKeylessDefaultCoversAnAccountThatCannotBeBuilt(t *testing.T) {
	r := NewResolver(Config{
		Source: &fakeSource{system: []*entity.Account{account("cg-broken", "coingecko", time.Now())}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(*entity.Account) (marketdata.PriceProvider, error) {
				return nil, errors.New("bad plan")
			},
		},
		KeylessPriceProviders: map[string]marketdata.PriceProvider{
			"coingecko": &fakeProvider{name: "keyless"},
		},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, inv.Keys["coingecko"], 1)
	assert.Empty(t, inv.Keys["coingecko"][0].AccountID)
	require.Len(t, inv.Skipped, 1)
	assert.Equal(t, entity.SkipCannotBuild, inv.Skipped[0].Kind)
}

// pricedBy builds a resolver whose CoinGecko and Binance providers are named
// after the account they came from.
func pricedBy(src *fakeSource) *Resolver {
	priced := func(a *entity.Account) (marketdata.PriceProvider, error) {
		if a.Data["api_key"] == "" {
			return nil, errors.New("no key")
		}
		return &fakeProvider{name: a.ID}, nil
	}
	return NewResolver(Config{
		Source:         src,
		PriceProviders: map[string]PriceProviderFactory{"coingecko": priced, "binance": priced},
	})
}

func ownedBy(userID string, a *entity.Account) *entity.Account {
	a.UserID = userID
	return a
}

// TestUnattendedWorkUsesTheChosenOperator: the operator's own accounts serve
// work with nobody in context, and how many other people hold a key changes
// neither which keys serve nor in what order.
func TestUnattendedWorkUsesTheChosenOperator(t *testing.T) {
	now := time.Now()
	src := &fakeSource{
		user:     map[string][]*entity.Account{"u1": {ownedBy("u1", account("cg-1", "coingecko", now))}},
		operator: "u1",
	}
	for _, holders := range []string{"one holder", "two holders"} {
		providers, err := pricedBy(src).PriceProvidersFor(context.Background(), "")
		require.NoError(t, err)
		assert.Equal(t, []string{"cg-1"}, served(providers, "coingecko"), holders)
		src.user["u2"] = []*entity.Account{
			ownedBy("u2", account("cg-2", "coingecko", now)),
			ownedBy("u2", account("bn-2", "binance", now)),
		}
	}
	providers, err := pricedBy(src).PriceProvidersFor(context.Background(), "")
	require.NoError(t, err)
	assert.NotContains(t, providers, "binance", "a key nobody chose is not spent, even where it is the only one")
}

// TestUnattendedWorkSpendsNobodysKeyUnchosen: with nobody chosen a single holder
// is not taken for the operator, and the log says why nothing served.
func TestUnattendedWorkSpendsNobodysKeyUnchosen(t *testing.T) {
	var logs bytes.Buffer
	r := pricedBy(&fakeSource{user: map[string][]*entity.Account{"u1": {account("cg-1", "coingecko", time.Now())}}})
	r.cfg.Log = slog.New(slog.NewTextHandler(&logs, nil))

	providers, err := r.PriceProvidersFor(context.Background(), "")
	require.NoError(t, err)
	assert.NotContains(t, providers, "coingecko")
	assert.Contains(t, logs.String(), "nobody is chosen for unattended work")
}

// TestUnattendedWorkSaysTheOperatorHasNoKey: a chosen user without an enabled
// account is reported as nobody chosen is, and only while others hold keys.
func TestUnattendedWorkSaysTheOperatorHasNoKey(t *testing.T) {
	now := time.Now()
	for name, own := range map[string][]*entity.Account{
		"no account":       nil,
		"disabled account": {ownedBy("u1", disabledAccount(account("cg-1", "coingecko", now)))},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			src := &fakeSource{operator: "u1", user: map[string][]*entity.Account{
				"u1": own, "u2": {ownedBy("u2", account("cg-2", "coingecko", now))},
			}}
			r := pricedBy(src)
			r.cfg.Log = slog.New(slog.NewTextHandler(&logs, nil))

			inv, err := r.PriceInventoryFor(context.Background(), "")
			require.NoError(t, err)
			assert.NotContains(t, inv.Keys, "coingecko")
			assert.Contains(t, logs.String(), "the user chosen for unattended work has no enabled account")
			assert.True(t, slices.ContainsFunc(inv.Skipped, func(s Skipped) bool { return s.Kind == entity.SkipNoOperator }))
		})
	}

	var logs bytes.Buffer
	r := pricedBy(&fakeSource{operator: "u1"})
	r.cfg.Log = slog.New(slog.NewTextHandler(&logs, nil))
	_, err := r.PriceInventoryFor(context.Background(), "")
	require.NoError(t, err)
	assert.Empty(t, logs.String(), "nobody holds a key: nothing is left unused")
}

// TestUnsharedAccountServesProvidersNoSharedOneCovers: prod 2026-08-17. Three
// shared accounts hid the operator's unshared binance one, and the sweep
// refreshed no crypto price for six days.
func TestUnsharedAccountServesProvidersNoSharedOneCovers(t *testing.T) {
	now := time.Now()
	shared := ownedBy("u1", account("cg-shared", "coingecko", now))
	providers, err := pricedBy(&fakeSource{
		user: map[string][]*entity.Account{"u1": {
			shared,
			ownedBy("u1", account("cg-own", "coingecko", now)),
			ownedBy("u1", account("bn-own", "binance", now)),
		}},
		system:   []*entity.Account{shared},
		operator: "u1",
	}).PriceProvidersFor(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []string{"cg-shared"}, served(providers, "coingecko"),
		"sharing one key and not another says which one the instance spends")
	assert.Equal(t, []string{"bn-own"}, served(providers, "binance"), "a scope on one provider must not hide another")
}

// TestSharedAccountOfAnotherUserStandsBehindTheOperators: it adds a key to what
// the operator's accounts supply and replaces none, whatever state it is in.
func TestSharedAccountOfAnotherUserStandsBehindTheOperators(t *testing.T) {
	now := time.Now()
	shared := ownedBy("u2", account("shared", "coingecko", now))
	r := pricedBy(&fakeSource{
		user:     map[string][]*entity.Account{"u1": {ownedBy("u1", account("own", "coingecko", now))}},
		system:   []*entity.Account{shared},
		operator: "u1",
	})

	providers, err := r.PriceProvidersFor(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []string{"own", "shared"}, served(providers, "coingecko"))

	shared.Data["api_key"], shared.UpdatedAt = "", now.Add(time.Second)
	providers, err = r.PriceProvidersFor(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []string{"own"}, served(providers, "coingecko"))
}

// TestHealthNamesAKeyUnattendedWorkDoesNotUse: the owner sees it on their own
// account; the report names nobody else's.
func TestHealthNamesAKeyUnattendedWorkDoesNotUse(t *testing.T) {
	now := time.Now()
	shared := ownedBy("u1", account("cg-1", "coingecko", now))
	copyOfShared := ownedBy("u1", account("cg-1-copy", "coingecko", now))
	copyOfShared.Data["api_key"] = shared.Data["api_key"]
	off := ownedBy("u2", disabledAccount(account("off", "binance", now)))
	broken := ownedBy("u2", account("broken", "binance", now))
	broken.Data["api_key"] = ""
	src := &fakeSource{
		user: map[string][]*entity.Account{
			"u1": {shared, copyOfShared},
			"u2": {ownedBy("u2", account("cg-2", "coingecko", now)), off, broken},
		},
		system:   []*entity.Account{shared},
		operator: "u1",
	}
	notUsed := func(userID string) []string {
		report, err := pricedBy(src).PriceSourceHealth(context.Background(), userID)
		require.NoError(t, err)
		var ids []string
		for _, s := range report.Skipped {
			if s.Kind == entity.SkipNotUnattended {
				ids = append(ids, s.AccountID)
			}
		}
		return ids
	}

	assert.Empty(t, notUsed("u1"), "a copy of a key in use is in use")
	assert.Equal(t, []string{"cg-2"}, notUsed("u2"), "a disabled or broken account has its own reason")

	// The same key as the operator's reads like any other unused one: its
	// absence would tell the owner that somebody else holds it.
	src.user["u2"][0].Data["api_key"] = shared.Data["api_key"]
	assert.Equal(t, []string{"cg-2"}, notUsed("u2"))

	src.system, src.operator = nil, "u2"
	assert.Equal(t, []string{"cg-1", "cg-1-copy"}, notUsed("u1"), "the key that dropped out says so")
	assert.Empty(t, notUsed("u2"))
}

// TestInventoryNamesWhatItPassedOver: the startup line is the only surface where
// an unattended-only failure can appear, and a list of what worked cannot show
// an absence. Both skips here price nothing and neither raises an error.
func TestInventoryNamesWhatItPassedOver(t *testing.T) {
	now := time.Now()
	r := NewResolver(Config{
		Source: &fakeSource{operator: "u1", user: map[string][]*entity.Account{
			"u1": {account("typo", "coingeko", now)},
		}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "")
	require.NoError(t, err)
	assert.Empty(t, inv.Keys)
	require.Len(t, inv.Skipped, 1)
	assert.Equal(t, "coingeko", inv.Skipped[0].Provider)
	assert.Equal(t, "typo", inv.Skipped[0].AccountID)
	assert.Contains(t, inv.Skipped[0].Reason, "no price adapter")

	// Nobody chosen: nobody's plan is spent by default, and the reason says so
	// rather than leaving the registry quietly short.
	r = NewResolver(Config{
		Source: &fakeSource{user: map[string][]*entity.Account{
			"u1": {account("cg-1", "coingecko", now)},
			"u2": {account("cg-2", "coingecko", now)},
		}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	inv, err = r.PriceInventoryFor(context.Background(), "")
	require.NoError(t, err)
	assert.NotContains(t, inv.Keys, "coingecko")
	require.Len(t, inv.Skipped, 1)
	assert.Contains(t, inv.Skipped[0].Reason, "nobody is chosen")
}

// TestUnusableAccountIsReportedNotFatal: one credential that cannot be built
// costs its own provider and is named, not the whole registry — a single
// misconfigured key must not stop CoinGecko, MOEX and the FX leg at once.
func TestUnusableAccountIsReportedNotFatal(t *testing.T) {
	now := time.Now()
	r := NewResolver(Config{
		Source: &fakeSource{system: []*entity.Account{
			account("broken", "coingecko", now),
			account("fine", "moex", now),
		}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(*entity.Account) (marketdata.PriceProvider, error) {
				return nil, errors.New("api key rejected")
			},
			"moex": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "")
	require.NoError(t, err)
	assert.Contains(t, inv.Keys, "moex")
	assert.NotContains(t, inv.Keys, "coingecko")
	require.Len(t, inv.Skipped, 1)
	assert.Equal(t, "broken", inv.Skipped[0].AccountID)
	assert.Contains(t, inv.Skipped[0].Reason, "api key rejected")
}

// TestUserRequestIsUnaffectedByTheOperator: the choice is for work with
// nobody in context. A request made BY someone resolves their own accounts and
// must not start borrowing another operator's key.
func TestUserRequestIsUnaffectedByTheOperator(t *testing.T) {
	now := time.Now()
	r := NewResolver(Config{
		Source: &fakeSource{operator: "owner", user: map[string][]*entity.Account{
			"owner": {account("theirs", "coingecko", now)},
		}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	providers, err := r.PriceProvidersFor(context.Background(), "someone-else")
	require.NoError(t, err)
	assert.NotContains(t, providers, "coingecko")
}

// TestKeylessSyncerNeedsNoAccount: a wallet syncer is chosen from accounts
// carrying onchain_lookup, and a wallet account holds only an address — it never
// names the reader. So before keyless readers were registered by default, a
// fresh instance synced NOTHING until somebody hand-created a service row per
// ecosystem, and nothing said so.
func TestKeylessSyncerNeedsNoAccount(t *testing.T) {
	r := NewResolver(Config{
		Source: &fakeSource{},
		KeylessWalletSyncers: map[string]WalletProvider{
			"esplora": {
				Factory:        func(*entity.Account) (entity.WalletSyncer, error) { return &fakeSyncer{name: "esplora"}, nil },
				Chains:         []string{"bitcoin"},
				HandlesAddress: func(a string) bool { return strings.HasPrefix(a, "bc1") },
			},
		},
	})

	s, err := r.WalletSyncerFor(context.Background(), "u1", "bc1qexample", nil)
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, "esplora", s.(*fakeSyncer).name)
}

// TestKeylessSyncerStillRoutes: needing no credential does not make a reader a
// catch-all. Serving a Substrate address from a Bitcoin explorer would report an
// empty wallet, which reads as "you hold nothing" rather than as an error.
func TestKeylessSyncerStillRoutes(t *testing.T) {
	r := NewResolver(Config{
		Source: &fakeSource{},
		KeylessWalletSyncers: map[string]WalletProvider{
			"esplora": {
				Factory:        func(*entity.Account) (entity.WalletSyncer, error) { return &fakeSyncer{name: "esplora"}, nil },
				Chains:         []string{"bitcoin"},
				HandlesAddress: func(a string) bool { return strings.HasPrefix(a, "bc1") },
			},
		},
	})

	s, err := r.WalletSyncerFor(context.Background(), "u1", "5C62W7", []string{"polkadot"})
	require.NoError(t, err)
	assert.Nil(t, s)
}

// TestAccountBeatsAKeylessSyncer: an account naming the same slug wins, which is
// how a free reader gets throttled or pointed at a different endpoint.
func TestAccountBeatsAKeylessSyncer(t *testing.T) {
	now := time.Now()
	r := NewResolver(Config{
		Source: &fakeSource{
			system: []*entity.Account{account("acct-tonapi", "tonapi", now)},
		},
		WalletSyncers: map[string]WalletProvider{
			"tonapi": {
				Factory:        func(a *entity.Account) (entity.WalletSyncer, error) { return &fakeSyncer{name: a.ID}, nil },
				HandlesAddress: func(string) bool { return true },
			},
		},
		KeylessWalletSyncers: map[string]WalletProvider{
			"tonapi": {
				Factory:        func(*entity.Account) (entity.WalletSyncer, error) { return &fakeSyncer{name: "keyless"}, nil },
				HandlesAddress: func(string) bool { return true },
			},
		},
	})

	s, err := r.WalletSyncerFor(context.Background(), "u1", "UQAny", nil)
	require.NoError(t, err)
	assert.Equal(t, "acct-tonapi", s.(*fakeSyncer).name)
}

// TestOverlappingKeylessSyncersResolveTheSameWay: if two keyless readers ever
// claim one address, every call must pick the same one, not whichever the map
// yields first.
func TestOverlappingKeylessSyncersResolveTheSameWay(t *testing.T) {
	reader := func(name string) WalletProvider {
		return WalletProvider{
			Factory:        func(*entity.Account) (entity.WalletSyncer, error) { return &fakeSyncer{name: name}, nil },
			HandlesAddress: func(string) bool { return true },
		}
	}
	keyless := map[string]WalletProvider{}
	for _, slug := range []string{"delta", "alpha", "echo", "charlie", "bravo"} {
		keyless[slug] = reader(slug)
	}
	r := NewResolver(Config{Source: &fakeSource{}, KeylessWalletSyncers: keyless})

	for range 50 {
		s, err := r.WalletSyncerFor(context.Background(), "u1", "addr", nil)
		require.NoError(t, err)
		require.Equal(t, "alpha", s.(*fakeSyncer).name)
	}
}

// pausedProvider is a price provider whose credential cannot carry unattended
// work until a known time.
type pausedProvider struct {
	fakeProvider
	until time.Time
}

func (p *pausedProvider) UnusableUntil() (string, time.Time, bool) {
	return "paused after repeated refusals", p.until, true
}

// TestEveryKeyOfAProviderIsKept: accounts of one provider are interchangeable,
// so a second one is the key the sweep moves to when the first is spent, not a
// duplicate. It used to be dropped and reported as shadowed, which is how a
// user's second CoinGecko account went unused while the first ran dry. Order is
// resolution order: the user's own, then shared.
func TestEveryKeyOfAProviderIsKept(t *testing.T) {
	now := time.Now()
	owned := func(id string) *entity.Account {
		a := account(id, "coingecko", now)
		a.UserID = "u1"
		return a
	}
	older, newer := owned("older"), owned("newer")
	foreign := account("shared", "coingecko", now)
	foreign.UserID = "admin"
	r := NewResolver(Config{
		Source: &fakeSource{
			user:   map[string][]*entity.Account{"u1": {older, newer}},
			system: []*entity.Account{foreign},
		},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"older", "newer", "shared"}, keyIDs(inv, "coingecko"))
	assert.Empty(t, inv.Skipped)

	providers, err := r.PriceProvidersFor(context.Background(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"older", "newer", "shared"}, served(providers, "coingecko"))

	// Two shared accounts for one provider serve everyone, in order.
	other := account("shared-2", "coingecko", now)
	other.UserID = "admin"
	r = NewResolver(Config{
		Source: &fakeSource{system: []*entity.Account{foreign, other}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})
	inv, err = r.PriceInventoryFor(context.Background(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"shared", "shared-2"}, keyIDs(inv, "coingecko"))
	assert.Empty(t, inv.Skipped)
}

// TestPriceSourceHealthReportsThePauseAsValues: the deadline arrives as a
// time, not inside a log phrase, and a credential-free source names no account.
func TestPriceSourceHealthReportsThePauseAsValues(t *testing.T) {
	now := time.Now()
	until := now.Add(time.Hour)
	r := NewResolver(Config{
		Source: &fakeSource{system: []*entity.Account{account("cg", "coingecko", now)}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &pausedProvider{fakeProvider: fakeProvider{name: a.ID}, until: until}, nil
			},
		},
		KeylessPriceProviders: map[string]marketdata.PriceProvider{"moex": &fakeProvider{name: "moex"}},
	})

	report, err := r.PriceSourceHealth(context.Background(), "u1")
	require.NoError(t, err)
	require.Len(t, report.Sources, 2)

	cg, moex := report.Sources[0], report.Sources[1]
	assert.Equal(t, "coingecko", cg.Provider)
	assert.Equal(t, "cg", cg.AccountID)
	assert.True(t, cg.Unusable)
	assert.Equal(t, until, cg.Until)

	assert.Equal(t, "moex", moex.Provider)
	assert.Empty(t, moex.AccountID)
	assert.False(t, moex.Unusable)
}

// TestPriceSourceHealthReportsEveryKey: a spent first key is a fact about that
// account, and the key behind it is what still serves; the report names both,
// in the order they are tried.
func TestPriceSourceHealthReportsEveryKey(t *testing.T) {
	now := time.Now()
	until := now.Add(time.Hour)
	r := NewResolver(Config{
		Source: &fakeSource{user: map[string][]*entity.Account{"u1": {
			account("spent", "coingecko", now),
			account("fresh", "coingecko", now),
		}}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				if a.ID == "spent" {
					return &pausedProvider{fakeProvider: fakeProvider{name: a.ID}, until: until}, nil
				}
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	report, err := r.PriceSourceHealth(context.Background(), "u1")
	require.NoError(t, err)
	require.Len(t, report.Sources, 2)
	assert.Equal(t, "spent", report.Sources[0].AccountID)
	assert.True(t, report.Sources[0].Unusable)
	assert.Equal(t, "fresh", report.Sources[1].AccountID)
	assert.False(t, report.Sources[1].Unusable)
}

// TestInventoryCountsEachAccountOnceAndCopiesOfAKeyAsOne: an account both owned and system scoped is one
// account, so it is passed over once; and accounts sharing one key — every
// account a broker token reaches — are one credential, not duplicates.
func TestInventoryCountsEachAccountOnceAndCopiesOfAKeyAsOne(t *testing.T) {
	now := time.Now()
	scoped := account("gate", "gateio", now)
	scoped.SystemScopes = []entity.AccountCapability{entity.CapabilityMarketData}
	copyA := account("tinvest-1", "tinvest", now)
	copyB := account("tinvest-2", "tinvest", now)
	copyB.Data["api_key"] = copyA.Data["api_key"]

	r := NewResolver(Config{
		Source: &fakeSource{
			user:   map[string][]*entity.Account{"u1": {scoped, copyA, copyB}},
			system: []*entity.Account{scoped},
		},
		PriceProviders: map[string]PriceProviderFactory{
			"tinvest": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "u1")
	require.NoError(t, err)
	require.Len(t, inv.Skipped, 1)
	assert.Equal(t, "gate", inv.Skipped[0].AccountID)
	assert.Equal(t, entity.SkipNoAdapter, inv.Skipped[0].Kind)
	assert.Equal(t, []string{"tinvest-1"}, keyIDs(inv, "tinvest"),
		"a copy of a spent key is the same spent plan, so it is no key to move to")
}

// TestOwnedAndSharedAccountKeepsItsOwnPriority: an account the user owns that
// is also shared arrives twice. Counting it once must not demote it to its
// shared position, behind a later own account, and change the key that prices
// first for this user.
func TestOwnedAndSharedAccountKeepsItsOwnPriority(t *testing.T) {
	now := time.Now()
	first := account("first", "coingecko", now)
	first.UserID = "u1"
	first.SystemScopes = []entity.AccountCapability{entity.CapabilityMarketData}
	second := account("second", "coingecko", now)
	second.UserID = "u1"
	r := NewResolver(Config{
		Source: &fakeSource{
			user:   map[string][]*entity.Account{"u1": {first, second}},
			system: []*entity.Account{first},
		},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"first", "second"}, keyIDs(inv, "coingecko"))
	assert.Empty(t, inv.Skipped)
}

// TestOwnKeyOutranksAnOlderSharedOne: the user's own shared account must keep
// coming before another owner's shared account of the same provider, which
// stays behind it as the next key.
func TestOwnKeyOutranksAnOlderSharedOne(t *testing.T) {
	now := time.Now()
	scopes := []entity.AccountCapability{entity.CapabilityMarketData}
	theirs := account("a-theirs", "coingecko", now)
	theirs.UserID, theirs.SystemScopes = "admin", scopes
	mine := account("b-mine", "coingecko", now)
	mine.UserID, mine.SystemScopes = "u1", scopes
	r := NewResolver(Config{
		Source: &fakeSource{
			user:   map[string][]*entity.Account{"u1": {mine}},
			system: []*entity.Account{theirs, mine},
		},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"b-mine", "a-theirs"}, keyIDs(inv, "coingecko"))
	assert.Empty(t, inv.Skipped)
}

func disabledAccount(a *entity.Account) *entity.Account {
	at := time.Now().Add(-time.Hour)
	a.DisabledAt = &at
	return a
}

// TestDisabledDuplicateHandsOverToTheOther: the 02.09 shape. A lapsed key
// was the older of two accounts for one provider, so it kept being chosen;
// a lapsed key fails rather than running out, so nothing moves past it, and
// disabling it must take it out of the order.
func TestDisabledDuplicateHandsOverToTheOther(t *testing.T) {
	now := time.Now()
	owned := func(id string) *entity.Account {
		a := account(id, "coingecko", now)
		a.UserID = "u1"
		return a
	}
	r := NewResolver(Config{
		Source: &fakeSource{user: map[string][]*entity.Account{
			"u1": {disabledAccount(owned("older")), owned("newer")},
		}},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"newer"}, keyIDs(inv, "coingecko"))
	require.Len(t, inv.Skipped, 1)
	assert.Equal(t, entity.SkipDisabled, inv.Skipped[0].Kind)
	assert.Equal(t, "older", inv.Skipped[0].AccountID)
	assert.Equal(t, "coingecko", inv.Skipped[0].Provider)
}

// TestDisabledSystemAccountDoesNotClaimItsSlug: a disabled shared account
// filtered only at the end would still cover its provider, and the operator's
// working key for it would never be asked.
func TestDisabledSystemAccountDoesNotClaimItsSlug(t *testing.T) {
	now := time.Now()
	r := NewResolver(Config{
		Source: &fakeSource{
			user:     map[string][]*entity.Account{"u1": {account("own", "coingecko", now)}},
			system:   []*entity.Account{ownedBy("u1", disabledAccount(account("shared", "coingecko", now)))},
			operator: "u1",
		},
		PriceProviders: map[string]PriceProviderFactory{
			"coingecko": func(a *entity.Account) (marketdata.PriceProvider, error) {
				return &fakeProvider{name: a.ID}, nil
			},
		},
	})

	providers, err := r.PriceProvidersFor(context.Background(), "")
	require.NoError(t, err)
	require.Contains(t, providers, "coingecko")
	assert.Equal(t, []string{"own"}, served(providers, "coingecko"))
}

// TestDisabledAccountIsNotASyncer: chain lookups go through the same funnel as
// prices, so a disabled onchain account is never the one a wallet syncs with.
func TestDisabledAccountIsNotASyncer(t *testing.T) {
	now := time.Now()
	builds := 0
	r := NewResolver(Config{
		Source: &fakeSource{user: map[string][]*entity.Account{
			"u1": {disabledAccount(account("lapsed", "moralis", now)), account("live", "alchemy", now)},
		}},
		WalletSyncers: map[string]WalletProvider{
			"moralis": {Factory: syncerFactory(&builds)},
			"alchemy": {Factory: syncerFactory(&builds)},
		},
	})

	syncer, err := r.WalletSyncerFor(context.Background(), "u1", "0xabc", nil)
	require.NoError(t, err)
	require.NotNil(t, syncer)
	assert.Equal(t, "live", syncer.(*fakeSyncer).name)
	assert.Equal(t, 1, builds, "the disabled account's client is never built")
}

// TestDisabledAccountWithoutAPriceAdapterIsNoSource: disabling an account
// whose slug never priced anything must not invent a disabled price source.
func TestDisabledAccountWithoutAPriceAdapterIsNoSource(t *testing.T) {
	now := time.Now()
	r := NewResolver(Config{
		Source: &fakeSource{user: map[string][]*entity.Account{
			"u1": {disabledAccount(account("scan", "subscan", now))},
		}},
		PriceProviders: map[string]PriceProviderFactory{},
	})

	inv, err := r.PriceInventoryFor(context.Background(), "u1")
	require.NoError(t, err)
	assert.Empty(t, inv.Skipped)
}

type fakeTransferReader struct{ name string }

func (f *fakeTransferReader) ReadTransfers(context.Context, string, string, uint64, uint64) (entity.TransferBatch, error) {
	return entity.TransferBatch{}, nil
}

// TestTransferReaderFor resolves from the onchain_lookup accounts by provider
// slug, routed by chain, and names the provider behind the reader.
func TestTransferReaderFor(t *testing.T) {
	now := time.Now()
	r := NewResolver(Config{
		Source: &fakeSource{
			user: map[string][]*entity.Account{"u1": {account("own-moralis", "moralis", now), account("own-alchemy", "alchemy", now)}},
		},
		TransferReaders: map[string]TransferProvider{"alchemy": {
			Factory: func(a *entity.Account) (entity.TransferReader, error) { return &fakeTransferReader{name: a.ID}, nil },
			Chains:  []string{"eth", "base"},
		}},
	})

	reader, slug, err := r.TransferReaderFor(context.Background(), "u1", "base")
	require.NoError(t, err)
	assert.Equal(t, "alchemy", slug)
	assert.Equal(t, "own-alchemy", reader.(*fakeTransferReader).name)

	reader, slug, err = r.TransferReaderFor(context.Background(), "u1", "fantom")
	require.NoError(t, err)
	assert.Nil(t, reader, "no reader for the chain is no reader, not a wrong one")
	assert.Empty(t, slug)
}
