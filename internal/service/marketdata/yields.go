package marketdata

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// yieldTTL is how long one read of the pools is served from memory. The
	// answer is tens of megabytes and people look at rates by the day.
	yieldTTL = 3 * time.Hour
	// yieldReadTimeout bounds a shared read: two answers of up to a minute each.
	yieldReadTimeout = 2*time.Minute + 10*time.Second
	// yieldSourceName is the publisher named in answers.
	yieldSourceName = "defillama"
	// yieldMemoryDays is how many days a recorded pool is still followed: one
	// the source dropped is shown as not found, and one that shrank below the
	// size setting is still recorded. Without the second, a pool that lost half
	// its money would leave the record on the very day that matters.
	yieldMemoryDays = 7
)

// YieldSource reads yield rates from their publisher.
type YieldSource interface {
	// YieldPools returns every pool in scope whatever its size, or an error; a
	// partial list is an error.
	YieldPools(ctx context.Context) ([]entity.YieldPool, error)
	// CoinPrices returns dollar prices by YieldPool.Coin. A coin with no recent
	// price is absent.
	CoinPrices(ctx context.Context, coins []string) (map[string]decimal.Decimal, error)
}

// YieldStore keeps the daily record of pools.
type YieldStore interface {
	// RecordYieldSnapshots writes at most one row per pool and day and returns
	// how many rows it wrote. The day's first row stands; one without a coin
	// price is replaced whole by a later one that has it.
	RecordYieldSnapshots(ctx context.Context, rows []entity.YieldSnapshot) (int, error)
	// LatestYieldSnapshots returns the newest row of every pool recorded within
	// the given number of days before the newest recorded day.
	LatestYieldSnapshots(ctx context.Context, days int) ([]entity.YieldSnapshot, error)
	// YieldPoolsAtLeast returns the ids of pools recorded at size or more on
	// since or later.
	YieldPoolsAtLeast(ctx context.Context, since time.Time, size decimal.Decimal) ([]string, error)
}

// YieldConfig is how this instance judges and records rates.
type YieldConfig struct {
	// MinSizeUSD is the smallest pool listed by default, recorded daily and
	// counted in a median.
	MinSizeUSD decimal.Decimal
	// HighRateMultiple marks a rate above this many medians of its kind.
	HighRateMultiple decimal.Decimal
	// RewardShare marks a pool whose rewards exceed this share of its rate.
	RewardShare decimal.Decimal
}

// Validate refuses settings that would mark or record nonsense.
func (c YieldConfig) Validate() error {
	switch {
	case !c.MinSizeUSD.IsPositive():
		return errors.New("the minimum pool size must be positive")
	case !c.HighRateMultiple.IsPositive():
		return errors.New("the high rate multiple must be positive")
	case c.RewardShare.IsNegative() || c.RewardShare.GreaterThanOrEqual(decimal.NewFromInt(1)):
		return errors.New("the reward share must be at least 0 and below 1")
	}
	return nil
}

type yieldService struct {
	source YieldSource
	store  YieldStore
	cfg    YieldConfig
	cache  *readCache[[]entity.YieldPool]
}

// WithYields returns a new Handler that serves and records yield rates.
func (h *Handler) WithYields(source YieldSource, store YieldStore, cfg YieldConfig) *Handler {
	copied := h.clone()
	copied.yields = &yieldService{
		source: source, store: store, cfg: cfg,
		cache: newReadCache[[]entity.YieldPool](yieldTTL, yieldReadTimeout),
	}
	return copied
}

// observedPool is a pool with the time its values were read.
type observedPool struct {
	entity.YieldPool
	readAt   time.Time
	notFound bool
}

// yieldReading is everything known about the source at one moment.
type yieldReading struct {
	pools         []observedPool
	readAt        time.Time
	refreshFailed bool
}

