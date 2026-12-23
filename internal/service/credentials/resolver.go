// Package credentials resolves provider clients from account credentials
// stored in the database. Resolution order per the account-capabilities
// design: the user's own account with the capability → an admin-shared system
// account → for unattended work, the sole operator's own.
//
// Credentials do not come from configuration. A key names a plan, a plan names
// money, and both belong to whoever owns the account — not to the service that
// happens to run beside them (personal-s05). Sources needing no credential at
// all are the exception and are registered directly; see KeylessPriceProviders.
package credentials

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
)

// DataProviderKey is the accounts.data key naming the external provider the
// account credentials belong to (e.g. "moralis", "coingecko", "binance").
// Accounts without it don't participate in credential resolution.
const DataProviderKey = "provider"

// AccountSource lists accounts able to satisfy a capability.
type AccountSource interface {
	ListUserAccountsByCapability(ctx context.Context, userID string, capability entity.AccountCapability) ([]*entity.Account, error)
	ListSystemAccountsByCapability(ctx context.Context, capability entity.AccountCapability) ([]*entity.Account, error)
	// ListCapabilityOwners returns the users holding an account with the
	// capability. Unattended work reads it to tell a single-operator instance
	// from a shared one.
	ListCapabilityOwners(ctx context.Context, capability entity.AccountCapability) ([]string, error)
}

// WalletSyncerFactory builds a wallet syncer from account credentials.
type WalletSyncerFactory func(a *entity.Account) (entity.WalletSyncer, error)

// WalletProvider couples a syncer factory with the chains that provider covers
// and the address shape it understands. Routing by chain is what lets EVM
// (Moralis) and non-EVM ecosystems coexist: an account naming chain "polkadot"
// must never reach an EVM-only syncer.
type WalletProvider struct {
	Factory WalletSyncerFactory

	// Chains this provider can sync. An empty list marks a catch-all provider
	// usable for any chain.
	Chains []string

	// HandlesAddress reports whether an address belongs to this provider's
	// ecosystem. It resolves auto-discovery — an account naming no chain —
	// where there is nothing but the address to route on. Providers that
	// leave it nil cannot serve auto-discovery.
	//
	// Discovery itself stays inside the syncer: each one sweeps the chains it
	// knows, exactly as the EVM syncer already probes its candidate list.
	HandlesAddress func(address string) bool
}

// matches reports whether the provider should serve this request.
//
// With chains named, it must cover every one of them: partial coverage would
// silently drop the balances of the chain it cannot reach. With none named the
// account wants discovery, which is decided by address shape.
func (p WalletProvider) matches(address string, chains []string) bool {
	if len(chains) == 0 {
		if len(p.Chains) == 0 {
			return true // catch-all
		}
		return p.HandlesAddress != nil && p.HandlesAddress(address)
	}
	if len(p.Chains) == 0 {
		return true
	}
	for _, want := range chains {
		if !slices.Contains(p.Chains, want) {
			return false
		}
	}
	return true
}

// TransferProvider builds a transfer history reader from account credentials
// and names the chains it reads.
type TransferProvider struct {
	Factory func(a *entity.Account) (entity.TransferReader, error)
	Chains  []string
}

// ExchangeSyncerFactory builds an exchange syncer from account credentials.
type ExchangeSyncerFactory func(a *entity.Account) (entity.ExchangeSyncer, error)

// BrokerSyncerFactory builds a broker syncer from account credentials.
//
// One factory call reads ONE account at the broker. A single token reaches
// several, and each of those is a separate account here: which one this syncer
// speaks for is named by the account itself, in data["broker_account_id"].
type BrokerSyncerFactory func(a *entity.Account) (entity.BrokerSyncer, error)

// BrokerAccountListerFactory builds, from an account's credentials, the reader
// that says which accounts its token reaches. It needs no broker account id —
// that is the thing it exists to find out.
type BrokerAccountListerFactory func(a *entity.Account) (entity.BrokerAccountLister, error)

// PriceProviderFactory builds a price provider from account credentials.
type PriceProviderFactory func(a *entity.Account) (marketdata.PriceProvider, error)

// MacroReaderFactory builds a macro series reader from account credentials.
type MacroReaderFactory func(a *entity.Account) (marketdata.MacroReader, error)

