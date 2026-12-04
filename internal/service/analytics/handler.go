package analytics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/foxcool/greedy-eye/internal/quoting"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// holdingsPageSize is how many holdings one ListHoldings round trip asks for.
// It is a batch size, not a limit: holdings keeps following the cursor until
// the portfolio service runs out, the same as portfolio's allHoldings. A cap
// here would drop the tail of a large portfolio from the map while the total
// still counted it.
const holdingsPageSize = 1000

// unassignedGroupID labels holdings whose account belongs to no portfolio
// when grouping a balance heatmap by portfolio.
const unassignedGroupID = "unassigned"

// Handler implements apiv1connect.AnalyticsServiceHandler.
type Handler struct {
	apiv1connect.UnimplementedAnalyticsServiceHandler
	pfClient  PortfolioClient
	mdClient  MarketDataClient         // optional; nil if not configured
	setClient pricefresh.SettingReader // optional; nil means valuation defaults
	rankings  MarketRankingSource      // optional; nil leaves scope MARKET unimplemented
	market    *marketCache             // shared by clones: the cache outlives any one builder step
	log       *slog.Logger
	news      NewsStore  // optional; nil means the news RPCs are Unimplemented
	feeds     FeedReader // optional; reads sources for IngestNews
	now       func() time.Time

	holdingsPageSize int32 // batch size of the holdings read; tests shrink it
}

func NewHandler(pc PortfolioClient, log *slog.Logger) *Handler {
	return &Handler{
		pfClient: pc, log: log, now: time.Now, holdingsPageSize: holdingsPageSize,
		market: &marketCache{now: time.Now},
	}
}

// WithMarketDataClient returns a new Handler with the MarketData client injected.
func (h *Handler) WithMarketDataClient(mc MarketDataClient) *Handler {
	copied := *h
	copied.mdClient = mc
	return &copied
}

// WithSettingsClient returns a new Handler that reads valuation rules from the
// caller's settings, so a map and a total answer under the same rules. Without
// it the built-in defaults apply.
func (h *Handler) WithSettingsClient(sc pricefresh.SettingReader) *Handler {
	copied := *h
	copied.setClient = sc
	return &copied
}

func (h *Handler) GetHeatmap(ctx context.Context, req *connect.Request[apiv1.GetHeatmapRequest]) (*connect.Response[apiv1.GetHeatmapResponse], error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}

	switch req.Msg.Scope {
	case apiv1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO, apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE:
		return h.heatmap(ctx, req.Msg)
	case apiv1.HeatmapScope_HEATMAP_SCOPE_MARKET:
		return h.marketHeatmap(ctx, req.Msg)
	case apiv1.HeatmapScope_HEATMAP_SCOPE_UNSPECIFIED:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("scope is required"))
	default:
		return nil, connect.NewError(connect.CodeUnimplemented,
			fmt.Errorf("scope %s is not implemented yet", req.Msg.Scope))
	}
}

