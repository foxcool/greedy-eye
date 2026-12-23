package marketdata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/foxcool/greedy-eye/internal/store"
)

// referenceTopN is how many coins of the ranking get a catalogue row.
const referenceTopN = 100

// RankingSource resolves the rankings a caller may read, in the order to try
// them. Satisfied by the credentials resolver.
type RankingSource interface {
	MarketRankersFor(ctx context.Context, userID string) ([]entity.MarketRanker, error)
}

// ReferenceConflictReason says why a ranked coin got no row and no binding.
type ReferenceConflictReason string

const (
	// ReferenceSharedTicker: another coin of the same ranking has this ticker.
	ReferenceSharedTicker ReferenceConflictReason = "shared_ticker"
	// ReferenceSeveralRows: more than one global crypto row has the ticker.
	ReferenceSeveralRows ReferenceConflictReason = "several_rows"
	// ReferenceOtherCoinID: the ticker's row is bound to another coin.
	ReferenceOtherCoinID ReferenceConflictReason = "other_coin_id"
	// ReferenceQuarantined: a row that is or would be the coin's carries a scam
	// or impersonation verdict.
	ReferenceQuarantined ReferenceConflictReason = "quarantined"
	// ReferenceCuratedOther: the curated list gives the ticker to another coin.
	ReferenceCuratedOther ReferenceConflictReason = "curated_other_coin"
	// ReferenceCurrency: the ticker belongs to a currency row.
	ReferenceCurrency ReferenceConflictReason = "currency_ticker"
	// ReferenceReleased: an admin removed a coin id from the ticker's row.
	ReferenceReleased ReferenceConflictReason = "released_by_admin"
	// ReferenceContractOther: a contract of the ticker's one row is listed as
	// another coin, so the row is not, or not only, the ranked one. A bridged
	// deployment the provider lists as a coin of its own counts too: its id
	// alone does not tell it from a stranger.
	ReferenceContractOther ReferenceConflictReason = "contract_of_other_coin"
	// ReferenceContractUnlisted: the provider lists a contract of the row under
	// no coin, so nothing says whose it is.
	ReferenceContractUnlisted ReferenceConflictReason = "contract_unlisted"
	// ReferenceContractUnchecked: the contracts could not be looked up.
	ReferenceContractUnchecked ReferenceConflictReason = "contract_unchecked"
	// ReferenceBoundContractOther: the coin id is bound already, to a row with a
	// contract of another coin. The row is priced as the coin while it stands.
	ReferenceBoundContractOther ReferenceConflictReason = "bound_with_contract_of_other_coin"
	// ReferenceUnnamed: the ranking gave no id or no ticker.
	ReferenceUnnamed ReferenceConflictReason = "unnamed"
)

// ReferenceConflict is one ranked coin the job left to an admin.
type ReferenceConflict struct {
	Symbol   string
	CoinID   string
	Reason   ReferenceConflictReason
	AssetIDs []string // the rows involved; empty when there are none
	// Contracts are the row's, as "<chain>/<address>=<coin id>", for the reasons
	// that are about contracts.
	Contracts []string
}

// MergeCandidate reports whether the rows involved are worth looking at as
// duplicates for MergeAssets.
func (c ReferenceConflict) MergeCandidate() bool {
	return c.Reason == ReferenceSeveralRows || c.Reason == ReferenceOtherCoinID
}

// ReferenceReport counts what one run did with each ranked coin: every coin is
// in exactly one of Adopted, Created, Held, Raced and Conflicts.
type ReferenceReport struct {
	Coins   int
	Adopted int // an existing row got the coin id
	Created int // a new row, bound to the coin id
	Held    int // the coin id was bound already
	// Raced counts coins whose row changed under the run; the next one looks again.
	Raced     int
	Conflicts []ReferenceConflict
}

// MergeCandidates counts the conflicts that may be duplicates.
func (r ReferenceReport) MergeCandidates() int {
	n := 0
	for _, c := range r.Conflicts {
		if c.MergeCandidate() {
			n++
		}
	}
	return n
}

