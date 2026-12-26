package marketdata

import (
	"context"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
)

// Store defines the data access contract for MarketDataService.
// Interface is defined here (consumer) per Go idiom "accept interfaces, return structs".
type Store interface {
	// Assets
	CreateAsset(ctx context.Context, asset *entity.Asset) (*entity.Asset, error)
	GetAsset(ctx context.Context, id string) (*entity.Asset, error)
	GetAssetBySymbol(ctx context.Context, symbol string) (*entity.Asset, error)
	// FindAssetByIdentity looks up an asset by its exact composite identity
	// (symbol, market, type); market and type must be concrete.
	FindAssetByIdentity(ctx context.Context, symbol, market string, typ entity.AssetType) (*entity.Asset, error)
	// FindAssetsInNamespace returns every asset with symbol on any of markets,
	// whatever its type, oldest first (see entity.SymbolNamespace).
	FindAssetsInNamespace(ctx context.Context, symbol string, markets []string) ([]*entity.Asset, error)
	GetOrCreateAssetBySymbol(ctx context.Context, symbol, nameIfNew string, typeIfNew entity.AssetType) (*entity.Asset, error)
	UpdateAsset(ctx context.Context, asset *entity.Asset, fields []string) (*entity.Asset, error)
	// FillPlaceholderAssetName sets name only while the row's name still equals
	// its symbol; held is false when someone named it in the meantime.
	FillPlaceholderAssetName(ctx context.Context, id, name string) (asset *entity.Asset, held bool, err error)
	DeleteAsset(ctx context.Context, id string) error
	// MergeAssets moves everything naming opts.SourceID onto opts.TargetID and
	// deletes the source, atomically (contract on the RPC in marketdata.proto).
	// A refusal is ErrConstraint; malformed or equal ids ErrInvalidArgument, a
	// missing asset ErrNotFound.
	MergeAssets(ctx context.Context, opts MergeAssetsOpts) (*MergeAssetsResult, error)
	// LinkAsset points opts.AssetID at the canonical opts.UnderlyingID, or
	// with an empty UnderlyingID removes its link (contract on the RPCs in
	// marketdata.proto). A refusal is ErrConstraint; malformed or equal ids
	// ErrInvalidArgument, a missing asset ErrNotFound.
	LinkAsset(ctx context.Context, opts LinkAssetOpts) (*LinkAssetResult, error)
	// ListLinkedAssets returns the assets linked to assetID in either
	// direction: its canonical asset and its members.
	ListLinkedAssets(ctx context.Context, assetID string) ([]*entity.Asset, error)
	// ListAssetCandidates proposes pairs of same-symbol catalogue rows that
	// look like the same real thing, for a human to merge or link (contract on
	// the RPC in marketdata.proto). It decides nothing. The returned token
	// continues the page: a malformed one is ErrInvalidArgument, a well-formed
	// one is a position, not a credential.
	ListAssetCandidates(ctx context.Context, opts ListAssetCandidatesOpts) ([]*AssetCandidatePair, string, error)
	ListAssets(ctx context.Context, opts ListAssetsOpts) ([]*entity.Asset, string, error)
	// ListStalePricingTargets returns assets due for a price refresh from one
	// source, oldest deadline first. Everything it leaves out is either already
	// in the database, backed off after repeated misses, deferred as unasked,
	// or on a market opts.Binding does not admit — re-requesting it would spend
	// provider quota to learn nothing.
	ListStalePricingTargets(ctx context.Context, opts StalePricingOpts) ([]*entity.Asset, error)
	// CountCoveredTargets counts the assets opts.Covered keeps out of the
	// selection the same opts would otherwise return, ignoring Limit.
	CountCoveredTargets(ctx context.Context, opts StalePricingOpts) (int, error)
	// FreshTradedQuotes returns, per (asset, source) other than excludeSource,
	// the newest price observed at or after since, if it is traded and carries
	// a volume.
	FreshTradedQuotes(ctx context.Context, excludeSource string, since time.Time) ([]*entity.StoredPrice, error)
	// RecordPriceAttempts records one sweep's outcome per asset. A miss pushes
	// the next attempt out exponentially, so assets the provider does not list
	// drain out of the rotation instead of blocking its head.
	RecordPriceAttempts(ctx context.Context, opts RecordAttemptsOpts) error
	// DeferUnaskedPricing keeps assets a sweep selected for a source but could
	// not ask about out of that source's selection until opts.At+opts.Retry.
	// Written apart from the attempt log, which records only requests made.
	DeferUnaskedPricing(ctx context.Context, opts DeferUnaskedOpts) error
	// ResetPriceAttempts forgives the back-off accrued against one source: the
	// miss counter goes to zero and every asset it holds becomes due now, and
	// so does every asset it deferred as unasked. It does not delete the rows —
	// attempted_at and succeeded_at stay, because they are the record of what
	// was asked and when, and only the schedule derived from them is wrong.
	// Returns how many assets were freed.
	ResetPriceAttempts(ctx context.Context, sourceID string, at time.Time) (int64, error)
	// PricingStatus reads the attempt log back for the given assets: whether any
	// source ever priced each one, over what period it has been asked about, and
	// by how many sources. Assets with no attempt record are omitted — there is
	// nothing recorded to report, and an empty status would read as "asked, and
	// nothing came back", which is the opposite claim.
	PricingStatus(ctx context.Context, assetIDs []string) ([]*entity.AssetPricingStatus, error)
	// PriceCoverage aggregates the attempt log of the given sources; see the
	// type. Assets carrying one of excludeVerdicts are left out: the sweep never
	// asks about them, so they would only grow old.
	PriceCoverage(ctx context.Context, sources, excludeVerdicts []string, freshSince time.Time) (*PriceCoverage, error)
	// ContestedAssets returns which of the given assets share their ticker with
	// another live asset on the same market, outside contract markets, and are
	// not the incumbent (the oldest claimant ever priced). No source may price
	// a contested asset (personal-avm.1). Assets carrying one of
	// excludeVerdicts are neither contested nor claimants: quarantining the
	// impostor is what settles a contest.
	ContestedAssets(ctx context.Context, assetIDs []string, excludeVerdicts []string) (map[string]bool, error)
	// SweepSchedule aggregates the attempt log into what the next sweep would
	// find: how many assets are due, how many are held back by their own
	// back-off or as unasked, how far out the queue reaches. Counted with the
	// predicate the selection runs, so it cannot disagree with the sweep it
	// describes.
	SweepSchedule(ctx context.Context, opts SweepScheduleOpts) ([]*entity.SourceSchedule, error)
	// SetAssetVerdict writes an identity verdict (scam-filtering axis 1). It
	// lands only over a source of its own rank or lower: user:* > provider:* >
	// heuristic. The bool reports whether the row was written.
	SetAssetVerdict(ctx context.Context, assetID, verdict string, score *float64, signals map[string]float64, source string) (bool, error)
	// RetractAssetVerdict replaces a verdict written by the retracted source
	// with one from source, and writes nothing when the row carries any other
	// source. The bool reports whether the row was written.
	RetractAssetVerdict(ctx context.Context, assetID, retracted, verdict string, score *float64, signals map[string]float64, source string) (bool, error)
	// FindAssetIDByExternalRef resolves an asset by its identifier in an external
	// namespace (contract on a chain, provider coin id). ErrNotFound when unmapped.
	FindAssetIDByExternalRef(ctx context.Context, source, ref string) (string, error)
	// CreateAssetExternalRef maps an asset to an external identifier; a
	// conflicting (source, ref) yields ErrConstraint (identity is stable).
	CreateAssetExternalRef(ctx context.Context, ref *entity.AssetExternalRef) (*entity.AssetExternalRef, error)
	// ListAssetExternalRefs returns every live external ref of the given assets
	// in one round trip. FindAssetIDByExternalRef answers the sync direction
	// (ref -> asset); pricing needs the reverse — which chain a contract lives
	// on — and one query per asset would be hundreds of round trips per sweep.
	ListAssetExternalRefs(ctx context.Context, assetIDs []string) ([]*entity.AssetExternalRef, error)
	// ListAssetExternalRefsIn is ListAssetExternalRefs narrowed to the given
	// namespaces, matched exactly; empty sources reads nothing. ListAssets
	// calls it once per page.
	ListAssetExternalRefsIn(ctx context.Context, assetIDs, sources []string) ([]*entity.AssetExternalRef, error)
	// AssetHasOrHadRef reports whether the asset carries a ref in source or
	// carried one an admin released.
	AssetHasOrHadRef(ctx context.Context, assetID, source string) (bool, error)
	// DeleteAssetExternalRef removes one binding, refusing a ref that belongs to
	// another asset. A coin-id binding is released (kept, marked with
	// releasedBy) rather than deleted. ErrNotFound when there is no such live
	// ref on this asset.
	DeleteAssetExternalRef(ctx context.Context, assetID, id, releasedBy string) error
	// CreateAssetRiskFlag records a situational risk on an asset (risk-model axis
	// 2). Flags accumulate: two exploits are two events, not one overwritten.
	// A flag never affects a valuation — it marks real money that may need
	// acting on, which is the opposite claim from an identity verdict.
	CreateAssetRiskFlag(ctx context.Context, flag *entity.AssetRiskFlag) (*entity.AssetRiskFlag, error)
	// ListAssetRiskFlags returns one asset's flags, newest first. Single-asset
	// on purpose: its only consumer is the asset card, and a batch form would
	// invite the catalogue list to carry flags it has no use for.
	ListAssetRiskFlags(ctx context.Context, assetID string) ([]*entity.AssetRiskFlag, error)
	// DeleteAssetRiskFlag removes one flag, refusing one that belongs to another
	// asset. ErrNotFound when there is no such flag on this asset.
	DeleteAssetRiskFlag(ctx context.Context, assetID, id string) error
	// FindTickerIncumbent answers whether this asset's ticker is already held on
	// one of its own chains by an older, price-listed asset bound to a different
	// contract. One chain cannot carry two contracts of the same asset, so the
	// answer names an asset the given one is claiming to be. ErrNotFound when the
	// ticker is unclaimed.
	FindTickerIncumbent(ctx context.Context, assetID string) (string, error)

	// Prices
	CreatePrice(ctx context.Context, price *entity.StoredPrice) (*entity.StoredPrice, error)
	// CreatePrices reports the rows it inserted apart from the rows it found
	// already held unchanged; a failed row counts as neither.
	CreatePrices(ctx context.Context, prices []*entity.StoredPrice) (inserted, held int, err error)
	// GetLatestPrice returns the asset's most recent price. An empty baseAssetID or
	// sourceID means "any" for that filter; omitting baseAssetID yields the price in
	// whatever pair the asset trades against (used for cross-rate valuation).
	GetLatestPrice(ctx context.Context, assetID, baseAssetID, sourceID string) (*entity.StoredPrice, error)
	// LatestPrices answers GetLatestPrice (any source) for every pair in one
	// query: result i is the latest price of pairs[i], nil when there is none.
	// An empty BaseAssetID means "any base", as it does for GetLatestPrice.
	LatestPrices(ctx context.Context, pairs []PricePair) ([]*entity.StoredPrice, error)
	// GetPriceInForce returns the pair's last price at or before at, from any
	// source, that is not older than notBefore. ErrNotFound when there is none.
	GetPriceInForce(ctx context.Context, assetID, baseAssetID string, at, notBefore time.Time) (*entity.StoredPrice, error)
	ListPriceHistory(ctx context.Context, opts ListPriceHistoryOpts) ([]*entity.StoredPrice, string, error)
	DeletePrice(ctx context.Context, id string) error
	DeletePrices(ctx context.Context, opts DeletePricesOpts) error
}