// heatmap serves both holding-backed scopes: PORTFOLIO (one portfolio) and
// BALANCE (all caller's holdings across portfolios).
func (h *Handler) heatmap(ctx context.Context, msg *apiv1.GetHeatmapRequest) (*connect.Response[apiv1.GetHeatmapResponse], error) {
	switch msg.SizeMetric {
	case apiv1.HeatmapSizeMetric_HEATMAP_SIZE_METRIC_UNSPECIFIED, apiv1.HeatmapSizeMetric_HEATMAP_SIZE_METRIC_VALUE:
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("size metric %s does not apply to scope %s", msg.SizeMetric, msg.Scope))
	}

	switch msg.ColorMetric {
	case apiv1.HeatmapColorMetric_HEATMAP_COLOR_METRIC_UNSPECIFIED, apiv1.HeatmapColorMetric_HEATMAP_COLOR_METRIC_CHANGE_PCT:
	default:
		return nil, connect.NewError(connect.CodeUnimplemented,
			fmt.Errorf("color metric %s is not implemented yet", msg.ColorMetric))
	}

	isBalance := msg.Scope == apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE

	switch msg.GroupBy {
	case apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_UNSPECIFIED, apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT:
	case apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_PORTFOLIO:
		if !isBalance {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				errors.New("grouping by portfolio only applies to scope BALANCE"))
		}
	default:
		return nil, connect.NewError(connect.CodeUnimplemented,
			fmt.Errorf("grouping by %s is not implemented yet", msg.GroupBy))
	}

	// Scope resolution: which holdings. Who may see them is the portfolio
	// service's call: it scopes the list to the caller and refuses a foreign
	// portfolio as not found.
	listReq := &apiv1.ListHoldingsRequest{}
	// An admin may draw a portfolio they do not own; see ownerPositions.
	foreignPortfolio := false
	if isBalance {
		if msg.ScopeId != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("scope_id must be empty for scope BALANCE"))
		}
		if _, ok := middleware.UserFromContext(ctx); !ok {
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
		}
		// BALANCE crosses portfolios, so a portfolio its owner flagged out of
		// totals (a paper model) must not add to it. PORTFOLIO scope names one
		// portfolio and values it in full.
		listReq.OmitExcludedFromTotals = true
	} else {
		if msg.ScopeId == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("scope_id (portfolio id) is required"))
		}
		// Read first so a missing or foreign portfolio is NotFound, not an
		// empty map.
		p, err := h.pfClient.GetPortfolio(ctx, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: msg.ScopeId}))
		if err != nil {
			return nil, err
		}
		listReq.PortfolioId = &msg.ScopeId
		if caller, ok := middleware.UserFromContext(ctx); !ok || caller.ID != p.Msg.UserId {
			foreignPortfolio = true
		}
	}

	// One read of the valuation policy, used for both the currency the map is
	// drawn in and the freshness rule below: the heatmap and the total must
	// answer under the same statement about how this instance reports money.
	valuation := pricefresh.PolicyFrom(ctx, h.setClient, h.log)

	quoteAssetID := msg.QuoteAssetId
	if quoteAssetID == "" {
		quoteAssetID = valuation.QuoteAsset()
	}
	// Resolved once, before any asset is priced. See quoting.ResolveQuote.
	quoteAssetID, err := quoting.ResolveQuote(ctx, h.mdClient, quoteAssetID)
	if err != nil {
		return nil, err
	}
	from := time.Now().Add(-windowDuration(msg.Window))

	holdings, err := h.holdings(ctx, listReq)
	if err != nil {
		return nil, err
	}

	// Aggregate holding values per leaf. Leaves are per asset when flat,
	// per (group, asset) when grouped.
	grouped := msg.GroupBy != apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_UNSPECIFIED
	type leafKey struct{ groupID, assetID string }
	values := map[leafKey]decimal.Decimal{}
	accountPortfolios := map[string]string{} // accountID → its portfolio id (for group_by=portfolio)

	coverage := &apiv1.ValuationCoverage{}
	var unpriced []*apiv1.UnpricedHolding
	// The oldest amount behind a tile dates the whole map, the same way it dates
	// a total: fresh prices over week-old quantities still draw last week.
	// Synced rows only, for the reason spelled out in CalculatePortfolioValue:
	// a manual amount has no sweep behind it, so its age is not a symptom and
	// would pin this date permanently.
	var oldestAmount time.Time
	// And the same for the price axis: a tile drawn from a quote that outlived
	// its market looks exactly like one drawn from this morning's print.
	// Fresh quotes only, matching CalculatePortfolioValue — a quote past the
	// policy is one nothing refreshes any more, and letting it date the map
	// freezes the field on the position that stopped being covered. Stale rows
	// stay on the map and are counted in StaleCount instead.
	var oldestQuote time.Time

	drawnAt := time.Now()
	var breadth breadthTally

	// Every asset is priced before any holding is valued: one market-data read
	// per set, not one per holding. See priceAssets.
	var assetIDs []string
	seen := map[string]bool{}
	for _, hld := range holdings {
		if !seen[hld.AssetID] {
			seen[hld.AssetID] = true
			assetIDs = append(assetIDs, hld.AssetID)
		}
	}
	positions, err := h.ownerPositions(ctx, isBalance || foreignPortfolio, holdings)
	if err != nil {
		return nil, err
	}
	assets, err := h.priceAssets(ctx, assetIDs, quoteAssetID, from, positions)
	if err != nil {
		return nil, err
	}
	for _, ap := range assets {
		ap.stale = ap.priced && valuation.StaleAt(ap.quotedAt, drawnAt)
	}

	for _, hld := range holdings {
		ap := assets[hld.AssetID]
		if !ap.priced {
			// No usable price: the holding draws no node at all, so say so. On a
			// map an omission is invisible in a way it is not in a total — there
			// is no zero-sized rectangle to notice.
			coverage.UnpricedCount++
			if len(unpriced) >= maxUnpricedDisclosed {
				coverage.UnpricedTruncated = true
			} else {
				unpriced = append(unpriced, &apiv1.UnpricedHolding{
					HoldingId: hld.ID,
					AssetId:   hld.AssetID,
					// The label is already resolved for the map; when the asset
					// lookup failed it is the id, which still identifies the row.
					Symbol: ap.label,
					Reason: ap.reason,
				})
			}
			continue
		}
		coverage.PricedCount++
		if hld.DatesAmounts() {
			oldestAmount = olderOf(oldestAmount, hld.UpdatedAt)
		}
		// Counted per holding even though pricing is cached per asset: the
		// question is how many POSITIONS on this map rest on a quote that may no
		// longer be a price, and two positions in one dead security are two.
		// A stale quote does not date the map; see oldestQuote.
		if ap.stale {
			coverage.StaleCount++
		} else {
			oldestQuote = olderOf(oldestQuote, ap.quotedAt)
		}
		key := leafKey{assetID: hld.AssetID}
		if grouped {
			key.groupID, err = h.groupID(ctx, msg.GroupBy, hld, accountPortfolios)
			if err != nil {
				return nil, err
			}
		}
		holdingValue := hld.Amount.Shift(-entity.DecI32(hld.Decimals)).Mul(ap.unit)
		values[key] = values[key].Add(holdingValue)
		breadth.addHolding(ap, holdingValue)
	}

	var nodes []*apiv1.HeatmapNode
	for key, value := range values {
		ap := assets[key.assetID]
		id, parent := key.assetID, ""
		if grouped {
			id = key.groupID + ":" + key.assetID
			parent = key.groupID
		}
		price := ap.unit.InexactFloat64()
		nodes = append(nodes, &apiv1.HeatmapNode{
			Id:         id,
			Label:      ap.label,
			ParentId:   parent,
			Size:       value.InexactFloat64(),
			ColorValue: ap.changePct,
			Price:      &price,
			AssetId:    key.assetID,
		})
		breadth.addLeaf(nodes[len(nodes)-1], ap)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Size > nodes[j].Size })

	if grouped {
		groups, err := h.groupNodes(ctx, msg.GroupBy, nodes)
		if err != nil {
			return nil, err
		}
		nodes = append(groups, nodes...)
	}

	h.sharpenUnpriced(ctx, unpriced)
	coverage.Unpriced = unpriced
	if !oldestAmount.IsZero() {
		coverage.AmountsAsOf = timestamppb.New(oldestAmount)
	}
	if !oldestQuote.IsZero() {
		coverage.PricesAsOf = timestamppb.New(oldestQuote)
	}

	return connect.NewResponse(&apiv1.GetHeatmapResponse{
		Nodes:        nodes,
		QuoteAssetId: quoteAssetID,
		CalculatedAt: timestamppb.New(time.Now()),
		Coverage:     coverage,
		Breadth:      breadth.result(coverage),
	}), nil
}

