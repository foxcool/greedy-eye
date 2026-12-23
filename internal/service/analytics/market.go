package analytics

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/quoting"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/foxcool/greedy-eye/internal/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// marketTopN is how many coins the market map draws. One source page holds
	// up to 250 at the same cost, so the bound is legibility: past about a
	// hundred tiles the tail is slivers nobody can read or click.
	marketTopN = 100
	// marketTTL is how long one ranking read serves every caller when the map
	// reads the source itself. The colors are 24h/7d/30d changes, which half an
	// hour does not move visibly.
	marketTTL = 30 * time.Minute
	// marketQuote is the only currency the map is quoted in. The source prices
	// one currency per request; a cache per display currency would multiply the
	// spend.
	marketQuote = "USD"
	// marketSource is whose snapshot the map draws: the one source that ranks.
	marketSource = entity.SourceCoinGecko
)

// MarketRankingSource resolves the rankers a caller may read, in the order to
// try them. Satisfied by the credentials resolver.
type MarketRankingSource interface {
	MarketRankersFor(ctx context.Context, userID string) ([]entity.MarketRanker, error)
}

// MarketSnapshotStore keeps the last ranking across restarts. Satisfied by
// postgres.MarketDataStore.
type MarketSnapshotStore interface {
	GetMarketSnapshot(ctx context.Context, source string) (*entity.MarketSnapshot, error)
	SaveMarketSnapshot(ctx context.Context, s entity.MarketSnapshot) error
}

// marketCache holds the last ranking this process read from the source.
type marketCache struct {
	mu   sync.Mutex
	last *entity.MarketSnapshot // nil until the first successful read
	now  func() time.Time
}

// WithMarketSnapshots returns a new Handler that keeps the ranking in s. With
// swept the price sweep refreshes it and the map only reads it, whatever its
// age; otherwise the map reads the source when the snapshot is older than
// marketTTL.
func (h *Handler) WithMarketSnapshots(s MarketSnapshotStore, swept bool) *Handler {
	copied := *h
	copied.snapshots, copied.swept = s, swept
	return &copied
}

// WithMarketRankingSource returns a new Handler that serves scope MARKET from
// the rankings src resolves. Without it the scope stays Unimplemented.
func (h *Handler) WithMarketRankingSource(src MarketRankingSource) *Handler {
	copied := *h
	copied.rankings = src
	return &copied
}

// marketHeatmap draws the top of the crypto market by capitalisation rank:
// size is capitalisation or 24h volume, color the change over the window.
// It writes no catalogue rows.
func (h *Handler) marketHeatmap(ctx context.Context, msg *apiv1.GetHeatmapRequest) (*connect.Response[apiv1.GetHeatmapResponse], error) {
	if h.rankings == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market ranking source not configured"))
	}
	if err := validateMarketRequest(msg); err != nil {
		return nil, err
	}
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	quoteAssetID, err := quoting.ResolveQuote(ctx, h.mdClient, marketQuote)
	if err != nil {
		return nil, err
	}
	if msg.QuoteAssetId != "" {
		asked, err := quoting.ResolveQuote(ctx, h.mdClient, msg.QuoteAssetId)
		if err != nil {
			return nil, err
		}
		if asked != quoteAssetID { // told so, rather than given USD under another name
			return nil, connect.NewError(connect.CodeInvalidArgument,
				errors.New("scope MARKET is quoted in USD only"))
		}
	}

	read, ranker, empty, err := h.readRanking(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if read == nil {
		return connect.NewResponse(&apiv1.GetHeatmapResponse{
			QuoteAssetId: quoteAssetID,
			CalculatedAt: timestamppb.New(time.Now()),
			Source:       marketSource,
			EmptyReason:  empty,
		}), nil
	}
	held, err := h.heldCoins(ctx, ranker)
	if err != nil {
		return nil, err
	}

	nodes := make([]*apiv1.HeatmapNode, 0, len(read.Coins))
	for _, coin := range read.Coins {
		color := 0.0 // no history: flat, as on the holdings maps
		if ch := windowChange(coin, msg.Window); ch != nil {
			color = *ch
		}
		label := coin.Symbol
		if label == "" {
			label = coin.Name
		}
		assetID, isHeld := held[coin.CoinID]
		node := &apiv1.HeatmapNode{
			Id:         read.Source + ":" + coin.CoinID,
			Label:      label,
			Size:       sizeOf(coin, msg.SizeMetric),
			ColorValue: color,
			Price:      proto.Float64(coin.Price),
			AssetId:    assetID,
			Rank:       proto.Int32(int32(coin.Rank)), // #nosec G115 -- RankedCoin.Rank fits int32 by contract; the adapter drops the rest
			Held:       isHeld,
		}
		if !coin.ReadAt.IsZero() {
			node.ReadAt = timestamppb.New(coin.ReadAt)
		}
		nodes = append(nodes, node)

	}

	return connect.NewResponse(&apiv1.GetHeatmapResponse{
		Nodes:        nodes,
		QuoteAssetId: quoteAssetID,
		CalculatedAt: timestamppb.New(time.Now()),
		SourceReadAt: timestamppb.New(read.ReadAt),
		Source:       read.Source,

		MembershipReadAt: timestamppb.New(read.RankedAt),
	}), nil
}