// ListAssetsOpts contains options for listing assets.
type ListAssetsOpts struct {
	PageSize  int
	PageToken string
	Tags      []string
	// IdentityVerdict filters by scam-filtering verdict when non-empty.
	IdentityVerdict string
	// IDs restricts the result to these asset IDs. Lets a caller that already
	// knows what it wants read exactly those rows instead of paging the whole
	// catalogue and filtering in Go.
	IDs []string
	// Query is a case-insensitive text search: symbol by prefix, name by
	// substring, an exact asset id or an exact bound external ref.
	Query string
}

// BudgetExemptSet is the assets whose price costs a provider nothing extra per
// asset. An asset is in it by either field.
type BudgetExemptSet struct {
	// Symbols admits by ticker outside contract markets: a contract is priced by
	// its address, in a request of its own.
	Symbols []string
	// CoinIDSource admits rows of the global crypto market with a live external
	// ref in this namespace. Empty admits none.
	CoinIDSource string
}

func (s BudgetExemptSet) empty() bool { return len(s.Symbols) == 0 && s.CoinIDSource == "" }

// StalePricingOpts selects what one sweep refreshes from one source.
type StalePricingOpts struct {
	// SourceID scopes freshness to one provider: an asset Binance priced a
	// minute ago is still stale for CoinGecko. Required.
	SourceID string
	// Now is the deadline the selection compares against; an asset is due when
	// its next attempt is not in the future.
	Now time.Time
	// Limit caps the result — this is the per-sweep budget, which is what makes
	// the long tail rotate in oldest-first instead of arriving as one spike.
	// Zero means no cap.
	Limit int
	// Exempt restricts the selection to the subset a provider prices in a
	// single request, which is not worth budgeting. Nil means no restriction;
	// an empty set selects nothing.
	Exempt *BudgetExemptSet
	// ExcludeExempt is the complement of Exempt, for selecting everything the
	// provider charges per unit for. Nil excludes nothing.
	ExcludeExempt *BudgetExemptSet
	// ExcludeVerdicts drops assets quarantined from the portfolio sums. Pricing
	// money that is not counted buys nothing.
	ExcludeVerdicts []string
	// IDs narrows the selection to these assets, for background work that
	// names what it touched. Freshness still applies inside the list: a sync
	// touching an asset is no reason to re-ask for a price the sweep just got.
	IDs []string
	// ExcludeIDs leaves these assets out of the source's population.
	ExcludeIDs []string
	// ExcludeContested drops contested assets (see Store.ContestedAssets). A
	// contested asset is never asked, so it never gets an attempt row; left in
	// the selection it would sort first on every sweep and spend the budget.
	ExcludeContested bool
	// Covered names assets another source already prices well. They are left
	// out unless this source last asked about them before CoveredRecheckBefore,
	// which keeps a slow overlap between sources.
	Covered              []string
	CoveredRecheckBefore time.Time
	// Binding, when set, admits only assets on a market it speaks for
	// (entity.PriceBinding.Admits). An asset the source may never price would
	// otherwise sit at the head of its queue: it is dropped before any request,
	// so it never gets an attempt row to move it back. Nil admits every market.
	Binding *entity.PriceBinding
}