// holdings reads every non-excluded holding scope selects.
// The RPC pages and does not filter exclusions, so both happen here: a wallet
// full of quarantined tokens must not crowd real positions off the first page.
func (h *Handler) holdings(ctx context.Context, scope *apiv1.ListHoldingsRequest) ([]*entity.Holding, error) {
	req := proto.CloneOf(scope)
	pageSize := h.holdingsPageSize
	req.PageSize = &pageSize
	var out []*entity.Holding
	for {
		resp, err := h.pfClient.ListHoldings(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		for _, ph := range resp.Msg.Holdings {
			if ph.Excluded {
				continue
			}
			hld, err := holdingFromProto(ph)
			if err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
			out = append(out, hld)
		}
		// An empty page guards against a server that repeats its cursor.
		next := resp.Msg.NextPageToken
		if next == "" || len(resp.Msg.Holdings) == 0 {
			return out, nil
		}
		req.PageToken = &next
	}
}

// ownerPositions is how much of each asset the owner holds across every
// account, the quantity the market-depth gate weighs a market against. It reads
// the same rows as the portfolio service's ownerPositions with one exception:
// holdings() drops every excluded row, including one whose quarantine the
// current verdict lifted, which the total counts. The wire carries only the
// flag, not who set it, so the map cannot apply the total's release rule; a
// lifted row is missing both from the map and from the position it gates.
//
// fromScoped answers from the holdings already read: the BALANCE scope read
// exactly the owner-wide set, and a portfolio the caller does not own (an
// admin's view) cannot be widened, because ListHoldings without a portfolio is
// the CALLER's holdings and adding them would gate the owner's market by the
// admin's position. Otherwise it costs one more owner-wide read.
//
// shortcut: an admin's map of a foreign portfolio weighs that portfolio alone,
// while its total weighs the owner's every account; the two agree unless the
// owner holds the asset elsewhere. Upgrade when ListHoldings can name an owner.
func (h *Handler) ownerPositions(ctx context.Context, fromScoped bool, scoped []*entity.Holding) (quoting.Positions, error) {
	if fromScoped {
		return quoting.SumPositions(scoped), nil
	}
	all, err := h.holdings(ctx, &apiv1.ListHoldingsRequest{OmitExcludedFromTotals: true})
	if err != nil {
		return nil, err
	}
	return quoting.SumPositions(all), nil
}

// maxUnpricedDisclosed caps the per-holding detail in a coverage block: the count
// is always exact, the list is a sample bounded by read size. Same cap and same
// reasoning as portfolio's; the two will share code on the third consumer.
const maxUnpricedDisclosed = 50

// olderOf keeps the earlier of two timestamps, treating a zero value as "no
// observation yet" rather than as the year 1.
func olderOf(current, candidate time.Time) time.Time {
	if candidate.IsZero() {
		return current
	}
	if current.IsZero() || candidate.Before(current) {
		return candidate
	}
	return current
}

// groupID resolves which group a holding belongs to for the given axis.
// For portfolio grouping a holding without its own portfolio inherits the
// account's; accounts outside any portfolio land in the "unassigned" group.
func (h *Handler) groupID(ctx context.Context, groupBy apiv1.HeatmapGroupBy, hld *entity.Holding, accountPortfolios map[string]string) (string, error) {
	if groupBy == apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT {
		return hld.AccountID, nil
	}

	// HEATMAP_GROUP_BY_PORTFOLIO
	if hld.PortfolioID != "" {
		return hld.PortfolioID, nil
	}
	if pid, ok := accountPortfolios[hld.AccountID]; ok {
		return pid, nil
	}
	pid := ""
	acc, err := h.pfClient.GetAccount(ctx, connect.NewRequest(&apiv1.GetAccountRequest{Id: hld.AccountID}))
	switch {
	case err == nil:
		pid = acc.Msg.GetPortfolioId()
	case connect.CodeOf(err) == connect.CodeNotFound:
		// Keep the holding under "unassigned"; it outlived its account record.
	default:
		return "", err
	}
	if pid == "" {
		pid = unassignedGroupID
	}
	accountPortfolios[hld.AccountID] = pid
	return pid, nil
}

// groupNodes builds one parent node per group referenced by leaves.
// Group size is the sum of child sizes; group color is the size-weighted
// average of child colors.
func (h *Handler) groupNodes(ctx context.Context, groupBy apiv1.HeatmapGroupBy, leaves []*apiv1.HeatmapNode) ([]*apiv1.HeatmapNode, error) {
	type agg struct {
		size, weightedColor float64
	}
	byGroup := map[string]*agg{}
	for _, n := range leaves {
		a := byGroup[n.ParentId]
		if a == nil {
			a = &agg{}
			byGroup[n.ParentId] = a
		}
		a.size += n.Size
		a.weightedColor += n.Size * n.ColorValue
	}

	groups := make([]*apiv1.HeatmapNode, 0, len(byGroup))
	for groupID, a := range byGroup {
		label, err := h.groupLabel(ctx, groupBy, groupID)
		if err != nil {
			return nil, err
		}
		color := 0.0
		if a.size != 0 {
			color = a.weightedColor / a.size
		}
		groups = append(groups, &apiv1.HeatmapNode{
			Id:         groupID,
			Label:      label,
			Size:       a.size,
			ColorValue: color,
		})
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Size > groups[j].Size })
	return groups, nil
}