// validateMarketRequest refuses the metrics and grouping scope MARKET does not
// draw.
func validateMarketRequest(msg *apiv1.GetHeatmapRequest) error {
	if msg.ScopeId != "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("scope_id must be empty for scope MARKET"))
	}
	switch msg.SizeMetric {
	case apiv1.HeatmapSizeMetric_HEATMAP_SIZE_METRIC_UNSPECIFIED,
		apiv1.HeatmapSizeMetric_HEATMAP_SIZE_METRIC_MARKET_CAP,
		apiv1.HeatmapSizeMetric_HEATMAP_SIZE_METRIC_VOLUME:
	default:
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("size metric %s does not apply to scope %s", msg.SizeMetric, msg.Scope))
	}
	switch msg.ColorMetric {
	case apiv1.HeatmapColorMetric_HEATMAP_COLOR_METRIC_UNSPECIFIED, apiv1.HeatmapColorMetric_HEATMAP_COLOR_METRIC_CHANGE_PCT:
	default:
		return connect.NewError(connect.CodeUnimplemented,
			fmt.Errorf("color metric %s is not implemented yet", msg.ColorMetric))
	}
	if msg.GroupBy != apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_UNSPECIFIED {
		return connect.NewError(connect.CodeUnimplemented,
			fmt.Errorf("grouping by %s is not implemented for scope MARKET", msg.GroupBy))
	}
	return nil
}

// sizeOf is a coin's tile size under a metric validateMarketRequest accepted.
func sizeOf(coin entity.RankedCoin, metric apiv1.HeatmapSizeMetric) float64 {
	if metric == apiv1.HeatmapSizeMetric_HEATMAP_SIZE_METRIC_VOLUME {
		return coin.Volume24h
	}
	return coin.MarketCap
}

// readRanking returns the ranking to draw and the ranker that names its coins.
// It is nil, with the reason, when the sweep keeps the ranking and there is no
// usable one yet: a map with nothing to draw, not an outage, and no reason to ask
// the source.
//
// Rankers are resolved first, so a kept ranking serves only a caller who could
// have read it.
func (h *Handler) readRanking(ctx context.Context, userID string) (*entity.MarketSnapshot, entity.MarketRanker, apiv1.MarketMapEmptyReason, error) {
	rankers, err := h.rankings.MarketRankersFor(ctx, userID)
	if err != nil {
		return nil, nil, 0, connect.NewError(connect.CodeInternal, fmt.Errorf("resolve market rankers: %w", err))
	}
	if len(rankers) == 0 {
		return nil, nil, 0, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("no market data provider can rank the market"))
	}
	if h.swept {
		kept, empty, err := h.storedRanking(ctx)
		if err != nil {
			return nil, nil, 0, connect.NewError(connect.CodeInternal, err)
		}
		return kept, rankers[0], empty, nil
	}
	read, err := h.refreshRanking(ctx, rankers)
	return read, rankers[0], 0, err
}