// Config wires a Resolver: per-provider factories. Credentials come from
// accounts only.
type Config struct {
	Source        AccountSource
	WalletSyncers map[string]WalletProvider // keyed by provider slug
	// TransferReaders read an address's transfer history, keyed by provider
	// slug. Chosen from the same onchain_lookup accounts as wallet syncers.
	TransferReaders map[string]TransferProvider
	ExchangeSyncers map[string]ExchangeSyncerFactory // keyed by provider slug
	BrokerSyncers   map[string]BrokerSyncerFactory   // keyed by provider slug
	// BrokerAccountListers are keyed by provider slug like the rest. A provider
	// may register a syncer without one: then its accounts are named by hand,
	// which is where every broker started.
	BrokerAccountListers map[string]BrokerAccountListerFactory
	PriceProviders       map[string]PriceProviderFactory // keyed by provider slug

	// MacroReaders read macro series (policy rates) with a key from a market_data
	// account, keyed by provider slug. A slug here is not a price source, so an
	// account naming it is never reported as lacking a price adapter.
	MacroReaders map[string]MacroReaderFactory
	// KeylessMacroReaders are publishers that need no credential. An account
	// naming the same slug still wins.
	KeylessMacroReaders map[string]marketdata.MacroReader

	// KeylessWalletSyncers are chain readers that need no credential: public
	// block explorers and RPC endpoints. Registered unconditionally for the same
	// reason as the price feeds below — there is nothing to configure and
	// nothing to keep secret.
	//
	// It matters more here than it looks. A wallet syncer is chosen from the
	// accounts carrying onchain_lookup, so before this a fresh instance synced
	// NOTHING until somebody hand-created a service row per ecosystem. The
	// wallet account holds the address; it never names the reader.
	//
	// An account naming the same slug still wins, which is how one of these gets
	// throttled or pointed elsewhere.
	KeylessWalletSyncers map[string]WalletProvider // may be empty

	// KeylessPriceProviders are sources that need no credential at all: a public
	// feed anyone may read. They are registered unconditionally, because there
	// is nothing to configure and nothing to keep secret — without the CBR rate
	// a rouble-quoted instrument has a price and still contributes nothing to a
	// USD total.
	//
	// An account naming the same provider still wins: that is how someone
	// throttles a free feed after an enforcement notice, or gives one
	// deployment a smaller share. Registering by default and overriding by
	// account beats seeding a row — accounts.user_id is NOT NULL, and a fresh
	// instance has no user to own one.
	KeylessPriceProviders map[string]marketdata.PriceProvider // may be empty
	Log                   *slog.Logger
}

// Resolver resolves per-account provider clients with an in-memory cache
// invalidated by the account's updated_at timestamp.
type Resolver struct {
	cfg Config

	mu    sync.Mutex
	cache map[string]cacheEntry // "<kind>:<account_id>" → built client
}

type cacheEntry struct {
	updatedAt time.Time
	client    any
}

func NewResolver(cfg Config) *Resolver {
	return &Resolver{cfg: cfg, cache: map[string]cacheEntry{}}
}

// Skipped names an account unattended work could have used and did not, with
// the reason it was passed over. It exists because the failure it describes has
// no other surface: a request made BY someone resolves that person's own
// accounts and works, so a provider missing only from the scheduler's view is
// invisible everywhere a human looks.
//
// Provider is empty when the skip is about the instance rather than one account.
type Skipped = entity.SkippedAccount

