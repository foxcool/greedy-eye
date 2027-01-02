// Package provider is the one place that knows which external adapters exist.
//
// Before it, that knowledge lived in a table inside main.go, which made it
// unreachable to everything else: a form asking a person to pick a provider had
// to carry a second copy of the list, and a second copy of a fact is how the
// two drift apart. Here the factory and the description of what it needs are
// written side by side, and a test asserts that neither exists without the
// other.
//
// Nothing above this package imports an adapter. Services take the interfaces
// they need (credentials.WalletProvider, marketdata.PriceProvider); the account
// form takes catalog.Descriptor, which carries no adapter code at all.
package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	alchemyadapter "github.com/foxcool/greedy-eye/internal/adapter/alchemy"
	binanceadapter "github.com/foxcool/greedy-eye/internal/adapter/binance"
	blockchairadapter "github.com/foxcool/greedy-eye/internal/adapter/blockchair"
	cbradapter "github.com/foxcool/greedy-eye/internal/adapter/cbr"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	cosmosadapter "github.com/foxcool/greedy-eye/internal/adapter/cosmos"
	"github.com/foxcool/greedy-eye/internal/adapter/defillama"
	esploraadapter "github.com/foxcool/greedy-eye/internal/adapter/esplora"
	fredadapter "github.com/foxcool/greedy-eye/internal/adapter/fred"
	gateioadapter "github.com/foxcool/greedy-eye/internal/adapter/gateio"
	moexadapter "github.com/foxcool/greedy-eye/internal/adapter/moex"
	moralisadapter "github.com/foxcool/greedy-eye/internal/adapter/moralis"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/adapter/requestlog"
	solanaadapter "github.com/foxcool/greedy-eye/internal/adapter/solana"
	subscanadapter "github.com/foxcool/greedy-eye/internal/adapter/subscan"
	tinvestadapter "github.com/foxcool/greedy-eye/internal/adapter/tinvest"
	tonapiadapter "github.com/foxcool/greedy-eye/internal/adapter/tonapi"
	tzktadapter "github.com/foxcool/greedy-eye/internal/adapter/tzkt"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/provider/catalog"
	"github.com/foxcool/greedy-eye/internal/service/credentials"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
)

// Registry holds every adapter this build can construct, keyed by the slug an
// account names in data["provider"].
type Registry struct {
	limits *ratelimit.Registry

	tinvestRetries tinvestadapter.RetryPolicy
	mu             sync.Mutex
	// tinvestGateways holds one record per host and token: the accounts a
	// broker token reaches each get a client, and the retry allowance is the
	// token's.
	tinvestGateways map[string]*tinvestadapter.Gateway
	// requests holds one record of answers per price source credential: a client
	// is rebuilt when its account is edited, and what its requests met is kept.
	requests map[requestsKey]*requestlog.Log
}

// requestsKey is what decides how a source answers: the key it is asked with and
// the root its certificate is checked against.
type requestsKey struct{ provider, apiKey, rootCA string }

// New builds the registry over a rate-limit registry. Every client it makes
// draws on the budget of the credential it was built from — clients are
// short-lived, budgets are not.
func New(limits *ratelimit.Registry) *Registry {
	return &Registry{
		limits:          limits,
		tinvestGateways: map[string]*tinvestadapter.Gateway{},
		requests:        map[requestsKey]*requestlog.Log{},
	}
}

// WithTInvestRetries sets how often a T-Invest request the gateway did not
// answer is asked again. Without it none is.
func (r *Registry) WithTInvestRetries(perRequest, perHour int) *Registry {
	r.tinvestRetries = tinvestadapter.RetryPolicy{PerRequest: perRequest, PerHour: perHour}
	return r
}

func (r *Registry) tinvestGateway(baseURL, token string) *tinvestadapter.Gateway {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := baseURL + "\x00" + token
	g, ok := r.tinvestGateways[key]
	if !ok {
		g = tinvestadapter.NewGateway(r.tinvestRetries)
		r.tinvestGateways[key] = g
	}
	return g
}

