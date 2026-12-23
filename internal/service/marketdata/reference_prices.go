package marketdata

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/spend"
)

// MarketSnapshotStore keeps the last market ranking of each source.
type MarketSnapshotStore interface {
	// GetMarketSnapshot returns *entity.NoRankingError when the source has none
	// and ErrCorrupt when the stored one cannot be used.
	GetMarketSnapshot(ctx context.Context, source string) (*entity.MarketSnapshot, error)
	// SaveMarketSnapshot replaces the source's snapshot, unless the stored one
	// has a newer membership or newer values.
	SaveMarketSnapshot(ctx context.Context, s entity.MarketSnapshot) error
	// ClaimFirstRanking reports whether the caller may ask for the source's
	// first ranking: there is none, and nobody has asked since notAfter.
	ClaimFirstRanking(ctx context.Context, source string, at, notAfter time.Time) (bool, error)
	// RecordRankingFailure says how a claimed ask failed.
	RecordRankingFailure(ctx context.Context, source string, failure entity.RankingFailure) error
	// ListCoinRows returns the global crypto rows bound to these coin ids: id
	// and symbol only.
	ListCoinRows(ctx context.Context, source string, coinIDs []string) ([]*entity.Asset, error)
}

// RankedPriceProvider is implemented by providers whose price request can carry
// the ranking's coins too, at no extra request.
type RankedPriceProvider interface {
	// FetchPricesAndRanked is FetchPrices that also returns the ranking values
	// of rankedIDs, or nil when they did not fit the requests made for assets.
	FetchPricesAndRanked(ctx context.Context, assets []*entity.Asset, rankedIDs []string) ([]entity.StoredPrice, []entity.RankedCoin, error)
}

// firstRankingRetry is how long a failed ask for the first ranking waits.
const firstRankingRetry = time.Hour

// DisplayCurrencySource lists the symbols or asset ids users chose to see their
// totals in.
type DisplayCurrencySource interface {
	DisplayCurrencies(ctx context.Context) ([]string, error)
}

// referencePrices refreshes the ranking and the rows only it needs, on the
// sweep's own request. The zero value does nothing.
type referencePrices struct {
	store    MarketSnapshotStore
	displays DisplayCurrencySource
	// period between refreshes; zero turns them off.
	period time.Duration
}

// WithReferencePrices keeps the market ranking in s and refreshes its values
// from the price sweep every period. A zero period turns the refresh off, and
// with it the prices of ranked coins nobody holds or counts in; everything else the sweep
// does is unaffected.
func (h *Handler) WithReferencePrices(s MarketSnapshotStore, displays DisplayCurrencySource, period time.Duration) *Handler {
	copied := h.clone()
	copied.reference = referencePrices{store: s, displays: displays, period: period}
	return copied
}

// due reports whether a snapshot read at readAt is to be refreshed at now.
// Periods are counted from fixed instants, so a restart moves none of them.
func (r referencePrices) due(readAt, now time.Time) bool {
	return r.period > 0 && now.Add(dueSlack).Truncate(r.period).After(readAt)
}

// fetchFrom asks a provider for prices. An unattended sweep with a refresh due
// carries the ranking in the same request.
func (h *Handler) fetchFrom(ctx context.Context, now time.Time, sourceID string, p PriceProvider, assets []*entity.Asset, sweep bool) ([]entity.StoredPrice, error) {
	rp, ok := p.(RankedPriceProvider)
	if !ok || !sweep || h.reference.period <= 0 {
		return p.FetchPrices(ctx, assets)
	}
	snapshot := h.loadSnapshot(ctx, sourceID)
	if snapshot == nil || !h.reference.due(snapshot.ReadAt, now) {
		return p.FetchPrices(ctx, assets)
	}
	// shortcut: with a full page of due coins the ranking does not fit and waits
	// for a sweep with room; give it a reserved share once bound coins near 250.
	prices, coins, err := rp.FetchPricesAndRanked(ctx, assets, snapshot.Members)
	if next, ok := snapshot.WithValues(coins, time.Now()); ok {
		h.saveSnapshot(ctx, next)
	}
	return prices, err
}

