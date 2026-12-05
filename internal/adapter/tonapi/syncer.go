package tonapi

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/foxcool/greedy-eye/internal/entity"
)

// SupportedChains returns the chains this adapter serves, for registration in
// the chain-keyed syncer registry.
func SupportedChains() []string { return []string{Chain} }

// tonAddress matches the user-facing TON form: base64url of a 36-byte tag,
// workchain, account id and checksum, which always renders as 48 characters
// starting with E or U (bounce/non-bounce flags). The raw "0:<hex>" form is
// accepted too since tonapi returns it.
var tonAddress = regexp.MustCompile(`^([EU][QF][A-Za-z0-9_-]{46}|-?\d:[0-9a-fA-F]{64})$`)

// HandlesAddress reports whether an address is a TON one, routing accounts
// that name no chain to this adapter.
func HandlesAddress(address string) bool {
	return tonAddress.MatchString(address)
}

// WalletSyncerAdapter adapts *Client to entity.WalletSyncer.
type WalletSyncerAdapter struct {
	client *Client
}

// NewWalletSyncer wraps a *Client as an entity.WalletSyncer.
func NewWalletSyncer(c *Client) *WalletSyncerAdapter {
	return &WalletSyncerAdapter{client: c}
}

// SyncWallet returns the native TON balance plus jetton balances, including
// liquid staking positions (tsTON is an ordinary jetton).
//
// TON is a single chain, so the chains argument only guards against being
// routed the wrong ecosystem. A failure fetching jettons still returns the
// native balance: losing the whole account over a jetton listing error would
// hide the largest position.
func (a *WalletSyncerAdapter) SyncWallet(ctx context.Context, address string, chains []string) ([]entity.WalletBalance, error) {
	for _, c := range chains {
		if c != Chain {
			return nil, fmt.Errorf("tonapi: unsupported chain %q", c)
		}
	}

	var (
		balances []entity.WalletBalance
		errs     []error
	)

	native, err := a.client.GetAccountBalance(ctx, address)
	if err != nil {
		errs = append(errs, fmt.Errorf("native balance: %w", err))
	} else if native != "0" && native != "" {
		balances = append(balances, entity.WalletBalance{
			Symbol:   nativeSymbol,
			Name:     nativeName,
			Amount:   native,
			Decimals: nativeDecimals,
			Chain:    Chain,
		})
	}

	jettons, err := a.client.GetJettons(ctx, address)
	if err != nil {
		errs = append(errs, fmt.Errorf("jettons: %w", err))
		return balances, errors.Join(errs...)
	}

	for _, j := range jettons {
		if j.Amount == "" || j.Amount == "0" {
			continue
		}
		// Flagged jettons are returned, not dropped: a dropped balance
		// vanishes from both the total and quarantine, and a provider's false
		// positive could never be disputed. The flags travel with the balance
		// and the sync turns them into a verdict or an exclusion.
		balances = append(balances, entity.WalletBalance{
			Symbol:   j.Symbol,
			Name:     j.Name,
			Amount:   j.Amount,
			Decimals: j.Decimals,
			// The jetton master doubles as the contract address, so price
			// providers can look the token up the same way as an ERC-20.
			ContractAddress: j.Address,
			Chain:           Chain,
			VerdictProvider: ProviderName,
			Blacklisted:     j.Verification == verificationBlacklist,
			HolderFlagged:   j.IsScam,
		})
	}

	return balances, errors.Join(errs...)
}

// verificationBlacklist is tonapi's explicit judgement that a jetton is a scam.
//
// It is the only verification state used. "none" is the normal state of every
// small legitimate jetton and of most airdrop spam alike (observed live:
// "TONNEL 💎 Unlock at TONNEL.ME" carries "none"), so it says nothing.
//
// shortcut: "whitelist" is not fed to the scorer as a weight either. Provider
// flags are not stored, so the nightly rescore cannot see a weight the sync
// applied and the verdict would flip between sync and night. Upgrade when a
// second live source of soft flags appears and storing them pays for itself.
const verificationBlacklist = "blacklist"