// accountsFor returns candidate accounts for the capability in resolution
// order: the user's own accounts first, then system-shared ones. It also
// returns what it passed over, so a caller can say so out loud.
//
// A disabled account is never a candidate, and every list is filtered as it is
// read rather than once at the end: a disabled system account left in the list
// would still claim its slug in unclaimedProviders and keep the operator's own
// working account for that provider out of unattended work.
func (r *Resolver) accountsFor(ctx context.Context, userID string, capability entity.AccountCapability) ([]*entity.Account, []Skipped, error) {
	var candidates, disabled []*entity.Account
	if userID != "" {
		own, err := r.cfg.Source.ListUserAccountsByCapability(ctx, userID, capability)
		if err != nil {
			return nil, nil, fmt.Errorf("list user accounts: %w", err)
		}
		own, off := splitDisabled(own)
		candidates, disabled = append(candidates, own...), append(disabled, off...)
	}
	system, err := r.cfg.Source.ListSystemAccountsByCapability(ctx, capability)
	if err != nil {
		return nil, nil, fmt.Errorf("list system accounts: %w", err)
	}
	system, off := splitDisabled(system)
	candidates, disabled = append(candidates, system...), append(disabled, off...)

	if userID != "" {
		return candidates, disabledSkips(disabled), nil
	}

	owned, skipped, err := r.soleOperatorAccounts(ctx, capability)
	if err != nil {
		return nil, nil, err
	}
	owned, off = splitDisabled(owned)
	disabled = append(disabled, off...)
	candidates = append(candidates, unclaimedProviders(candidates, owned)...)
	return candidates, append(skipped, disabledSkips(disabled)...), nil
}

// splitDisabled separates the accounts whose owner stood them down.
func splitDisabled(accounts []*entity.Account) (active, disabled []*entity.Account) {
	for _, a := range accounts {
		if a.Disabled() {
			disabled = append(disabled, a)
		} else {
			active = append(active, a)
		}
	}
	return active, disabled
}

// disabledSkips names each disabled account once: one owned and system scoped
// is read by two lists.
func disabledSkips(accounts []*entity.Account) []Skipped {
	var out []Skipped
	for _, a := range firstOccurrences(accounts) {
		out = append(out, Skipped{
			Provider:  a.Data[DataProviderKey],
			AccountID: a.ID,
			Kind:      entity.SkipDisabled,
			Reason:    "disabled by its owner",
		})
	}
	return out
}

// unclaimedProviders returns the operator's accounts for the providers no
// candidate covers.
//
// The fallback used to fire only when the candidate list came back empty, which
// answers "this instance has no system account at all" — not "it has one for
// some other provider", which is the far more likely state of a real instance,
// because scopes are granted one at a time as each account is created.
//
// Prod 2026-08-17 held a market-data system scope on coingecko, subscan and
// helius, so the list was never empty and binance — the one live crypto source
// left after the CoinGecko plan burned out — was simply absent from it. The
// hourly sweep refreshed no crypto price for six days while every manual fetch
// succeeded, because those carry a user id. Falling back per capability is what
// made partial coverage silent; the rule is per provider.
//
// An explicitly scoped account still wins its own slug: the fallback exists for
// instances with no way to grant a scope, not to overrule one that was granted.
func unclaimedProviders(candidates, owned []*entity.Account) []*entity.Account {
	covered := make(map[string]bool, len(candidates))
	for _, a := range candidates {
		covered[a.Data[DataProviderKey]] = true
	}

	var extra []*entity.Account
	for _, a := range owned {
		if covered[a.Data[DataProviderKey]] {
			continue
		}
		extra = append(extra, a)
	}
	return extra
}

// soleOperatorAccounts returns the credentials of the one person who holds them,
// for work that runs with nobody in context.
//
// Unattended jobs see only accounts carrying system_scopes, and setting those
// requires the admin role — which no RPC grants, so on a self-hosted instance
// there is no supported way to reach it. The result was a deadlock with a
// silent failure mode: prod 2026-07-25 had fresh keys sitting in accounts while
// the sweep quietly went on using stale environment ones.
//
// On an instance with a single operator the distinction between "their account"
// and "the system's account" is ceremony, and it is the ceremony that produced
// the deadlock. With several credential holders it stops being ceremony — one
// person's plan must not be spent on everyone's behalf — so the fallback
// declines, and says so rather than leaving an operator to wonder why the sweep
// found nothing.
func (r *Resolver) soleOperatorAccounts(ctx context.Context, capability entity.AccountCapability) ([]*entity.Account, []Skipped, error) {
	owners, err := r.cfg.Source.ListCapabilityOwners(ctx, capability)
	if err != nil {
		return nil, nil, fmt.Errorf("list capability owners: %w", err)
	}
	if len(owners) != 1 {
		if len(owners) <= 1 {
			return nil, nil, nil
		}
		if r.cfg.Log != nil {
			r.cfg.Log.Warn("unattended work will not choose between operators",
				slog.String("capability", string(capability)),
				slog.Int("credential_holders", len(owners)))
		}
		return nil, []Skipped{{Kind: entity.SkipOperators, Reason: fmt.Sprintf(
			"%d operators hold %s credentials and no system scope names one",
			len(owners), capability)}}, nil
	}

	own, err := r.cfg.Source.ListUserAccountsByCapability(ctx, owners[0], capability)
	if err != nil {
		return nil, nil, fmt.Errorf("list sole operator accounts: %w", err)
	}
	return own, nil, nil
}

