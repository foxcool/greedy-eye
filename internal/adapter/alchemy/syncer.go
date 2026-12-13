package alchemy

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"github.com/foxcool/greedy-eye/internal/entity"
)

// network maps this system's chain identifier to Alchemy's network slug and
// the metadata of the coin that pays for gas there.
//
// THE CHAIN ID IS PART OF AN ASSET'S IDENTITY: the same contract address on two
// chains is two assets, and a balance stamped with the wrong chain merges them.
// So the response is translated back through this table rather than by trimming
// "-mainnet" off whatever the API said — a slug this build does not know must
// fail loudly, not become a plausible-looking chain name.
var network = map[string]struct {
	slug string
	// aliases are slugs the API may ANSWER with for this same network. They are
	// not interchangeable with slug: polygon is asked for as "polygon-mainnet",
	// which the API accepts, and comes back as "matic-mainnet" — measured
	// against the live API on 2026-09-02, and documented nowhere. A response
	// slug that is not the request slug is exactly the case a "trim -mainnet"
	// shortcut would have turned into a chain called "matic", quietly minting a
	// second identity for every token already held on polygon.
	aliases       []string
	symbol, title string

	// internalTransfers: alchemy_getAssetTransfers serves category "internal"
	// (coin moved by a contract call) here. Elsewhere the coin's history
	// misses those movements. transferTimes: the same call returns block
	// timestamps here; elsewhere they are read per block. Both from the API
	// reference, 2026-11-26.
	internalTransfers, transferTimes bool
}{
	"eth":       {slug: "eth-mainnet", symbol: "ETH", title: "Ethereum", internalTransfers: true, transferTimes: true},
	"base":      {slug: "base-mainnet", symbol: "ETH", title: "Ethereum", internalTransfers: true, transferTimes: true},
	"arbitrum":  {slug: "arb-mainnet", symbol: "ETH", title: "Ethereum", transferTimes: true},
	"optimism":  {slug: "opt-mainnet", symbol: "ETH", title: "Ethereum", transferTimes: true},
	"linea":     {slug: "linea-mainnet", symbol: "ETH", title: "Ethereum"},
	"zksync":    {slug: "zksync-mainnet", symbol: "ETH", title: "Ethereum"},
	"scroll":    {slug: "scroll-mainnet", symbol: "ETH", title: "Ethereum"},
	"polygon":   {slug: "polygon-mainnet", aliases: []string{"matic-mainnet"}, symbol: "POL", title: "Polygon", internalTransfers: true, transferTimes: true},
	"bsc":       {slug: "bnb-mainnet", symbol: "BNB", title: "BNB Chain", internalTransfers: true},
	"avalanche": {slug: "avax-mainnet", symbol: "AVAX", title: "Avalanche", internalTransfers: true},

	// Fantom is deliberately absent. Moralis read it; Alchemy has deprecated
	// it, and claiming a chain this adapter cannot read would put a wallet's
	// fantom holdings out of the sum with nothing saying why. An account whose
	// chain list names it is routed elsewhere by the registry, which is the
	// honest outcome: no source, rather than a silent zero.
}

// chainBySlug reverses the table once, over both request slugs and the slugs
// the API answers with.
var chainBySlug = func() map[string]string {
	byslug := make(map[string]string, len(network))
	for chain, n := range network {
		byslug[n.slug] = chain
		for _, alias := range n.aliases {
			byslug[alias] = chain
		}
	}
	return byslug
}()

const nativeDecimals = 18

// evmAddress matches a 20-byte hex address.
var evmAddress = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// HandlesAddress reports whether an address belongs to an EVM chain, routing
// accounts that name no chain (auto-discovery) to this adapter.
func HandlesAddress(address string) bool {
	return evmAddress.MatchString(address)
}

// SupportedChains returns the chain identifiers this adapter can sync.
func SupportedChains() []string {
	chains := make([]string, 0, len(network))
	for chain := range network {
		chains = append(chains, chain)
	}
	slices.Sort(chains) // map iteration order is random; keep the result stable
	return chains
}

// chainOf resolves a slug the API answered with to this build's chain id.
func chainOf(slug string) (string, bool) {
	chain, ok := chainBySlug[slug]
	return chain, ok
}

