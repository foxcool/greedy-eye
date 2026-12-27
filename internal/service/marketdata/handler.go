package marketdata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/marketdepth"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/foxcool/greedy-eye/internal/quoting"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/foxcool/greedy-eye/internal/store"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// PriceProvider fetches prices from an external source.
type PriceProvider interface {
	// FetchPrices fetches current prices for the given assets.
	// Returned StoredPrice.BaseAssetID is intentionally empty — the handler resolves
	// the base asset UUID from BaseAssetSymbol() before persisting.
	FetchPrices(ctx context.Context, assets []*entity.Asset) ([]entity.StoredPrice, error)
	// BaseAssetSymbol returns the ticker of the quote currency (e.g. "USD", "USDT").
	// Used by FetchExternalPrices to resolve or create the base asset on demand.
	BaseAssetSymbol() string
	// BaseAssetType is the asset type to use when the base asset must be created.
	// Fiat quotes (USD) are forex; stablecoin quotes (USDT) are cryptocurrency.
	BaseAssetType() entity.AssetType
	// Binding declares which assets this provider may price. Required rather
	// than optional, so an adapter that has not decided cannot be registered.
	Binding() entity.PriceBinding
}

// RefDiscoverer is implemented by providers whose universe has identifiers of
// its own — a broker's FIGI, a data vendor's coin id — that the catalogue has
// no way to derive.
//
// Called before FetchPrices so the same sweep can already price by what it
// learns. The handler persists the bindings; an adapter has no store, and
// giving it one would put catalogue writes behind an HTTP client.
//
// Returning nothing is the correct answer for an ambiguous match. A binding is
// identity, it outlives the sweep that made it, and a wrong one prices a
// position as somebody else's paper until a human notices.
type RefDiscoverer interface {
	DiscoverRefs(ctx context.Context, assets []*entity.Asset) ([]entity.AssetExternalRef, error)
}

// HealthReportingProvider is implemented by providers that can tell whether
// their own credential is able to carry work right now.
//
// Asked on the PROVIDER rather than looked up by slug, because a plan is
// metered per credential: one slug can have several, of which one is spent and
// another fine, and nothing outside the provider knows which one it holds.
type HealthReportingProvider interface {
	// Unusable returns why this provider cannot be asked now, in a phrase fit
	// for a log line. False means go ahead.
	Unusable() (reason string, unusable bool)
}

// SelectiveProvider is implemented by providers that price only a subset of
// what they are handed, and can say which subset before being asked.
//
// It exists because a miss is evidence about an ASSET, not about a request. The
// sweep selects per source but cannot know what a source speaks for: MOEX is
// handed the whole due list and prices the Moscow-listed part of it, Binance the
// crypto part. Recording the remainder as misses files a provider's silence
// against assets it was never asked about, and the back-off doubles per miss up
// to a week — so on dev, moex carried 575 miss rows for crypto assets and cbr
// 533, driving assets those sources never cover to the ceiling and freezing the
// queue for the sources that DO cover them.
//
// Providers that do not implement it are asked about everything they are given,
// which is the old behaviour and correct for a source with no such subset.
type SelectiveProvider interface {
	// Asked returns the subset of assets this provider will actually request,
	// in the same order. Only these are recorded as attempts.
	Asked(assets []*entity.Asset) []*entity.Asset
}

// askedOf reports which of the selected assets a provider will actually ask
// about, so only those are credited with an attempt.
func askedOf(p PriceProvider, assets []*entity.Asset) []*entity.Asset {
	sp, ok := p.(SelectiveProvider)
	if !ok {
		return assets
	}
	return sp.Asked(assets)
}

// BudgetExemptProvider is implemented by providers whose request cost does not
// grow with the number of assets in some subset — CoinGecko covers up to 250
// curated coin ids in a single /coins/markets call. Those symbols bypass the
// per-sweep portion: refreshing them costs nothing extra, and they are the
// assets carrying most of the portfolio's value.
type BudgetExemptProvider interface {
	BudgetExemptSymbols() []string
}

// CoinIDExemptProvider is implemented by providers that also price by coin id
// in that same request, so a global crypto row bound to an id in refSource is
// exempt whatever its symbol. perRequest is how many ids the request carries:
// the sweep takes that many exempt rows and the rest wait for the next one rather
// than cost a second request.
type CoinIDExemptProvider interface {
	BudgetExemptCoinIDs() (refSource string, perRequest int)
}

// BudgetedProvider reports how many assets it may be asked for in one sweep,
// derived from what is left of its credential's plan for the period. The
// handler cannot compute this: it knows neither the credential nor how many
// assets fit in one request of this particular API.
//
// ok is false when the plan meters only rate, in which case the sweep is not
// capped by volume at all.
type BudgetedProvider interface {
	AssetBudget(now time.Time, window time.Duration) (n int, ok bool)
}

// ProviderSource resolves the effective price provider registry for a user
// from stored account credentials (see internal/service/credentials).
type ProviderSource interface {
	// PriceProvidersFor returns every key able to serve each provider slug, in
	// the order they are tried: a key whose plan is spent hands the work to the
	// next one rather than ending it.
	PriceProvidersFor(ctx context.Context, userID string) (map[string][]PriceProvider, error)
}

// ContractResolver confirms a token's on-chain identity: given a chain and a
// contract address it reports the coin the provider lists that contract under.
// A provider implements it opportunistically; FindOrCreateAsset uses it to
// decide whether an unknown contract may claim an existing ticker.
type ContractResolver interface {
	// ResolveContract returns the coin the contract belongs to: the provider's
	// coin id and the ticker it is listed under. listed is false when the
	// contract is not in the provider's universe (or the chain is not covered);
	// an error means the provider could not be consulted and must never be read
	// as "not listed".
	//
	// The id travels with the ticker because only the id is an identity: a
	// catalogue holds several coins under one ticker on one chain, and matching
	// on the ticker alone merges them (personal-dvgm). Both are plain strings —
	// this is a provider's answer about a listing, not a property of an asset,
	// and it is read and discarded within one call.
	ResolveContract(ctx context.Context, chain, address string) (coinID, symbol string, listed bool, err error)
}

// HoldingProvenance is the portfolio-side answer to "was this asset ever
// bought", which marketdata cannot read from its own tables.
type HoldingProvenance interface {
	// UnsolicitedAssets maps each held asset to whether all its live positions
	// came from sync and no ledger event outside a sync names it. Unheld
	// assets are omitted.
	UnsolicitedAssets(ctx context.Context, assetIDs []string) (map[string]bool, error)
}

// UnsolicitedAssetsClient is the subset of PortfolioServiceClient that remote
// provenance needs.
type UnsolicitedAssetsClient interface {
	ListUnsolicitedAssets(context.Context, *connect.Request[apiv1.ListUnsolicitedAssetsRequest]) (*connect.Response[apiv1.ListUnsolicitedAssetsResponse], error)
}

// RemoteProvenance reads holding provenance from a portfolio service in
// another process.
type RemoteProvenance struct {
	Client UnsolicitedAssetsClient
}

func (p RemoteProvenance) UnsolicitedAssets(ctx context.Context, assetIDs []string) (map[string]bool, error) {
	resp, err := p.Client.ListUnsolicitedAssets(ctx,
		connect.NewRequest(&apiv1.ListUnsolicitedAssetsRequest{AssetIds: assetIDs}))
	if err != nil {
		return nil, fmt.Errorf("list unsolicited assets: %w", err)
	}
	return resp.Msg.Unsolicited, nil
}

// Handler implements apiv1connect.MarketDataServiceHandler.
type Handler struct {
	apiv1connect.UnimplementedMarketDataServiceHandler
	store          Store
	providers      map[string]PriceProvider // keyed by source name e.g. "coingecko"
	providerSource ProviderSource           // optional; takes precedence over providers
	provenance     HoldingProvenance        // optional; without it the unsolicited signal never fires
	// refreshWindow is how long until the next unattended sweep. Zero disables
	// budgeting, which keeps tests and minimal configs on the old behaviour.
	refreshWindow time.Duration
	macroSource   MacroSource // optional; without it every macro series is unavailable
	// curatedCoinIDs is symbol -> CoinGecko coin id from the curated list, which
	// outranks the market ranking (ADR-014). Empty disables seeding.
	curatedCoinIDs map[string]string
	rankings       RankingSource // optional; without it SyncReferenceCatalogue fails
	reference      referencePrices
	// macro is shared by clones: the cache outlives any one builder step.
	macro  *readCache[entity.MacroObservation]
	yields *yieldService // optional; without it GetYieldRates is unimplemented
	// payouts keeps payout schedules; optional, without it ReadPayouts fails.
	payouts PayoutStore
	log     *slog.Logger
}

func NewHandler(store Store, log *slog.Logger) *Handler {
	return &Handler{store: store, macro: newReadCache[entity.MacroObservation](macroTTL, macroReadTimeout), log: log}
}

func (h *Handler) clone() *Handler {
	copied := *h
	return &copied
}

// WithProvider returns a new Handler with the named price provider added.
func (h *Handler) WithProvider(name string, p PriceProvider) *Handler {
	providers := make(map[string]PriceProvider, len(h.providers)+1)
	maps.Copy(providers, h.providers)
	providers[name] = p
	copied := h.clone()
	copied.providers = providers
	return copied
}

// WithProviderSource returns a new Handler resolving providers from stored
// account credentials; the static registry is the fallback.
func (h *Handler) WithProviderSource(src ProviderSource) *Handler {
	copied := h.clone()
	copied.providerSource = src
	return copied
}

// WithRefreshWindow enables budgeted sweeps: window is the time until the next
// one, which is what a provider divides its remaining plan allowance by. Zero
// (the default) leaves sweeps unbudgeted.
func (h *Handler) WithRefreshWindow(window time.Duration) *Handler {
	copied := h.clone()
	copied.refreshWindow = window
	return copied
}

// WithCuratedCoinIDs gives the catalogue pass the curated symbol -> coin id map
// it seeds onto the global crypto rows (see SeedCuratedCoinIDs). It also names
// the coin of a row nothing is bound to, for a contract that asks to join it
// (rivalCoin).
func (h *Handler) WithCuratedCoinIDs(ids map[string]string) *Handler {
	copied := h.clone()
	copied.curatedCoinIDs = maps.Clone(ids)
	return copied
}

// WithHoldingProvenance lets identity scoring see whether an asset was ever
// bought; without it the unsolicited signal stays unjudged.
func (h *Handler) WithHoldingProvenance(p HoldingProvenance) *Handler {
	copied := h.clone()
	copied.provenance = p
	return copied
}

// CreateAsset creates a new asset. Admin-only, for two reasons: the row is a
// claimant to its ticker in the shared catalogue (see mayCreateAsset), and its
// tags are stored as the caller sent them, while a "contract:" tag decides
// whether CoinGecko prices the asset by contract (coingecko/provider.go).
func (h *Handler) CreateAsset(ctx context.Context, req *connect.Request[apiv1.CreateAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	if _, err := requireAdmin(ctx, "adding an asset to the catalogue"); err != nil {
		return nil, err
	}
	if req.Msg.Asset == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset is required"))
	}

	asset := assetFromProto(req.Msg.Asset)
	created, err := h.store.CreateAsset(ctx, asset)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(assetToProto(created)), nil
}

// GetAsset retrieves an asset by ID.
func (h *Handler) GetAsset(ctx context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset ID is required"))
	}

	// A ticker is accepted here for the same reason GetLatestPrice and
	// ListPriceHistory accept one: a caller that knows a currency by its symbol
	// should not have to learn its UUID first. This is the call a valuation uses
	// to resolve its display currency once, before pricing anything.
	id, err := h.resolveAssetID(ctx, req.Msg.Id)
	if err != nil {
		return nil, toConnectError(err)
	}

	asset, err := h.store.GetAsset(ctx, id)
	if err != nil {
		return nil, toConnectError(err)
	}

	// The single-asset read is where the bindings belong: this is the call
	// behind an asset card, and a card that shows a verdict without showing
	// what the asset was bound through can state a suspicion it cannot explain.
	// Best-effort — a failure to load them must not cost the caller the asset.
	if err := h.attachExternalRefs(ctx, []*entity.Asset{asset}); err != nil && h.log != nil {
		h.log.Warn("load asset external refs failed", "asset_id", asset.ID, "error", err)
	}
	h.attachRiskFlags(ctx, asset)
	h.attachLinkedAssets(ctx, asset)

	return connect.NewResponse(assetToProto(asset)), nil
}

// requireAdmin gates a write to the catalogue. An asset is one row shared by
// every user who holds it, so changing it — or anything bound to it — changes
// it for everyone; that is catalogue maintenance, not a personal preference.
// Admin-only until per-asset RBAC lands (personal-rme). The FE hiding a button
// is presentation; this is the enforcement.
func requireAdmin(ctx context.Context, action string) (*entity.User, error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication required"))
	}
	if !user.IsAdmin() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(action+" is admin-only"))
	}
	return user, nil
}

// mayBindRef decides who may bind a ref, the one place this rule is argued.
//
// A ref is identity the catalogue keeps: the first binding of (source, ref)
// owns it, and lookups resolve by it before the symbol. In a provider's
// namespace (a venue pair, a broker FIGI) PriceBinding.Bound prices by it, so a
// caller naming another instrument's id routes that instrument's price onto
// this asset for every holder. In a chain namespace the resolver only decides
// which market the asset lands on, not whether the ref may be taken, so a
// caller can still squat a real contract before any holder's wallet sync binds
// it. Either way the binding is made for everyone by someone who reported
// nothing (personal-l4tc).
//
// So only the in-process sync, binding what a provider reported for a position
// it holds, and an admin may name a ref; no RPC client has needed to.
//
// A provider coin id is narrower still: it says which coin the asset is, and a
// sync only ever learns which coin a CONTRACT is listed as — for a bridged
// deployment, another coin than the asset's. Only an admin binds one by hand;
// the curated list and the reference job seed the rest (ADR-014).
func mayBindRef(ctx context.Context, refSource string) error {
	if entity.IsCoinIDSource(refSource) {
		_, err := requireAdmin(ctx, "binding a provider coin id")
		return err
	}
	return requireSyncOrAdmin(ctx, "binding an external ref")
}

// mayReportProviderFlags decides who may send provider_spam and
// contract_verified. They score the verdict on a shared catalogue row, and a
// scam verdict takes the asset out of every holder's total. They are what a
// provider said about a balance it reported, so only the in-process sync has
// heard them. An admin judges through SetAssetVerdict, which is terminal,
// rather than through a heuristic fed claims of its own (personal-ztoc).
func mayReportProviderFlags(ctx context.Context, req *apiv1.FindOrCreateAssetRequest) error {
	if req.ProviderSpam == nil && req.ContractVerified == nil &&
		req.VerdictProvider == nil && req.ProviderBlacklisted == nil {
		return nil
	}
	if !middleware.SyncAuthority(ctx) {
		return connect.NewError(connect.CodePermissionDenied,
			errors.New("provider flags are reported by sync only"))
	}
	if req.ProviderBlacklisted != nil && verdictProvider(req) == "" {
		return connect.NewError(connect.CodeInvalidArgument,
			errors.New("provider_blacklisted needs verdict_provider"))
	}
	return nil
}

// verdictProvider is the normalized name of the provider whose explicit scam
// statement the request carries; empty when it carries none.
func verdictProvider(req *apiv1.FindOrCreateAssetRequest) string {
	return strings.ToLower(strings.TrimSpace(req.GetVerdictProvider()))
}

// mayCreateAsset decides who may add a row to the catalogue, the one place
// this rule is argued.
//
// A row is a claimant. Two live rows sharing (symbol, market) outside contract
// markets contest the ticker, and the incumbent is the oldest one ever priced
// (contestedWhere). A ticker nobody has priced yet has no incumbent, so a row
// minted ahead of the real one keeps the real holder's position contested,
// and unpriced, until an admin quarantines it — and the holder cannot do that
// (SetAssetVerdict is admin-only). Refusing only a row that would join an
// existing (symbol, market) is not enough: the squat comes FIRST, so it joins
// nothing, and the real row arrives later through sync.
//
// So only the in-process sync, creating what a provider reported for a
// position it holds or a coin of the reference (SyncReferenceCatalogue), and
// an admin may create a row through this handler (personal-a483). The one other writer is FetchExternalPrices creating a
// price source's own base currency, whose symbol is the adapter's constant
// and never the caller's. A user's manual import still resolves rows that
// exist; a new one is an admin's call.
// The refusal comes before a dry run answers, so the plan says what the
// commit would do.
func mayCreateAsset(ctx context.Context) error {
	return requireSyncOrAdmin(ctx, "adding an asset to the catalogue")
}

// mayFetchPrices decides who may start a price fetch, the one place this rule
// is argued.
//
// A fetch spends a provider plan the whole instance shares: an unnamed request
// sweeps the catalogue, and a named one skips the sweep's portion and the
// provider's own refusal back-off, so a caller naming a thousand ids spends
// what the planner sized for everyone. Which assets get priced, and when, is
// the operator's call (personal-nywa).
//
// So only in-process callers — the price sweep and the pricing that follows a
// sync — and an admin may ask. A user refreshes their own prices by syncing:
// the sync prices exactly what it touched, and nothing they do not hold.
func mayFetchPrices(ctx context.Context) error {
	return requireSyncOrAdmin(ctx, "fetching external prices")
}