// clientFor returns the cached client for the account, rebuilding it when the
// account has been updated since it was cached.
func (r *Resolver) clientFor(kind string, a *entity.Account, build func() (any, error)) (any, error) {
	key := kind + ":" + a.ID

	r.mu.Lock()
	defer r.mu.Unlock()

	if entry, ok := r.cache[key]; ok && entry.updatedAt.Equal(a.UpdatedAt) {
		return entry.client, nil
	}

	client, err := build()
	if err != nil {
		return nil, err
	}
	r.cache[key] = cacheEntry{updatedAt: a.UpdatedAt, client: client}
	return client, nil
}

// WalletSyncerFor resolves a wallet syncer for the user (onchain_lookup
// capability) able to sync every chain in chains. An empty chains list means
// auto-discovery, resolved by the address's shape. Returns a keyless reader
// (possibly nil) when no account-based credentials match.
func (r *Resolver) WalletSyncerFor(ctx context.Context, userID, address string, chains []string) (entity.WalletSyncer, error) {
	candidates, _, err := r.accountsFor(ctx, userID, entity.CapabilityOnchainLookup)
	if err != nil {
		return nil, err
	}

	for _, a := range candidates {
		provider, ok := r.cfg.WalletSyncers[a.Data[DataProviderKey]]
		if !ok || !provider.matches(address, chains) {
			continue
		}
		client, err := r.clientFor("wallet_syncer", a, func() (any, error) { return provider.Factory(a) })
		if err != nil {
			return nil, fmt.Errorf("build wallet syncer from account %s: %w", a.ID, err)
		}
		return client.(entity.WalletSyncer), nil
	}

	// Nobody's account claims this address, so fall back to the readers that
	// need no credential. Routing still decides: a keyless reader serves its own
	// ecosystem and no other. Sorted, so overlapping claims resolve the same
	// way on every call.
	for _, slug := range slices.Sorted(maps.Keys(r.cfg.KeylessWalletSyncers)) {
		provider := r.cfg.KeylessWalletSyncers[slug]
		if !provider.matches(address, chains) {
			continue
		}
		syncer, err := provider.Factory(nil)
		if err != nil {
			return nil, fmt.Errorf("build keyless wallet syncer %s: %w", slug, err)
		}
		return syncer, nil
	}

	// Still nothing, and that is the answer. There is no catch-all: one would
	// reach for an EVM syncer on a Substrate address and report an empty wallet,
	// which reads as "you hold nothing" rather than as an error.
	return nil, nil
}

// TransferReaderFor resolves a transfer reader for the user (onchain_lookup
// capability) that reads chain, with the slug of the provider behind it. A
// nil reader means none is configured; there is no keyless one.
func (r *Resolver) TransferReaderFor(ctx context.Context, userID, chain string) (entity.TransferReader, string, error) {
	candidates, _, err := r.accountsFor(ctx, userID, entity.CapabilityOnchainLookup)
	if err != nil {
		return nil, "", err
	}
	for _, a := range candidates {
		slug := a.Data[DataProviderKey]
		provider, ok := r.cfg.TransferReaders[slug]
		if !ok || !slices.Contains(provider.Chains, chain) {
			continue
		}
		client, err := r.clientFor("transfer_reader", a, func() (any, error) { return provider.Factory(a) })
		if err != nil {
			return nil, "", fmt.Errorf("build transfer reader from account %s: %w", a.ID, err)
		}
		return client.(entity.TransferReader), slug, nil
	}
	return nil, "", nil
}