// SweepScheduleOpts selects which sources to report a queue for.
type SweepScheduleOpts struct {
	// Sources holds one selection per source, built the way the sweep builds
	// its own, so the report counts exactly what the sweep would select from.
	// Now in each is the boundary between due and deferred. Limit and Covered
	// are ignored: the report is the queue before the budget is applied.
	Sources []StalePricingOpts
}

// DeferUnaskedOpts records assets one sweep selected for a source and did not
// ask about.
type DeferUnaskedOpts struct {
	SourceID string
	At       time.Time
	// Retry is how long the selection leaves the assets out.
	Retry    time.Duration
	AssetIDs []string
}

// RecordAttemptsOpts records what one sweep asked a source for and what came back.
type RecordAttemptsOpts struct {
	SourceID string
	At       time.Time
	// Priced are the assets the provider returned a price for.
	Priced []string
	// Missed are the assets asked for that came back without one.
	Missed []string
	// TTL is how long a successful fetch counts as current.
	TTL time.Duration
	// MaxBackoff caps the exponential push-out applied to consecutive misses.
	MaxBackoff time.Duration
}

// PricePair names one latest-price read for LatestPrices.
type PricePair struct {
	AssetID     string
	BaseAssetID string // empty: any base
}

// ListPriceHistoryOpts contains options for listing price history.
type ListPriceHistoryOpts struct {
	AssetID     string
	BaseAssetID string
	SourceID    string
	Interval    string
	From        *time.Time
	To          *time.Time
	PageSize    int
	PageToken   string
}