// requireSyncOrAdmin passes the sync (middleware.WithSyncAuthority, in-process
// or from a sibling service) and an admin.
func requireSyncOrAdmin(ctx context.Context, action string) error {
	if middleware.SyncAuthority(ctx) {
		return nil
	}
	_, err := requireAdmin(ctx, action)
	return err
}

// UpdateAsset updates an asset. Admin-only: the row is global.
func (h *Handler) UpdateAsset(ctx context.Context, req *connect.Request[apiv1.UpdateAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	if _, err := requireAdmin(ctx, "updating a catalogue asset"); err != nil {
		return nil, err
	}
	if req.Msg.Asset == nil || req.Msg.Asset.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset with ID is required"))
	}

	var fields []string
	if req.Msg.UpdateMask != nil {
		fields = req.Msg.UpdateMask.Paths
	}

	asset := assetFromProto(req.Msg.Asset)
	updated, err := h.store.UpdateAsset(ctx, asset, fields)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(assetToProto(updated)), nil
}

// DeleteAsset deletes an asset by ID. Admin-only: it disappears for everyone.
func (h *Handler) DeleteAsset(ctx context.Context, req *connect.Request[apiv1.DeleteAssetRequest]) (*connect.Response[emptypb.Empty], error) {
	if _, err := requireAdmin(ctx, "deleting a catalogue asset"); err != nil {
		return nil, err
	}
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset ID is required"))
	}

	if err := h.store.DeleteAsset(ctx, req.Msg.Id); err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&emptypb.Empty{}), nil
}

// MergeAssets folds a duplicate catalogue row into the asset it duplicates;
// the contract is on the RPC in marketdata.proto.
func (h *Handler) MergeAssets(ctx context.Context, req *connect.Request[apiv1.MergeAssetsRequest]) (*connect.Response[apiv1.MergeAssetsResponse], error) {
	if _, err := requireAdmin(ctx, "merging catalogue assets"); err != nil {
		return nil, err
	}
	m := req.Msg
	if m.SourceId == "" || m.TargetId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("source_id and target_id are required"))
	}
	if m.ExpectedSourceSymbol == "" || m.ExpectedTargetSymbol == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("expected_source_symbol and expected_target_symbol are required: name the rows you mean to merge"))
	}
	dryRun := m.DryRun == nil || *m.DryRun

	res, err := h.store.MergeAssets(ctx, MergeAssetsOpts{
		SourceID:             m.SourceId,
		TargetID:             m.TargetId,
		ExpectedSourceSymbol: m.ExpectedSourceSymbol,
		ExpectedTargetSymbol: m.ExpectedTargetSymbol,
		RefusedVerdicts:      scamfilter.QuarantineVerdicts(),
		DryRun:               dryRun,
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&apiv1.MergeAssetsResponse{
		DryRun:                   dryRun,
		HoldingsMoved:            res.HoldingsMoved,
		LedgerLegsMoved:          res.LedgerLegsMoved,
		LedgerPayersMoved:        res.LedgerPayersMoved,
		PricesMoved:              res.PricesMoved,
		PricesDropped:            res.PricesDropped,
		ExternalRefsMoved:        res.ExternalRefsMoved,
		RiskFlagsMoved:           res.RiskFlagsMoved,
		RulesRewritten:           res.RulesRewritten,
		MembersRepointed:         res.MembersRepointed,
		LinksDropped:             res.LinksDropped,
		CarriedUnderlyingAssetId: res.CarriedUnderlyingID,
	}), nil
}

// LinkAsset points a row at its canonical asset; the contract is on the RPC
// in marketdata.proto.
func (h *Handler) LinkAsset(ctx context.Context, req *connect.Request[apiv1.LinkAssetRequest]) (*connect.Response[apiv1.LinkAssetResponse], error) {
	if _, err := requireAdmin(ctx, "linking catalogue assets"); err != nil {
		return nil, err
	}
	m := req.Msg
	if m.AssetId == "" || m.UnderlyingAssetId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset_id and underlying_asset_id are required"))
	}
	dryRun := m.DryRun == nil || *m.DryRun
	res, err := h.store.LinkAsset(ctx, LinkAssetOpts{
		AssetID:         m.AssetId,
		UnderlyingID:    m.UnderlyingAssetId,
		RefusedVerdicts: scamfilter.QuarantineVerdicts(),
		DryRun:          dryRun,
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&apiv1.LinkAssetResponse{
		DryRun:     dryRun,
		Changed:    res.Changed,
		Asset:      linkedAssetToProto(res.Asset),
		Underlying: linkedAssetToProto(res.Underlying),
	}), nil
}

// UnlinkAsset removes a row's link to its canonical asset; the contract is on
// the RPC in marketdata.proto.
func (h *Handler) UnlinkAsset(ctx context.Context, req *connect.Request[apiv1.UnlinkAssetRequest]) (*connect.Response[apiv1.UnlinkAssetResponse], error) {
	if _, err := requireAdmin(ctx, "unlinking catalogue assets"); err != nil {
		return nil, err
	}
	if req.Msg.AssetId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset_id is required"))
	}
	dryRun := req.Msg.DryRun == nil || *req.Msg.DryRun
	res, err := h.store.LinkAsset(ctx, LinkAssetOpts{AssetID: req.Msg.AssetId, DryRun: dryRun})
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&apiv1.UnlinkAssetResponse{
		DryRun:                    dryRun,
		Changed:                   res.Changed,
		PreviousUnderlyingAssetId: optionalString(res.PreviousUnderlying),
	}), nil
}

// ListAssetCandidates proposes pairs of same-symbol rows a human may want to
// merge or link; the contract is on the RPC in marketdata.proto.
func (h *Handler) ListAssetCandidates(ctx context.Context, req *connect.Request[apiv1.ListAssetCandidatesRequest]) (*connect.Response[apiv1.ListAssetCandidatesResponse], error) {
	if _, err := requireAdmin(ctx, "listing asset candidates"); err != nil {
		return nil, err
	}
	opts := ListAssetCandidatesOpts{RefusedVerdicts: scamfilter.QuarantineVerdicts()}
	if req.Msg.PageSize != nil {
		opts.PageSize = int(*req.Msg.PageSize)
	}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}

	pairs, nextPageToken, err := h.store.ListAssetCandidates(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}

	protoPairs := make([]*apiv1.AssetCandidatePair, 0, len(pairs))
	for _, p := range pairs {
		protoPairs = append(protoPairs, candidatePairToProto(p))
	}
	return connect.NewResponse(&apiv1.ListAssetCandidatesResponse{
		Pairs:         protoPairs,
		NextPageToken: nextPageToken,
	}), nil
}

func candidatePairToProto(p *AssetCandidatePair) *apiv1.AssetCandidatePair {
	if p == nil {
		return nil
	}
	return &apiv1.AssetCandidatePair{
		A:               candidateToProto(p.A),
		B:               candidateToProto(p.B),
		HoldingsOverlap: p.HoldingsOverlap,
	}
}

func candidateToProto(c *AssetCandidate) *apiv1.AssetCandidate {
	if c == nil || c.Asset == nil {
		return nil
	}
	a := c.Asset
	return &apiv1.AssetCandidate{
		Id:          a.ID,
		Symbol:      a.Symbol,
		Name:        a.Name,
		Type:        apiv1.AssetType(a.Type),
		Market:      a.Market,
		CoingeckoId: optionalString(c.CoinGeckoID),
	}
}

// ListAssets lists assets with pagination and optional tag filtering.
// Bounds on a ListAssets request: an id list is a page of holdings, not the
// catalogue, and a query is something a person typed.
const (
	maxListAssetIDs  = 1000
	maxAssetQueryLen = 200
)

func (h *Handler) ListAssets(ctx context.Context, req *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	opts := ListAssetsOpts{
		Tags: req.Msg.Tags,
	}
	if req.Msg.PageSize != nil {
		opts.PageSize = int(*req.Msg.PageSize)
	}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}
	if req.Msg.IdentityVerdict != nil {
		opts.IdentityVerdict = *req.Msg.IdentityVerdict
	}
	if len(req.Msg.Ids) > maxListAssetIDs {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("at most %d ids per request", maxListAssetIDs))
	}
	for _, id := range req.Msg.Ids {
		if _, err := uuid.Parse(id); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("id %q is not a UUID", id))
		}
	}
	opts.IDs = req.Msg.Ids
	if req.Msg.Query != nil {
		// Trimmed here, before the bound is checked, so the handler and the
		// store agree on what was asked. A query that trims to nothing is no
		// query: the request is an unfiltered list, as the field documents.
		q := strings.TrimSpace(*req.Msg.Query)
		if len(q) > maxAssetQueryLen {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("query longer than %d characters", maxAssetQueryLen))
		}
		opts.Query = q
	}
	refSources, err := listRefSources(req.Msg.RefSources)
	if err != nil {
		return nil, err
	}

	assets, nextPageToken, err := h.store.ListAssets(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}
	if err := h.attachListRefs(ctx, assets, refSources); err != nil {
		return nil, err
	}

	protoAssets := make([]*apiv1.Asset, 0, len(assets))
	for _, a := range assets {
		protoAssets = append(protoAssets, assetToProto(a))
	}

	return connect.NewResponse(&apiv1.ListAssetsResponse{
		Assets:        protoAssets,
		NextPageToken: nextPageToken,
	}), nil
}

// CreatePrice creates a new price record. Admin-only, like every price write:
// a price row is global — it values every holder of the asset — and its
// existence also decides which claimant of a contested ticker is the incumbent
// (Store.ContestedAssets).
func (h *Handler) CreatePrice(ctx context.Context, req *connect.Request[apiv1.CreatePriceRequest]) (*connect.Response[apiv1.Price], error) {
	if _, err := requireAdmin(ctx, "writing a price"); err != nil {
		return nil, err
	}
	if req.Msg.Price == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("price is required"))
	}

	price, err := priceFromProto(req.Msg.Price)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	created, err := h.store.CreatePrice(ctx, price)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(priceToProto(created)), nil
}

// CreatePrices creates multiple price records in bulk. Admin-only (see CreatePrice).
func (h *Handler) CreatePrices(ctx context.Context, req *connect.Request[apiv1.CreatePricesRequest]) (*connect.Response[apiv1.CreatePricesResponse], error) {
	if _, err := requireAdmin(ctx, "writing prices"); err != nil {
		return nil, err
	}
	prices := make([]*entity.StoredPrice, 0, len(req.Msg.Prices))
	for _, p := range req.Msg.Prices {
		price, err := priceFromProto(p)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		prices = append(prices, price)
	}

	inserted, _, err := h.store.CreatePrices(ctx, prices)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&apiv1.CreatePricesResponse{
		CreatedCount: int32(inserted), // #nosec G115 -- count of rows created, bounded by request size
	}), nil
}

// GetLatestPrice returns the most recent price for an asset. When base_asset_id is
// provided it returns the price in that specific pair; when omitted it returns the
// latest price in whatever base the asset actually trades against (the response's
// base_asset_id tells the caller which). This lets callers value an asset without
// knowing its quote currency in advance.
func (h *Handler) GetLatestPrice(ctx context.Context, req *connect.Request[apiv1.GetLatestPriceRequest]) (*connect.Response[apiv1.Price], error) {
	if req.Msg.AssetId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset_id is required"))
	}

	assetID, err := h.resolveAssetID(ctx, req.Msg.AssetId)
	if err != nil {
		return nil, toConnectError(err)
	}

	var sourceID string
	if req.Msg.SourceId != nil {
		sourceID = *req.Msg.SourceId
	}

	// base_asset_id is optional: empty means "any base", letting the store return the
	// asset's latest price in whatever pair it trades against.
	var baseAssetID string
	if req.Msg.BaseAssetId != "" {
		baseAssetID, err = h.resolveAssetID(ctx, req.Msg.BaseAssetId)
		if err != nil {
			return nil, toConnectError(err)
		}
	}

	price, err := h.store.GetLatestPrice(ctx, assetID, baseAssetID, sourceID)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(priceToProto(price)), nil
}

// resolveAssetID returns id unchanged if it is a valid UUID, otherwise treats it
// as a symbol and looks up the asset by symbol. This allows callers to pass either
// a UUID or a well-known ticker (e.g. "USD", "usd") interchangeably.
func (h *Handler) resolveAssetID(ctx context.Context, id string) (string, error) {
	if _, err := uuid.Parse(id); err == nil {
		return id, nil
	}
	if strings.EqualFold(id, pricefresh.DefaultDisplayCurrency) {
		return h.displayCurrency(ctx)
	}
	asset, err := h.store.GetAssetBySymbol(ctx, id) // store normalizes symbol case
	if err != nil {
		return "", fmt.Errorf("resolve asset %q: %w", id, err)
	}
	return asset.ID, nil
}

// displayCurrency resolves the default display currency by its full identity,
// forex USD, the row the price sweep creates as a provider's base. Two reasons
// it does not take the symbol-only lookup every other ticker takes:
//   - that lookup returns whatever row holds the symbol, so a crypto or contract
//     token named "USD" — airdrop spam is full of them — could become the
//     currency every total is expressed in;
//   - nothing created USD before a price landed, so a new instance answered not
//     found for its own currency: an empty portfolio could not be valued and
//     the dashboard opened on an error. It is created here on first use.
//
// Only this one symbol is created on a read; any other unknown ticker stays
// not found.
func (h *Handler) displayCurrency(ctx context.Context) (string, error) {
	symbol := pricefresh.DefaultDisplayCurrency
	id, refused, err := h.quoteBase(ctx, symbol, entity.AssetTypeForex)
	if refused != nil {
		return "", fmt.Errorf("resolve asset %q: %w", symbol, refused)
	}
	if err != nil {
		return "", fmt.Errorf("resolve asset %q: %w", symbol, err)
	}
	return id, nil
}

// ListPriceHistory returns price history for an asset pair.
func (h *Handler) ListPriceHistory(ctx context.Context, req *connect.Request[apiv1.ListPriceHistoryRequest]) (*connect.Response[apiv1.ListPriceHistoryResponse], error) {
	if req.Msg.AssetId == "" || req.Msg.BaseAssetId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset_id and base_asset_id are required"))
	}

	baseAssetID, err := h.resolveAssetID(ctx, req.Msg.BaseAssetId)
	if err != nil {
		return nil, toConnectError(err)
	}

	opts := ListPriceHistoryOpts{
		AssetID:     req.Msg.AssetId,
		BaseAssetID: baseAssetID,
	}
	if req.Msg.SourceId != nil {
		opts.SourceID = *req.Msg.SourceId
	}
	if req.Msg.From != nil {
		t := req.Msg.From.AsTime()
		opts.From = &t
	}
	if req.Msg.To != nil {
		t := req.Msg.To.AsTime()
		opts.To = &t
	}
	if req.Msg.PageSize != nil {
		opts.PageSize = int(*req.Msg.PageSize)
	}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}

	prices, nextPageToken, err := h.store.ListPriceHistory(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}

	protoPrices := make([]*apiv1.Price, 0, len(prices))
	for _, p := range prices {
		protoPrices = append(protoPrices, priceToProto(p))
	}

	return connect.NewResponse(&apiv1.ListPriceHistoryResponse{
		Prices:        protoPrices,
		NextPageToken: nextPageToken,
	}), nil
}

// ListPricesByInterval aggregates prices by interval (stub for MVP).
func (h *Handler) ListPricesByInterval(ctx context.Context, req *connect.Request[apiv1.ListPricesByIntervalRequest]) (*connect.Response[apiv1.ListPriceHistoryResponse], error) {
	// MVP: fallback to ListPriceHistory
	return h.ListPriceHistory(ctx, connect.NewRequest(&apiv1.ListPriceHistoryRequest{
		AssetId:     req.Msg.AssetId,
		BaseAssetId: req.Msg.BaseAssetId,
		From:        req.Msg.From,
		To:          req.Msg.To,
		SourceId:    req.Msg.SourceId,
		PageSize:    req.Msg.PageSize,
		PageToken:   req.Msg.PageToken,
	}))
}

// DeletePrice deletes a price record by ID. Admin-only (see CreatePrice).
func (h *Handler) DeletePrice(ctx context.Context, req *connect.Request[apiv1.DeletePriceRequest]) (*connect.Response[emptypb.Empty], error) {
	if _, err := requireAdmin(ctx, "deleting a price"); err != nil {
		return nil, err
	}
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("price ID is required"))
	}

	if err := h.store.DeletePrice(ctx, req.Msg.Id); err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&emptypb.Empty{}), nil
}

// DeletePrices deletes price records by criteria. Admin-only (see CreatePrice).
func (h *Handler) DeletePrices(ctx context.Context, req *connect.Request[apiv1.DeletePricesRequest]) (*connect.Response[emptypb.Empty], error) {
	if _, err := requireAdmin(ctx, "deleting prices"); err != nil {
		return nil, err
	}
	opts := DeletePricesOpts{}
	if req.Msg.AssetId != nil {
		opts.AssetID = *req.Msg.AssetId
	}
	if req.Msg.BaseAssetId != nil {
		opts.BaseAssetID = *req.Msg.BaseAssetId
	}
	if req.Msg.SourceId != nil {
		opts.SourceID = *req.Msg.SourceId
	}
	if req.Msg.From != nil {
		t := req.Msg.From.AsTime()
		opts.From = &t
	}
	if req.Msg.To != nil {
		t := req.Msg.To.AsTime()
		opts.To = &t
	}

	if err := h.store.DeletePrices(ctx, opts); err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&emptypb.Empty{}), nil
}