// readFirstRanking asks for the ranking when there has never been one, so a new
// instance does not wait a day for the reference job. Later the job alone picks
// the coins. It runs after the sweep has asked for its prices: on a nearly spent
// plan the holdings come first. It asks at most hourly, whatever the outcome.
func (h *Handler) readFirstRanking(ctx context.Context, now time.Time) {
	if h.reference.store == nil || h.reference.period <= 0 || h.rankings == nil {
		return
	}
	const source = entity.SourceCoinGecko
	claimed, err := h.reference.store.ClaimFirstRanking(ctx, source, now, now.Add(dueSlack-firstRankingRetry))
	if err != nil {
		h.log.Warn("first market ranking not claimed", "error", err)
		return
	}
	if !claimed {
		return
	}
	ranking, err := h.readReferenceRanking(ctx)
	if err == nil {
		h.saveSnapshot(ctx, entity.NewMarketSnapshot(ranking))
		return
	}
	failure := entity.RankingFailed
	if spend.KeyRefused(err) {
		failure = entity.RankingRefused
	}
	h.log.Warn("first market ranking not read", "failure", string(failure), "error", err)
	if err := h.reference.store.RecordRankingFailure(ctx, source, failure); err != nil {
		h.log.Warn("market ranking failure not recorded", "error", err)
	}
}

// referenceHeldBack lists the rows a sweep at now leaves out because only the
// ranking needs them and its refresh is off or not due yet: bound to a ranked
// coin, not on the curated list, held by nobody and nobody's display currency.
// Whatever cannot be established
// holds nothing back, so a failure here never costs a holding its price.
//
// shortcut: interest is read from holdings alone, so with the refresh off a rule
// on a ranked coin nobody holds loses this source's price; replace once the
// sweep selects by holdings and rules.
func (h *Handler) referenceHeldBack(ctx context.Context, sourceID string, p PriceProvider, now time.Time) []string {
	if _, ok := p.(RankedPriceProvider); !ok || h.provenance == nil {
		return nil
	}
	snapshot := h.loadSnapshot(ctx, sourceID)
	if snapshot == nil || h.reference.due(snapshot.ReadAt, now) {
		return nil
	}
	rows, err := h.reference.store.ListCoinRows(ctx, sourceID, snapshot.Members)
	if err != nil {
		h.log.Warn("reference prices: ranked rows not read, none held back", "provider", sourceID, "error", err)
		return nil
	}
	displays, err := h.reference.displays.DisplayCurrencies(ctx)
	if err != nil {
		h.log.Warn("reference prices: display currencies not read, no row held back", "provider", sourceID, "error", err)
		return nil
	}
	var ids []string
	for _, a := range rows {
		displayed := slices.ContainsFunc(displays, func(d string) bool {
			return strings.EqualFold(d, a.Symbol) || strings.EqualFold(d, a.ID)
		})
		if !displayed && h.curatedCoinIDs[entity.NormalizeSymbol(a.Symbol)] == "" {
			ids = append(ids, a.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	held, err := h.provenance.UnsolicitedAssets(ctx, ids) // keyed by held asset
	if err != nil {
		h.log.Warn("reference prices: holdings not read, no row held back", "provider", sourceID, "error", err)
		return nil
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		_, isHeld := held[id]
		return isHeld
	})
}

// loadSnapshot returns the source's snapshot, or nil when there is none to use.
// A corrupt one waits for the daily job; it is no reason to ask.
func (h *Handler) loadSnapshot(ctx context.Context, sourceID string) *entity.MarketSnapshot {
	if h.reference.store == nil {
		return nil
	}
	s, err := h.reference.store.GetMarketSnapshot(ctx, sourceID)
	if err != nil {
		if none := (*entity.NoRankingError)(nil); !errors.As(err, &none) {
			h.log.Warn("market snapshot unusable", "provider", sourceID, "error", err)
		}
		return nil
	}
	return s
}

// saveSnapshot stores s. A failure is logged only: the prices or the catalogue
// rows read with it stand on their own.
func (h *Handler) saveSnapshot(ctx context.Context, s entity.MarketSnapshot) {
	if h.reference.store == nil {
		return
	}
	if err := h.reference.store.SaveMarketSnapshot(ctx, s); err != nil {
		h.log.Warn("market snapshot not saved", "provider", s.Source, "error", err)
	}
}