// ExchangeSyncerForAccount builds an exchange syncer from the account's own
// stored credentials (the account being synced holds the API key — there is no
// user→system fallback as with wallets). Returns nil when no adapter is
// registered for the account's provider slug.
func (r *Resolver) ExchangeSyncerForAccount(a *entity.Account) (entity.ExchangeSyncer, error) {
	factory, ok := r.cfg.ExchangeSyncers[a.Data[DataProviderKey]]
	if !ok {
		return nil, nil
	}
	client, err := r.clientFor("exchange_syncer", a, func() (any, error) { return factory(a) })
	if err != nil {
		return nil, fmt.Errorf("build exchange syncer from account %s: %w", a.ID, err)
	}
	return client.(entity.ExchangeSyncer), nil
}

// BrokerSyncerForAccount builds a broker syncer from the account's own stored
// credentials. Same shape as ExchangeSyncerForAccount and for the same reason:
// the account being synced holds the token, so there is no user->system
// fallback. Returns nil when no adapter is registered for the account's
// provider slug.
func (r *Resolver) BrokerSyncerForAccount(a *entity.Account) (entity.BrokerSyncer, error) {
	factory, ok := r.cfg.BrokerSyncers[a.Data[DataProviderKey]]
	if !ok {
		return nil, nil
	}
	client, err := r.clientFor("broker_syncer", a, func() (any, error) { return factory(a) })
	if err != nil {
		return nil, fmt.Errorf("build broker syncer from account %s: %w", a.ID, err)
	}
	return client.(entity.BrokerSyncer), nil
}

// BrokerAccountListerForAccount builds the account lister from the account's
// own stored credentials. Returns nil when the account's provider registers
// none, which is not an error: it means this broker's accounts are named by
// hand.
func (r *Resolver) BrokerAccountListerForAccount(a *entity.Account) (entity.BrokerAccountLister, error) {
	factory, ok := r.cfg.BrokerAccountListers[a.Data[DataProviderKey]]
	if !ok {
		return nil, nil
	}
	client, err := r.clientFor("broker_account_lister", a, func() (any, error) { return factory(a) })
	if err != nil {
		return nil, fmt.Errorf("build broker account lister from account %s: %w", a.ID, err)
	}
	return client.(entity.BrokerAccountLister), nil
}

// PriceKey is one credential able to serve a provider slug.
type PriceKey struct {
	Provider marketdata.PriceProvider
	// AccountID is the account the credential came from. Empty for a source
	// that needs no credential.
	AccountID string
}

// PriceInventory is what one resolution of the price registry saw: the keys it
// can reach for each provider, and the accounts it could have used and did not.
type PriceInventory struct {
	// Keys lists each provider's keys in the order a fetch tries them: the
	// user's own accounts, then shared ones, then the sole operator's.
	Keys    map[string][]PriceKey
	Skipped []Skipped

	servingAccounts map[string]*entity.Account
}

// PriceProvidersFor resolves the effective price provider registry for the
// user: every key per provider slug, the most specific first. A credential-free
// source stands in only for a slug no account serves.
func (r *Resolver) PriceProvidersFor(ctx context.Context, userID string) (map[string][]marketdata.PriceProvider, error) {
	inv, err := r.PriceInventoryFor(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]marketdata.PriceProvider, len(inv.Keys))
	for slug, keys := range inv.Keys {
		for _, k := range keys {
			out[slug] = append(out[slug], k.Provider)
		}
	}
	return out, nil
}

