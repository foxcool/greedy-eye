package marketdata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
	"github.com/foxcool/greedy-eye/internal/store"
)

// rescorePageSize bounds each catalogue page walked during a rescore.
const rescorePageSize = 200

// rescoreVerdictSource marks verdicts written by the automated pass, so a later
// pass (or a user verdict) can tell machine judgements from human ones.
const rescoreVerdictSource = "heuristic"

// RescoreReport summarizes one rescore pass for the log — the human-readable
// output reviewed before the sync path starts deriving holdings.excluded from
// these verdicts (that derivation lands in A3).
type RescoreReport struct {
	Scored    int            // assets seen
	Written   int            // verdicts actually changed (user verdicts skipped)
	ByVerdict map[string]int // verdict -> count among scored
	// Flagged lists the non-legit assets by descending score, for eyeballing.
	Flagged []FlaggedAsset
}

// FlaggedAsset is one non-legit result in a rescore report.
type FlaggedAsset struct {
	AssetID string
	Symbol  string
	Name    string
	Verdict string
	Score   float64
}

// RescoreAssets walks the whole catalogue, scores each asset's identity with
// scamfilter and persists the verdict, skipping assets a user has judged and
// those a provider's verdict still stands on (see outlivedProviderVerdicts). It
// logs a report (counts by verdict, the flagged assets by score) so a human can
// review the poisoned catalogue before the verdicts start excluding holdings.
//
// The score uses text signals (symbol/name) plus a cheap listing check: an asset
// no price provider can resolve is a weak scam signal, and the catalogue's
// unpriced tokens are exactly the unlisted scams. Beside it, whether anyone
// ever bought the asset. Provider signals (moralis
// possible_spam, contract-verified) are not available here — they enter at sync
// intake (A3); this pass judges what the stored catalogue alone reveals.
func (h *Handler) RescoreAssets(ctx context.Context) (RescoreReport, error) {
	// The daily catalogue pass also seeds curated coin ids. Its failure is
	// logged and does not stop scoring: the two touch different columns.
	if _, err := h.SeedCuratedCoinIDs(ctx); err != nil && h.log != nil {
		h.log.Warn("catalogue: curated coin id seeding failed", slog.Any("error", err))
	}

	weights := scamfilter.DefaultWeights()
	report := RescoreReport{ByVerdict: map[string]int{}}

	pageToken := ""
	for {
		assets, next, err := h.store.ListAssets(ctx, ListAssetsOpts{
			PageSize:  rescorePageSize,
			PageToken: pageToken,
		})
		if err != nil {
			return report, fmt.Errorf("list assets for rescore: %w", err)
		}

		unsolicited := h.unsolicitedAssets(ctx, assetIDs(assets))
		outlived := h.outlivedProviderVerdicts(ctx, assets)
		for _, a := range assets {
			// A user verdict is terminal, and a provider's explicit word stands
			// while the asset is the one contract it was said about — the store
			// would refuse both writes anyway, so do not even rescore them.
			if isUserVerdict(a.VerdictSource) || isProviderVerdict(a.VerdictSource) && !outlived[a.ID] {
				continue
			}
			// The page's refs were read before the assets ahead of this one were
			// scored, and an admin may have unbound a contract since. Asked again
			// for the few rows about to lose a verdict.
			if outlived[a.ID] && !h.stillOutlived(ctx, a.ID) {
				continue
			}

			result := scamfilter.Score(scamfilter.Input{
				Symbol:          a.Symbol,
				Name:            a.Name,
				HasPriceListing: h.hasPriceListing(ctx, a.ID),
				Unsolicited:     unsolicitedOf(unsolicited, a.ID),
				// The catalogue changes under an asset: a ticker unclaimed when
				// the asset was first seen may be held by the time the real one
				// is listed, so the collision is re-asked here rather than
				// frozen at intake.
				ClaimsHeldTicker: h.claimsHeldTicker(ctx, a.ID),
				// The venue is read from the stored row, so a catalogue poisoned
				// by the old rule repairs itself on the next pass rather than
				// waiting for each instrument to be synced again.
				VenueListed: entity.IsListedVenue(a.Market),
			}, weights)

			report.Scored++
			report.ByVerdict[string(result.Verdict)]++

			score := result.Score
			var written bool
			if outlived[a.ID] {
				written, err = h.store.RetractAssetVerdict(
					ctx, a.ID, a.VerdictSource, string(result.Verdict), &score, result.Signals, rescoreVerdictSource)
			} else {
				written, err = h.store.SetAssetVerdict(
					ctx, a.ID, string(result.Verdict), &score, result.Signals, rescoreVerdictSource)
			}
			if err != nil {
				return report, fmt.Errorf("set verdict for asset %s: %w", a.ID, err)
			}
			if written {
				report.Written++
			}
			if result.Verdict != scamfilter.VerdictLegit && result.Verdict != scamfilter.VerdictUnknown {
				report.Flagged = append(report.Flagged, FlaggedAsset{
					AssetID: a.ID, Symbol: a.Symbol, Name: a.Name,
					Verdict: string(result.Verdict), Score: result.Score,
				})
			}
		}

		if next == "" {
			break
		}
		pageToken = next
	}

	sort.Slice(report.Flagged, func(i, j int) bool {
		return report.Flagged[i].Score > report.Flagged[j].Score
	})
	h.logRescoreReport(report)
	return report, nil
}