// WithReferenceRanking enables SyncReferenceCatalogue.
func (h *Handler) WithReferenceRanking(src RankingSource) *Handler {
	copied := h.clone()
	copied.rankings = src
	return copied
}

// SyncReferenceCatalogue gives each of the largest coins a global catalogue row
// bound to its coin id, so the real coin holds its ticker before a look-alike
// token arrives with it (ADR-014).
//
// It writes only where nothing has to be chosen: a ticker with no row gets one,
// a ticker with exactly one unbound row has it adopted, provided every contract
// of the row is listed as that coin (contractCheck). Everything else is
// reported and left to an admin, because a binding prices the row for every
// holder. An existing binding is never replaced and nothing is ever removed, so
// a second run changes nothing and a coin that left the top keeps its row.
//
// The ranking is read in full before the first write: a provider that does not
// answer changes nothing.
func (h *Handler) SyncReferenceCatalogue(ctx context.Context) (ReferenceReport, error) {
	var report ReferenceReport
	if err := mayCreateAsset(ctx); err != nil {
		return report, err
	}
	ranking, err := h.readReferenceRanking(ctx)
	if err != nil {
		return report, err
	}
	report.Coins = len(ranking.Coins)
	h.saveSnapshot(ctx, entity.NewMarketSnapshot(ranking))

	idsPerSymbol := map[string][]string{}
	for _, c := range ranking.Coins {
		symbol := entity.NormalizeSymbol(c.Symbol)
		if !slices.Contains(idsPerSymbol[symbol], c.CoinID) {
			idsPerSymbol[symbol] = append(idsPerSymbol[symbol], c.CoinID)
		}
	}
	check := h.newContractCheck(ranking.Source)
	for _, c := range ranking.Coins {
		shared := len(idsPerSymbol[entity.NormalizeSymbol(c.Symbol)]) > 1
		if err := h.referenceCoin(ctx, check, c, shared, &report); err != nil {
			return report, fmt.Errorf("reference row for %s: %w", c.CoinID, err)
		}
	}
	return report, nil
}

// readReferenceRanking tries the keys in order; only a refused key hands over
// to the next, since an outage would refuse every key alike.
func (h *Handler) readReferenceRanking(ctx context.Context) (entity.MarketRanking, error) {
	if h.rankings == nil {
		return entity.MarketRanking{}, errors.New("no ranking source is configured")
	}
	// No user: the job reads with the keys unattended work may use.
	rankers, err := h.rankings.MarketRankersFor(ctx, "")
	if err != nil {
		return entity.MarketRanking{}, fmt.Errorf("resolve market rankers: %w", err)
	}
	if len(rankers) == 0 {
		return entity.MarketRanking{}, errors.New("no market data provider can rank the market")
	}
	var errs []error
	for _, r := range rankers {
		ranking, err := r.TopByMarketCap(ctx, referenceTopN)
		if err == nil {
			if !entity.IsCoinIDSource(ranking.Source) {
				return entity.MarketRanking{}, fmt.Errorf("ranking source %q has no coin ids", ranking.Source)
			}
			if len(ranking.Coins) == 0 {
				return entity.MarketRanking{}, fmt.Errorf("ranking from %s is empty", ranking.Source)
			}
			if ranking.ReadAt.IsZero() {
				ranking.ReadAt = time.Now()
			}
			return ranking, nil
		}
		errs = append(errs, err)
		if !spend.KeyRefused(err) {
			break
		}
	}
	return entity.MarketRanking{}, fmt.Errorf("read market ranking: %w", errors.Join(errs...))
}