// EnrichAssetData enriches asset with external data (stub).
func (h *Handler) EnrichAssetData(ctx context.Context, req *connect.Request[apiv1.EnrichAssetDataRequest]) (*connect.Response[apiv1.Asset], error) {
	// TODO: Implement with external data sources
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("EnrichAssetData not implemented"))
}

// FindSimilarAssets finds similar assets (stub).
func (h *Handler) FindSimilarAssets(ctx context.Context, req *connect.Request[apiv1.FindSimilarAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	// TODO: Implement similarity search
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("FindSimilarAssets not implemented"))
}

// FindOrCreateAsset resolves an asset by its composite identity (symbol,
// market, type), creating it only when nothing matches and dry_run is false.
// Find-first keeps batch imports from polluting the catalog with duplicates.
//
// Resolution and writing are two steps: planAsset only reads, and every write
// lives in applyAssetPlan. A dry run stops at the plan, so it cannot reach a
// write on any branch rather than relying on each write to check the flag.
func (h *Handler) FindOrCreateAsset(ctx context.Context, req *connect.Request[apiv1.FindOrCreateAssetRequest]) (*connect.Response[apiv1.FindOrCreateAssetResponse], error) {
	plan, err := h.planAsset(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	if req.Msg.DryRun {
		if plan.asset == nil {
			// Would create: report the plan without an asset payload.
			return connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Created: true}), nil
		}
		// The verdict that stands; re-scoring would persist it.
		return connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: assetToProto(plan.asset)}), nil
	}
	return h.applyAssetPlan(ctx, plan, req.Msg)
}

// assetPlan is what FindOrCreateAsset resolved before writing anything.
type assetPlan struct {
	// asset is the row the request resolves to; nil means one must be created.
	asset *entity.Asset
	// bindRef is set when asset was found by identity rather than by the ref,
	// so the ref is not bound to it yet.
	bindRef bool
	// byRef is set when asset was found by the request's own external ref:
	// the provider that issued the ref is the one describing the row.
	byRef bool

	symbol    string
	market    string
	typ       entity.AssetType
	refSource string // empty when the request carries no external ref
	ref       string
}

// planAsset resolves a FindOrCreateAsset request without writing.
func (h *Handler) planAsset(ctx context.Context, msg *apiv1.FindOrCreateAssetRequest) (assetPlan, error) {
	symbol := entity.NormalizeSymbol(msg.Symbol)

	typ := entity.AssetType(msg.Type)
	if typ == entity.AssetTypeUnspecified {
		typ = entity.AssetTypeCryptocurrency
	}

	market := ""
	if msg.Market != nil {
		market = entity.NormalizeMarket(*msg.Market)
	}
	if market == "" {
		market = entity.DefaultMarket(typ)
	}
	if market == "" {
		return assetPlan{}, connect.NewError(connect.CodeInvalidArgument, errors.New("market is required for this asset type"))
	}

	if err := mayReportProviderFlags(ctx, msg); err != nil {
		return assetPlan{}, err
	}

	refSource := strings.TrimSpace(msg.GetExternalRefSource())
	ref := strings.TrimSpace(msg.GetExternalRef())
	hasRef := refSource != "" && ref != ""
	if hasRef {
		// One spelling per coin-id namespace too: "CoinGecko" would otherwise be
		// a namespace of its own, invisible to the seed and to the one-id index.
		if entity.IsCoinIDSource(refSource) {
			refSource = strings.ToLower(refSource)
		}
		if err := mayBindRef(ctx, refSource); err != nil {
			return assetPlan{}, err
		}
		// One spelling per chain, set here because every ref read and write
		// below uses it and the store matches the column by exact prefix.
		if chain, ok := entity.ChainFromOnchainSource(refSource); ok {
			refSource = entity.OnchainSource(chain)
		} else if entity.InOnchainNamespace(refSource) {
			return assetPlan{}, connect.NewError(connect.CodeInvalidArgument,
				errors.New("external_ref_source "+entity.OnchainPrefix+" needs a chain"))
		}
	} else {
		refSource, ref = "", ""
	}

	// Resolve by external ref first: a token's contract is its identity, so a
	// bound contract wins over symbol matching and a scam clone of a real ticker
	// stays its own asset instead of resolving to the real one.
	if hasRef {
		if assetID, ferr := h.store.FindAssetIDByExternalRef(ctx, refSource, ref); ferr == nil {
			a, gerr := h.store.GetAsset(ctx, assetID)
			if gerr == nil {
				// The ref is identity; a type declared differently is a
				// classification the row keeps (ADR-006), named for the admin.
				if a.Type != typ && h.log != nil {
					h.log.Warn("asset resolved by external ref has another type; the row keeps its own",
						"asset_id", a.ID, "ref_source", refSource, "ref", ref,
						"requested_type", apiv1.AssetType(typ).String(),
						"asset_type", apiv1.AssetType(a.Type).String())
				}
				return assetPlan{asset: a, byRef: true, refSource: refSource, ref: ref}, nil
			}
			// Only a ref whose asset is gone may fall through to the symbol. Any
			// other error says nothing about the bound asset, and resolving by
			// symbol instead would land the position on another row.
			if !errors.Is(gerr, store.ErrNotFound) {
				return assetPlan{}, toConnectError(gerr)
			}
		} else if !errors.Is(ferr, store.ErrNotFound) {
			return assetPlan{}, toConnectError(ferr)
		}
	}

	// Past the ref lookup, identity has nothing left to match on but the symbol.
	// The check sits here rather than at the top because a contract that the
	// catalogue already knows IS an identity: a provider that reports a balance
	// with an empty symbol still names the token by address, and refusing it made
	// the caller lose a position it could resolve. Sync pays for that twice — the
	// balance is dropped AND the account's snapshot counts as incomplete, which
	// keeps it from removing positions that really are gone.
	if symbol == "" {
		return assetPlan{}, connect.NewError(connect.CodeInvalidArgument,
			errors.New("symbol is required unless the external ref resolves a known asset"))
	}

	// An unbound contract may only claim the global market once its identity is
	// confirmed; otherwise it gets a market of its own (see marketForContract).
	if hasRef {
		resolved, merr := h.marketForContract(ctx, market, symbol, typ, refSource, ref)
		if merr != nil {
			return assetPlan{}, connect.NewError(connect.CodeUnavailable, merr)
		}
		market = resolved
	}

	plan := assetPlan{symbol: symbol, market: market, typ: typ, refSource: refSource, ref: ref}
	found, err := h.store.FindAssetByIdentity(ctx, symbol, market, typ)
	if err == nil {
		plan.asset = found
		plan.bindRef = hasRef
		return plan, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return assetPlan{}, toConnectError(err)
	}

	existing, err := h.findUnderAnotherType(ctx, plan, hasRef)
	if err != nil {
		return assetPlan{}, toConnectError(err)
	}
	if existing != nil {
		plan.asset = existing
		plan.bindRef = hasRef
		return plan, nil
	}

	if err := mayCreateAsset(ctx); err != nil {
		return assetPlan{}, err
	}
	return plan, nil
}

// findUnderAnotherType returns the asset that already holds the plan's symbol
// in its namespace under another type, or nil when there is none. Type is a
// classification: a request that declares it differently takes the existing
// row with its own type rather than minting a twin, and correcting the type is
// UpdateAsset (ADR-006). Several candidates resolve to the oldest; a warning
// names them all instead of failing the caller's batch.
//
// A contract never adopts a forex row: binding an address to a fiat currency
// would price the token as that currency.
func (h *Handler) findUnderAnotherType(ctx context.Context, p assetPlan, hasRef bool) (*entity.Asset, error) {
	candidates, err := h.rowsOfAnotherType(ctx, p.symbol, p.market, p.typ, hasRef)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	if h.log != nil {
		ids := make([]string, len(candidates))
		for i, c := range candidates {
			ids[i] = fmt.Sprintf("%s (%s, %s)", c.ID, c.Market, apiv1.AssetType(c.Type))
		}
		h.log.Warn("asset resolved to an existing row of another type or market; the row keeps its own",
			"symbol", p.symbol, "requested_market", p.market, "requested_type", apiv1.AssetType(p.typ).String(),
			"asset_id", candidates[0].ID, "asset_market", candidates[0].Market,
			"asset_type", apiv1.AssetType(candidates[0].Type).String(), "candidates", ids)
	}
	return candidates[0], nil
}

// rowsOfAnotherType lists the rows findUnderAnotherType chooses from, the
// chosen one first.
func (h *Handler) rowsOfAnotherType(ctx context.Context, symbol, market string, typ entity.AssetType, hasRef bool) ([]*entity.Asset, error) {
	rows, err := h.store.FindAssetsInNamespace(ctx, symbol, entity.SymbolNamespace(market, typ))
	if err != nil {
		return nil, err
	}
	if hasRef {
		rows, _ = partition(rows, func(a *entity.Asset) bool { return a.Type != entity.AssetTypeForex })
	}
	return rows, nil
}

// applyAssetPlan performs the writes a plan calls for.
func (h *Handler) applyAssetPlan(ctx context.Context, p assetPlan, req *apiv1.FindOrCreateAssetRequest) (*connect.Response[apiv1.FindOrCreateAssetResponse], error) {
	hasRef := p.refSource != ""
	if p.asset != nil {
		// Bind the contract to the resolved asset so the next sync short-circuits
		// on the ref (and cross-chain contracts of the same symbol collapse onto
		// one asset).
		if p.bindRef {
			if err := h.bindExternalRef(ctx, p.asset.ID, p.refSource, p.ref); err != nil {
				return nil, err
			}
		}
		h.fillPlaceholderName(ctx, p, req)
		return h.respondScored(ctx, p.asset, req, false), nil
	}

	name := p.symbol
	if n := entity.NormalizeName(req.GetName()); n != "" {
		name = n
	}
	// Mirror the contract as a tag on an on-chain create. It is a snapshot of the
	// first binding, never updated when refs are re-bound, so its ADDRESS is not
	// a pricing input: CoinGecko routes by the external ref (personal-qyxn). Its
	// presence still says "created from a contract", which is what admits the
	// asset to the contract price path; clients also show it when no refs load.
	tags := []string{}
	if _, onchain := entity.ChainFromOnchainSource(p.refSource); hasRef && onchain {
		tags = append(tags, "contract:"+p.ref)
	}
	created, err := h.store.CreateAsset(ctx, &entity.Asset{
		Symbol: p.symbol,
		Name:   name,
		Type:   p.typ,
		Market: p.market,
		Tags:   tags,
	})
	if err != nil {
		if errors.Is(err, store.ErrConstraint) {
			// Concurrent insert won the race — read back the existing row.
			if existing, ferr := h.store.FindAssetByIdentity(ctx, p.symbol, p.market, p.typ); ferr == nil {
				if hasRef {
					if err := h.bindExternalRef(ctx, existing.ID, p.refSource, p.ref); err != nil {
						return nil, err
					}
				}
				return h.respondScored(ctx, existing, req, false), nil
			}
		}
		return nil, toConnectError(err)
	}

	if hasRef {
		if err := h.bindExternalRef(ctx, created.ID, p.refSource, p.ref); err != nil {
			return nil, err
		}
	}
	return h.respondScored(ctx, created, req, true), nil
}

// fillPlaceholderName replaces a name that is only the symbol — what creation
// writes when the request carried none — with the name the sync now reports.
//
// Narrow on purpose, because the row is shared by every holder:
//   - only the sync, which heard the name from the provider;
//   - only on a hit by the provider's own ref, so the name describes this row
//     and not a namesake that matched by symbol;
//   - only for a venue's ref, never an on-chain one: a venue curates its
//     instrument names, while a token's name is written by whoever deployed it
//     and is the classic carrier of a phishing link;
//   - only over the placeholder, so a name anyone chose is never overwritten.
//
// A failed write keeps the placeholder and is logged; the next sync retries.
func (h *Handler) fillPlaceholderName(ctx context.Context, p assetPlan, req *apiv1.FindOrCreateAssetRequest) {
	a := p.asset
	if !p.byRef || !middleware.SyncAuthority(ctx) || entity.InOnchainNamespace(p.refSource) {
		return
	}
	name := entity.NormalizeName(req.GetName())
	if name == "" || name == a.Name || a.Name != a.Symbol {
		return
	}
	updated, held, err := h.store.FillPlaceholderAssetName(ctx, a.ID, name)
	if err != nil {
		if h.log != nil {
			h.log.Warn("fill placeholder asset name failed", "asset_id", a.ID, "error", err)
		}
		return
	}
	if held {
		// Named by someone between the read and this write; theirs stands.
		return
	}
	a.Name = updated.Name
}

// respondScored returns the response with the effective verdict stamped on the
// asset so the sync path can derive holdings.excluded from it.
//
// Only the sync, or the call that just created the row, re-scores and persists
// the verdict (never over a user verdict); a dry run never gets here (see
// FindOrCreateAsset). Anyone
// else gets the verdict that stands: they reported no provider flags, so their
// score would overwrite the sync's judgement drawn from the provider's flags
// (personal-ztoc).
func (h *Handler) respondScored(ctx context.Context, a *entity.Asset, req *apiv1.FindOrCreateAssetRequest, created bool) *connect.Response[apiv1.FindOrCreateAssetResponse] {
	verdict := a.IdentityVerdict
	if created || middleware.SyncAuthority(ctx) {
		verdict = h.scoreAndPersistVerdict(ctx, a, req, created)
	}
	p := assetToProto(a)
	if verdict != "" {
		p.IdentityVerdict = &verdict
	}
	return connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: p, Created: created})
}

// scoreAndPersistVerdict scores an asset with scamfilter and stores the verdict
// under the "heuristic" source, which the store guards against overwriting a
// user or provider verdict. It returns the effective verdict: the freshly
// written one, or the asset's existing (possibly user) verdict when the write
// was skipped or failed — so the caller never acts on a verdict the store
// rejected.
//
// A provider's explicit blacklist (verdict_provider + provider_blacklisted) is
// written as the verdict itself, provenanced "provider:<name>": the provider's
// word is distinguishable from a guess and outranks it. It is trusted only for
// an asset that is that one contract (providerMayJudge); anywhere else it is a
// weighted signal. The same provider reporting the asset unflagged retracts its
// verdict back to the scorer's.
//
// A known asset gets the same stored-state signals as the nightly rescore, so
// the hourly sync does not undo it. A new one has none to read yet.
func (h *Handler) scoreAndPersistVerdict(ctx context.Context, a *entity.Asset, req *apiv1.FindOrCreateAssetRequest, created bool) string {
	provider := verdictProvider(req)
	providerSource := ""
	if provider != "" {
		providerSource = providerVerdictPrefix + provider
	}

	blacklisted := provider != "" && req.GetProviderBlacklisted()
	if blacklisted {
		mayJudge, err := h.providerMayJudge(ctx, a.ID)
		if err != nil {
			if h.log != nil {
				h.log.Warn("external ref lookup failed; provider flag not taken as a verdict",
					"asset_id", a.ID, "symbol", a.Symbol, "provider", provider, "error", err)
			}
			// The provider still flags the asset, and nothing read says its
			// word stopped counting: its standing verdict is not retracted.
			if a.VerdictSource == providerSource {
				return a.IdentityVerdict
			}
		}
		if mayJudge {
			if verdict, done := h.persistProviderVerdict(ctx, a, providerSource); done {
				return verdict
			}
			// Refused: a user verdict stands, or another contract was bound
			// since the check (the store re-checks in the write).
			if isUserVerdict(a.VerdictSource) {
				return a.IdentityVerdict
			}
		}
		if err == nil && h.log != nil {
			h.log.Warn("provider flag downgraded",
				"asset_id", a.ID, "symbol", a.Symbol, "provider", provider,
				"reason", "asset is more than one contract or carries a coin id")
		}
	}

	in := scamfilter.Input{
		Symbol:           a.Symbol,
		Name:             a.Name,
		ProviderSpam:     req.ProviderSpam,
		ContractVerified: req.ContractVerified,
		ClaimsHeldTicker: h.claimsHeldTicker(ctx, a.ID),
		VenueListed:      entity.IsListedVenue(a.Market),
	}
	if blacklisted {
		// Downgraded: the blacklist weighs as a provider's spam flag.
		spam := true
		in.ProviderSpam = &spam
	}
	if !created {
		in.HasPriceListing = h.hasPriceListing(ctx, a.ID)
		in.Unsolicited = unsolicitedOf(h.unsolicitedAssets(ctx, []string{a.ID}), a.ID)
	}
	res := scamfilter.Score(in, scamfilter.DefaultWeights())
	score := res.Score

	var (
		written bool
		err     error
	)
	// This provider's verdict stands until this provider stops flagging the
	// asset (or it stops being the one contract); its silence is the only
	// thing that may bring it down to the heuristic.
	if providerSource != "" && a.VerdictSource == providerSource {
		written, err = h.store.RetractAssetVerdict(ctx, a.ID, providerSource,
			string(res.Verdict), &score, res.Signals, rescoreVerdictSource)
	}
	if err == nil && !written {
		written, err = h.store.SetAssetVerdict(ctx, a.ID, string(res.Verdict), &score, res.Signals, rescoreVerdictSource)
	}
	if err != nil {
		if h.log != nil {
			h.log.Warn("persist identity verdict failed", "asset_id", a.ID, "error", err)
		}
		return a.IdentityVerdict
	}
	if !written {
		// A user or provider verdict outranks the heuristic; report what stands.
		return a.IdentityVerdict
	}
	return string(res.Verdict)
}