// outlivedProviderVerdicts names the assets among these whose provider verdict
// lost its ground: a bind or a merge made the asset more than one contract
// after the provider spoke. The provider's own sync would retract it, but
// nobody may hold the flagged contract any more, and then the verdict would
// quarantine the coin on every other chain for good.
//
// One ref read for the page; stillOutlived confirms each. When it fails the verdicts stand until the next
// pass: a read that did not happen decides nothing.
func (h *Handler) outlivedProviderVerdicts(ctx context.Context, assets []*entity.Asset) map[string]bool {
	var ids []string
	for _, a := range assets {
		if isProviderVerdict(a.VerdictSource) {
			ids = append(ids, a.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	refs, err := h.store.ListAssetExternalRefs(ctx, ids)
	if err != nil {
		if h.log != nil {
			h.log.Warn("external ref lookup failed; provider verdicts left as they are", "assets", len(ids), "error", err)
		}
		return nil
	}
	byAsset := make(map[string][]*entity.AssetExternalRef, len(ids))
	for _, r := range refs {
		byAsset[r.AssetID] = append(byAsset[r.AssetID], r)
	}
	outlived := map[string]bool{}
	for _, id := range ids {
		if !isOneContract(byAsset[id]) {
			outlived[id] = true
		}
	}
	return outlived
}

// stillOutlived re-reads one asset's refs just before its provider verdict is
// retracted. A failed read answers false, so the verdict stands.
func (h *Handler) stillOutlived(ctx context.Context, assetID string) bool {
	mayJudge, err := h.providerMayJudge(ctx, assetID)
	if err != nil {
		if h.log != nil {
			h.log.Warn("external ref lookup failed; provider verdict left as it is", "asset_id", assetID, "error", err)
		}
		return false
	}
	return !mayJudge
}

// hasPriceListing reports whether any price provider has resolved this asset,
// returning nil (unknown, does not contribute) on a lookup error rather than a
// spurious false. An empty base/source means "any".
func (h *Handler) hasPriceListing(ctx context.Context, assetID string) *bool {
	_, err := h.store.GetLatestPrice(ctx, assetID, "", "")
	if err == nil {
		yes := true
		return &yes
	}
	if errors.Is(err, store.ErrNotFound) {
		no := false
		return &no
	}
	return nil
}

// unsolicitedAssets asks which of these assets were never bought. On error it
// logs and returns nil, leaving the signal unjudged.
func (h *Handler) unsolicitedAssets(ctx context.Context, ids []string) map[string]bool {
	if h.provenance == nil || len(ids) == 0 {
		return nil
	}
	m, err := h.provenance.UnsolicitedAssets(ctx, ids)
	if err != nil {
		if h.log != nil {
			h.log.Warn("holding provenance lookup failed", "assets", len(ids), "error", err)
		}
		return nil
	}
	return m
}

func assetIDs(assets []*entity.Asset) []string {
	out := make([]string, 0, len(assets))
	for _, a := range assets {
		out = append(out, a.ID)
	}
	return out
}

// unsolicitedOf turns the lookup into the scorer's tri-state: an asset absent
// from it is held by nobody (or was not asked about) and is not judged.
func unsolicitedOf(m map[string]bool, assetID string) *bool {
	v, ok := m[assetID]
	if !ok {
		return nil
	}
	return &v
}

// logRescoreReport emits the pass summary and the flagged assets. The flagged
// list is capped so a badly poisoned catalogue does not flood the log; the
// counts still reflect the whole catalogue.
func (h *Handler) logRescoreReport(r RescoreReport) {
	if h.log == nil {
		return
	}
	h.log.Info("asset rescore complete",
		slog.Int("scored", r.Scored),
		slog.Int("written", r.Written),
		slog.Int("scam", r.ByVerdict[string(scamfilter.VerdictScam)]),
		slog.Int("impersonation", r.ByVerdict[string(scamfilter.VerdictImpersonation)]),
		slog.Int("suspect", r.ByVerdict[string(scamfilter.VerdictSuspect)]),
		slog.Int("legit", r.ByVerdict[string(scamfilter.VerdictLegit)]),
	)

	const maxLogged = 50
	for i, f := range r.Flagged {
		if i >= maxLogged {
			h.log.Info("asset rescore: flagged list truncated",
				slog.Int("shown", maxLogged), slog.Int("total", len(r.Flagged)))
			break
		}
		h.log.Info("asset rescore: flagged",
			slog.String("verdict", f.Verdict),
			slog.Float64("score", f.Score),
			slog.String("symbol", f.Symbol),
			slog.String("name", f.Name),
			slog.String("asset_id", f.AssetID),
		)
	}
}

// isUserVerdict reports whether a verdict source is a terminal human judgement.
func isUserVerdict(source string) bool {
	return len(source) >= 5 && source[:5] == "user:"
}

// isProviderVerdict reports whether a verdict source is a provider's explicit
// statement, which outranks the rescore.
func isProviderVerdict(source string) bool {
	return strings.HasPrefix(source, providerVerdictPrefix)
}