// WalletSyncerAdapter adapts *Client to entity.WalletSyncer.
type WalletSyncerAdapter struct {
	client *Client
}

// NewWalletSyncer wraps a *Client as an entity.WalletSyncer.
func NewWalletSyncer(c *Client) *WalletSyncerAdapter {
	return &WalletSyncerAdapter{client: c}
}

// SyncWallet fetches native and token balances across the given chains.
//
// An empty chain set means every chain this adapter supports. That IS the
// discovery step here: the Portfolio API answers five networks per call, so
// asking all ten costs two requests, and asking is cheaper than a separate
// endpoint that guesses which chains a wallet has touched — the previous
// source had one, and it refused to probe three of the chains it could
// otherwise read, hiding those balances from any account that relied on it.
//
// Per-chain failures are returned alongside the balances that were read, never
// instead of them: a chain that could not be reached is a hole to disclose, not
// a reason to discard the nine that answered.
func (a *WalletSyncerAdapter) SyncWallet(ctx context.Context, address string, chains []string) ([]entity.WalletBalance, error) {
	if len(chains) == 0 {
		chains = SupportedChains()
	}

	slugs, errs := a.slugsFor(chains)
	if len(slugs) == 0 {
		return nil, errors.Join(errs...)
	}

	var result []entity.WalletBalance
	for _, batch := range slices.Collect(slices.Chunk(slugs, maxNetworksPerCall)) {
		tokens, netErrs, err := a.client.TokensByAddress(ctx, address, batch)
		if err != nil {
			// One request carries the whole batch, so its failure is each
			// chain's: every one of them went unread.
			for _, slug := range batch {
				chain, _ := chainOf(slug)
				errs = append(errs, &entity.ChainError{Chain: chain, Err: err})
			}
			continue
		}
		for _, ne := range netErrs {
			chain, ok := chainOf(ne.Network)
			if !ok {
				chain = ne.Network
			}
			errs = append(errs, &entity.ChainError{Chain: chain, Err: errors.New(ne.Message)})
		}

		balances, converted := a.convert(tokens)
		result = append(result, balances...)
		errs = append(errs, converted...)
	}

	return result, errors.Join(errs...)
}

// slugsFor translates chain identifiers, naming the ones this adapter cannot
// read rather than dropping them: an account configured for a chain with no
// source must produce an error somebody can see, not a shorter answer.
func (a *WalletSyncerAdapter) slugsFor(chains []string) ([]string, []error) {
	var (
		slugs []string
		errs  []error
	)
	for _, chain := range chains {
		n, ok := network[chain]
		if !ok {
			errs = append(errs, &entity.ChainError{Chain: chain, Err: errors.New("alchemy has no network for it")})
			continue
		}
		slugs = append(slugs, n.slug)
	}
	return slugs, errs
}