// requestLog returns the record of a price source's requests under an account's
// credential, or under none for a nil account.
func (r *Registry) requestLog(slug string, a *entity.Account) *requestlog.Log {
	key := requestsKey{provider: slug}
	if a != nil {
		key.apiKey, key.rootCA = a.Data["api_key"], a.Data["root_ca"]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.requests[key]
	if !ok {
		l = requestlog.New(nil)
		r.requests[key] = l
	}
	return l
}

// WalletSyncers are chain readers built from an account's credentials, routed
// by chain: an account naming "polkadot" must never reach an EVM-only syncer.
func (r *Registry) WalletSyncers() map[string]credentials.WalletProvider {
	return map[string]credentials.WalletProvider{
		// Two EVM readers are registered on purpose. Moralis was the only one
		// until its free tier ended on 2026-09-01, and one vendor's pricing
		// page freezing every EVM balance in the instance is exactly what
		// personal-psu says must not be possible. An account names which it
		// uses; the registry routes by chain, so both can be live at once.
		alchemyadapter.ProviderName: {
			Factory: func(a *entity.Account) (entity.WalletSyncer, error) {
				return r.alchemy(a), nil
			},
			Chains:         alchemyadapter.SupportedChains(),
			HandlesAddress: alchemyadapter.HandlesAddress,
		},
		moralisadapter.ProviderName: {
			Factory: func(a *entity.Account) (entity.WalletSyncer, error) {
				return moralisadapter.NewWalletSyncer(
					moralisadapter.NewClient(moralisadapter.Config{
						APIKey:    a.Data["api_key"],
						Transport: r.transport(moralisadapter.ProviderName, a),
					}),
				), nil
			},
			Chains:         moralisadapter.SupportedChains(),
			HandlesAddress: moralisadapter.HandlesAddress,
		},
		subscanadapter.ProviderName: {
			Factory: func(a *entity.Account) (entity.WalletSyncer, error) {
				return subscanadapter.NewWalletSyncer(
					subscanadapter.NewClient(subscanadapter.Config{
						APIKey:    a.Data["api_key"],
						Transport: r.transport(subscanadapter.ProviderName, a),
						// Chain nodes are keyless and none of Subscan's plan:
						// metered on their own, at the fallback rate.
						RPCTransport: r.limits.Transport(ratelimit.Credential{Provider: subscanadapter.RPCBudget}, nil),
					}),
				), nil
			},
			Chains:         subscanadapter.SupportedChains(),
			HandlesAddress: subscanadapter.HandlesAddress,
		},
		tonapiadapter.ProviderName: {
			Factory: func(a *entity.Account) (entity.WalletSyncer, error) {
				return tonapiadapter.NewWalletSyncer(
					tonapiadapter.NewClient(tonapiadapter.Config{
						APIKey:    a.Data["api_key"],
						Transport: r.transport(tonapiadapter.ProviderName, a),
					}),
				), nil
			},
			Chains:         tonapiadapter.SupportedChains(),
			HandlesAddress: tonapiadapter.HandlesAddress,
		},
		solanaadapter.ProviderName: {
			Factory: func(a *entity.Account) (entity.WalletSyncer, error) {
				return solanaadapter.NewWalletSyncer(
					solanaadapter.NewClient(solanaadapter.Config{
						APIKey:    a.Data["api_key"],
						Transport: r.transport(solanaadapter.ProviderName, a),
					}),
				), nil
			},
			Chains:         solanaadapter.SupportedChains(),
			HandlesAddress: solanaadapter.HandlesAddress,
		},
		// Esplora needs no credentials; the account exists only so the registry
		// has something to route to.
		//
		// The endpoint is not configurable per account on purpose. accounts.data
		// is user-supplied, and a client whose base URL comes from it would make
		// the server issue requests to any address its caller names — cloud
		// metadata, loopback, anything inside the trust boundary — with the
		// response surfacing through sync errors. If a self-hosted instance is
		// ever needed it belongs in operator config, not in user data.
		esploraadapter.ProviderName: r.keylessWallet(esploraadapter.ProviderName),
		cosmosadapter.ProviderName:  r.keylessWallet(cosmosadapter.ProviderName),
		tzktadapter.ProviderName:    r.keylessWallet(tzktadapter.ProviderName),
		blockchairadapter.ProviderName: {
			Factory: func(a *entity.Account) (entity.WalletSyncer, error) {
				return blockchairadapter.NewWalletSyncer(
					blockchairadapter.NewClient(blockchairadapter.Config{
						APIKey:    a.Data["api_key"],
						Transport: r.transport(blockchairadapter.ProviderName, a),
					}),
				), nil
			},
			Chains:         blockchairadapter.SupportedChains(),
			HandlesAddress: blockchairadapter.HandlesAddress,
		},
	}
}

// TransferReaders read an address's transfer history into the ledger, built
// from the same accounts as the wallet syncers.
func (r *Registry) TransferReaders() map[string]credentials.TransferProvider {
	return map[string]credentials.TransferProvider{
		alchemyadapter.ProviderName: {
			// The same adapter as the wallet syncer, on the same key and budget.
			Factory: func(a *entity.Account) (entity.TransferReader, error) {
				return r.alchemy(a), nil
			},
			Chains: alchemyadapter.SupportedChains(),
		},
	}
}

// RecordedTransfers read a transfer back from the row a wallet sync kept in a
// ledger event, one per provider in TransferReaders.
func (r *Registry) RecordedTransfers() map[string]func(string, json.RawMessage) (entity.AssetTransfer, error) {
	return map[string]func(string, json.RawMessage) (entity.AssetTransfer, error){
		alchemyadapter.ProviderName: alchemyadapter.RecordedTransfer,
	}
}

// alchemy builds the Alchemy adapter on the account's key: it is both a
// wallet syncer and a transfer reader.
func (r *Registry) alchemy(a *entity.Account) *alchemyadapter.WalletSyncerAdapter {
	return alchemyadapter.NewWalletSyncer(alchemyadapter.NewClient(alchemyadapter.Config{
		APIKey:    a.Data["api_key"],
		Transport: r.transport(alchemyadapter.ProviderName, a),
	}))
}

// KeylessWalletSyncers are chain readers registered without any account.
//
// They matter more than they look. A syncer is chosen from the accounts
// carrying onchain_lookup, and a wallet account holds only an address — it
// never names its reader. Without these a fresh instance reads no chain at all
// until somebody hand-creates a service row per ecosystem, silently. Seeding
// one instead is not available: accounts.user_id is NOT NULL, so before the
// first user there is nobody to own the row.
//
// TON and Blockchair answer without a key on a much tighter allowance
// ("<slug>:keyless" in the limits table). An account carrying a key still
// overrides this and gets the keyed rate.
func (r *Registry) KeylessWalletSyncers() map[string]credentials.WalletProvider {
	return map[string]credentials.WalletProvider{
		esploraadapter.ProviderName: r.keylessWallet(esploraadapter.ProviderName),
		cosmosadapter.ProviderName:  r.keylessWallet(cosmosadapter.ProviderName),
		tzktadapter.ProviderName:    r.keylessWallet(tzktadapter.ProviderName),
		tonapiadapter.ProviderName:  r.keylessWallet(tonapiadapter.ProviderName),
		// Best effort: the free tier is IP-metered and refuses busy shared
		// networks. Unregistered, a fresh instance cannot sync dash or doge at all.
		blockchairadapter.ProviderName: r.keylessWallet(blockchairadapter.ProviderName),
	}
}

// keylessWallet builds the reader for a slug that needs no credential. The
// account, if any, is ignored beyond its budget: these adapters have nothing to
// authenticate with.
func (r *Registry) keylessWallet(slug string) credentials.WalletProvider {
	cred := ratelimit.Credential{Provider: slug}
	switch slug {
	case esploraadapter.ProviderName:
		return credentials.WalletProvider{
			Factory: func(*entity.Account) (entity.WalletSyncer, error) {
				return esploraadapter.NewWalletSyncer(esploraadapter.NewClient(esploraadapter.Config{
					Transport: r.limits.Transport(cred, nil),
				})), nil
			},
			Chains:         esploraadapter.SupportedChains(),
			HandlesAddress: esploraadapter.HandlesAddress,
		}
	case cosmosadapter.ProviderName:
		return credentials.WalletProvider{
			Factory: func(*entity.Account) (entity.WalletSyncer, error) {
				return cosmosadapter.NewWalletSyncer(cosmosadapter.NewClient(cosmosadapter.Config{
					Transport: r.limits.Transport(cred, nil),
				})), nil
			},
			Chains:         cosmosadapter.SupportedChains(),
			HandlesAddress: cosmosadapter.HandlesAddress,
		}
	case tzktadapter.ProviderName:
		return credentials.WalletProvider{
			Factory: func(*entity.Account) (entity.WalletSyncer, error) {
				return tzktadapter.NewWalletSyncer(tzktadapter.NewClient(tzktadapter.Config{
					Transport: r.limits.Transport(cred, nil),
				})), nil
			},
			Chains:         tzktadapter.SupportedChains(),
			HandlesAddress: tzktadapter.HandlesAddress,
		}
	case tonapiadapter.ProviderName:
		return credentials.WalletProvider{
			Factory: func(*entity.Account) (entity.WalletSyncer, error) {
				return tonapiadapter.NewWalletSyncer(tonapiadapter.NewClient(tonapiadapter.Config{
					Transport: r.limits.Transport(cred, nil),
				})), nil
			},
			Chains:         tonapiadapter.SupportedChains(),
			HandlesAddress: tonapiadapter.HandlesAddress,
		}
	case blockchairadapter.ProviderName:
		return credentials.WalletProvider{
			Factory: func(*entity.Account) (entity.WalletSyncer, error) {
				return blockchairadapter.NewWalletSyncer(blockchairadapter.NewClient(blockchairadapter.Config{
					Transport: r.limits.Transport(cred, nil),
				})), nil
			},
			Chains:         blockchairadapter.SupportedChains(),
			HandlesAddress: blockchairadapter.HandlesAddress,
		}
	default:
		return credentials.WalletProvider{}
	}
}

// ExchangeSyncers read positions held at a venue. The account being synced
// holds the key itself, so there is no user→system fallback here.
func (r *Registry) ExchangeSyncers() map[string]credentials.ExchangeSyncerFactory {
	return map[string]credentials.ExchangeSyncerFactory{
		binanceadapter.ProviderName: func(a *entity.Account) (entity.ExchangeSyncer, error) {
			return binanceadapter.NewExchangeSyncer(binanceadapter.NewClient(binanceadapter.Config{
				APIKey:    a.Data["api_key"],
				APISecret: a.Data["api_secret"],
				Transport: r.transport(binanceadapter.ProviderName, a),
			})), nil
		},
		gateioadapter.ProviderName: func(a *entity.Account) (entity.ExchangeSyncer, error) {
			return gateioadapter.NewExchangeSyncer(gateioadapter.NewClient(gateioadapter.Config{
				APIKey:    a.Data["api_key"],
				APISecret: a.Data["api_secret"],
				BaseURL:   a.Data["base_url"],
				Transport: r.transport(gateioadapter.ProviderName, a),
			})), nil
		},
	}
}

// BrokerSyncers read the positions of ONE account at a broker. Like the
// exchange syncers, the account being synced holds the token, so there is no
// user->system fallback here either.
//
// Which of the broker's accounts this one speaks for is the account's own
// statement, data[entity.BrokerAccountDataKey]: one token reaches several, and merging
// them would collapse two holdings of the same share into one row and make a
// transfer between the accounts invisible.
func (r *Registry) BrokerSyncers() map[string]credentials.BrokerSyncerFactory {
	return map[string]credentials.BrokerSyncerFactory{
		tinvestadapter.ProviderName: func(a *entity.Account) (entity.BrokerSyncer, error) {
			brokerAccountID := strings.TrimSpace(a.Data[entity.BrokerAccountDataKey])
			if brokerAccountID == "" {
				// Named rather than defaulted to "the first one". The token
				// reaches several accounts, and picking one here would write
				// somebody's other portfolio into this account and report
				// success — the silent-degradation shape this work exists to
				// end (personal-1y6i).
				//
				// The key is spelled once: an operator reads this message to
				// learn the field's name, so a rename that misses the text
				// sends them to a field that no longer exists.
				return nil, fmt.Errorf("account names no broker account: set data[%q]", entity.BrokerAccountDataKey)
			}
			client, err := r.tinvestClient(a)
			if err != nil {
				return nil, err
			}
			return tinvestadapter.NewBrokerSyncer(client, brokerAccountID), nil
		},
	}
}

// IncomePayerRefs read, from an income operation a broker sync recorded, the
// id the paying paper is bound by in the catalogue.
func (r *Registry) IncomePayerRefs() map[string]func(json.RawMessage) (string, error) {
	return map[string]func(json.RawMessage) (string, error){
		tinvestadapter.ProviderName: tinvestadapter.IncomePayerRef,
	}
}

// BrokerAccountListers report which accounts a broker token reaches.
//
// Registered beside the syncers and built from the same client, but WITHOUT
// data[brokerAccountDataKey]: this is what an account carrying only a token can
// answer, and the answer is how it learns which accounts to create.
func (r *Registry) BrokerAccountListers() map[string]credentials.BrokerAccountListerFactory {
	return map[string]credentials.BrokerAccountListerFactory{
		tinvestadapter.ProviderName: func(a *entity.Account) (entity.BrokerAccountLister, error) {
			client, err := r.tinvestClient(a)
			if err != nil {
				return nil, err
			}
			return tinvestadapter.NewAccountLister(client), nil
		},
	}
}

// PriceProviders quote assets, built from an account's credentials.
func (r *Registry) PriceProviders() map[string]credentials.PriceProviderFactory {
	return map[string]credentials.PriceProviderFactory{
		coingecko.ProviderName: func(a *entity.Account) (marketdata.PriceProvider, error) {
			cred := accountCred(coingecko.ProviderName, a)
			return coingecko.NewProvider(coingecko.NewClient(coingecko.Config{
				Requests: r.requestLog(coingecko.ProviderName, a),
				APIKey:   a.Data["api_key"],
				// accountCred already folded the legacy "pro" flag into the
				// tier; reading data["pro"] separately here is what let the
				// host and the plan disagree.
				Tier:      cred.Tier,
				Transport: r.limits.Transport(cred, nil),
				Budget:    r.limits.Budget(cred),
			})), nil
		},
		binanceadapter.ProviderName: func(a *entity.Account) (marketdata.PriceProvider, error) {
			return binanceadapter.NewProvider(binanceadapter.NewClient(binanceadapter.Config{
				Requests:  r.requestLog(binanceadapter.ProviderName, a),
				Budget:    r.limits.Budget(accountCred(binanceadapter.ProviderName, a)),
				APIKey:    a.Data["api_key"],
				APISecret: a.Data["api_secret"],
				Transport: r.transport(binanceadapter.ProviderName, a),
			})), nil
		},
		// The feed needs no credential, but an account is still how a provider
		// gets throttled or given a share of a shared plan, so the slug is
		// registered on both paths.
		cbradapter.ProviderName: func(a *entity.Account) (marketdata.PriceProvider, error) {
			return cbradapter.NewProvider(cbradapter.NewClient(cbradapter.Config{
				Requests:  r.requestLog(cbradapter.ProviderName, a),
				Budget:    r.limits.Budget(accountCred(cbradapter.ProviderName, a)),
				Transport: r.transport(cbradapter.ProviderName, a),
			})), nil
		},
		// An account also carries the root the exchange's certificate chain ends
		// in: the keyless client trusts only the system store, which lacks it.
		moexadapter.ProviderName: func(a *entity.Account) (marketdata.PriceProvider, error) {
			var base http.RoundTripper
			if root := a.Data["root_ca"]; root != "" {
				var err error
				if base, err = moexadapter.TLSTransport([]byte(root)); err != nil {
					return nil, err
				}
			}
			return moexadapter.NewProvider(moexadapter.NewClient(moexadapter.Config{
				Requests:  r.requestLog(moexadapter.ProviderName, a),
				Budget:    r.limits.Budget(accountCred(moexadapter.ProviderName, a)),
				Transport: r.limits.Transport(accountCred(moexadapter.ProviderName, a), base),
			})), nil
		},
		// Registered whether or not a root CA was supplied. Without one the
		// factory refuses and the resolver skips this account with a warning
		// naming what is missing, so the account exists, says what it needs, and
		// costs nothing else — every other provider in the sweep keeps working.
		// Leaving the slug unregistered instead would report the provider as
		// simply absent, which is the silence that let stale env credentials
		// serve the sweep for days (personal-cpw).
		//
		// The trust anchor travels with the account, in data["root_ca"]. The
		// host's chain terminates in a root no standard store carries, so
		// reaching this API means an operator deciding to trust that authority —
		// a decision that belongs beside the token it is used with, not in the
		// service's own configuration.
		tinvestadapter.ProviderName: func(a *entity.Account) (marketdata.PriceProvider, error) {
			client, err := r.tinvestClient(a)
			if err != nil {
				return nil, err
			}
			return tinvestadapter.NewProvider(client), nil
		},
	}
}

// tinvestClient builds the broker's client from one account. Quotes and
// positions come from the same host under the same token, so the transport
// decisions below are made once rather than in each factory: the second copy
// is where an anchor or a base URL silently stops applying to half the calls.
func (r *Registry) tinvestClient(a *entity.Account) (*tinvestadapter.Client, error) {
	// data["base_url"] points this account somewhere other than the production
	// gateway; empty keeps today's behaviour exactly. Its purpose is a local
	// server replaying captured responses, so the whole path can be exercised
	// without the live broker — NOT the vendor's sandbox, which answers
	// different methods entirely and holds no copy of the real portfolio
	// (personal-hbb1).
	baseURL := a.Data["base_url"]

	// Checked before anything is built. Reversed, a typo here on an account
	// with no anchor comes back as "no root CA configured", which sends the
	// operator to fix a field they did not touch.
	if err := tinvestadapter.CheckBaseURL(baseURL); err != nil {
		return nil, err
	}

	// The verified transport is built first and the rate limiter wraps it. The
	// other order would hand NewClient a ready Transport, which takes
	// precedence over the anchor and would leave the connection trusting only
	// the system store.
	//
	// A plaintext base URL has no certificate to verify, so demanding a trust
	// anchor for it would refuse the one configuration this field exists to
	// allow. The limiter still wraps the default transport: a replay server is
	// not a reason to stop counting requests.
	var base http.RoundTripper
	if !tinvestadapter.InsecureBaseURL(baseURL) {
		var err error
		if base, err = tinvestadapter.TLSTransport([]byte(a.Data["root_ca"])); err != nil {
			return nil, err
		}
	}
	return tinvestadapter.NewClient(tinvestadapter.Config{
		Token:     a.Data["api_key"],
		BaseURL:   baseURL,
		Gateway:   r.tinvestGateway(baseURL, a.Data["api_key"]),
		Transport: r.limits.Transport(accountCred(tinvestadapter.ProviderName, a), base),
	})
}

// KeylessPriceProviders are feeds anyone may read, registered with no account
// at all: without the CBR rate a rouble-quoted instrument has a price and still
// contributes nothing to a USD total, and a portfolio holding Russian shares
// reads zero without MOEX. An account naming the same slug still wins.
//
// CoinGecko is here for the same reason: with no account a fresh instance would
// price no crypto at all. Its credential is the empty one, so it meters on the
// "coingecko:keyless" budget — a bucket no keyed account shares — and the
// resolver offers it only for a slug no account serves, never as another key.
func (r *Registry) KeylessPriceProviders() map[string]marketdata.PriceProvider {
	coingeckoCred := ratelimit.Credential{Provider: coingecko.ProviderName}
	return map[string]marketdata.PriceProvider{
		coingecko.ProviderName: coingecko.NewProvider(coingecko.NewClient(coingecko.Config{
			Requests:  r.requestLog(coingecko.ProviderName, nil),
			Transport: r.limits.Transport(coingeckoCred, nil),
			Budget:    r.limits.Budget(coingeckoCred),
		})),
		cbradapter.ProviderName: cbradapter.NewProvider(cbradapter.NewClient(cbradapter.Config{
			Requests:  r.requestLog(cbradapter.ProviderName, nil),
			Budget:    r.limits.Budget(ratelimit.Credential{Provider: cbradapter.ProviderName}),
			Transport: r.limits.Transport(ratelimit.Credential{Provider: cbradapter.ProviderName}, nil),
		})),
		moexadapter.ProviderName: moexadapter.NewProvider(moexadapter.NewClient(moexadapter.Config{
			Requests:  r.requestLog(moexadapter.ProviderName, nil),
			Budget:    r.limits.Budget(ratelimit.Credential{Provider: moexadapter.ProviderName}),
			Transport: r.limits.Transport(ratelimit.Credential{Provider: moexadapter.ProviderName}, nil),
		})),
	}
}

// MacroReaders read macro series with a key from an account. FRED is the only
// keyed one: its key is free but required, so it arrives as an account like any
// other credential rather than as service configuration.
func (r *Registry) MacroReaders() map[string]credentials.MacroReaderFactory {
	return map[string]credentials.MacroReaderFactory{
		fredadapter.ProviderName: func(a *entity.Account) (marketdata.MacroReader, error) {
			if strings.TrimSpace(a.Data["api_key"]) == "" {
				return nil, fmt.Errorf("account carries no api_key")
			}
			return fredadapter.NewClient(fredadapter.Config{
				APIKey:    a.Data["api_key"],
				Transport: r.transport(fredadapter.ProviderName, a),
			}), nil
		},
	}
}

// KeylessMacroReaders are macro publishers anyone may read, registered with no
// account: the Bank of Russia key rate comes from the same keyless host as its
// FX feed.
func (r *Registry) KeylessMacroReaders() map[string]marketdata.MacroReader {
	return map[string]marketdata.MacroReader{
		cbradapter.ProviderName: cbradapter.NewClient(cbradapter.Config{
			Transport: r.limits.Transport(ratelimit.Credential{Provider: cbradapter.ProviderName}, nil),
		}),
	}
}

// YieldSource reads DeFi yield rates. The service is open and nothing about it
// is per user, so no account names it and it has no catalogue entry.
func (r *Registry) YieldSource() marketdata.YieldSource {
	return defillama.NewClient(defillama.Config{
		Transport: r.limits.Transport(ratelimit.Credential{Provider: defillama.ProviderName}, nil),
	})
}

// transport is the rate-limited transport for an account-backed client.
func (r *Registry) transport(slug string, a *entity.Account) http.RoundTripper {
	return r.limits.Transport(accountCred(slug, a), nil)
}

// Descriptors returns the catalogue: what each provider is and what it needs,
// with no client built.
//
// Ordered by slug so a form renders the same list twice running.
func (r *Registry) Descriptors() []catalog.Descriptor {
	return describeAll()
}