// providerVerdictPrefix provenances a verdict a provider stated explicitly.
const providerVerdictPrefix = "provider:"

// signalProviderBlacklist names, in identity_signals, the provider's explicit
// statement behind a provider verdict. It is not a scorer weight.
const signalProviderBlacklist = "provider_blacklist"

// persistProviderVerdict writes a provider's blacklist as a scam verdict. done
// is false when the store refused the write, and then verdict is empty.
func (h *Handler) persistProviderVerdict(ctx context.Context, a *entity.Asset, source string) (verdict string, done bool) {
	scam := string(scamfilter.VerdictScam)
	written, err := h.store.SetAssetVerdict(ctx, a.ID, scam, nil,
		map[string]float64{signalProviderBlacklist: 1}, source)
	if err != nil {
		if h.log != nil {
			h.log.Warn("persist provider verdict failed", "asset_id", a.ID, "error", err)
		}
		return a.IdentityVerdict, true
	}
	if !written {
		return "", false
	}
	return scam, true
}

// providerMayJudge reports whether a provider's verdict on one contract may
// stand as the verdict of the whole asset: only when the asset is that one
// contract. An asset bound to more than one on-chain ref, or carrying a coin
// id, is a coin seen through several contracts, and one provider's word about
// one of them would condemn the rest in every holder's total. Released refs do
// not count. A failed read is an error and not a no: it may neither condemn an
// asset nor clear one.
func (h *Handler) providerMayJudge(ctx context.Context, assetID string) (bool, error) {
	refs, err := h.store.ListAssetExternalRefs(ctx, []string{assetID})
	if err != nil {
		return false, err
	}
	return isOneContract(refs), nil
}

// isOneContract is the rule behind providerMayJudge, over one asset's live
// refs. SetAssetVerdict in the store repeats it in the write.
func isOneContract(refs []*entity.AssetExternalRef) bool {
	onchain := 0
	for _, r := range refs {
		if entity.IsCoinIDSource(r.Source) {
			return false
		}
		if entity.InOnchainNamespace(r.Source) {
			onchain++
		}
	}
	return onchain <= 1
}

// claimsHeldTicker asks the catalogue whether this asset's ticker is already
// held on one of its own chains by an older listed asset with a different
// contract. A lookup error answers false and logs: the signal is terminal, and
// condemning an asset because a query failed would be a worse failure than
// missing one impostor until the next rescore.
func (h *Handler) claimsHeldTicker(ctx context.Context, assetID string) bool {
	if assetID == "" {
		return false
	}
	incumbent, err := h.store.FindTickerIncumbent(ctx, assetID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && h.log != nil {
			h.log.Warn("ticker incumbent lookup failed", "asset_id", assetID, "error", err)
		}
		return false
	}
	if h.log != nil {
		h.log.Warn("ticker already held on this chain by another contract",
			"asset_id", assetID, "incumbent_asset_id", incumbent)
	}
	return true
}

// settableVerdicts are the identity verdicts a human may assign. "unknown" is
// the never-scored default and is not a judgement, so it cannot be set.
var settableVerdicts = map[string]bool{
	string(scamfilter.VerdictLegit):         true,
	string(scamfilter.VerdictSuspect):       true,
	string(scamfilter.VerdictScam):          true,
	string(scamfilter.VerdictImpersonation): true,
}

// SetAssetVerdict records a human identity verdict, provenanced to the user so
// the automated scorer never overwrites it. Admin-only until per-asset RBAC
// lands (personal-rme).
func (h *Handler) SetAssetVerdict(ctx context.Context, req *connect.Request[apiv1.SetAssetVerdictRequest]) (*connect.Response[apiv1.Asset], error) {
	user, err := requireAdmin(ctx, "setting an asset verdict")
	if err != nil {
		return nil, err
	}
	if req.Msg.AssetId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset_id is required"))
	}
	verdict := req.Msg.Verdict
	if !settableVerdicts[verdict] {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("verdict must be one of legit, suspect, scam, impersonation; got %q", verdict))
	}

	// A user verdict carries no automated score/signals and is terminal.
	if _, err := h.store.SetAssetVerdict(ctx, req.Msg.AssetId, verdict, nil, nil, "user:"+user.ID); err != nil {
		return nil, toConnectError(err)
	}
	updated, err := h.store.GetAsset(ctx, req.Msg.AssetId)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(assetToProto(updated)), nil
}

// riskFlagKinds are the situational risks that can be recorded on axis 2. The
// list is closed on purpose: a free-text kind cannot be filtered, counted or
// acted on, and the axis is only worth having if the flags are comparable.
var riskFlagKinds = map[string]bool{
	"exploit":          true,
	"depeg":            true,
	"frozen_transfers": true,
	"deprecation":      true,
	"delisting":        true,
	"sanctions_freeze": true,
}

// riskActionHints are the action directions a flag may carry (axis 3).
var riskActionHints = map[string]bool{
	"none":      true,
	"hold":      true,
	"exit_soon": true,
}

// AddAssetRiskFlag records a situational risk on an asset: an exploit, a depeg,
// frozen transfers, a deprecation, a delisting, a sanctions freeze.
//
// The flag does NOT touch the sum. It does not derive holdings.excluded and it
// does not enter ValuationCoverage: the asset is real and so is its value, and
// the only thing in question is what happens to it next. An identity verdict
// makes the opposite claim — that the asset is not what it says — which is why
// that one removes money from the total and this one must never do so.
//
// Admin-only, like a verdict: a flag is catalogue-wide and every user sees it.
func (h *Handler) AddAssetRiskFlag(ctx context.Context, req *connect.Request[apiv1.AddAssetRiskFlagRequest]) (*connect.Response[apiv1.AssetRiskFlag], error) {
	user, err := requireAdmin(ctx, "adding an asset risk flag")
	if err != nil {
		return nil, err
	}
	if req.Msg.AssetId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset_id is required"))
	}
	if !riskFlagKinds[req.Msg.Kind] {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("kind must be one of exploit, depeg, frozen_transfers, deprecation, delisting, sanctions_freeze; got %q", req.Msg.Kind))
	}
	hint := req.Msg.GetActionHint()
	if hint == "" {
		hint = "none"
	}
	if !riskActionHints[hint] {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("action_hint must be one of none, hold, exit_soon; got %q", hint))
	}
	// A flag with no review date outlives the situation it describes and turns
	// the axis into background noise, so there is no way to write one.
	if req.Msg.ReviewAt == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("review_at is required: a flag with no review date never expires"))
	}
	reviewAt := req.Msg.ReviewAt.AsTime()

	flag, err := h.store.CreateAssetRiskFlag(ctx, &entity.AssetRiskFlag{
		AssetID:    req.Msg.AssetId,
		Kind:       req.Msg.Kind,
		Note:       req.Msg.GetNote(),
		ActionHint: hint,
		ReviewAt:   &reviewAt,
		SetBy:      "user:" + user.ID,
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(riskFlagToProto(flag)), nil
}

// DeleteAssetRiskFlag removes one flag. Admin-only, and naming the asset as
// well as the flag so a mistyped id cannot reach an unrelated asset's row.
//
// Removal is ordinary here, unlike removing an external ref: review_at exists
// precisely so flags are revisited and retired.
func (h *Handler) DeleteAssetRiskFlag(ctx context.Context, req *connect.Request[apiv1.DeleteAssetRiskFlagRequest]) (*connect.Response[emptypb.Empty], error) {
	if _, err := requireAdmin(ctx, "removing an asset risk flag"); err != nil {
		return nil, err
	}
	if req.Msg.AssetId == "" || req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("asset_id and id are required"))
	}
	if err := h.store.DeleteAssetRiskFlag(ctx, req.Msg.AssetId, req.Msg.Id); err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&emptypb.Empty{}), nil
}

// discoverRefs lets a provider bind assets to identifiers in its own namespace
// and persists what it finds, so the binding outlives the sweep.
//
// Best-effort, and deliberately so: a binding that cannot be written costs this
// sweep a price, not the whole fetch. The refs are also attached in memory,
// because the provider is about to be asked for prices and re-reading them from
// the store would be a round trip to learn what we just wrote.
//
// A duplicate is not an error. CreateAssetExternalRef refuses to overwrite an
// existing (source, ref) — identity is stable once bound — so re-discovering
// the same instrument every sweep is the expected steady state.
//
// p is the caller's key and only says that the source has a namespace. The row is
// everybody's and the binding is for good, so instance, the keys of unattended
// work, finds it: by the caller's, what a row is bound to would depend on whose
// keys exist (see contractResolver). A refused key hands over to the next.
//
// noKey says why no key could look, for the response. It is empty when one did, and
// on an outage, which is logged only.
func (h *Handler) discoverRefs(
	ctx context.Context, name string, p PriceProvider, assets []*entity.Asset,
	instance func() (map[string][]PriceProvider, error),
) (noKey string) {
	if _, ok := p.(RefDiscoverer); !ok {
		return ""
	}
	if _, unbound := partition(assets, p.Binding().Bound); len(unbound) == 0 {
		return ""
	}
	providers, err := instance()
	if err != nil {
		if h.log != nil {
			h.log.Warn("provider ref discovery failed", "source", name, "error", fmt.Errorf("resolve instance keys: %w", err))
		}
		return ""
	}
	noKey = "the instance has no key of this source"
	var refs []entity.AssetExternalRef
	for _, key := range providers[name] {
		d, ok := key.(RefDiscoverer)
		if !ok {
			continue
		}
		found, err := d.DiscoverRefs(ctx, assets)
		refs = append(refs, found...)
		if err != nil && h.log != nil {
			// Partial results still travel: the error names one asset's lookup, not
			// the whole batch.
			h.log.Warn("provider ref discovery failed", "source", name, "error", err)
		}
		if !spend.KeyRefused(err) {
			noKey = ""
			break
		}
		noKey = "the instance's keys of this source are refused or their plan is spent"
	}
	if len(refs) == 0 {
		return noKey
	}

	byID := make(map[string]*entity.Asset, len(assets))
	for _, a := range assets {
		byID[a.ID] = a
	}
	for i := range refs {
		created, err := h.store.CreateAssetExternalRef(ctx, &refs[i])
		if err != nil {
			// Only a unique refusal is the ref already bound; a foreign-key
			// one is the asset deleted under the sweep, which bound nothing.
			if !isUniqueRefusal(err) && h.log != nil {
				h.log.Warn("persist discovered ref failed", "source", name,
					"asset_id", refs[i].AssetID, "asset_gone", isForeignKeyRefusal(err), "error", err)
			}
			continue
		}
		if a, ok := byID[created.AssetID]; ok {
			a.ExternalRefs = append(a.ExternalRefs, *created)
		}
	}
	return noKey
}

// attachRiskFlags loads an asset's axis-2 flags for the single-asset read.
//
// Best-effort, like the bindings next to it: a card that cannot list flags is
// worse without the asset than with an incomplete card. The cost of the
// omission is bounded because the flag never enters a number — nothing is
// miscounted when this fails, only unsaid.
func (h *Handler) attachRiskFlags(ctx context.Context, asset *entity.Asset) {
	flags, err := h.store.ListAssetRiskFlags(ctx, asset.ID)
	if err != nil {
		if h.log != nil {
			h.log.Warn("load asset risk flags failed", "asset_id", asset.ID, "error", err)
		}
		return
	}
	for _, f := range flags {
		asset.RiskFlags = append(asset.RiskFlags, *f)
	}
}

// attachLinkedAssets loads both sides of the asset's link for the single-asset
// read: its canonical asset on a member, its members on a canonical asset.
// Best-effort, like the flags above: the link never enters a number.
func (h *Handler) attachLinkedAssets(ctx context.Context, asset *entity.Asset) {
	linked, err := h.store.ListLinkedAssets(ctx, asset.ID)
	if err != nil {
		if h.log != nil {
			h.log.Warn("load linked assets failed", "asset_id", asset.ID, "error", err)
		}
		return
	}
	for _, a := range linked {
		// Classify by the row's own link, not by the asset read earlier: this
		// list is a later snapshot, and a link written between the two reads
		// would otherwise put the canonical asset in Members (or the reverse).
		// A member points at this asset; the canonical asset points at nothing.
		if a.UnderlyingAssetID == asset.ID {
			asset.Members = append(asset.Members, a)
		} else {
			asset.Underlying = a
		}
	}
}

// DeleteAssetExternalRef removes one binding between an asset and an external
// identifier.
//
// Admin-only, like setting a verdict: a binding is catalogue identity and is
// shared by every user, so undoing one is not a personal preference.
//
// What happens next is deliberately left to the sync rather than done here. Once
// the ref is gone, FindOrCreateAsset stops short-circuiting on it, marketForContract
// judges the contract on its own merits, and a contract that cannot confirm the
// ticker it claims gets a market of its own. The old holding then falls out of the
// account snapshot and is zeroed by the ordinary path. Reassigning holdings from
// here would mean this RPC deciding what the balance IS, which is exactly the
// judgement that produced the wrong binding in the first place.
//
// A coin id is released rather than deleted, so the curated seed does not
// write it back (rationale at the store's DeleteAssetExternalRef).
func (h *Handler) DeleteAssetExternalRef(ctx context.Context, req *connect.Request[apiv1.DeleteAssetExternalRefRequest]) (*connect.Response[emptypb.Empty], error) {
	user, err := requireAdmin(ctx, "removing an asset external ref")
	if err != nil {
		return nil, err
	}
	if req.Msg.AssetId == "" || req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("asset_id and id are both required"))
	}

	if err := h.store.DeleteAssetExternalRef(ctx, req.Msg.AssetId, req.Msg.Id, user.ID); err != nil {
		return nil, toConnectError(err)
	}
	if h.log != nil {
		// An identity change with no trace is how the next investigation starts
		// from nothing.
		h.log.Info("asset external ref removed",
			"asset_id", req.Msg.AssetId, "ref_id", req.Msg.Id, "by", user.ID)
	}
	return connect.NewResponse(&emptypb.Empty{}), nil
}

// bindExternalRef maps a contract identity to an asset, best-effort: a conflict
// means the ref is already bound (identity is stable), which is not an error for
// the sync path. Other failures are logged, not surfaced — a missing mapping
// only costs the next sync a symbol lookup, it does not corrupt the holding.
//
// A coin id is the exception. Only an admin binds one (mayBindRef), and there a
// conflict can also mean the asset already carries another id of that
// namespace (asset_external_ref_one_coin_id): the admin's judgement did not
// land, so it is returned rather than swallowed (coinIDRefusal). One refusal
// stays silent: the id bound to another asset, which only a race after
// planAsset's ref lookup reaches. That binding stands, as it would for a sync.
func (h *Handler) bindExternalRef(ctx context.Context, assetID, source, ref string) error {
	_, err := h.store.CreateAssetExternalRef(ctx, &entity.AssetExternalRef{
		AssetID: assetID,
		Source:  source,
		Ref:     ref,
		Origin:  refOrigin(ctx),
	})
	switch {
	case err == nil:
		return nil
	case isUniqueRefusal(err):
		if entity.IsCoinIDSource(source) {
			return h.coinIDRefusal(ctx, assetID, source, ref, err)
		}
		return nil
	case entity.IsCoinIDSource(source) && errors.Is(err, store.ErrConstraint):
		// The asset deleted in between (foreign key), or any other refusal:
		// the admin's binding did not land.
		return toConnectError(err)
	}
	if h.log != nil {
		h.log.Warn("bind external ref failed",
			"asset_id", assetID, "source", source, "ref", ref,
			"asset_gone", isForeignKeyRefusal(err), "error", err)
	}
	return nil
}

// isUniqueRefusal reports a write refused by a unique index: for a ref, the
// binding is already held. Any other refusal (a foreign key: the asset deleted
// in between) bound nothing and must not be read as held.
func isUniqueRefusal(err error) bool {
	ce, ok := store.ConstraintOf(err)
	return ok && ce.Kind == store.ConstraintUnique
}

func isForeignKeyRefusal(err error) bool {
	ce, ok := store.ConstraintOf(err)
	return ok && ce.Kind == store.ConstraintForeignKey
}

// coinIDRefusal explains a refused coin-id binding by what is bound now. The
// refusal names its constraint, not the row that holds it, so the refs tell the
// cases apart: another id of the namespace on the asset is the one-id refusal; the
// requested id on the asset means a concurrent writer bound what was asked;
// (source, ref) on another asset went there in between and, like a sync
// conflict, stands. Only a unique refusal reaches it (bindExternalRef).
func (h *Handler) coinIDRefusal(ctx context.Context, assetID, source, ref string, refused error) error {
	refs, err := h.store.ListAssetExternalRefs(ctx, []string{assetID})
	if err != nil {
		return toConnectError(fmt.Errorf("coin id %s/%s refused; reading the asset's refs: %w", source, ref, err))
	}
	for _, r := range refs {
		if r.Source != source {
			continue
		}
		if r.Ref == ref {
			return nil
		}
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"asset %s already carries %s id %q; remove it with DeleteAssetExternalRef before binding %q",
			assetID, source, r.Ref, ref))
	}
	if _, err := h.store.FindAssetIDByExternalRef(ctx, source, ref); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return toConnectError(fmt.Errorf("coin id %s/%s refused; looking it up: %w", source, ref, err))
	}
	return toConnectError(refused)
}