// referenceCoin decides one coin and writes at most one row and one binding.
func (h *Handler) referenceCoin(ctx context.Context, check *contractCheck, coin entity.RankedCoin, shared bool, report *ReferenceReport) error {
	source := check.source
	symbol := entity.NormalizeSymbol(coin.Symbol)
	conflict := func(reason ReferenceConflictReason, contracts []string, rows ...*entity.Asset) error {
		c := ReferenceConflict{Symbol: symbol, CoinID: coin.CoinID, Reason: reason, Contracts: contracts}
		for _, a := range rows {
			c.AssetIDs = append(c.AssetIDs, a.ID)
		}
		report.Conflicts = append(report.Conflicts, c)
		if h.log != nil {
			h.log.Warn("reference catalogue: coin left to an admin",
				"symbol", symbol, "coin_id", coin.CoinID, "reason", string(reason),
				"asset_ids", c.AssetIDs, "contracts", c.Contracts, "merge_candidate", c.MergeCandidate())
		}
		return nil
	}
	if symbol == "" || coin.CoinID == "" {
		return conflict(ReferenceUnnamed, nil)
	}

	// Currencies are looked up too: a creation path takes the older of a crypto
	// and a forex row under one ticker (entity.SymbolNamespace), so a coin row
	// beside a currency could answer for it.
	found, err := h.store.FindAssetsInNamespace(ctx, symbol, []string{entity.MarketCrypto, entity.MarketForex})
	if err != nil {
		return fmt.Errorf("find rows of %s: %w", symbol, err)
	}
	rows, currencies := partition(found, func(a *entity.Asset) bool { return a.Market == entity.MarketCrypto })

	ownerID, err := h.store.FindAssetIDByExternalRef(ctx, source, coin.CoinID)
	if err == nil {
		return h.referenceHeld(ctx, check, coin.CoinID, ownerID, rows, report, conflict)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("look up the coin id: %w", err)
	}

	quarantined := slices.ContainsFunc(rows, isQuarantined)
	switch {
	case shared:
		return conflict(ReferenceSharedTicker, nil, rows...)
	case h.curatedCoinIDs[symbol] != "" && h.curatedCoinIDs[symbol] != coin.CoinID:
		return conflict(ReferenceCuratedOther, nil, rows...)
	case quarantined:
		return conflict(ReferenceQuarantined, nil, rows...)
	case len(rows) > 1:
		return conflict(ReferenceSeveralRows, nil, rows...)
	case len(currencies) > 0:
		return conflict(ReferenceCurrency, nil, found...)
	case len(rows) == 0:
		return h.createReferenceRow(ctx, source, symbol, coin, report)
	case rows[0].Type == entity.AssetTypeForex:
		// The binding would price a currency as the coin.
		return conflict(ReferenceCurrency, nil, rows...)
	}

	row := rows[0]
	live, err := h.store.ListAssetExternalRefsIn(ctx, []string{row.ID}, []string{source})
	if err != nil {
		return fmt.Errorf("read coin ids of %s: %w", row.ID, err)
	}
	if len(live) > 0 {
		return conflict(ReferenceOtherCoinID, nil, row)
	}
	released, err := h.store.AssetHasOrHadRef(ctx, row.ID, source)
	if err != nil {
		return fmt.Errorf("read released coin ids of %s: %w", row.ID, err)
	}
	if released {
		return conflict(ReferenceReleased, nil, row)
	}
	reason, contracts, err := check.row(ctx, row, coin.CoinID)
	if err != nil {
		return err
	}
	if reason != "" {
		return conflict(reason, contracts, row)
	}
	bound, err := h.bindReference(ctx, row.ID, source, coin.CoinID)
	if err != nil {
		return err
	}
	if bound {
		report.Adopted++
	} else {
		report.Raced++
	}
	return nil
}