// DeletePricesOpts contains options for batch deleting prices.
type DeletePricesOpts struct {
	AssetID     string
	BaseAssetID string
	SourceID    string
	From        *time.Time
	To          *time.Time
}

// MergeAssetsOpts names the duplicate (Source) and the survivor (Target), with
// the symbols the caller saw on each.
type MergeAssetsOpts struct {
	SourceID             string
	TargetID             string
	ExpectedSourceSymbol string
	ExpectedTargetSymbol string
	// RefusedVerdicts are the verdicts LinkAsset refuses; they refuse a merge
	// whose target would inherit source's link or whose source members would be
	// repointed to a refused target or member (see LinkAssetOpts).
	RefusedVerdicts []string
	DryRun          bool
}

// MergeAssetsResult counts the rows a merge moved, dropped or rewrote.
type MergeAssetsResult struct {
	HoldingsMoved     int64
	LedgerLegsMoved   int64
	LedgerPayersMoved int64
	PricesMoved       int64
	PricesDropped     int64
	ExternalRefsMoved int64
	RiskFlagsMoved    int64
	RulesRewritten    int64
	MembersRepointed  int64
	LinksDropped      int64
	// CarriedUnderlyingID is the canonical asset source was linked to, which
	// target is linked to after the merge; "" when there is none.
	CarriedUnderlyingID string
}