// GetYieldRates lists DeFi rates, largest pool first.
//
// Caching and failures work as in GetMacroRates, with one step more: when no
// read is in memory, the last daily record is served, marked the same way.
func (h *Handler) GetYieldRates(ctx context.Context, req *connect.Request[apiv1.GetYieldRatesRequest]) (*connect.Response[apiv1.GetYieldRatesResponse], error) {
	if h.yields == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("yield rates are not configured"))
	}
	if _, ok := middleware.UserFromContext(ctx); !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication required"))
	}
	filter, err := newYieldFilter(req.Msg, h.yields.cfg.MinSizeUSD)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	resp := &apiv1.GetYieldRatesResponse{MinSizeUsd: filter.minSize.String()}
	status := &apiv1.YieldSource{Source: yieldSourceName}
	resp.Sources = append(resp.Sources, status)

	reading, err := h.readYields(ctx)
	if err != nil {
		return nil, err
	}
	if reading == nil {
		reason := "the publisher could not be read right now"
		status.UnavailableReason = &reason
		return connect.NewResponse(resp), nil
	}
	status.Available = true
	status.ReadAt = timestamppb.New(reading.readAt)
	status.RefreshFailed = reading.refreshFailed

	medians := map[entity.YieldKind]*decimal.Decimal{}
	for _, kind := range filter.kinds {
		rates := groupRates(reading.pools, kind, h.yields.cfg.MinSizeUSD)
		group := &apiv1.YieldGroup{Kind: yieldKindToProto[kind], Count: uint32(len(rates))} // #nosec G115 -- a list length
		if m := median(rates); m != nil {
			medians[kind] = m
			group.MedianRate = decimalString(m)
		}
		resp.Groups = append(resp.Groups, group)
	}

	var listed []observedPool
	for _, p := range reading.pools {
		if filter.match(p.YieldPool) && !paysNothing(p.YieldPool) {
			listed = append(listed, p)
		}
	}
	// The id settles equal sizes, so the order is the same on every call.
	slices.SortFunc(listed, func(a, b observedPool) int {
		return cmp.Or(b.SizeUSD.Cmp(a.SizeUSD), cmp.Compare(a.ID, b.ID))
	})
	for _, p := range listed {
		resp.Rates = append(resp.Rates, yieldRateToProto(p, h.yields.cfg, medians[p.Kind]))
	}
	return connect.NewResponse(resp), nil
}

// readYields returns the current reading, or nil when nothing is known at all.
func (h *Handler) readYields(ctx context.Context) (*yieldReading, error) {
	recorded, err := h.yields.store.LatestYieldSnapshots(ctx, yieldMemoryDays)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read recorded yields: %w", err))
	}

	entry, known, fresh := h.yields.cache.get(yieldSourceName)
	var refreshFailed bool
	if !fresh {
		read, err := h.yields.cache.read(ctx, yieldSourceName, h.yields.source.YieldPools)
		switch {
		case err == nil:
			entry, known = read, true
		case ctx.Err() != nil:
			// The caller gave up; that says nothing about the source.
			return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
		default:
			h.log.Warn("yield refresh failed, serving the last known rates", "source", yieldSourceName, "in_memory", known, "error", err)
			refreshFailed = true
		}
	}
	if known {
		return liveReading(entry, recorded, refreshFailed), nil
	}
	return recordedReading(recorded), nil
}

// liveReading is an answer of the source plus the pools it no longer lists.
func liveReading(entry cachedRead[[]entity.YieldPool], recorded []entity.YieldSnapshot, refreshFailed bool) *yieldReading {
	r := &yieldReading{readAt: entry.readAt, refreshFailed: refreshFailed}
	present := make(map[string]bool, len(entry.value))
	for _, p := range withRecordedKinds(entry.value, recorded) {
		present[p.ID] = true
		r.pools = append(r.pools, observedPool{YieldPool: p, readAt: entry.readAt})
	}
	for _, s := range recorded {
		if !present[s.ID] {
			r.pools = append(r.pools, observedPool{YieldPool: s.YieldPool, readAt: s.RecordedAt, notFound: true})
		}
	}
	return r
}

// recordedReading stands in for the source when it has not answered since the
// start: the newest recorded day is the last known list, and a pool recorded
// only before it had already gone.
func recordedReading(recorded []entity.YieldSnapshot) *yieldReading {
	if len(recorded) == 0 {
		return nil
	}
	newest := slices.MaxFunc(recorded, func(a, b entity.YieldSnapshot) int { return a.Day.Compare(b.Day) }).Day
	r := &yieldReading{refreshFailed: true}
	for _, s := range recorded {
		if s.RecordedAt.After(r.readAt) {
			r.readAt = s.RecordedAt
		}
		r.pools = append(r.pools, observedPool{YieldPool: s.YieldPool, readAt: s.RecordedAt, notFound: s.Day.Before(newest)})
	}
	return r
}

// withRecordedKinds gives a pool of unknown kind the kind it was recorded with.
// The source joins pools to protocols by name, so a protocol renamed on one
// side only would otherwise drop its pools from the list.
func withRecordedKinds(pools []entity.YieldPool, recorded []entity.YieldSnapshot) []entity.YieldPool {
	kinds := make(map[string]entity.YieldKind, len(recorded))
	for _, s := range recorded {
		kinds[s.ID] = s.Kind
	}
	out := slices.Clone(pools)
	for i, p := range out {
		if p.Kind == entity.YieldKindUnknown {
			out[i].Kind = kinds[p.ID]
		}
	}
	return out
}

