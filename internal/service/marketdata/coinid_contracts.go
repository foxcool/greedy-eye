package marketdata

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/foxcool/greedy-eye/internal/entity"
)

// contractCheck compares the contracts of catalogue rows with the coin ids a
// system job is about to bind, or has bound. A binding prices the row for every
// holder, and a ticker does not tell a large coin from a small one that shares
// it; the contract does (ADR-014, decision 6).
//
// One check serves one pass. The provider answers from its cached catalogue, so
// a pass costs at most one request, and none once that request has failed: the
// adapter does not cache a failure, and asking again per contract would
// download the catalogue per contract.
type contractCheck struct {
	h        *Handler
	source   string // the coin-id namespace being bound
	resolver ContractResolver
	resolved bool  // resolver has been looked up
	down     error // why contracts cannot be checked for the rest of the pass
}

func (h *Handler) newContractCheck(source string) *contractCheck {
	return &contractCheck{h: h, source: source}
}

// row judges whether a row's contracts allow it to be coinID. An empty reason
// means they do: every one is listed as that coin, or the row has none, which
// is a native coin or a position a venue reports by ticker. claims spells out
// the contracts behind a reason.
//
// Contracts live in the asset's on-chain refs and nowhere else: a holding
// records its chain but no address. The "contract:" tag is a snapshot without a
// chain; on a row with no on-chain ref it says a contract was there and can no
// longer be checked.
func (c *contractCheck) row(ctx context.Context, a *entity.Asset, coinID string) (reason ReferenceConflictReason, claims []string, err error) {
	refs, err := c.h.store.ListAssetExternalRefs(ctx, []string{a.ID})
	if err != nil {
		return "", nil, fmt.Errorf("read contracts of %s: %w", a.ID, err)
	}

	var other, unlisted, unchecked, contracts bool
	for _, r := range refs {
		chain, ok := entity.ChainFromOnchainSource(r.Source)
		if !ok {
			continue
		}
		contracts = true
		listedID, listed, err := c.resolve(ctx, chain, r.Ref)
		claim := chain + "/" + r.Ref
		switch {
		case err != nil:
			unchecked = true
			claim += "=unchecked"
		case !listed:
			unlisted = true
			claim += "=unlisted"
		default:
			other = other || listedID != coinID
			claim += "=" + listedID
		}
		claims = append(claims, claim)
	}
	if !contracts {
		if i := slices.IndexFunc(a.Tags, isContractTag); i >= 0 {
			return ReferenceContractUnlisted, []string{a.Tags[i]}, nil
		}
		return "", nil, nil
	}

	switch {
	case other:
		return ReferenceContractOther, claims, nil
	case unchecked:
		return ReferenceContractUnchecked, claims, nil
	case unlisted:
		return ReferenceContractUnlisted, claims, nil
	}
	return "", nil, nil
}

func (c *contractCheck) resolve(ctx context.Context, chain, address string) (coinID string, listed bool, err error) {
	if !c.resolved {
		c.resolved = true
		c.resolver, err = c.h.coinIDResolver(ctx, c.source)
		if err != nil {
			c.fail(err)
		}
	}
	if c.down != nil {
		return "", false, c.down
	}
	coinID, _, listed, err = c.resolver.ResolveContract(ctx, chain, address)
	if err != nil {
		c.fail(err)
	}
	return coinID, listed, err
}

// fail gives up on the provider for the rest of the pass. Logged here, once:
// the rows are reported one by one, the cause is the same for all of them.
func (c *contractCheck) fail(err error) {
	c.down = err
	if c.h.log != nil {
		c.h.log.Warn("catalogue: contracts cannot be checked against coin ids; existing bindings go unchecked and rows with contracts stay unbound until the next run",
			"source", c.source, "error", err)
	}
}

// coinIDResolver is a resolver whose ids are of the given namespace: comparing
// a contract's id with one of another provider would call every contract
// foreign. Unlike contractResolver it takes no substitute.
func (h *Handler) coinIDResolver(ctx context.Context, source string) (ContractResolver, error) {
	providers, err := h.providerKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve price providers: %w", err)
	}
	r, ok := resolverKey(providers[source])
	if !ok {
		return nil, fmt.Errorf("no %s key can look up contracts", source)
	}
	return r, nil
}

func isContractTag(tag string) bool { return strings.HasPrefix(tag, "contract:") }