// PriceInventoryFor resolves the same registry as PriceProvidersFor and reports
// what it left out along the way.
//
// The skipped list is the point. A startup line naming only the providers it
// reached is a complete, correct and reassuring sentence that says nothing about
// the configured account sitting unused beside them — which is exactly how prod
// went six days without refreshing a crypto price.
//
// Every account of a provider is kept, not only the first: they are
// interchangeable, and a second key behind a spent one is what keeps the sweep
// going until the period rolls over.
func (r *Resolver) PriceInventoryFor(ctx context.Context, userID string) (PriceInventory, error) {
	candidates, skipped, err := r.accountsFor(ctx, userID, entity.CapabilityMarketData)
	if err != nil {
		return PriceInventory{}, err
	}
	// A disabled account for a slug with no price adapter was never a price
	// source; reporting it as a disabled one would invent a source.
	skipped = slices.DeleteFunc(skipped, func(s Skipped) bool {
		_, priced := r.cfg.PriceProviders[s.Provider]
		_, macro := r.cfg.MacroReaders[s.Provider]
		return s.Kind == entity.SkipDisabled && !priced && !macro
	})

	// An account both owned and system scoped arrives twice. It is one
	// account, and it keeps its first — highest-priority — position.
	candidates = firstOccurrences(candidates)

	keys := make(map[string][]PriceKey)
	apiKeys := make(map[string][]string)        // slug → the api_key behind each kept key
	serving := make(map[string]*entity.Account) // slug → the account its first key came from
	for _, a := range candidates {
		slug := a.Data[DataProviderKey]
		factory, ok := r.cfg.PriceProviders[slug]
		if _, macro := r.cfg.MacroReaders[slug]; macro && !ok {
			continue // a macro-series key; MacroReadersFor reads it
		}
		if !ok {
			// An account claiming market data whose provider this build cannot
			// talk to: a slug typo, or an adapter that left with an upgrade.
			// Either way its owner entered a credential that prices nothing.
			skipped = append(skipped, Skipped{
				Provider:  slug,
				AccountID: a.ID,
				Kind:      entity.SkipNoAdapter,
				Reason:    "no price adapter is registered for this provider",
			})
			continue
		}
		client, err := r.clientFor("price_provider", a, func() (any, error) { return factory(a) })
		if err != nil {
			// One account that cannot be built costs its own key, not the
			// registry. Failing the whole resolution here would let a single
			// misconfigured credential stop every price in the sweep —
			// CoinGecko, MOEX, the FX leg — which is a far larger outage than
			// the thing that is actually broken.
			//
			// Loud rather than silent: an unusable account is a configuration
			// problem its owner has to see, and quiet degradation is what let
			// stale env credentials serve the sweep for days (personal-cpw).
			if r.cfg.Log != nil {
				r.cfg.Log.Warn("price provider account unusable, skipped",
					slog.String("provider", slug), slog.String("account_id", a.ID),
					slog.Any("error", err))
			}
			skipped = append(skipped, Skipped{
				Provider:  slug,
				AccountID: a.ID,
				Kind:      entity.SkipCannotBuild,
				Reason:    "account unusable: " + err.Error(),
			})
			continue
		}
		// Copies of one key — every account a broker token reaches — are one
		// plan: moving to a copy would ask the same spent allowance again.
		if slices.Contains(apiKeys[slug], a.Data["api_key"]) {
			continue
		}
		apiKeys[slug] = append(apiKeys[slug], a.Data["api_key"])
		keys[slug] = append(keys[slug], PriceKey{Provider: client.(marketdata.PriceProvider), AccountID: a.ID})
		if _, ok := serving[slug]; !ok {
			serving[slug] = a
		}
	}

	// A credential-free source stands in only where no account serves its
	// slug. Behind one it would be a way round the account's own limit, which
	// is how a free feed gets throttled after an enforcement notice.
	for slug, p := range r.cfg.KeylessPriceProviders {
		if _, claimed := keys[slug]; !claimed {
			keys[slug] = []PriceKey{{Provider: p}}
		}
	}

	return PriceInventory{Keys: keys, Skipped: skipped, servingAccounts: serving}, nil
}

// MacroReadersFor resolves the macro publishers the caller may read: keyless
// ones, replaced per slug by the first usable account carrying market_data.
//
// An account whose reader cannot be built is passed over with a warning rather
// than failing the call, so a malformed key costs that series only.
func (r *Resolver) MacroReadersFor(ctx context.Context, userID string) (map[string]marketdata.MacroReader, error) {
	res, err := r.resolveMacro(ctx, userID)
	if err != nil {
		return nil, err
	}
	return res.readers, nil
}

