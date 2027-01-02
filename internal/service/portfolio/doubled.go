package portfolio

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// inSums says which rows a sum has now. The zero value has every row in one sum.
type inSums struct {
	// excluded says whether a row is out of every sum; nil means none is.
	excluded func(*entity.Holding) bool
	// uncounted is the owner's portfolios that count nowhere for them.
	uncounted []string
}

// together reports whether one sum has both rows: that of the portfolio they
// share, or the owner's own, where a portfolio that counts nowhere is not.
func (s inSums) together(a, b *entity.Holding) bool {
	return a.CountedIn() == b.CountedIn() ||
		!slices.Contains(s.uncounted, a.CountedIn()) && !slices.Contains(s.uncounted, b.CountedIn())
}

// doubledRows finds, by asset, the rows of an account that may count one balance
// more than once: a row entered by hand, which no sync has written, beside one a
// sync has. A sync takes such a row over only when it is the asset's one row and
// the source speaks of it (see soleMarkedRow and mayBecome), and may not remove the rest: nobody but the owner knows
// whether they are the same money. An account turned back to manual, or disabled,
// keeps both kinds of row and both stay in the sums.
//
// A source that splits a balance by state or network wrote all of its rows, so
// it raises nothing. A synced row emptied since still counts as the source's
// word: it says the money is gone while the row by hand says it is there. Not on
// a manual account, where the owner's word is the later one.
func doubledRows(account *entity.Account, rows []*entity.Holding, sums inSums) map[string][]*entity.Holding {
	byAsset := map[string][]*entity.Holding{}
	for _, r := range rows {
		if r.Amount.IsZero() && (!r.Swept() || account.Type == entity.AccountTypeManual) {
			continue
		}
		if sums.excluded == nil || !sums.excluded(r) {
			byAsset[r.AssetID] = append(byAsset[r.AssetID], r)
		}
	}
	out := map[string][]*entity.Holding{}
	for assetID, all := range byAsset {
		inDoubt := slices.DeleteFunc(slices.Clone(all), func(r *entity.Holding) bool {
			return !slices.ContainsFunc(all, func(other *entity.Holding) bool {
				return r.Swept() != other.Swept() && mayShareNetwork(r, other) && sums.together(r, other)
			})
		})
		if len(inDoubt) > 0 {
			out[assetID] = inDoubt
		}
	}
	return out
}

// maybeDoubled is every row doubledRows could name whatever the verdicts and the
// portfolios say. Those are read only when there is one.
func maybeDoubled(account *entity.Account, rows []*entity.Holding) []*entity.Holding {
	return slices.Concat(slices.Collect(maps.Values(doubledRows(account, rows, inSums{})))...)
}

// mayShareNetwork reports whether two rows can be one balance: a row with no
// chain could be on any.
func mayShareNetwork(a, b *entity.Holding) bool {
	return a.Chain == "" || b.Chain == "" || a.Chain == b.Chain
}

// doubledPositions describes what doubledRows finds on one account, in a stable
// order. symbols names the assets.
func doubledPositions(account *entity.Account, rows []*entity.Holding, sums inSums, symbols map[string]string) []*apiv1.DoubledPosition {
	var out []*apiv1.DoubledPosition
	for assetID, inDoubt := range doubledRows(account, rows, sums) {
		d := &apiv1.DoubledPosition{AccountId: account.ID, AssetId: assetID, Symbol: symbols[assetID]}
		for _, r := range inDoubt {
			d.Holdings = append(d.Holdings, &apiv1.DoubledHolding{
				HoldingId: r.ID, Chain: r.Chain, Liquidity: string(r.Liquidity), EnteredByHand: !r.Swept(),
			})
		}
		d.Message = doubledPhrase(cmp.Or(d.Symbol, "asset "+assetID), inDoubt)
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b *apiv1.DoubledPosition) int {
		return cmp.Or(cmp.Compare(a.Symbol, b.Symbol), cmp.Compare(a.AssetId, b.AssetId))
	})
	return out
}

// doubledPhrase says what is wrong with the rows and what to do.
func doubledPhrase(asset string, inDoubt []*entity.Holding) string {
	var byHand []string
	sourceHasSome := false
	for _, r := range inDoubt {
		if r.Swept() {
			sourceHasSome = sourceHasSome || !r.Amount.IsZero()
			continue
		}
		byHand = append(byHand, fmt.Sprintf("%s (%s)", r.ID, cmp.Or(string(r.Liquidity), "no liquidity mark")))
	}
	ids := strings.Join(byHand, ", ")
	if !sourceHasSome {
		return fmt.Sprintf("%s may be counted though it is gone: the source no longer reports any, and %d position(s) entered by hand are still in the sums: %s. "+
			"Delete the ones that are gone; keep money the source does not report on a manual account of its own", asset, len(byHand), ids)
	}
	return fmt.Sprintf("%s may be counted more than once: beside the balance the source reported stand %d position(s) entered by hand: %s. "+
		"Delete the ones that are the same money; keep money the source does not report on a manual account of its own", asset, len(byHand), ids)
}

// doubledAfterSync reads what the account holds now that its snapshot landed.
func (h *Handler) doubledAfterSync(ctx context.Context, account *entity.Account) ([]*apiv1.DoubledPosition, error) {
	rows, err := h.allHoldings(ctx, ListHoldingsOpts{AccountID: account.ID})
	if err != nil {
		return nil, err
	}
	inDoubt := maybeDoubled(account, rows)
	if len(inDoubt) == 0 {
		return nil, nil
	}
	assets, err := h.currentAssets(ctx, inDoubt)
	if err != nil {
		return nil, err
	}
	uncounted, err := h.store.UncountedPortfolios(ctx, account.UserID)
	if err != nil {
		return nil, err
	}
	return doubledPositions(account, rows, inSums{excluded: assets.excluded, uncounted: uncounted}, assets.symbols), nil
}

// doubledReason is the account's doubled positions as one reason, nil when it
// has none.
func doubledReason(doubled []*apiv1.DoubledPosition) *apiv1.HealthReason {
	if len(doubled) == 0 {
		return nil
	}
	messages := make([]string, len(doubled))
	for i, d := range doubled {
		messages[i] = d.Message
	}
	return &apiv1.HealthReason{
		Kind:    apiv1.HealthReasonKind_HEALTH_REASON_KIND_DOUBLED_POSITIONS,
		Message: strings.Join(messages, "; "),
		Doubled: doubled,
	}
}