// referenceHeld settles a coin whose id is bound: the binding stands whoever
// made it, and what is wrong around it is only reported.
func (h *Handler) referenceHeld(
	ctx context.Context, check *contractCheck, coinID, ownerID string, rows []*entity.Asset, report *ReferenceReport,
	conflict func(reason ReferenceConflictReason, contracts []string, rows ...*entity.Asset) error,
) error {
	owner, err := h.store.GetAsset(ctx, ownerID)
	if errors.Is(err, store.ErrNotFound) {
		report.Raced++
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the bound row %s: %w", ownerID, err)
	}
	if isQuarantined(owner) {
		return conflict(ReferenceQuarantined, nil, owner)
	}
	// Only a contradiction is worth a report here: a contract nobody lists says
	// nothing against a binding that exists.
	reason, contracts, err := check.row(ctx, owner, coinID)
	if err != nil {
		return err
	}
	if reason == ReferenceContractOther {
		return conflict(ReferenceBoundContractOther, contracts, owner)
	}

	// A twin bound to a coin of its own is another coin, and a quarantined one
	// is already judged; neither is a duplicate of this row.
	twins, _ := partition(rows, func(a *entity.Asset) bool { return a.ID != ownerID && !isQuarantined(a) })
	if len(twins) > 0 {
		ids := make([]string, len(twins))
		for i, a := range twins {
			ids[i] = a.ID
		}
		refs, err := h.store.ListAssetExternalRefsIn(ctx, ids, []string{check.source})
		if err != nil {
			return fmt.Errorf("read coin ids of the ticker's rows: %w", err)
		}
		twins, _ = partition(twins, func(a *entity.Asset) bool {
			return !slices.ContainsFunc(refs, func(r *entity.AssetExternalRef) bool { return r.AssetID == a.ID })
		})
	}
	if len(twins) > 0 {
		return conflict(ReferenceSeveralRows, nil, append([]*entity.Asset{owner}, twins...)...)
	}
	report.Held++
	return nil
}

// createReferenceRow adds the coin's row and binds it. The two writes are
// separate: a row left unbound by a failure in between is adopted next run.
func (h *Handler) createReferenceRow(ctx context.Context, source, symbol string, coin entity.RankedCoin, report *ReferenceReport) error {
	name := entity.NormalizeName(coin.Name)
	if name == "" {
		name = symbol
	}
	created, err := h.store.CreateAsset(ctx, &entity.Asset{
		Symbol: symbol,
		Name:   name,
		Type:   entity.AssetTypeCryptocurrency,
		Market: entity.MarketCrypto,
		Tags:   []string{},
	})
	if isUniqueRefusal(err) {
		report.Raced++
		return nil
	}
	if err != nil {
		return fmt.Errorf("create row: %w", err)
	}
	bound, err := h.bindReference(ctx, created.ID, source, coin.CoinID)
	if err != nil {
		return err
	}
	if bound {
		report.Created++
		return nil
	}
	report.Raced++
	return h.dropUnboundRow(ctx, created.ID)
}

// dropUnboundRow removes the row this run just created when its coin id went to
// another row: left behind, it would be reported as a duplicate on every run.
// A row someone has bound or uses by now stays; deleting it would take their
// refs with it, and holdings refuse the delete.
func (h *Handler) dropUnboundRow(ctx context.Context, assetID string) error {
	refs, err := h.store.ListAssetExternalRefs(ctx, []string{assetID})
	if err != nil {
		return fmt.Errorf("read refs of the unbound row %s: %w", assetID, err)
	}
	if len(refs) > 0 {
		return nil
	}
	err = h.store.DeleteAsset(ctx, assetID)
	if err != nil && !errors.Is(err, store.ErrConstraint) && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("remove the unbound row %s: %w", assetID, err)
	}
	return nil
}

// bindReference writes the coin id; false means someone else changed the row or
// took the id since it was read, and theirs stands.
func (h *Handler) bindReference(ctx context.Context, assetID, source, coinID string) (bool, error) {
	_, err := h.store.CreateAssetExternalRef(ctx, &entity.AssetExternalRef{
		AssetID: assetID, Source: source, Ref: coinID, Origin: entity.RefOriginSeed,
	})
	if isUniqueRefusal(err) || isForeignKeyRefusal(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("bind to %s: %w", assetID, err)
	}
	return true, nil
}

func isQuarantined(a *entity.Asset) bool {
	return scamfilter.Quarantines(scamfilter.Verdict(a.IdentityVerdict))
}
