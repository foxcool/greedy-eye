package marketdata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// CoinIDSeedReport counts what one seeding pass did with each curated symbol.
type CoinIDSeedReport struct {
	Bound int // a coin id written this pass
	// Held counts ids already bound to some asset, or rows that carry a coin
	// id or carried one an admin released: an existing binding is only ever
	// released by an admin, and a released one is the admin's word.
	Held int
	// NoRow counts symbols with no global crypto row yet; the next pass after
	// one appears binds it.
	NoRow int
	// RowGone counts rows deleted between the lookup and the write (the
	// foreign key refused the binding). Nothing is held; the next pass looks
	// again.
	RowGone int
	// Ambiguous lists symbols with more than one global crypto row, and symbols
	// whose coin id the curated map also gives to another symbol (it prices
	// stkAAVE as AAVE). Nothing is written for them: picking one would make the
	// id's owner whichever row or symbol came first.
	Ambiguous []string
	// Quarantined lists symbols whose one row carries a scam or impersonation
	// verdict. Binding it would confirm the row as the coin.
	Quarantined []string
	// Contracts names, per symbol, what a row's contracts say against the id:
	// the row was left unbound, or it is bound already and a contract belongs to
	// another coin (ReferenceBoundContractOther). An admin decides both.
	Contracts map[string]ReferenceConflictReason
}

// SeedCuratedCoinIDs binds each curated coin id to the one row of its symbol
// in the global crypto market (ADR-014). That market is the only one the price
// path applies the curated map to; a per-contract row carrying the same ticker
// is an unverified instrument and never gets the id.
//
// It never replaces a binding: an id already bound anywhere, or a row already
// carrying a coin id, is left as it stands. Nor does it undo a removal: a row
// whose coin id an admin released (DeleteAssetExternalRef) gets no id from the
// seed again, whichever id the map now gives; an admin binds one by hand.
//
// A row whose contracts are not all listed as the coin gets no id either
// (contractCheck). It keeps the price the curated map gives its symbol: this
// pass writes identity, and the price path falls back to the map without it.
func (h *Handler) SeedCuratedCoinIDs(ctx context.Context) (CoinIDSeedReport, error) {
	report := CoinIDSeedReport{Contracts: map[string]ReferenceConflictReason{}}
	check := h.newContractCheck(entity.SourceCoinGecko)
	refused := func(symbol, coinID, assetID string, reason ReferenceConflictReason, contracts []string) {
		report.Contracts[symbol] = reason
		if h.log != nil {
			h.log.Warn("catalogue: curated coin id left to an admin", "symbol", symbol, "coin_id", coinID,
				"reason", string(reason), "asset_id", assetID, "contracts", contracts)
		}
	}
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
		if ownerID, err := h.store.FindAssetIDByExternalRef(ctx, entity.SourceCoinGecko, coinID); err == nil {
			report.Held++
			reason, contracts, err := check.row(ctx, &entity.Asset{ID: ownerID}, coinID)
			if err != nil {
				return report, err
			}
			if reason == ReferenceContractOther {
				refused(symbol, coinID, ownerID, ReferenceBoundContractOther, contracts)
			}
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

		if isQuarantined(rows[0]) {
			report.Quarantined = append(report.Quarantined, symbol)
			continue
		}

		held, err := h.store.AssetHasOrHadRef(ctx, rows[0].ID, entity.SourceCoinGecko)
		if err != nil {
			return report, fmt.Errorf("look up coin ids of %s: %w", rows[0].ID, err)
		}
		if held {
			report.Held++
			continue
		}

		reason, contracts, err := check.row(ctx, rows[0], coinID)
		if err != nil {
			return report, err
		}
		if reason != "" {
			refused(symbol, coinID, rows[0].ID, reason, contracts)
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
		case isUniqueRefusal(err):
			// Bound by someone else since the lookup above; theirs stands.
			report.Held++
		case isForeignKeyRefusal(err):
			report.RowGone++
		default:
			return report, fmt.Errorf("bind coin id %s to %s: %w", coinID, rows[0].ID, err)
		}
	}

	if h.log != nil {
		h.log.Info("catalogue: curated coin ids seeded",
			slog.Int("bound", report.Bound),
			slog.Int("held", report.Held),
			slog.Int("no_row", report.NoRow),
			slog.Int("row_gone", report.RowGone),
			slog.Any("ambiguous", report.Ambiguous),
			slog.Any("quarantined", report.Quarantined),
			slog.Any("contracts", report.Contracts))
	}
	return report, nil
}