// refOrigin names who made a binding. The sync binds what a provider reported,
// which is auto-discovery; an admin naming a ref (mayBindRef) made a judgement,
// which is manual. Sync authority wins when both are present: an admin's own
// sync is still a provider's report.
func refOrigin(ctx context.Context) string {
	if middleware.SyncAuthority(ctx) {
		return entity.RefOriginAuto
	}
	if user, ok := middleware.UserFromContext(ctx); ok && user.IsAdmin() {
		return entity.RefOriginManual
	}
	return entity.RefOriginAuto
}

// marketForContract decides which market an unbound contract may be resolved
// in. The global crypto market is reserved for contracts a price provider
// actually lists under that ticker; anything else lands in a market of its own
// (entity.ContractMarket) so it can neither merge into the genuine asset nor be
// priced as it.
//
// This is the fix for personal-c3b: matching by ticker alone let the first
// appearance of a counterfeit bind its contract to the real asset, after which
// its balance was summed into the real position and valued at the real price.
// Name, ticker and amount are all copyable — the contract is the only thing
// that is not.
//
// CONFIRMATION IS TWO TESTS, NOT ONE, and the second is personal-dvgm. Asking
// which ticker a contract is listed under confirms it belongs to SOME listed
// coin with that ticker — it does not confirm the coin. CoinGecko lists both
// catcoin-cash and cat-inu as "CAT" on bsc; both pass the ticker test, both
// land on one asset, and their balances merge because a holding is keyed by
// (account, asset, chain) with no contract in it.
//
// The row is everybody's and the binding is for good, so the instance's own keys
// confirm, whoever syncs: see contractResolver. Without a resolver nothing can be
// confirmed, so every unbound contract is isolated: a duplicate row is visible
// and mergeable, an inflated total is neither.
func (h *Handler) marketForContract(
	ctx context.Context, market, symbol string, typ entity.AssetType, refSource, ref string,
) (string, error) {
	chain, ok := entity.ChainFromOnchainSource(refSource)
	if !ok {
		// Non-chain namespaces (broker/FIGI, provider coin IDs) are assigned by
		// an authority, not minted by whoever pays the gas.
		return market, nil
	}

	resolver, err := h.contractResolver(ctx)
	if err != nil {
		return "", err
	}
	if resolver == nil {
		if h.log != nil {
			h.log.Warn("contract not confirmed, it gets a market of its own: neither the unattended operator's accounts nor the shared ones have a provider that confirms contracts",
				"chain", chain, "contract", ref, "symbol", symbol)
		}
		return entity.ContractMarket(chain, ref), nil
	}

	coinID, listedSymbol, found, err := resolver.ResolveContract(ctx, chain, ref)
	if err != nil {
		// Fail loud: treating an unreachable provider as "not listed" would
		// scatter genuine multi-chain tokens into per-contract rows for good.
		return "", fmt.Errorf("confirm contract %s on %s: %w", ref, chain, instanceKeyError(err))
	}
	if !found {
		return entity.ContractMarket(chain, ref), nil
	}
	if entity.NormalizeSymbol(listedSymbol) != symbol {
		if h.log != nil {
			// The contract is listed but under another ticker: the balance claims
			// a symbol its own contract does not have.
			h.log.Warn("contract listed under a different symbol",
				"chain", chain, "contract", ref, "claimed", symbol, "listed", listedSymbol)
		}
		return entity.ContractMarket(chain, ref), nil
	}

	rival, err := h.rivalCoin(ctx, resolver, symbol, market, typ, chain, ref, coinID)
	if err != nil {
		return "", err
	}
	if rival != "" {
		if h.log != nil {
			// Both coins are real and both are listed under this ticker. Naming
			// them matters: the row that follows is a legitimate asset of its
			// own, not a quarantine.
			h.log.Warn("contract is a different coin from the one its ticker's row stands for",
				"chain", chain, "contract", ref, "symbol", symbol,
				"coin_id", coinID, "row_coin_id", rival)
		}
		return entity.ContractMarket(chain, ref), nil
	}
	return market, nil
}

// rivalCoin names the coin the row a contract would join stands for, when it is
// not the contract's own. An empty string means the contract may join.
//
// The row stands for the coin it is priced as: the id bound to it, else the one
// the curated list gives its symbol (the order assetCoinID prices by). A
// contract of any other coin would be valued at that price, so it gets a row of
// its own. That splits off bridged deployments listed under their own id, on
// purpose (ADR-014, decision 7): a second row is visible and can be linked, a
// wrong price is neither. Asking the row's coin, not its contracts, makes the
// answer the same whichever contract arrived first.
//
// A row that names no coin is judged by its listed contracts. One chain has one
// contract per coin, so another coin there refuses the newcomer; on other
// chains one contract of the same coin is enough to join. An unlisted contract
// asserts nothing and is skipped, which keeps LP tokens whole: UNI-V2 and
// CAKE-LP give every pool its own contract under one symbol on one chain.
//
// A contract the row already holds in another spelling stays with the row:
// moving it would zero the position held there.
func (h *Handler) rivalCoin(
	ctx context.Context, resolver ContractResolver,
	symbol, market string, typ entity.AssetType, chain, ref, coinID string,
) (string, error) {
	curated := h.curatedCoinIDs[symbol]
	incumbent, err := h.rowForContract(ctx, symbol, market, typ)
	if err != nil {
		return "", err
	}
	if incumbent == nil {
		return otherCoin(curated, coinID), nil
	}

	refs, err := h.store.ListAssetExternalRefs(ctx, []string{incumbent.ID})
	if err != nil {
		return "", err
	}
	source := entity.OnchainSource(chain)
	expected := curated
	for _, r := range refs {
		if strings.EqualFold(r.Source, source) && strings.EqualFold(r.Ref, ref) {
			return "", nil
		}
		if r.Source == entity.SourceCoinGecko {
			expected = r.Ref
		}
	}
	if expected != "" {
		return otherCoin(expected, coinID), nil
	}

	var elsewhere string
	var same bool
	for _, r := range refs {
		heldChain, ok := entity.ChainFromOnchainSource(r.Source)
		if !ok {
			continue
		}
		heldID, _, found, err := resolver.ResolveContract(ctx, heldChain, r.Ref)
		if err != nil {
			// Same rule as the incoming contract: an unreachable catalogue is not
			// evidence, and guessing here would split a genuine asset for good.
			return "", fmt.Errorf("confirm held contract %s on %s: %w", r.Ref, heldChain, instanceKeyError(err))
		}
		switch {
		case !found:
		case heldID == coinID:
			same = true
		case strings.EqualFold(r.Source, source):
			return heldID, nil
		case elsewhere == "":
			elsewhere = heldID
		}
	}
	if same {
		return "", nil
	}
	return elsewhere, nil
}

// otherCoin is expected when it names a coin other than coinID, else "".
func otherCoin(expected, coinID string) string {
	if expected == coinID {
		return ""
	}
	return expected
}

// rowForContract is the row a contract confirmed for market would land on: the
// exact identity, else the row planAsset takes under another type. nil when
// there is none and a row would be created.
func (h *Handler) rowForContract(ctx context.Context, symbol, market string, typ entity.AssetType) (*entity.Asset, error) {
	row, err := h.store.FindAssetByIdentity(ctx, symbol, market, typ)
	if err == nil {
		return row, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	rows, err := h.rowsOfAnotherType(ctx, symbol, market, typ, true)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// contractResolver picks a price provider that can confirm contract identity,
// preferring CoinGecko as the one with a full-universe contract catalog.
//
// It takes the registry of unattended work and never the caller's: the chosen
// operator's keys, the shared ones, and a source that needs no key where neither
// serves it. By the keys of whoever synced first, one person's missing key would
// decide what a contract is for everybody. With no operator chosen the shared keys
// and the keyless source are left, and the credentials resolver logs why.
//
// A nil resolver means none of these can confirm anything; an error means the
// registry itself could not be read, which is not evidence about the contract.
// It is consulted only for contracts that are not bound yet, so a settled
// catalog costs nothing per sync.
func (h *Handler) contractResolver(ctx context.Context) (ContractResolver, error) {
	providers, err := h.providerKeysOf(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("resolve price providers: %w", err)
	}

	if r, ok := resolverKey(providers[coingeckoProvider]); ok {
		return r, nil
	}
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		if r, ok := resolverKey(providers[name]); ok {
			return r, nil
		}
	}
	return nil, nil
}

// instanceKeyError says whose keys a failed contract lookup used: the person who
// syncs reads the error, and would otherwise go and repair a working key of theirs.
func instanceKeyError(err error) error {
	const whose = "contracts are confirmed with the keys of the instance, whoever syncs"
	if !spend.KeyRefused(err) {
		return fmt.Errorf("%s: %w", whose, err)
	}
	return fmt.Errorf("%s, and the provider refused them or their plan is spent; an administrator is needed: %w", whose, err)
}

// resolverKey picks a slug's key for a contract lookup by the sweep's rule
// (sweepKey), so a spent first key hands the lookup to the next.
func resolverKey(keys []PriceProvider) (ContractResolver, bool) {
	var resolvers []PriceProvider
	for _, p := range keys {
		if _, ok := p.(ContractResolver); ok {
			resolvers = append(resolvers, p)
		}
	}
	if len(resolvers) == 0 {
		return nil, false
	}
	p, _, _ := sweepKey(resolvers)
	return p.(ContractResolver), true
}

// namedAssets reads every asset ids names, over as many pages as the store's
// page cap takes.
func (h *Handler) namedAssets(ctx context.Context, ids []string) ([]*entity.Asset, error) {
	var all []*entity.Asset
	opts := ListAssetsOpts{IDs: ids, PageSize: len(ids)}
	for {
		page, next, err := h.store.ListAssets(ctx, opts)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" || len(page) == 0 {
			return all, nil
		}
		opts.PageToken = next
	}
}

// coingeckoProvider is the provider slug whose contract catalog is preferred for
// identity confirmation. Named here to avoid importing the adapter package.
const coingeckoProvider = "coingecko"

// Freshness policy for unattended sweeps. These are product decisions, not
// operator knobs: the sweep's size already follows the plan's remaining
// allowance, and nobody has needed to tune these separately.
const (
	// priceTTL is how long a fetched price counts as current. An hour matches
	// the sweep cadence — fresher spends quota on prices nobody read, staler
	// defeats the point of sweeping at all.
	priceTTL = time.Hour
	// missBackoffCap bounds the exponential push-out for assets a provider
	// keeps not listing. A week means a newly listed token is picked up within
	// days, while the permanently unlistable tail costs one request a week
	// instead of one per sweep.
	missBackoffCap = 7 * 24 * time.Hour
	// coverFreshness is how old another source's quote may be and still let a
	// plan-metered source skip the asset. Metered sources now run last
	// (sweepOrder), so this run's quotes are already in.
	// shortcut: a covering quote up to two sweeps old still skips the metered
	// source; drop to priceTTL once covering sources are shown to refresh
	// every sweep.
	coverFreshness = 2 * priceTTL
	// coverRecheck is how often a covered asset is still asked of the metered
	// source, so the two sources stay comparable.
	coverRecheck = 24 * time.Hour
	// dueSlack is how early a deadline still counts as due. Attempts are
	// stamped with the sweep's start, so the next hourly sweep meets them
	// exactly on the deadline, and a start a few milliseconds earlier than the
	// last one would otherwise skip a whole hour.
	dueSlack = time.Minute
	// unaskedRetry is how long an asset the sweep selected and could not ask
	// about stays out of that source's selection. A day: such assets come back
	// rarely enough not to share a budgeted LIMIT with the askable ones, and a
	// ref bound in the meantime is used within a day without a trigger of its
	// own. ResetSweepSchedule is the lever for sooner.
	unaskedRetry = 24 * time.Hour
)

// baseAssetKey identifies a quote currency the way the catalogue does: a ticker
// is not an identity on its own.
type baseAssetKey struct {
	symbol string
	typ    entity.AssetType
}

// quotableBase reports whether a resolved row may serve as a quote currency,
// naming the reason when it may not.
//
// It is the guard on resolveBase below: a base is resolved once per provider per
// sweep and denominates every price in the batch, so a wrong base is not one bad
// row but a whole source priced against something nobody vouched for.
//
// What can be refused without a row is refused by quotableIdentity BEFORE the
// catalogue is asked to create one: a refused base must not leave a row behind
// in the catalogue.
//
// Two rows are refused. One on a CONTRACT market stands for a specific
// unverified contract, minted by whoever paid the gas — dev 2026-08-04 showed
// what that means for a lookup by ticker, when syncing a whale wallet pulled in
// a counterfeit "US Dollar" token. One of an UNQUOTABLE type is refused for the
// plainer reason that a price is a ratio between an instrument and a currency: a
// share of a fund is not something other things are worth an amount of.
func quotableBase(a *entity.Asset) error {
	if a == nil {
		return fmt.Errorf("%w: no asset resolved", store.ErrInvalidArgument)
	}
	return quotableIdentity(a.Symbol, a.Market, a.Type)
}

// quotableIdentity is quotableBase for what is known without a row: the ticker
// asked for and the market its type implies.
func quotableIdentity(symbol, market string, typ entity.AssetType) error {
	if entity.IsContractMarket(market) {
		return fmt.Errorf("%w: %s resolves to contract market %s, which cannot be a quote currency",
			store.ErrInvalidArgument, symbol, market)
	}
	switch typ {
	case entity.AssetTypeForex, entity.AssetTypeCryptocurrency:
		return nil
	default:
		return fmt.Errorf("%w: %s resolves to an asset of type %d, which cannot be a quote currency",
			store.ErrInvalidArgument, symbol, typ)
	}
}

// quoteBase finds or creates symbol as a quote currency of type typ, guarded by
// quotableIdentity before the catalogue is asked and by quotableBase after.
// refused and err come back apart because callers treat them apart: a refusal
// is a fact about the identity, worth remembering; a store error is not.
func (h *Handler) quoteBase(ctx context.Context, symbol string, typ entity.AssetType) (id string, refused, err error) {
	if r := quotableIdentity(symbol, entity.DefaultMarket(typ), typ); r != nil {
		return "", r, nil
	}
	a, err := h.store.GetOrCreateAssetBySymbol(ctx, symbol, symbol, typ)
	if err != nil {
		return "", nil, err
	}
	if r := quotableBase(a); r != nil {
		return "", r, nil
	}
	return a.ID, nil, nil
}