// convert turns API rows into balances, returning the rows it refused.
//
// Refusal, not omission, is the point of the second return value. Three things
// get refused and every one of them would otherwise be a wrong NUMBER rather
// than a missing one:
//
//   - a row the API itself marked failed: its metadata is unknown, so its
//     scale is unknown;
//   - a token with no decimals: the raw amount would be read as whole units,
//     which is how a balance becomes a thousandfold overstatement;
//   - a balance that is not a hex quantity: unparseable is not zero.
//
// A zero balance is dropped silently and that is different: zero is a fact the
// API stated, and a holding that goes to zero is zeroed by the sync from the
// snapshot's completeness, not from a row saying so.
func (a *WalletSyncerAdapter) convert(tokens []Token) ([]entity.WalletBalance, []error) {
	var (
		result []entity.WalletBalance
		errs   []error
		// An unknown network is a property of the network, not of each row on
		// it: a wallet with ninety balances there produced ninety identical
		// lines, which is a report nobody reads. Counted once, named once.
		unknownNetworks = map[string]int{}
		unknownOrder    []string
	)
	for _, t := range tokens {
		chain, ok := chainOf(t.Network)
		if !ok {
			if unknownNetworks[t.Network] == 0 {
				unknownOrder = append(unknownOrder, t.Network)
			}
			unknownNetworks[t.Network]++
			continue
		}
		if t.Err != "" {
			errs = append(errs, refused(chain, t, t.Err))
			continue
		}

		amount, ok := hexToDecimal(t.TokenBalance)
		if !ok {
			errs = append(errs, refused(chain, t, fmt.Sprintf("balance %q is not a hex quantity", t.TokenBalance)))
			continue
		}
		if amount == "0" {
			continue
		}

		native := t.TokenAddress == ""
		if native {
			n := network[chain]
			result = append(result, entity.WalletBalance{
				Symbol:    n.symbol,
				Name:      n.title,
				Amount:    amount,
				Decimals:  nativeDecimals,
				Chain:     chain,
				Liquidity: entity.LiquidityLiquid,
			})
			continue
		}

		if t.Decimals == nil {
			errs = append(errs, refused(chain, t, "no decimals reported, so the amount has no scale"))
			continue
		}

		// ProviderSpam and ContractVerified stay nil: Alchemy reports neither.
		// nil means "this source makes no statement", which the scorer treats
		// as no evidence — as opposed to false, which would be evidence of
		// innocence this adapter has not got. Losing those two signals is a
		// real cost of leaving Moralis, and it is carried here rather than
		// papered over.
		result = append(result, entity.WalletBalance{
			Symbol:          t.Symbol,
			Name:            t.Name,
			Amount:          amount,
			Decimals:        *t.Decimals,
			ContractAddress: t.TokenAddress,
			Chain:           chain,
			// What the address holds is what it can move. A receipt token
			// with a cooldown (stkAAVE) is counted liquid too.
			Liquidity: entity.LiquidityLiquid,
		})
	}

	for _, slug := range unknownOrder {
		errs = append(errs, fmt.Errorf(
			"network %s: unknown to this build, so %d balance(s) on it were not read",
			slug, unknownNetworks[slug]))
	}
	return result, errs
}

// ConfirmBalances reads the named contracts on one chain directly. A contract
// the API reported an error for, or answered with something that is not a hex
// quantity, is left out: unanswered is not zero.
func (a *WalletSyncerAdapter) ConfirmBalances(ctx context.Context, address, chain string, contracts []string) (map[string]string, error) {
	n, ok := network[chain]
	if !ok {
		return nil, fmt.Errorf("alchemy: no network for chain %q", chain)
	}
	out := make(map[string]string, len(contracts))
	for batch := range slices.Chunk(contracts, maxContractsPerCall) {
		balances, err := a.client.TokenBalances(ctx, n.slug, address, batch)
		if err != nil {
			return nil, err
		}
		for _, b := range balances {
			if b.Err != "" {
				continue
			}
			amount, ok := hexToDecimal(b.Balance)
			if !ok {
				continue
			}
			out[strings.ToLower(b.Contract)] = amount
		}
	}
	return out, nil
}

// refused names one token a chain answered with that this reader could not
// read. Behind a contract it is an EntryError, which withholds removal for that
// position alone; the native coin has no contract to scope it to.
func refused(chain string, t Token, reason string) error {
	if t.TokenAddress == "" {
		return fmt.Errorf("chain %s, token %s: %s", chain, tokenLabel(t), reason)
	}
	return &entity.EntryError{Chain: chain, Ref: t.TokenAddress, Err: errors.New(reason)}
}

// tokenLabel names a row for an error message, preferring the contract address
// because a symbol is attacker-controlled and two rows can share one.
func tokenLabel(t Token) string {
	if t.TokenAddress != "" {
		return t.TokenAddress
	}
	if t.Symbol != "" {
		return t.Symbol
	}
	return "native"
}

// hexToDecimal converts a hex quantity string to a decimal integer string.
//
// The wire format differs from the previous source's: Moralis sent decimal
// strings, Alchemy sends "0x..." quantities. Reading one as the other does not
// fail, it produces a different number — which is why this is a conversion with
// a boolean rather than a cast.
func hexToDecimal(hex string) (string, bool) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(hex, "0x"), "0X")
	if trimmed == "" {
		return "", false
	}
	n, ok := new(big.Int).SetString(trimmed, 16)
	if !ok {
		return "", false
	}
	return n.String(), true
}