// LinkAssetOpts links AssetID to UnderlyingID, or unlinks it when
// UnderlyingID is "". Either row carrying one of RefusedVerdicts refuses a
// link; an unlink checks no verdict.
type LinkAssetOpts struct {
	AssetID         string
	UnderlyingID    string
	RefusedVerdicts []string
	DryRun          bool
}

// LinkAssetResult is the member after the change (or the plan), the canonical
// asset it now points at (nil after an unlink), and the one it pointed at
// before ("" when none). Changed is false when nothing was or would be
// written.
type LinkAssetResult struct {
	Asset              *entity.Asset
	Underlying         *entity.Asset
	PreviousUnderlying string
	Changed            bool
}

// ListAssetCandidatesOpts contains options for listing asset candidate pairs.
type ListAssetCandidatesOpts struct {
	PageSize  int
	PageToken string
	// RefusedVerdicts are the identity verdicts that disqualify a row from the
	// list (scam, impersonation): a link to a fake reads as a confirmation it
	// is the real thing, so the detector never raises the question.
	RefusedVerdicts []string
}

// AssetCandidate is one row of a proposed pair, with the signals that inform
// the choice: the row itself and its CoinGecko coin id when it carries a live
// one.
type AssetCandidate struct {
	Asset       *entity.Asset
	CoinGeckoID string
}

// AssetCandidatePair is two same-symbol rows a human may want to merge or link,
// and whether one account holds both.
type AssetCandidatePair struct {
	A, B            *AssetCandidate
	HoldingsOverlap bool
}

// PriceCoverage says how much of what the sources once priced they still price.
type PriceCoverage struct {
	// LastSuccess is when each source last returned a price. A source that never
	// has is absent.
	LastSuccess map[string]time.Time
	// EverPriced counts assets any of the sources has priced, Fresh those of them
	// priced since the cutoff.
	EverPriced, Fresh int64
}