// paysNothing reports a stated rate of exactly zero. A missing rate is not one.
func paysNothing(p entity.YieldPool) bool { return p.Rate != nil && p.Rate.IsZero() }

// groupRates collects the rates a kind's median is taken over: listed pools of
// at least minSize that the source still names.
func groupRates(pools []observedPool, kind entity.YieldKind, minSize decimal.Decimal) []decimal.Decimal {
	var rates []decimal.Decimal
	for _, p := range pools {
		if p.Kind != kind || p.notFound || p.Rate == nil || p.Rate.IsZero() || p.SizeUSD.LessThan(minSize) {
			continue
		}
		rates = append(rates, *p.Rate)
	}
	return rates
}

// median returns nil for an empty list. A median, not a mean: a single absurd
// or negative rate moves it by one place at most.
func median(values []decimal.Decimal) *decimal.Decimal {
	if len(values) == 0 {
		return nil
	}
	sorted := slices.SortedFunc(slices.Values(values), decimal.Decimal.Cmp)
	mid := len(sorted) / 2
	m := sorted[mid]
	if len(sorted)%2 == 0 {
		m = m.Add(sorted[mid-1]).Mul(decimal.New(5, -1))
	}
	return &m
}

// mostlyRewards reports whether rewards exceed share of the whole rate. When
// either is missing the split is unknown, and an unknown is not marked.
func mostlyRewards(p entity.YieldPool, share decimal.Decimal) bool {
	return p.Rate != nil && p.RewardRate != nil && p.RewardRate.IsPositive() &&
		p.RewardRate.GreaterThan(p.Rate.Mul(share))
}

// unusuallyHigh reports whether the rate is above multiple medians. Against a
// median of zero or less a multiple means nothing, so nothing is marked.
func unusuallyHigh(p entity.YieldPool, multiple decimal.Decimal, median *decimal.Decimal) bool {
	return p.Rate != nil && median != nil && median.IsPositive() && p.Rate.GreaterThan(median.Mul(multiple))
}

type yieldFilter struct {
	kinds             []entity.YieldKind
	chains, protocols map[string]bool
	minSize           decimal.Decimal
}

func newYieldFilter(req *apiv1.GetYieldRatesRequest, defaultMinSize decimal.Decimal) (yieldFilter, error) {
	f := yieldFilter{
		kinds:     []entity.YieldKind{entity.YieldKindStablecoin, entity.YieldKindLiquidStaking},
		chains:    lowerSet(req.GetChains()),
		protocols: lowerSet(req.GetProtocols()),
		minSize:   defaultMinSize,
	}
	if len(req.GetKinds()) > 0 {
		f.kinds = nil
		for _, k := range req.GetKinds() {
			kind, ok := yieldKindFromProto(k)
			if !ok {
				return yieldFilter{}, fmt.Errorf("unknown yield kind %s", k)
			}
			if !slices.Contains(f.kinds, kind) {
				f.kinds = append(f.kinds, kind)
			}
		}
	}
	if req.MinSizeUsd != nil {
		size, err := decimal.NewFromString(req.GetMinSizeUsd())
		// The exponent bound keeps "1e999999999" from being written out in full.
		if err != nil || size.IsNegative() || size.Exponent() > 15 || size.Exponent() < -15 {
			return yieldFilter{}, errors.New("min_size_usd must be a decimal number of dollars, zero or more")
		}
		f.minSize = size
	}
	return f, nil
}

func (f yieldFilter) match(p entity.YieldPool) bool {
	return slices.Contains(f.kinds, p.Kind) &&
		p.SizeUSD.GreaterThanOrEqual(f.minSize) &&
		(len(f.chains) == 0 || f.chains[strings.ToLower(p.Chain)]) &&
		(len(f.protocols) == 0 || f.protocols[strings.ToLower(p.Protocol)])
}

func lowerSet(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, v := range values {
		out[strings.ToLower(strings.TrimSpace(v))] = true
	}
	return out
}

var yieldKindToProto = map[entity.YieldKind]apiv1.YieldKind{
	entity.YieldKindStablecoin:    apiv1.YieldKind_YIELD_KIND_STABLECOIN,
	entity.YieldKindLiquidStaking: apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING,
}

func yieldKindFromProto(want apiv1.YieldKind) (entity.YieldKind, bool) {
	for kind, k := range yieldKindToProto {
		if k == want {
			return kind, true
		}
	}
	return entity.YieldKindUnknown, false
}