// FetchExternalPrices fetches prices from configured providers and stores them.
// If source_ids is specified in the request, only those providers are called.
//
// Naming asset_ids makes the request a deliberate reconciliation: those assets
// are priced whatever their freshness, and the per-sweep portion does not apply
// (the credential's plan quota still does — a ceiling is a ceiling). An empty
// request is an unattended sweep and takes only what is due, oldest first,
// within what the plan can afford until the next sweep.
//
// Background work that names assets is neither: it is selected like the sweep,
// narrowed to those assets, so it cannot spend outside the planned share. What
// it leaves is counted in deferred_assets for the next sweep.
func (h *Handler) FetchExternalPrices(ctx context.Context, req *connect.Request[apiv1.FetchExternalPricesRequest]) (*connect.Response[apiv1.FetchExternalPricesResponse], error) {
	if err := mayFetchPrices(ctx); err != nil {
		return nil, err
	}
	// One clock for the whole run: every source is selected and stamped at the
	// sweep's start, not at the end of its own fetch, so the next hourly sweep
	// finds the TTL elapsed whichever position the source ran in.
	sweepAt := time.Now()

	providers, err := h.resolveProviders(ctx)
	if err != nil {
		return nil, err
	}

	// A background caller's list narrows the sweep's own selection instead of
	// replacing it, so it is never loaded as a list to price in full.
	var backgroundIDs []string
	if len(req.Msg.AssetIds) > 0 && spend.ClassFromContext(ctx) == spend.ClassBackground {
		backgroundIDs = uniqueIDs(req.Msg.AssetIds)
	}

	// Sources this run had nothing to ask, keyed by why. Reported so an
	// unattended sweep can say "postponed" rather than only "zero".
	idleSources := map[string]string{}
	// The provider loop only visits configured sources and the named-asset path
	// can return before it, so a named source without a provider is recorded
	// first or it would vanish from the response.
	for _, id := range req.Msg.SourceIds {
		if _, ok := providers[id]; !ok {
			idleSources[id] = string(outcomeNotConfigured)
		}
	}

	// Reconciliation reads exactly the assets it names. Paging the catalogue and
	// filtering in Go is both wasteful and lossy — the discarded page token used
	// to cap the whole sweep at 500 assets.
	//
	// Background work reads them too, only to tell ids that exist from ids that
	// do not: an id with no asset is named back as unknown, not counted as left
	// to a sweep that will never price it.
	var named []*entity.Asset
	var unknownAssets string
	if len(req.Msg.AssetIds) > 0 {
		found, err := h.namedAssets(ctx, req.Msg.AssetIds)
		if err != nil {
			return nil, toConnectError(err)
		}
		// A typo'd or deleted id must not read as "priced, nothing to report":
		// the caller named it, so the response names it back.
		unknown := unknownIDs(req.Msg.AssetIds, found)
		if len(unknown) > 0 {
			unknownAssets = "unknown asset_ids: " + strings.Join(unknown, ", ")
		}
		if backgroundIDs == nil {
			named = found
		} else {
			backgroundIDs = slices.DeleteFunc(backgroundIDs, func(id string) bool {
				return slices.Contains(unknown, id)
			})
		}
		if len(found) == 0 {
			// Falling through would select as an unattended sweep (named is
			// nil, backgroundIDs empty), so the request ends here, saying what
			// every source in scope did: nothing, because there was nothing
			// to ask.
			for id := range providers {
				if len(req.Msg.SourceIds) == 0 || slices.Contains(req.Msg.SourceIds, id) {
					idleSources[id] = string(outcomeNoAssets)
				}
			}
			return connect.NewResponse(&apiv1.FetchExternalPricesResponse{
				Errors:      []string{unknownAssets},
				IdleSources: idleSources,
			}), nil
		}
	}

	var allPrices []*entity.StoredPrice
	// This run's prices by source. They are stored only after the loop, so a
	// metered source reads them here to see what the sources before it quoted.
	runPrices := map[string][]*entity.StoredPrice{}
	var fetchErrs []string
	if unknownAssets != "" {
		fetchErrs = append(fetchErrs, unknownAssets)
	}
	var totalFetched int
	// Named assets background work left to the sweep, per source.
	deferredAssets := map[string]int32{}
	// Due assets a metered source skipped because another source covers them.
	coveredAssets := map[string]int32{}

	// Cache base asset UUIDs to avoid repeated lookups across providers. Keyed by
	// symbol AND type: identity is composite, and two providers naming the same
	// ticker for different kinds of thing (a stablecoin USDT against a fiat USDT
	// row) do not mean the same asset.
	baseAssetCache := map[baseAssetKey]string{}
	// Refusals live as long as this call, like the cache above: a base refused
	// once is refused for every row of the batch without asking the catalogue
	// again. Not kept across calls, so a fixed provider or catalogue is picked
	// up by the next sweep.
	baseRefused := map[baseAssetKey]error{}
	reportedErrs := map[string]bool{}
	reportErr := func(msg string) {
		if reportedErrs[msg] {
			return
		}
		reportedErrs[msg] = true
		fetchErrs = append(fetchErrs, msg)
	}
	// The keys that bind shared rows, read once and only if a source binds any.
	instanceKeys := sync.OnceValues(func() (map[string][]PriceProvider, error) {
		return h.providerKeysOf(ctx, "")
	})
	// Contest verdicts, shared by every provider in this run: the answer is a
	// property of the catalogue, not of the source asking.
	contested := map[string]bool{}

	// A source's keys are tried in order, and the next one gets a turn only
	// when the provider refuses this one — its plan spent or the credential
	// rejected (spend.KeyRefused) — before anything is selected for it, or
	// during the fetch. Any other outcome — prices, nothing due, a failed
	// request — is the source's answer for this run, and its remaining keys
	// are passed over: an outage would refuse every key alike, and asking each
	// would spend every allowance on it.
	answered := map[string]bool{}
	// A key refused mid-fetch, kept until a later key of the source completes
	// a fetch: whatever stops that from happening (no usable key, nothing
	// selected, a failure of its own), the refusal is still the source's answer
	// for what the refused key left, as it is with a single key. Reported after
	// the loop, so no path through it can drop it.
	refusedMidFetch := map[string]string{}
	// What keys refused mid-fetch priced before the refusal. Their prices are
	// kept, and a later key is asked only for the rest.
	pricedBefore := map[string][]*entity.Asset{}
	for _, k := range keyTurns(h.sweepOrder(providers, sweepAt), providers) {
		name, provider := k.name, k.provider
		if answered[name] {
			continue
		}
		if len(req.Msg.SourceIds) > 0 && !slices.Contains(req.Msg.SourceIds, name) {
			continue
		}

		// A provider that cannot answer is skipped before anything is selected
		// for it. Asking anyway costs a refusal per asset, and recordAttempts
		// files each one against the ASSET — so a token's own back-off would
		// grow because a plan it never heard of ran out.
		//
		// Only the reconciliation path (named assets, a person waiting) goes
		// through regardless: that is not background work, it is not sized by
		// the background share, and the request may well be somebody checking
		// whether the provider is back. Background work naming its assets is
		// not that path, and is skipped like the sweep.
		pricedEarlier := pricedBefore[name]
		if hp, ok := provider.(HealthReportingProvider); ok && named == nil {
			if reason, unusable := hp.Unusable(); unusable {
				h.log.Info("price sweep: provider skipped", "provider", name, "key", k.index, "reason", reason)
				if k.last && len(pricedEarlier) == 0 {
					// Every key of the source was tried and none can carry work:
					// that is the source's answer, and without it the source
					// vanishes from the response like an unconfigured one did.
					idleSources[name] = string(outcomeUnusable) + ": " + reason
				}
				if left := len(backgroundIDs) - len(pricedEarlier); k.last && backgroundIDs != nil && left > 0 {
					deferredAssets[name] = int32(left) // #nosec G115 -- bounded by request size
				}
				continue
			}
		}
		answered[name] = true
		// A previous key's counts describe work it never finished.
		delete(deferredAssets, name)
		delete(coveredAssets, name)

		// Selection is per source because freshness is: an asset Binance priced
		// a minute ago is still stale for CoinGecko.
		assets := named
		outcome := outcomeSelected
		var coveredCount int
		if assets == nil {
			var err error
			assets, outcome, coveredCount, err = h.refreshTargets(ctx, sweepAt, name, provider, backgroundIDs, runPrices)
			if err != nil {
				fetchErrs = append(fetchErrs, fmt.Sprintf("%s: select targets: %v", name, err))
				continue
			}
			if coveredCount > 0 {
				coveredAssets[name] = int32(coveredCount) // #nosec G115 -- bounded by catalogue size
				h.log.Info("price sweep: assets left to another source",
					"provider", name, "covered", coveredCount)
			}
		}
		if backgroundIDs != nil {
			// What is left over is a statement about these assets, not about
			// the source, so it is counted here and kept out of idle_sources:
			// nothing due among them is the normal case, the hourly sweep
			// having priced them half an hour earlier.
			// Covered assets are not waiting for the sweep; they are reported
			// in covered_assets instead.
			// What an earlier key priced this run is not left over, whether
			// or not this key's selection still holds it.
			if left := len(backgroundIDs) - len(assets) - coveredCount - len(notIn(pricedEarlier, assets)); left > 0 {
				deferredAssets[name] = int32(left) // #nosec G115 -- bounded by request size
				h.log.Info("price fetch: named assets left to the sweep",
					"provider", name, "named", len(backgroundIDs), "asked", len(assets), "deferred", left)
			}
			if len(assets) == 0 {
				continue
			}
		}
		if len(assets) == 0 {
			// Named with its reason, so "nothing due" and "everything
			// postponed" do not read the same.
			deferredUntil := ""
			if outcome == outcomeAllDeferred {
				if until := h.soonestDue(ctx, name, provider); !until.IsZero() {
					deferredUntil = until.Format(time.RFC3339)
				}
			}
			h.log.Info("price sweep: nothing selected",
				"provider", name, "reason", string(outcome), "soonest_due", deferredUntil)
			if len(pricedEarlier) == 0 {
				idleSources[name] = string(outcome)
			}
			continue
		}
		if len(pricedEarlier) > 0 {
			// Priced by a key refused mid-fetch; asking again would pay twice.
			if assets = notIn(assets, pricedEarlier); len(assets) == 0 {
				continue
			}
		}

		// A price lands only on a bound asset, enforced once here rather than
		// per adapter. Unbound assets leave silently; a batch emptied by a
		// contest is reported, since that is a decision about assets this
		// provider does speak for.
		binding := provider.Binding()
		var withheld int
		assets, withheld, err = h.admitted(ctx, binding, assets, contested)
		if err != nil {
			fetchErrs = append(fetchErrs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if len(assets) == 0 {
			if withheld > 0 {
				idleSources[name] = string(outcomeContested)
			}
			continue
		}

		// Resolve base asset UUID for this provider (create the asset if it doesn't
		// exist yet). A row that quotableBase refuses fails the batch rather than
		// being used: refusing costs this provider's prices, accepting costs the
		// meaning of every number in them.
		resolveBase := func(sym string) (string, error) {
			key := baseAssetKey{symbol: strings.ToUpper(sym), typ: provider.BaseAssetType()}
			if id, ok := baseAssetCache[key]; ok {
				return id, nil
			}
			if err, ok := baseRefused[key]; ok {
				return "", err
			}
			refuse := func(err error) (string, error) {
				err = fmt.Errorf("resolve base asset %s: %w", key.symbol, err)
				baseRefused[key] = err
				return "", err
			}
			id, refused, err := h.quoteBase(ctx, key.symbol, key.typ)
			if refused != nil {
				return refuse(refused)
			}
			if err != nil {
				return "", fmt.Errorf("resolve base asset %s: %w", key.symbol, err)
			}
			baseAssetCache[key] = id
			return id, nil
		}

		// Resolved before the provider is asked: a bad base fails the whole
		// batch anyway, and resolving it afterwards would spend quota on prices
		// that get thrown away.
		defaultBaseID, err := resolveBase(provider.BaseAssetSymbol())
		if err != nil {
			reportErr(fmt.Sprintf("%s: %v", name, err))
			continue
		}

		if err := h.attachExternalRefs(ctx, assets); err != nil {
			reportErr(fmt.Sprintf("%s: %v", name, err))
			continue
		}
		noKey := h.discoverRefs(ctx, name, provider, assets, instanceKeys)
		// Known before any request, so deferred whatever the request does.
		var unbound []*entity.Asset
		assets, unbound = partition(assets, binding.Bound)
		if noKey != "" && len(unbound) > 0 {
			msg := fmt.Sprintf("%s: %d asset(s) not bound, so not priced: new assets are bound with the keys of the instance, and %s; an administrator is needed",
				name, len(unbound), noKey)
			h.log.Warn("price fetch: " + msg)
			reportErr(msg)
		}
		h.deferUnasked(ctx, sweepAt, name, unbound)
		if len(assets) == 0 {
			continue
		}

		results, err := h.fetchFrom(ctx, sweepAt, name, provider, assets, named == nil && backgroundIDs == nil)

		// Only what this provider actually requested counts as an attempt. The
		// rest was never asked, and a miss recorded against it would be one
		// source's silence filed against an asset it does not cover. Asked AFTER
		// the fetch on purpose: a provider that consults a cached listing set
		// has it warm by now, so the first sweep filters as well as the tenth.
		asked := askedOf(provider, assets)
		if err != nil {
			// A failed request is about the source, not the assets: Binance
			// rejects a whole request over one untradable symbol, and recording
			// misses would grow the back-off of every asset in the batch. What
			// came back before the failure is kept and recorded as priced, and
			// nothing is recorded against the rest.
			priced := pricedAmong(asked, results)
			msg := fmt.Sprintf("%s: %v", name, err)
			if len(priced) > 0 {
				msg += fmt.Sprintf("; %d of %d assets left unpriced", len(asked)-len(priced), len(asked))
			}
			if !k.last && spend.KeyRefused(err) {
				// Nothing is recorded for the rest, so the next key selects
				// them within its own allowance.
				h.log.Info("price sweep: key refused mid-fetch, next key takes over",
					"provider", name, "key", k.index, "priced", len(priced), "reason", err)
				answered[name] = false
				refusedMidFetch[name] = msg
				pricedBefore[name] = append(pricedBefore[name], priced...)
			} else {
				fetchErrs = append(fetchErrs, msg)
			}
			if len(priced) == 0 {
				continue
			}
			asked = priced
		} else {
			// This key asked for what the refused one left.
			delete(refusedMidFetch, name)
			h.deferUnasked(ctx, sweepAt, name, notIn(assets, asked))
		}
		h.recordAttempts(ctx, sweepAt, name, asked, results)

		totalFetched += len(results)
		for i := range results {
			// Most sources quote everything in one currency and say so once. A
			// broker prices a foreign share in dollars and a domestic one in
			// roubles out of the same response, so a row may name its own base;
			// storing those under the provider's default would be a hundredfold
			// error, not a rounding one.
			baseID := defaultBaseID
			if sym := results[i].BaseSymbol; sym != "" {
				resolved, err := resolveBase(sym)
				if err != nil {
					reportErr(fmt.Sprintf("%s: %v", name, err))
					continue
				}
				baseID = resolved
			}
			results[i].BaseAssetID = baseID
			allPrices = append(allPrices, &results[i])
			runPrices[name] = append(runPrices[name], &results[i])
		}
	}

	for _, name := range slices.Sorted(maps.Keys(refusedMidFetch)) {
		fetchErrs = append(fetchErrs, refusedMidFetch[name])
	}

	var stored, held int
	if len(allPrices) > 0 {
		var err error
		stored, held, err = h.store.CreatePrices(ctx, allPrices)
		if err != nil {
			// Partial failures are non-fatal: surface them in the response errors field.
			h.log.Warn("some prices failed to store", "error", err)
			fetchErrs = append(fetchErrs, err.Error())
		}
	}
	// prices_stored counts only rows this run inserted, so "fetched 118,
	// stored 93" alone cannot tell a re-delivered fixing from a lost price.
	// Every fetched price lands in exactly one of these four — including a run
	// where all of them were dropped before reaching the store.
	if totalFetched > 0 {
		h.log.Info("price sweep: prices stored",
			"caller", spend.CallerFromContext(ctx),
			"fetched", totalFetched,
			"inserted", stored,
			"held", held,
			"failed", len(allPrices)-stored-held,
			"dropped", totalFetched-len(allPrices))
	}

	if named == nil && backgroundIDs == nil && len(req.Msg.SourceIds) == 0 {
		h.readFirstRanking(ctx, sweepAt)
	}

	return connect.NewResponse(&apiv1.FetchExternalPricesResponse{
		PricesFetched:  int32(totalFetched), // #nosec G115 -- count of fetched prices, bounded by request size
		PricesStored:   int32(stored),       // #nosec G115 -- count of rows stored, bounded by request size
		Errors:         fetchErrs,
		IdleSources:    idleSources,
		DeferredAssets: deferredAssets,
		CoveredAssets:  coveredAssets,
	}), nil
}

// unknownIDs returns the requested ids no returned asset carries, once each and
// in request order. The store matches ids as uuids, so an upper-case or
// hyphenless spelling finds its asset; compared as text it would be reported
// unknown while being priced.
func unknownIDs(requested []string, found []*entity.Asset) []string {
	canon := func(id string) string {
		if u, err := uuid.Parse(id); err == nil {
			return u.String()
		}
		return id
	}
	have := make(map[string]bool, len(found))
	for _, a := range found {
		have[canon(a.ID)] = true
	}
	var out []string
	for _, id := range uniqueIDs(requested) {
		if !have[canon(id)] {
			out = append(out, id)
		}
	}
	return out
}

// uniqueIDs drops repeats while keeping order, so that what is counted as
// deferred is assets, not mentions of them.
func uniqueIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// admitted keeps the assets a provider's binding speaks for and drops the
// contested ones.
//
// A contested asset is withheld from every provider, bound or not: when a
// newcomer claims a listing an incumbent already holds, or two claimants have
// never been priced, nothing here can tell the real one from the impostor (see
// Store.ContestedAssets for who counts as contested). A ref is never removed;
// a quarantine of the impostor settles the contest.
//
// Contest is judged against the catalogue, never the batch: a twin outside
// this sweep's selection is as much a claimant as one inside it, and judging by
// the batch lets arrival order decide who owns a listing. The sweep's own
// selection already excludes contested assets; this check covers the named
// path, which reads exactly what it is given.
//
// A failed lookup withholds the whole batch. "Could not check" is not the claim
// "nobody contests it", and the cost of the mistake runs one way.
//
// withheld counts the admitted assets dropped as contested.
func (h *Handler) admitted(ctx context.Context, b entity.PriceBinding, assets []*entity.Asset, known map[string]bool) (_ []*entity.Asset, withheld int, _ error) {
	out := make([]*entity.Asset, 0, len(assets))
	var unknown []string
	for _, a := range assets {
		if !b.Admits(a) {
			continue
		}
		out = append(out, a)
		if _, ok := known[a.ID]; !ok {
			unknown = append(unknown, a.ID)
		}
	}
	if len(unknown) > 0 {
		found, err := h.store.ContestedAssets(ctx, unknown, scamfilter.QuarantineVerdicts())
		if err != nil {
			return nil, 0, fmt.Errorf("check contested tickers: %w", err)
		}
		for _, id := range unknown {
			known[id] = found[id]
		}
		// Logged where first found, so a run names each contest once rather
		// than once per provider.
		if len(found) > 0 && h.log != nil {
			var symbols []string
			for _, a := range out {
				if found[a.ID] {
					symbols = append(symbols, a.Symbol)
				}
			}
			h.log.Info("price fetch: contested tickers withheld from every source",
				"count", len(found), "symbols", symbols)
		}
	}

	kept := slices.DeleteFunc(out, func(a *entity.Asset) bool { return known[a.ID] })
	return kept, len(out) - len(kept), nil
}

// refreshTargets picks what an unattended sweep asks one source for: assets
// whose next attempt is due, oldest first, capped by the portion the source's
// remaining plan allowance affords between now and the next sweep. A non-nil
// ids narrows the same selection to the assets background work named.
//
// The assets a provider prices for free are selected separately and outside the
// budget: one request covers them, and they carry most of the portfolio's value,
// so budgeting them would cost freshness and save nothing. They are capped only
// by what that one request carries (firstInLine).
func (h *Handler) refreshTargets(ctx context.Context, now time.Time, sourceID string, p PriceProvider, ids []string, run map[string][]*entity.StoredPrice) ([]*entity.Asset, selectionOutcome, int, error) {
	due := now.Add(dueSlack)
	plan := h.planSweep(sourceID, p, now, due, ids)
	plan.opts.ExcludeIDs = h.referenceHeldBack(ctx, sourceID, p, now)
	base, exempt := plan.opts, plan.exempt

	var targets []*entity.Asset
	if !exempt.empty() {
		free := base
		free.Exempt = &exempt
		got, err := h.store.ListStalePricingTargets(ctx, free)
		if err != nil {
			return nil, "", 0, err
		}
		targets = append(targets, h.firstInLine(ctx, got, exempt.Symbols, plan.exemptLimit)...)
	}

	budgeted := base
	budgeted.ExcludeExempt = &exempt
	if plan.metered {
		if plan.budget <= 0 {
			// Nothing outside the exempt set is worth asking for. That is
			// not the same statement as "this provider has nothing left":
			// CBR answers zero permanently, because its whole feed is the
			// one exempt document. Whether a provider can be asked at all
			// is HealthReportingProvider's question, asked before this.
			return targets, outcomeBudgetZero, 0, nil
		}
		budgeted.Limit = plan.budget
		// Only a plan-metered source yields: its allowance is the scarce
		// one, and the free sources are what take load off it.
		budgeted.Covered = h.coveredElsewhere(ctx, sourceID, now, run)
		budgeted.CoveredRecheckBefore = due.Add(-coverRecheck)
	}
	got, err := h.store.ListStalePricingTargets(ctx, budgeted)
	if err != nil {
		return nil, "", 0, err
	}
	targets = append(targets, got...)
	coveredCount := h.countCovered(ctx, budgeted)
	if len(targets) > 0 {
		return targets, outcomeSelected, coveredCount, nil
	}
	if coveredCount > 0 {
		return targets, outcomeCovered, coveredCount, nil
	}
	if ids != nil {
		// The schedule explains a source's silence, not a short list's.
		return targets, outcomeNothingDue, 0, nil
	}

	// Nothing came back, and the empty slice cannot say which silence this is:
	// a catalogue backed off until next week produces exactly the same empty
	// slice as one that is entirely up to date. Asking the schedule is the only
	// way to tell, and it is only asked on the empty path — a sweep that found
	// work pays nothing for this.
	return targets, h.explainEmptySelection(ctx, plan.population()), 0, nil
}

// firstInLine caps due exempt assets at what one request carries: assets
// somebody holds first, then curated symbols, then the rest, each group in the
// order it came (oldest first). Without the groups a batch of new reference rows,
// never asked and so ahead of everything, would push a holding out of the sweep.
//
// Holdings are read only when something has to be left out. If they cannot be,
// the curated symbols still go first.
//
// shortcut: assets of active rules get no priority of their own, so one nobody
// holds and the curated list lacks waits with the rest; add it once the sweep
// selects by holdings and rules.
func (h *Handler) firstInLine(ctx context.Context, due []*entity.Asset, curated []string, limit int) []*entity.Asset {
	if limit <= 0 || len(due) <= limit {
		return due
	}
	var held map[string]bool
	if h.provenance != nil {
		ids := make([]string, len(due))
		for i, a := range due {
			ids[i] = a.ID
		}
		var err error
		if held, err = h.provenance.UnsolicitedAssets(ctx, ids); err != nil { // keyed by held asset
			h.log.Warn("price sweep: holdings not read, curated coins go first", "error", err)
		}
	}
	first, rest := partition(due, func(a *entity.Asset) bool { _, ok := held[a.ID]; return ok })
	second, last := partition(rest, func(a *entity.Asset) bool { return slices.Contains(curated, a.Symbol) })
	h.log.Info("price sweep: more assets than one request carries, the rest wait",
		"due", len(due), "limit", limit, "held", len(first), "curated", len(second))
	return slices.Concat(first, second, last)[:limit]
}

// sweepPlan is what one source's sweep selects from, and how its budget
// splits that selection.
type sweepPlan struct {
	// opts admits what the source may be asked about at all: its binding's
	// markets, without quarantined or contested assets.
	opts StalePricingOpts
	// exempt is what one request covers, selected outside the budget.
	exempt BudgetExemptSet
	// exemptLimit is how many of them that request carries; zero is all.
	exemptLimit int
	// budget caps the rest when metered is true.
	budget  int
	metered bool
}

// planSweep reads a provider's binding, exempt set and budget into the
// selection its sweep runs. The sweep and GetSweepSchedule both start here, so
// the schedule counts the population the sweep draws from.
func (h *Handler) planSweep(sourceID string, p PriceProvider, now, due time.Time, ids []string) sweepPlan {
	binding := p.Binding()
	plan := sweepPlan{opts: StalePricingOpts{
		SourceID:         sourceID,
		Now:              due,
		ExcludeVerdicts:  scamfilter.QuarantineVerdicts(),
		IDs:              ids,
		ExcludeContested: true,
		Binding:          &binding,
	}}
	if bp, ok := p.(BudgetExemptProvider); ok {
		plan.exempt.Symbols = bp.BudgetExemptSymbols()
	}
	if cp, ok := p.(CoinIDExemptProvider); ok {
		plan.exempt.CoinIDSource, plan.exemptLimit = cp.BudgetExemptCoinIDs()
	}
	if bp, ok := p.(BudgetedProvider); ok && h.refreshWindow > 0 {
		plan.budget, plan.metered = bp.AssetBudget(now, h.refreshWindow)
	}
	return plan
}

// population is the whole selection before the budget caps it. A source with
// no budget selects only its exempt set, so only that is its queue: CBR
// is never asked about a currency outside its feed, and counting one as due
// would report work nobody intends to do.
func (p sweepPlan) population() StalePricingOpts {
	o := p.opts
	if p.metered && p.budget <= 0 {
		o.Exempt = &p.exempt
	}
	return o
}

// sweepPopulation is what one source's next sweep would select from, with due
// and deferred counted at now.
func (h *Handler) sweepPopulation(ctx context.Context, sourceID string, p PriceProvider, now time.Time) StalePricingOpts {
	o := h.planSweep(sourceID, p, now, now, nil).population()
	o.ExcludeIDs = h.referenceHeldBack(ctx, sourceID, p, now.Add(h.refreshWindow))
	return o
}

// countCovered reports how many due assets opts.Covered kept out. A failed
// count is logged and read as zero: it feeds a report, not the selection.
func (h *Handler) countCovered(ctx context.Context, opts StalePricingOpts) int {
	if len(opts.Covered) == 0 {
		return 0
	}
	n, err := h.store.CountCoveredTargets(ctx, opts)
	if err != nil {
		h.log.Warn("count covered pricing targets failed", "provider", opts.SourceID, "error", err)
		return 0
	}
	return n
}

// coveredElsewhere lists assets with a fresh traded quote from another source
// that clears the market-depth gate (ADR-009). A quote with no reported volume
// does not count: here it would be the only evidence of a market. On error it
// logs and returns nil, so the source asks as before.
//
// run holds the prices other sources fetched earlier in this run, not yet
// stored; sweepOrder puts the unmetered sources first so they are here.
func (h *Handler) coveredElsewhere(ctx context.Context, sourceID string, now time.Time, run map[string][]*entity.StoredPrice) []string {
	since := now.Add(-coverFreshness)
	stored, err := h.store.FreshTradedQuotes(ctx, sourceID, since)
	if err != nil {
		h.log.Warn("read fresh traded quotes failed", "provider", sourceID, "error", err)
		return nil
	}
	quotes := withRunQuotes(stored, run, sourceID, since)
	if len(quotes) == 0 {
		return nil
	}
	// The depth gate's threshold is denominated in the default display currency.
	quoteID, err := h.resolveAssetID(ctx, pricefresh.DefaultDisplayCurrency)
	if err != nil {
		h.log.Warn("resolve depth-gate currency failed", "provider", sourceID, "error", err)
		return nil
	}

	type rate struct {
		value decimal.Decimal
		ok    bool
	}
	rates := map[string]rate{quoteID: {decimal.NewFromInt(1), true}}
	seen := map[string]bool{}
	var covered []string
	for _, q := range quotes {
		if seen[q.AssetID] {
			continue
		}
		r, cached := rates[q.BaseAssetID]
		if !cached {
			v, ok, rateErr := quoting.CrossRate(ctx, h, h.log, q.BaseAssetID, quoteID)
			if rateErr != nil {
				h.log.Warn("depth-gate cross rate failed", "provider", sourceID,
					"base_asset_id", q.BaseAssetID, "error", rateErr)
			}
			r = rate{v, ok && rateErr == nil}
			rates[q.BaseAssetID] = r
		}
		if !r.ok || marketdepth.Thin(priceToProto(q), r.value) {
			continue
		}
		seen[q.AssetID] = true
		covered = append(covered, q.AssetID)
	}
	return covered
}

// withRunQuotes adds this run's prices from sources other than exclude to the
// stored traded quotes. A run price is the newest for its (asset, source), so
// it replaces the stored one, and like FreshTradedQuotes it counts only when
// traded with a volume: a newer untraded price must not leave an older traded
// one covering. A run price stamped before since is outside the window
// FreshTradedQuotes reads, so it is ignored exactly as the store would ignore
// that row: a source may return an old print as its latest.
func withRunQuotes(stored []*entity.StoredPrice, run map[string][]*entity.StoredPrice, exclude string, since time.Time) []*entity.StoredPrice {
	type key struct{ asset, source string }
	newer := map[key]bool{}
	var out []*entity.StoredPrice
	for name, prices := range run {
		if name == exclude {
			continue
		}
		for _, p := range prices {
			if p.Timestamp.Before(since) {
				continue
			}
			newer[key{p.AssetID, p.SourceID}] = true
			if p.Provenance == entity.PriceProvenanceTraded && p.Volume.Valid {
				out = append(out, p)
			}
		}
	}
	for _, q := range stored {
		if !newer[key{q.AssetID, q.SourceID}] {
			out = append(out, q)
		}
	}
	return out
}

// selectionOutcome says why a sweep selected what it did, so the log can tell
// "nothing was due" from "everything is postponed". not_configured is the one
// outcome decided before selection: there was no source to select with.
type selectionOutcome string

const (
	outcomeSelected    selectionOutcome = "selected"
	outcomeNothingDue  selectionOutcome = "nothing_due"
	outcomeAllDeferred selectionOutcome = "all_deferred"
	outcomeBudgetZero  selectionOutcome = "budget_exhausted"
	outcomeUnknown     selectionOutcome = "unknown"
	// outcomeContested is a batch whose every admitted asset is contested
	// (personal-avm.1). Only a named fetch can produce it: the sweep's own
	// selection and schedule leave contested assets out, as they leave out
	// quarantined ones.
	outcomeContested selectionOutcome = "contested"
	// outcomeCovered: every due asset was left to another source's fresh
	// traded quote.
	outcomeCovered selectionOutcome = "covered"
	// outcomeNotConfigured: the request named a source the caller has no
	// provider for.
	outcomeNotConfigured selectionOutcome = "not_configured"
	// outcomeNoAssets: the request named assets and none of them exists, so
	// there was nothing to ask any source.
	outcomeNoAssets selectionOutcome = "no_assets"
	// outcomeUnusable: the source is configured but its credential cannot carry
	// work now. The response value is this prefix, ": " and the reason the
	// source gave.
	outcomeUnusable selectionOutcome = "unusable"
)

// soonestDue reports when this source's earliest deferred asset comes due, for
// the log line that says how long a frozen queue stays frozen: the nearer of a
// back-off ending and an unasked deferral ending. Zero when unknown — a log
// line is not worth failing a sweep over.
func (h *Handler) soonestDue(ctx context.Context, sourceID string, p PriceProvider) time.Time {
	now := time.Now()
	scheds, err := h.store.SweepSchedule(ctx, SweepScheduleOpts{
		Sources: []StalePricingOpts{h.sweepPopulation(ctx, sourceID, p, now)},
	})
	if err != nil || len(scheds) == 0 {
		return time.Time{}
	}
	due, reconsider := scheds[0].SoonestDue, scheds[0].SoonestReconsider
	if due.IsZero() || (!reconsider.IsZero() && reconsider.Before(due)) {
		return reconsider
	}
	return due
}

// explainEmptySelection asks the attempt log why a selection came back empty.
//
// Best-effort by design: this runs to produce a log line, and failing to
// explain an empty sweep must not fail the sweep itself.
func (h *Handler) explainEmptySelection(ctx context.Context, population StalePricingOpts) selectionOutcome {
	scheds, err := h.store.SweepSchedule(ctx, SweepScheduleOpts{Sources: []StalePricingOpts{population}})
	if err != nil || len(scheds) == 0 {
		return outcomeUnknown
	}
	// Unaskable counts too: an unasked deferral postpones an asset as surely as
	// a back-off does, and the schedule keeps the two in separate counts.
	if scheds[0].Deferred+scheds[0].Unaskable > 0 {
		return outcomeAllDeferred
	}
	return outcomeNothingDue
}

// attachExternalRefs loads the assets' identities in external namespaces so a
// provider can route a contract to the platform it actually lives on. Without
// the chain, a Base address asked for under Ethereum is a request spent on a
// certain miss — or worse, an address collision priced as somebody else's token.
//
// A failed read must not price anything: without its refs a row bound to one
// coin is indistinguishable from an unbound one and would take the price the
// curated list gives its symbol. Only a card may go on without them.
func (h *Handler) attachExternalRefs(ctx context.Context, assets []*entity.Asset) error {
	ids := make([]string, 0, len(assets))
	byID := make(map[string]*entity.Asset, len(assets))
	for _, a := range assets {
		ids = append(ids, a.ID)
		byID[a.ID] = a
	}

	refs, err := h.store.ListAssetExternalRefs(ctx, ids)
	if err != nil {
		return fmt.Errorf("load asset external refs: %w", err)
	}
	for _, ref := range refs {
		if a, ok := byID[ref.AssetID]; ok {
			a.ExternalRefs = append(a.ExternalRefs, *ref)
		}
	}
	return nil
}

// GetPricingStatus reads the attempt log back so a caller can tell an asset
// nothing has looked at from one every source has looked at and none could
// price. Both produce no price row; only the second says anything about the
// instrument.
//
// Read-only and unauthenticated beyond the usual interceptor: the attempt log
// holds no user data, only which catalogue assets this instance has asked its
// own providers about.
func (h *Handler) GetPricingStatus(ctx context.Context, req *connect.Request[apiv1.GetPricingStatusRequest]) (*connect.Response[apiv1.GetPricingStatusResponse], error) {
	ids := req.Msg.GetAssetIds()
	if len(ids) == 0 {
		return connect.NewResponse(&apiv1.GetPricingStatusResponse{}), nil
	}

	statuses, err := h.store.PricingStatus(ctx, ids)
	if err != nil {
		return nil, toConnectError(err)
	}
	// The same predicate the sweep withholds by, so the disclosure names the
	// rule that was actually applied rather than a second reading of it.
	contested, err := h.store.ContestedAssets(ctx, ids, scamfilter.QuarantineVerdicts())
	if err != nil {
		return nil, toConnectError(err)
	}

	out := make([]*apiv1.AssetPricingStatus, 0, len(statuses))
	for _, st := range statuses {
		item := &apiv1.AssetPricingStatus{
			AssetId:         st.AssetID,
			EverPriced:      st.EverPriced,
			SourcesAsked:    st.SourcesAsked,
			AmbiguousTicker: contested[st.AssetID],
		}
		if !st.FirstAskedAt.IsZero() {
			item.FirstAskedAt = timestamppb.New(st.FirstAskedAt)
		}
		if !st.LastAskedAt.IsZero() {
			item.LastAskedAt = timestamppb.New(st.LastAskedAt)
		}
		delete(contested, st.AssetID)
		out = append(out, item)
	}
	// A contested asset is never asked, so it usually has no attempt record to
	// carry the flag. It is reported on its own; ranging over ids rather than
	// the map keeps the response order stable.
	for _, id := range ids {
		if contested[id] {
			out = append(out, &apiv1.AssetPricingStatus{AssetId: id, AmbiguousTicker: true})
			delete(contested, id)
		}
	}
	return connect.NewResponse(&apiv1.GetPricingStatusResponse{Statuses: out}), nil
}

// GetSweepSchedule reports, per source, the queue the next sweep would find.
//
// This exists because the sweep's own summary cannot tell two states apart: a
// run that asked nobody logs the same "fetched=0, stored=0" as a run with
// nothing to ask. The facts that separate them live in price_fetch_attempts,
// and until now reading them meant a psql session on the host — which is to
// say, an instance could sit with its whole catalogue backed off for a week
// and look healthy from every surface anyone actually consults.
//
// The counts come from the attempt log; skip_reason comes from the provider
// itself, so the answer is the sweep's own judgement rather than a second one
// computed here and free to drift from it.
func (h *Handler) GetSweepSchedule(ctx context.Context, req *connect.Request[apiv1.GetSweepScheduleRequest]) (*connect.Response[apiv1.GetSweepScheduleResponse], error) {
	providers, err := h.resolveProviders(ctx)
	if err != nil {
		return nil, err
	}

	sourceIDs := make([]string, 0, len(providers))
	for name := range providers {
		if want := req.Msg.GetSourceId(); want != "" && want != name {
			continue
		}
		sourceIDs = append(sourceIDs, name)
	}
	if len(sourceIDs) == 0 {
		return nil, connect.NewError(connect.CodeNotFound,
			fmt.Errorf("no price provider named %q", req.Msg.GetSourceId()))
	}
	slices.Sort(sourceIDs)

	now := time.Now()
	populations := make([]StalePricingOpts, 0, len(sourceIDs))
	for _, name := range sourceIDs {
		key, _, _ := sweepKey(providers[name])
		populations = append(populations, h.sweepPopulation(ctx, name, key, now))
	}
	schedules, err := h.store.SweepSchedule(ctx, SweepScheduleOpts{Sources: populations})
	if err != nil {
		return nil, toConnectError(err)
	}

	out := make([]*apiv1.SourceSchedule, 0, len(schedules))
	for _, sched := range schedules {
		item := &apiv1.SourceSchedule{
			SourceId:       sched.SourceID,
			DueNow:         sched.DueNow,
			Deferred:       sched.Deferred,
			NeverAttempted: sched.NeverAttempted,
			Unaskable:      sched.Unaskable,
			MaxMisses:      sched.MaxMisses,
		}
		if !sched.SoonestDue.IsZero() {
			item.SoonestDue = timestamppb.New(sched.SoonestDue)
		}
		if !sched.LatestDeferred.IsZero() {
			item.LatestDeferred = timestamppb.New(sched.LatestDeferred)
		}
		// Asked of the provider rather than inferred: "would this be skipped"
		// is a question only the provider can answer, and answering it here
		// from the counts would be a guess dressed as a fact.
		if keys, ok := providers[sched.SourceID]; ok {
			if _, reason, unusable := sweepKey(keys); unusable {
				item.SkipReason = &reason
			}
		}
		out = append(out, item)
	}

	return connect.NewResponse(&apiv1.GetSweepScheduleResponse{Sources: out}), nil
}

// PriceCoverage reports how current the prices of the configured sources are,
// from the attempt log. A source whose key was removed is not counted: nobody
// expects it to answer. Fresh is what a valuation calls fresh by default.
func (h *Handler) PriceCoverage(ctx context.Context) (*PriceCoverage, error) {
	providers, err := h.resolveProviders(ctx)
	if err != nil {
		return nil, err
	}
	return h.store.PriceCoverage(ctx, slices.Sorted(maps.Keys(providers)),
		scamfilter.QuarantineVerdicts(), time.Now().Add(-pricefresh.DefaultMaxAge))
}

// ResetSweepSchedule forgives the back-off accrued against the named sources.
//
// Validated against the resolved provider registry rather than applied blind:
// a typo in a source name would otherwise report a confident zero, which reads
// exactly like "the schedule was already clear" — the answer most likely to
// send an operator looking for the problem somewhere else.
//
// Admin-only: the back-off is shared by every holder of every asset it covers,
// and forgiving it re-spends the plan on what the sources kept refusing
// (personal-nywa). Nothing in-process calls it.
func (h *Handler) ResetSweepSchedule(ctx context.Context, req *connect.Request[apiv1.ResetSweepScheduleRequest]) (*connect.Response[apiv1.ResetSweepScheduleResponse], error) {
	if _, err := requireAdmin(ctx, "resetting the sweep schedule"); err != nil {
		return nil, err
	}

	want := req.Msg.GetSourceIds()
	if len(want) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("source_ids is required: name the sources to reset"))
	}

	providers, err := h.resolveProviders(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range want {
		if _, ok := providers[name]; !ok {
			return nil, connect.NewError(connect.CodeNotFound,
				fmt.Errorf("no price provider named %q", name))
		}
	}

	// One timestamp for the whole call, so every source freed by it becomes due
	// at the same instant rather than staggered by however long the loop took.
	at := time.Now()
	freed := make(map[string]uint32, len(want))
	for _, name := range want {
		n, err := h.store.ResetPriceAttempts(ctx, name, at)
		if err != nil {
			return nil, toConnectError(err)
		}
		freed[name] = uint32(n) // #nosec G115 -- rows freed for one source, bounded by the catalogue
		h.log.Info("sweep schedule reset", "provider", name, "assets_freed", n)
	}

	return connect.NewResponse(&apiv1.ResetSweepScheduleResponse{AssetsFreed: freed}), nil
}

// resolveProviders returns the price registry as the caller's credentials
// define it, falling back to the static one.
//
// Shared by the sweep and by GetSweepSchedule on purpose: a schedule computed
// against a different set of providers than the one that does the fetching
// would answer a question about an instance that does not exist.
func (h *Handler) resolveProviders(ctx context.Context) (map[string][]PriceProvider, error) {
	providers, err := h.providerKeys(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("resolve price providers: %w", err))
	}
	if len(providers) == 0 {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("no price providers configured"))
	}
	return providers, nil
}

