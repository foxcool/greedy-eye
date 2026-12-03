package marketdata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// CoinIDSeedReport counts what one seeding pass did with each curated symbol.
type CoinIDSeedReport struct {
	Bound int // a coin id written this pass
	// Held counts ids already bound to some asset, or rows already carrying a
	// coin id: an existing binding is only ever released by an admin.
	Held int
	// NoRow counts symbols with no global crypto row yet; the next pass after
	// one appears binds it.
	NoRow int
	// Ambiguous lists symbols with more than one global crypto row, and symbols
	// whose coin id the curated map also gives to another symbol (it prices
	// stkAAVE as AAVE). Nothing is written for them: picking one would make the
	// id's owner whichever row or symbol came first.
	Ambiguous []string
}

// SeedCuratedCoinIDs binds each curated coin id to the one row of its symbol
// in the global crypto market (ADR-014). That market is the only one the price
// path applies the curated map to; a per-contract row carrying the same ticker
// is an unverified instrument and never gets the id.
//
// It never replaces a binding: an id already bound anywhere, or a row already
// carrying a coin id, is left as it stands.
func (h *Handler) SeedCuratedCoinIDs(ctx context.Context) (CoinIDSeedReport, error) {
	var report CoinIDSeedReport
	symbols := make([]string, 0, len(h.curatedCoinIDs))
	for symbol := range h.curatedCoinIDs {
		symbols = append(symbols, symbol)
	}
	sort.Strings(symbols)
	symbolsPerID := make(map[string]int, len(symbols))
	for _, symbol := range symbols {
		symbolsPerID[h.curatedCoinIDs[symbol]]++
	}

	for _, symbol := range symbols {
		coinID := h.curatedCoinIDs[symbol]
		if symbolsPerID[coinID] > 1 {
			report.Ambiguous = append(report.Ambiguous, symbol)
			continue
		}
		if _, err := h.store.FindAssetIDByExternalRef(ctx, entity.SourceCoinGecko, coinID); err == nil {
			report.Held++
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return report, fmt.Errorf("look up coin id %s: %w", coinID, err)
		}

		rows, err := h.store.FindAssetsInNamespace(ctx, symbol, []string{entity.MarketCrypto})
		if err != nil {
			return report, fmt.Errorf("find global rows for %s: %w", symbol, err)
		}
		switch len(rows) {
		case 0:
			report.NoRow++
			continue
		case 1:
		default:
			report.Ambiguous = append(report.Ambiguous, symbol)
			continue
		}

		held, err := h.carriesCoinID(ctx, rows[0].ID)
		if err != nil {
			return report, err
		}
		if held {
			report.Held++
			continue
		}

		_, err = h.store.CreateAssetExternalRef(ctx, &entity.AssetExternalRef{
			AssetID: rows[0].ID,
			Source:  entity.SourceCoinGecko,
			Ref:     coinID,
			Origin:  entity.RefOriginSeed,
		})
		switch {
		case err == nil:
			report.Bound++
		case errors.Is(err, store.ErrConstraint):
			// Bound by someone else since the lookup above; theirs stands.
			report.Held++
		default:
			return report, fmt.Errorf("bind coin id %s to %s: %w", coinID, rows[0].ID, err)
		}
	}

	if h.log != nil {
		h.log.Info("catalogue: curated coin ids seeded",
			slog.Int("bound", report.Bound),
			slog.Int("held", report.Held),
			slog.Int("no_row", report.NoRow),
			slog.Any("ambiguous", report.Ambiguous))
	}
	return report, nil
}

// carriesCoinID reports whether the asset already has a CoinGecko coin id.
func (h *Handler) carriesCoinID(ctx context.Context, assetID string) (bool, error) {
	refs, err := h.store.ListAssetExternalRefs(ctx, []string{assetID})
	if err != nil {
		return false, fmt.Errorf("list refs of %s: %w", assetID, err)
	}
	return slices.ContainsFunc(refs, func(r *entity.AssetExternalRef) bool {
		return r.Source == entity.SourceCoinGecko
	}), nil
}