// refreshRanking serves the newest ranking this process or the store holds,
// reading the source when it is older than marketTTL. The read runs under the
// lock, so a cold burst costs one. Keys are tried in order and only a refused
// key moves on. A failure is not remembered: the last ranking is served with its
// own time and the next request asks again.
func (h *Handler) refreshRanking(ctx context.Context, rankers []entity.MarketRanker) (*entity.MarketSnapshot, error) {
	cache := h.market
	cache.mu.Lock()
	defer cache.mu.Unlock()
	fresh := func() bool { return cache.last != nil && cache.now().Sub(cache.last.ReadAt) < marketTTL }
	if fresh() {
		return cache.last, nil
	}
	stored, _, err := h.storedRanking(ctx)
	if err != nil {
		h.log.WarnContext(ctx, "heatmap: stored ranking not read", "error", err)
	}
	if stored != nil && (cache.last == nil || stored.ReadAt.After(cache.last.ReadAt)) {
		cache.last = stored
	}
	if fresh() {
		return cache.last, nil
	}

	var errs []error
	for _, ranker := range rankers {
		ranking, err := ranker.TopByMarketCap(ctx, marketTopN)
		if err == nil && len(ranking.Coins) == 0 {
			err = errors.New("the source returned an empty ranking")
		}
		if err == nil {
			if ranking.ReadAt.IsZero() {
				ranking.ReadAt = cache.now() // undated would never count as fresh
			}
			read := entity.NewMarketSnapshot(ranking)
			cache.last = &read
			if h.snapshots != nil {
				if err := h.snapshots.SaveMarketSnapshot(ctx, read); err != nil {
					h.log.WarnContext(ctx, "heatmap: ranking not saved", "error", err)
				}
			}
			return cache.last, nil
		}
		errs = append(errs, err)
		if !spend.KeyRefused(err) {
			break
		}
	}
	err = errors.Join(errs...)
	h.log.WarnContext(ctx, "heatmap: market ranking unavailable", "error", err)
	if cache.last != nil {
		return cache.last, nil
	}
	return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("read market ranking: %w", err))
}

// storedRanking returns the stored ranking, or nil and the reason when there is
// none that can be drawn.
func (h *Handler) storedRanking(ctx context.Context) (*entity.MarketSnapshot, apiv1.MarketMapEmptyReason, error) {
	const notReadYet = apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_NOT_READ_YET
	if h.snapshots == nil {
		return nil, notReadYet, nil
	}
	s, err := h.snapshots.GetMarketSnapshot(ctx, marketSource)
	var none *entity.NoRankingError
	switch {
	case errors.As(err, &none):
		switch none.Failure {
		case entity.RankingRefused:
			return nil, apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_SOURCE_REFUSED, nil
		case entity.RankingFailed:
			return nil, apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_SOURCE_FAILED, nil
		}
		return nil, notReadYet, nil
	case errors.Is(err, store.ErrCorrupt):
		h.log.WarnContext(ctx, "heatmap: stored ranking is unusable", "error", err)
		return nil, apiv1.MarketMapEmptyReason_MARKET_MAP_EMPTY_REASON_STORED_UNREADABLE, nil
	case err != nil:
		return nil, 0, fmt.Errorf("read stored ranking: %w", err)
	}
	return s, 0, nil
}

// heldCoins maps each ranked coin the caller holds to the asset that links to
// its card. It reads the same holdings scope BALANCE draws, and recognises an
// asset only under the identity the ranker prices it by, so a contract row
// carrying a famous ticker never marks the real coin. When two catalogue rows
// are the same coin the lowest id wins, so the link is stable between draws.
func (h *Handler) heldCoins(ctx context.Context, ranker entity.MarketRanker) (map[string]string, error) {
	holdings, err := h.holdings(ctx, &apiv1.ListHoldingsRequest{OmitExcludedFromTotals: true})
	if err != nil {
		return nil, err
	}
	var ids []string
	listed := map[string]bool{}
	for _, hld := range holdings {
		if !listed[hld.AssetID] {
			listed[hld.AssetID] = true
			ids = append(ids, hld.AssetID)
		}
	}
	held := map[string]string{}
	err = h.eachAsset(ctx, ids, func(a *apiv1.Asset) {
		asset := &entity.Asset{Symbol: a.GetSymbol(), Market: a.GetMarket()}
		for _, r := range a.GetExternalRefs() {
			asset.ExternalRefs = append(asset.ExternalRefs, entity.AssetExternalRef{Source: r.GetSource(), Ref: r.GetRef()})
		}
		coinID, ok := ranker.RankedCoinID(asset)
		if !ok {
			return
		}
		if prev, found := held[coinID]; !found || a.GetId() < prev {
			held[coinID] = a.GetId()
		}
	}, entity.CoinIDSources...)
	if err != nil {
		return nil, err
	}
	return held, nil
}

// windowChange picks the change the request's window asks for.
func windowChange(c entity.RankedCoin, w apiv1.HeatmapWindow) *float64 {
	switch w {
	case apiv1.HeatmapWindow_HEATMAP_WINDOW_7D:
		return c.Change7d
	case apiv1.HeatmapWindow_HEATMAP_WINDOW_30D:
		return c.Change30d
	default:
		return c.Change24h
	}
}