// providerKeys returns the keys of the caller, or of unattended work when there is
// none.
func (h *Handler) providerKeys(ctx context.Context) (map[string][]PriceProvider, error) {
	userID := ""
	if user, ok := middleware.UserFromContext(ctx); ok {
		userID = user.ID
	}
	return h.providerKeysOf(ctx, userID)
}

// providerKeysOf returns each slug's keys in the order they are tried, for a user
// or, with no userID, for unattended work. The static registry holds one key per
// slug and is everybody's.
func (h *Handler) providerKeysOf(ctx context.Context, userID string) (map[string][]PriceProvider, error) {
	if h.providerSource == nil {
		keys := make(map[string][]PriceProvider, len(h.providers))
		for name, p := range h.providers {
			keys[name] = []PriceProvider{p}
		}
		return keys, nil
	}
	return h.providerSource.PriceProvidersFor(ctx, userID)
}

// keyTurn is one key's place in a fetch: index within its source's keys, and
// whether no key comes after it.
type keyTurn struct {
	name     string
	provider PriceProvider
	index    int
	last     bool
}

// keyTurns lays every source's keys out in the order they are tried: sources
// in order, each source's keys in the order they were resolved.
func keyTurns(order []string, providers map[string][]PriceProvider) []keyTurn {
	var out []keyTurn
	for _, name := range order {
		keys := providers[name]
		for i, p := range keys {
			out = append(out, keyTurn{name: name, provider: p, index: i, last: i == len(keys)-1})
		}
	}
	return out
}