func yieldRateToProto(p observedPool, cfg YieldConfig, median *decimal.Decimal) *apiv1.YieldRate {
	return &apiv1.YieldRate{
		Id:       p.ID,
		Kind:     yieldKindToProto[p.Kind],
		Source:   yieldSourceName,
		Name:     p.Symbol,
		Currency: nonEmpty(p.Currency),
		Rate:     decimalString(p.Rate),
		ReadAt:   timestamppb.New(p.readAt),
		NotFound: p.notFound,
		Details: &apiv1.YieldRate_Pool{Pool: &apiv1.DefiPool{
			Chain:         p.Chain,
			Protocol:      p.Protocol,
			Note:          nonEmpty(p.Note),
			SizeUsd:       p.SizeUSD.String(),
			BaseRate:      decimalString(p.BaseRate),
			RewardRate:    decimalString(p.RewardRate),
			MostlyRewards: mostlyRewards(p.YieldPool, cfg.RewardShare),
			UnusuallyHigh: unusuallyHigh(p.YieldPool, cfg.HighRateMultiple, median),
		}},
	}
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func decimalString(d *decimal.Decimal) *string {
	if d == nil {
		return nil
	}
	s := d.String()
	return &s
}

// YieldSnapshotReport is what one run of the daily record did.
type YieldSnapshotReport struct {
	// Pools is how many were due a row today; Written how many rows this run
	// wrote, zero when an earlier run of the day had written them all.
	Pools   int
	Written int
	// Unpriced staking pools were recorded with no coin price, so their size
	// that day can be read in dollars only.
	Unpriced int
	// PriceError is why no coin price could be read at all.
	PriceError string
	// Unclassified are large pools whose protocol the source does not describe.
	// They may be staking, and are neither listed nor recorded.
	Unclassified []string
}

// SnapshotYields records today's pools: those at or above the size setting, and
// those that were within the last yieldMemoryDays. It always asks the source,
// since a cached answer may be from the day before, and writes nothing when the
// source fails.
func (h *Handler) SnapshotYields(ctx context.Context) (YieldSnapshotReport, error) {
	var report YieldSnapshotReport
	if h.yields == nil {
		return report, errors.New("yield rates are not configured")
	}
	y := h.yields
	read, err := y.source.YieldPools(ctx)
	if err != nil {
		return report, fmt.Errorf("read yield pools: %w", err)
	}
	now := y.cache.now().UTC()
	y.cache.put(yieldSourceName, cachedRead[[]entity.YieldPool]{value: read, readAt: now})

	recorded, err := y.store.LatestYieldSnapshots(ctx, yieldMemoryDays)
	if err != nil {
		return report, fmt.Errorf("read recorded yields: %w", err)
	}
	day := now.Truncate(24 * time.Hour)
	followed, err := y.store.YieldPoolsAtLeast(ctx, day.AddDate(0, 0, -yieldMemoryDays), y.cfg.MinSizeUSD)
	if err != nil {
		return report, fmt.Errorf("read followed yield pools: %w", err)
	}

	var rows []entity.YieldSnapshot
	var coins []string
	for _, p := range withRecordedKinds(read, recorded) {
		if p.SizeUSD.LessThan(y.cfg.MinSizeUSD) && !slices.Contains(followed, p.ID) {
			continue
		}
		if p.Kind == entity.YieldKindUnknown {
			report.Unclassified = append(report.Unclassified, p.Protocol+" "+p.Symbol)
			continue
		}
		rows = append(rows, entity.YieldSnapshot{YieldPool: p, Day: day, RecordedAt: now})
		if p.Kind == entity.YieldKindLiquidStaking && p.Coin != "" && !slices.Contains(coins, p.Coin) {
			coins = append(coins, p.Coin)
		}
	}
	report.Pools = len(rows)

	// Without prices the rates are still worth a row; a later run of the day
	// replaces it.
	prices, err := y.source.CoinPrices(ctx, coins)
	if err != nil {
		report.PriceError = err.Error()
	}
	for i := range rows {
		if rows[i].Kind != entity.YieldKindLiquidStaking {
			continue
		}
		if price, ok := prices[rows[i].Coin]; ok {
			rows[i].CoinPriceUSD = &price
		} else {
			report.Unpriced++
		}
	}

	if report.Written, err = y.store.RecordYieldSnapshots(ctx, rows); err != nil {
		return report, fmt.Errorf("record yields: %w", err)
	}
	return report, nil
}