// MarketRankersFor resolves the market rankings the caller may read: every key
// of every price provider that can rank, in the order PriceProvidersFor tries
// them. A ranking is read through the price registry rather than a registry of
// its own so that it is charged to the same plan and fails over the same way.
func (r *Resolver) MarketRankersFor(ctx context.Context, userID string) ([]entity.MarketRanker, error) {
	providers, err := r.PriceProvidersFor(ctx, userID)
	if err != nil {
		return nil, err
	}
	var out []entity.MarketRanker
	for _, slug := range slices.Sorted(maps.Keys(providers)) {
		for _, p := range providers[slug] {
			if ranker, ok := p.(entity.MarketRanker); ok {
				out = append(out, ranker)
			}
		}
	}
	return out, nil
}

// macroResolution is what one resolution of the macro registry saw: the reader
// per slug, the account behind each reader that came from one, and the
// accounts whose reader could not be built.
type macroResolution struct {
	readers map[string]marketdata.MacroReader
	serving map[string]*entity.Account
	skipped []Skipped
}

// resolveMacro is the single resolution behind MacroReadersFor and the macro
// role of Inventory. Two walks over the same accounts once disagreed: the
// inventory named an account whose reader the other walk had refused to build.
func (r *Resolver) resolveMacro(ctx context.Context, userID string) (macroResolution, error) {
	res := macroResolution{
		readers: make(map[string]marketdata.MacroReader, len(r.cfg.KeylessMacroReaders)),
		serving: map[string]*entity.Account{},
	}
	for slug, reader := range r.cfg.KeylessMacroReaders {
		res.readers[slug] = reader
	}
	if len(r.cfg.MacroReaders) == 0 {
		return res, nil
	}

	candidates, _, err := r.accountsFor(ctx, userID, entity.CapabilityMarketData)
	if err != nil {
		return macroResolution{}, err
	}
	for _, a := range firstOccurrences(candidates) {
		slug := a.Data[DataProviderKey]
		factory, ok := r.cfg.MacroReaders[slug]
		if _, claimed := res.serving[slug]; !ok || claimed {
			continue
		}
		client, err := r.clientFor("macro_reader", a, func() (any, error) { return factory(a) })
		if err != nil {
			if r.cfg.Log != nil {
				r.cfg.Log.Warn("macro reader account unusable, skipped",
					slog.String("provider", slug), slog.String("account_id", a.ID), slog.Any("error", err))
			}
			res.skipped = append(res.skipped, Skipped{
				Provider:  slug,
				AccountID: a.ID,
				Kind:      entity.SkipCannotBuild,
				Reason:    "account unusable: " + err.Error(),
			})
			continue
		}
		res.serving[slug] = a
		res.readers[slug] = client.(marketdata.MacroReader)
	}
	return res, nil
}

// firstOccurrences drops repeated accounts, keeping each at its first position.
func firstOccurrences(accounts []*entity.Account) []*entity.Account {
	seen := make(map[string]bool, len(accounts))
	out := make([]*entity.Account, 0, len(accounts))
	for _, a := range accounts {
		if !seen[a.ID] {
			seen[a.ID] = true
			out = append(out, a)
		}
	}
	return out
}

// unusableUntil is implemented by price providers that can say, as values,
// whether their credential may carry unattended work now and until when not.
type unusableUntil interface {
	UnusableUntil() (reason string, until time.Time, unusable bool)
}

// PriceSourceHealth reports, for the user's price registry, every key it
// reached with whether it can be asked now, and every account it passed over.
// It resolves exactly what PriceProvidersFor resolves, so the answer describes
// the registry the user's work actually runs on.
func (r *Resolver) PriceSourceHealth(ctx context.Context, userID string) (*entity.PriceSourceReport, error) {
	inv, err := r.PriceInventoryFor(ctx, userID)
	if err != nil {
		return nil, err
	}

	report := &entity.PriceSourceReport{Skipped: inv.Skipped}
	for _, slug := range slices.Sorted(maps.Keys(inv.Keys)) {
		for _, k := range inv.Keys[slug] {
			state := entity.PriceSourceState{Provider: slug, AccountID: k.AccountID}
			if hp, ok := k.Provider.(unusableUntil); ok {
				state.Reason, state.Until, state.Unusable = hp.UnusableUntil()
			}
			if tr, ok := k.Provider.(entity.TroubleReporter); ok {
				if trouble, failing := tr.Trouble(); failing {
					state.Trouble = &trouble
				}
			}
			report.Sources = append(report.Sources, state)
		}
	}
	return report, nil
}