// sweepOrder is the order sources run in one fetch: unmetered sources first,
// then plan-metered ones, each group by name. A metered source skips assets
// another source quoted recently (coveredElsewhere), so running it after the
// free sources lets it see this run's quotes instead of depending on which
// source map iteration happened to reach first. Metered is planSweep's verdict
// for the key the sweep would ask, the same one that decides whether it yields.
func (h *Handler) sweepOrder(providers map[string][]PriceProvider, now time.Time) []string {
	order := make([]string, 0, len(providers))
	metered := make(map[string]bool, len(providers))
	for name, keys := range providers {
		order = append(order, name)
		if key, _, _ := sweepKey(keys); key != nil {
			metered[name] = h.planSweep(name, key, now, now, nil).metered
		}
	}
	slices.SortFunc(order, func(a, b string) int {
		if metered[a] != metered[b] {
			if metered[a] {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	})
	return order
}

// sweepKey is the key an unattended sweep asks first: the first whose
// credential can carry background work. With every key unusable it is the last
// one, with its reason.
func sweepKey(keys []PriceProvider) (p PriceProvider, reason string, unusable bool) {
	for _, p = range keys {
		hp, ok := p.(HealthReportingProvider)
		if !ok {
			return p, "", false
		}
		if reason, unusable = hp.Unusable(); !unusable {
			return p, "", false
		}
	}
	return p, reason, unusable
}

// deferUnasked keeps assets the sweep selected for a source and did not ask
// about out of that source's selection for unaskedRetry.
//
// Nothing is written to the attempt log for them: no request was made, and a
// row there would turn "never asked" into "asked, no quote" for every reader
// of it. Without some record, though, the asset keeps its place at the head of
// the queue and a budgeted selection spends its limit on it every sweep.
// Best-effort, like recordAttempts.
func (h *Handler) deferUnasked(ctx context.Context, at time.Time, sourceID string, assets []*entity.Asset) {
	if len(assets) == 0 {
		return
	}
	ids := make([]string, 0, len(assets))
	for _, a := range assets {
		ids = append(ids, a.ID)
	}
	err := h.store.DeferUnaskedPricing(ctx, DeferUnaskedOpts{
		SourceID: sourceID,
		At:       at,
		Retry:    unaskedRetry,
		AssetIDs: ids,
	})
	if h.log == nil {
		return
	}
	if err != nil {
		h.log.Warn("defer unasked pricing targets failed", "source", sourceID, "error", err)
		return
	}
	h.log.Info("price sweep: selected but not asked, deferred", "provider", sourceID,
		"count", len(ids), "until", at.Add(unaskedRetry).Format(time.RFC3339))
}

// partition splits assets into those keep accepts and the rest, both in order.
func partition(assets []*entity.Asset, keep func(*entity.Asset) bool) (kept, dropped []*entity.Asset) {
	for _, a := range assets {
		if keep(a) {
			kept = append(kept, a)
		} else {
			dropped = append(dropped, a)
		}
	}
	return kept, dropped
}

// notIn returns the assets absent from subset, in order.
func notIn(assets, subset []*entity.Asset) []*entity.Asset {
	in := make(map[string]bool, len(subset))
	for _, a := range subset {
		in[a.ID] = true
	}
	_, out := partition(assets, func(a *entity.Asset) bool { return in[a.ID] })
	return out
}

// pricedAmong returns the assets some result prices, in order.
func pricedAmong(assets []*entity.Asset, results []entity.StoredPrice) []*entity.Asset {
	got := make(map[string]bool, len(results))
	for i := range results {
		got[results[i].AssetID] = true
	}
	kept, _ := partition(assets, func(a *entity.Asset) bool { return got[a.ID] })
	return kept
}

// recordAttempts marks what was asked of a source and what came back, so the
// next sweep can skip what is still fresh and back off from what the provider
// does not price. Best-effort: failing to record costs the next sweep a
// repeated request, which is not worth failing the whole fetch over.
func (h *Handler) recordAttempts(ctx context.Context, at time.Time, sourceID string, asked []*entity.Asset, got []entity.StoredPrice) {
	priced := make(map[string]bool, len(got))
	for i := range got {
		priced[got[i].AssetID] = true
	}

	opts := RecordAttemptsOpts{
		SourceID:   sourceID,
		At:         at,
		TTL:        priceTTL,
		MaxBackoff: missBackoffCap,
	}
	for _, a := range asked {
		if priced[a.ID] {
			opts.Priced = append(opts.Priced, a.ID)
		} else {
			opts.Missed = append(opts.Missed, a.ID)
		}
	}

	if err := h.store.RecordPriceAttempts(ctx, opts); err != nil && h.log != nil {
		h.log.Warn("record price attempts failed", "source", sourceID, "error", err)
	}
}

// toConnectError converts store errors to Connect errors.
func toConnectError(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	if errors.Is(err, store.ErrInvalidArgument) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	if errors.Is(err, store.ErrConstraint) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// Conversion helpers

func assetFromProto(p *apiv1.Asset) *entity.Asset {
	return &entity.Asset{
		ID:     p.Id,
		Name:   p.Name,
		Symbol: p.GetSymbol(),
		Type:   entity.AssetType(p.Type),
		Market: p.GetMarket(),
		Quote:  p.GetQuote(),
		Tags:   p.Tags,
	}
}

func assetToProto(e *entity.Asset) *apiv1.Asset {
	out := &apiv1.Asset{
		Id:              e.ID,
		Name:            e.Name,
		Symbol:          optionalString(e.Symbol),
		Type:            apiv1.AssetType(e.Type),
		Market:          optionalString(e.Market),
		Quote:           optionalString(e.Quote),
		Tags:            e.Tags,
		IdentityVerdict: optionalString(e.IdentityVerdict),
		VerdictSource:   optionalString(e.VerdictSource),
		IdentityScore:   e.IdentityScore,
		IdentitySignals: e.IdentitySignals,
		CreatedAt:       timestamppb.New(e.CreatedAt),
		UpdatedAt:       timestamppb.New(e.UpdatedAt),
	}
	if e.VerdictSetAt != nil {
		out.VerdictSetAt = timestamppb.New(*e.VerdictSetAt)
	}
	// Nil means "not loaded" on every path but GetAsset and ListAssets with
	// ref_sources, and an empty list on the wire cannot say which it is — so an
	// unloaded field stays absent rather than becoming a claim that the asset
	// has no bindings.
	for _, ref := range e.ExternalRefs {
		out.ExternalRefs = append(out.ExternalRefs, &apiv1.AssetExternalRef{
			Id:        ref.ID,
			AssetId:   ref.AssetID,
			Source:    ref.Source,
			Ref:       ref.Ref,
			Origin:    ref.Origin,
			CreatedAt: timestamppb.New(ref.CreatedAt),
		})
	}
	// Same "nil means not loaded" contract as the bindings above.
	for _, f := range e.RiskFlags {
		out.RiskFlags = append(out.RiskFlags, riskFlagToProto(&f))
	}
	out.UnderlyingAssetId = optionalString(e.UnderlyingAssetID)
	out.Underlying = linkedAssetToProto(e.Underlying)
	for _, m := range e.Members {
		out.Members = append(out.Members, linkedAssetToProto(m))
	}
	return out
}

func linkedAssetToProto(e *entity.Asset) *apiv1.LinkedAsset {
	if e == nil {
		return nil
	}
	return &apiv1.LinkedAsset{
		Id:              e.ID,
		Name:            e.Name,
		Type:            apiv1.AssetType(e.Type),
		Symbol:          e.Symbol,
		Market:          e.Market,
		IdentityVerdict: e.IdentityVerdict,
	}
}

func riskFlagToProto(f *entity.AssetRiskFlag) *apiv1.AssetRiskFlag {
	out := &apiv1.AssetRiskFlag{
		Id:         f.ID,
		AssetId:    f.AssetID,
		Kind:       f.Kind,
		Note:       optionalString(f.Note),
		ActionHint: optionalString(f.ActionHint),
		SetBy:      optionalString(f.SetBy),
		CreatedAt:  timestamppb.New(f.CreatedAt),
	}
	if f.ReviewAt != nil {
		out.ReviewAt = timestamppb.New(*f.ReviewAt)
	}
	return out
}

// optionalString maps "" to an absent proto optional field.
func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// parseDecimal parses a plain decimal price amount. Empty is treated as unset
// (zero); a non-empty but malformed or out-of-bound value is an error.
func parseDecimal(s string) (decimal.Decimal, error) {
	if s == "" {
		return decimal.Zero, nil
	}
	return amount.Parse(s)
}

// parseNullDecimal converts an optional proto string into a NullDecimal. A nil pointer
// is a valid absent value; a non-nil but malformed or out-of-bound value is an error.
func parseNullDecimal(s *string) (decimal.NullDecimal, error) {
	if s == nil {
		return decimal.NullDecimal{}, nil
	}
	d, err := amount.Parse(*s)
	if err != nil {
		return decimal.NullDecimal{}, err
	}
	return decimal.NullDecimal{Decimal: d, Valid: true}, nil
}

// nullDecimalToProto converts a NullDecimal into an optional proto string.
func nullDecimalToProto(d decimal.NullDecimal) *string {
	if !d.Valid {
		return nil
	}
	s := d.Decimal.String()
	return &s
}

func priceFromProto(p *apiv1.Price) (*entity.StoredPrice, error) {
	if err := amount.CheckDecimals(p.Decimals); err != nil {
		return nil, err
	}
	last, err := parseDecimal(p.Last)
	if err != nil {
		return nil, fmt.Errorf("invalid last %q: %w", p.Last, err)
	}
	open, err := parseNullDecimal(p.Open)
	if err != nil {
		return nil, fmt.Errorf("invalid open: %w", err)
	}
	high, err := parseNullDecimal(p.High)
	if err != nil {
		return nil, fmt.Errorf("invalid high: %w", err)
	}
	low, err := parseNullDecimal(p.Low)
	if err != nil {
		return nil, fmt.Errorf("invalid low: %w", err)
	}
	closeVal, err := parseNullDecimal(p.Close)
	if err != nil {
		return nil, fmt.Errorf("invalid close: %w", err)
	}
	volume, err := parseNullDecimal(p.Volume)
	if err != nil {
		return nil, fmt.Errorf("invalid volume: %w", err)
	}
	marketCap, err := parseNullDecimal(p.MarketCap)
	if err != nil {
		return nil, fmt.Errorf("invalid market_cap: %w", err)
	}

	price := &entity.StoredPrice{
		ID:          p.Id,
		SourceID:    p.SourceId,
		AssetID:     p.AssetId,
		BaseAssetID: p.BaseAssetId,
		Interval:    p.Interval,
		Decimals:    p.Decimals,
		Last:        last,
		Open:        open,
		High:        high,
		Low:         low,
		Close:       closeVal,
		Volume:      volume,
		MarketCap:   marketCap,
	}
	if p.Timestamp != nil {
		price.Timestamp = p.Timestamp.AsTime()
	}
	return price, nil
}

func priceToProto(e *entity.StoredPrice) *apiv1.Price {
	return &apiv1.Price{
		Id:          e.ID,
		SourceId:    e.SourceID,
		AssetId:     e.AssetID,
		BaseAssetId: e.BaseAssetID,
		Interval:    e.Interval,
		Decimals:    e.Decimals,
		Last:        e.Last.String(),
		Open:        nullDecimalToProto(e.Open),
		High:        nullDecimalToProto(e.High),
		Low:         nullDecimalToProto(e.Low),
		Close:       nullDecimalToProto(e.Close),
		Volume:      nullDecimalToProto(e.Volume),
		MarketCap:   nullDecimalToProto(e.MarketCap),
		Timestamp:   timestamppb.New(e.Timestamp),
	}
}