// groupLabel resolves a human label for a group node; a group whose entity
// record is gone keeps its ID as the label.
func (h *Handler) groupLabel(ctx context.Context, groupBy apiv1.HeatmapGroupBy, groupID string) (string, error) {
	if groupBy == apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_PORTFOLIO && groupID == unassignedGroupID {
		return "Unassigned", nil
	}

	var name string
	var err error
	switch groupBy {
	case apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT:
		var acc *connect.Response[apiv1.Account]
		if acc, err = h.pfClient.GetAccount(ctx, connect.NewRequest(&apiv1.GetAccountRequest{Id: groupID})); err == nil {
			name = acc.Msg.Name
		}
	case apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_PORTFOLIO:
		var p *connect.Response[apiv1.Portfolio]
		if p, err = h.pfClient.GetPortfolio(ctx, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: groupID})); err == nil {
			name = p.Msg.Name
		}
	default:
		return groupID, nil
	}

	switch {
	case err == nil:
		return name, nil
	case connect.CodeOf(err) == connect.CodeNotFound:
		return groupID, nil
	default:
		return "", err
	}
}

func windowDuration(w apiv1.HeatmapWindow) time.Duration {
	switch w {
	case apiv1.HeatmapWindow_HEATMAP_WINDOW_7D:
		return 7 * 24 * time.Hour
	case apiv1.HeatmapWindow_HEATMAP_WINDOW_30D:
		return 30 * 24 * time.Hour
	default:
		return 24 * time.Hour
	}
}
