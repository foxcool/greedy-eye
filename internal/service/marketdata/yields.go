package marketdata

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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
	// yieldReadTimeout bounds a shared read: 15 seconds for the protocols, a minute
	// for the pools, and the wait for the request budget.
	yieldReadTimeout = 90 * time.Second
	// yieldPatience is how long a caller waits for one source. The read goes on
	// without them. Only the pools are waited for to the end, and only when no
	// earlier ones are known.
	yieldPatience = 5 * time.Second
	// brokerPatience is yieldPatience for the broker, whose ordinary read of four
	// requests takes 6 to 8 seconds. The exchange is waited for after it, so the two
	// together are the longest a call lasts, but for pools of which none are known.
	brokerPatience = 10 * time.Second
	// yieldPartialTTL is yieldTTL for a read without staking.
	yieldPartialTTL = 15 * time.Minute
	// loggedPoolIDs bounds the list of skipped pools in one log line.
	loggedPoolIDs = 20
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
	// YieldPools returns every pool in scope whatever its size. An answer that names
	// what it lacks is no error; one that lacks more than it can name is.
	YieldPools(ctx context.Context) (entity.YieldAnswer, error)
	// Loans returns the deposits and loans of the pools that lend, by pool id.
	Loans(ctx context.Context) (map[string]entity.PoolLoans, error)
	// CoinPrices returns dollar prices by YieldPool.Coin. A coin with no recent
	// price is absent.
	CoinPrices(ctx context.Context, coins []string) (map[string]decimal.Decimal, error)
	// CoinRef translates YieldPool.Coin into the identity an asset is bound by.
	CoinRef(coin string) (entity.AssetRef, bool)
	// RateHistory returns a pool's base rate on past days. A pool the publisher
	// has nothing about is entity.ErrNoRateHistory; one with no base rate is an
	// empty list.
	RateHistory(ctx context.Context, poolID string) ([]entity.DailyRate, error)
}

// YieldStore keeps the daily record of pools and the alerts made from it.
type YieldStore interface {
	YieldAlertStore
	// AssetsByRefs returns the asset each ref is bound to, leaving out unbound refs
	// and assets carrying one of excludeVerdicts. An EVM address
	// matches in lower and in checksum case; any other ref matches exactly.
	AssetsByRefs(ctx context.Context, refs []entity.AssetRef, excludeVerdicts []string) ([]entity.BoundAsset, error)
	// RecordYieldSnapshots writes at most one row per pool and day and returns
	// how many rows it wrote. The day's first row stands; one without a coin
	// price or without deposits is replaced whole by a later one that has them.
	RecordYieldSnapshots(ctx context.Context, rows []entity.YieldSnapshot) (int, error)
	// LatestYieldSnapshots returns the newest row of every pool recorded within
	// the given number of days before the newest recorded day.
	LatestYieldSnapshots(ctx context.Context, days int) ([]entity.YieldSnapshot, error)
	// YieldPoolsAtLeast returns the ids of pools recorded at size or more on
	// since or later.
	YieldPoolsAtLeast(ctx context.Context, since time.Time, size decimal.Decimal) ([]string, error)
	// PoolsWithoutRateHistory returns the ids of listed pools of the newest recorded
	// day whose past was not read: those never asked about, largest first, then those
	// that failed fewer than maxAttempts times, the last at triedBefore or earlier.
	PoolsWithoutRateHistory(ctx context.Context, triedBefore time.Time, maxAttempts int) ([]string, error)
	// RateHistoryFailed counts a failed attempt to read a pool's past.
	RateHistoryFailed(ctx context.Context, poolID string, at time.Time) error
	// SaveRateHistory keeps what source states of a pool's past, beside our own
	// record and never in it, and marks the pool as read. No rates mark it too.
	SaveRateHistory(ctx context.Context, poolID, source string, readAt time.Time, rates []entity.DailyRate) error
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
	// HighPremium marks a rouble corporate bond whose premium is above this many
	// percentage points.
	HighPremium decimal.Decimal
	// PoolsOff turns the source of pools off: it is never asked, and no pool is
	// listed or recorded.
	PoolsOff bool
	// SourcesOff are the other publishers GetYieldRates never asks, by the name
	// they have in its answer: "fred", "cbr", "tinvest", "moex".
	SourcesOff []string
	// DepositsOff turns off reading what lending markets took in and lent out.
	// Their outflow is then measured by size, like any other pool's.
	DepositsOff bool
	// HistoryOff turns off reading the past rates of pools. What was read before is
	// still used.
	HistoryOff bool
	// AlertRatePoints is how many percentage points a base rate may be from its
	// 30-day mean before two such days raise an alert. Zero turns the rule off,
	// here and in the two limits below.
	AlertRatePoints decimal.Decimal
	// AlertOutflow1d and AlertOutflow7d are the falls in size, in percent, over a
	// day and over seven that raise an alert.
	AlertOutflow1d, AlertOutflow7d decimal.Decimal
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
	case !c.HighPremium.IsPositive():
		return errors.New("the high premium must be positive")
	case c.AlertRatePoints.IsNegative():
		return errors.New("the alert limit of a rate must be 0 (off) or above")
	case !isPercent(c.AlertOutflow1d), !isPercent(c.AlertOutflow7d):
		return errors.New("the alert limits of an outflow must be from 0 (off) to 100 percent")
	}
	return nil
}

func (c YieldConfig) isOff(source string) bool { return slices.Contains(c.SourcesOff, source) }

func isPercent(p decimal.Decimal) bool {
	return !p.IsNegative() && p.LessThanOrEqual(hundred)
}

type yieldService struct {
	source YieldSource
	store  YieldStore
	cfg    YieldConfig
	cache  *readCache[entity.YieldAnswer]
	// bonds is keyed by the publisher, terms holds the exchange's alone.
	bonds *readCache[[]entity.BondYield]
	terms *readCache[exchangeTerms]
	// past is where the reading of past rates stands.
	past pastRates
}

// WithYields returns a new Handler that serves and records yield rates.
func (h *Handler) WithYields(source YieldSource, store YieldStore, cfg YieldConfig) *Handler {
	copied := h.clone()
	copied.yields = &yieldService{
		source: source, store: store, cfg: cfg,
		cache: newReadCache[entity.YieldAnswer](h.reads, yieldTTL, yieldReadTimeout),
		bonds: newReadCache[[]entity.BondYield](h.reads, yieldTTL, bondReadTimeout),
		terms: newReadCache[exchangeTerms](h.reads, yieldTTL, bondReadTimeout),
	}
	copied.yields.cache.lesser = func(late, held entity.YieldAnswer) bool { return late.StakingUnread && !held.StakingUnread }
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
	// stakingUnread: see entity.YieldAnswer. Pools recorded as staking are listed.
	stakingUnread bool
}

// GetYieldRates lists what instruments pay, each kind from its own publisher.
//
// Caching and failures work as in GetMacroRates: one publisher failing leaves
// the others alone, and its last read is served, marked. Pools have one step
// more: when no read is in memory, the last daily record is served.
//
// A slow source holds a call for yieldPatience, the broker for brokerPatience (the pools, when none are known, for
// yieldReadTimeout). What is known of it is then served, what is not is named as not
// read yet, and the read goes on for the next call.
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
	publishers, err := h.yieldPublishersFor(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("resolve yield publishers: %w", err))
	}

	var (
		pools, treasuries  = filter.wantsPools(), filter.wants(entity.YieldKindTreasury)
		money              = filter.wants(entity.YieldKindMoneyMarket)
		corporates         = filter.wants(entity.YieldKindCorporate)
		bonds              = corporates || filter.wants(entity.YieldKindOFZ)
		wg                 sync.WaitGroup
		reading            *yieldReading
		poolsErr           error
		fred, cbr          map[string]cachedRead[entity.MacroObservation]
		fredStatus, cbrSrc *apiv1.YieldSource
		bondsRead          bondReading
	)
	if pools && !h.yields.cfg.PoolsOff {
		wg.Go(func() { reading, poolsErr = h.readYields(ctx) })
	}
	if pools || treasuries || corporates {
		defs := []macroSeriesDef{treasurySeries[0].macroSeriesDef}
		if treasuries {
			for _, s := range treasurySeries[1:] {
				defs = append(defs, s.macroSeriesDef)
			}
		}
		wg.Go(func() { fred, fredStatus = h.readSeries(ctx, publishers.macro, defs, entity.YieldKindTreasury) })
	}
	if money || corporates {
		defs := []macroSeriesDef{keyRateSeries}
		if money {
			defs = append(defs, ruoniaSeries)
		}
		wg.Go(func() { cbr, cbrSrc = h.readSeries(ctx, publishers.macro, defs, entity.YieldKindMoneyMarket) })
	}
	if bonds {
		wg.Go(func() { bondsRead = h.readBonds(ctx, publishers, corporates) })
	}
	wg.Wait()
	if ctx.Err() != nil {
		// The caller gave up; that says nothing about the sources.
		return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
	}
	if poolsErr != nil {
		return nil, poolsErr
	}

	today := h.yields.cache.now().UTC()
	var base riskFree
	if obs, ok := fred[treasurySeries[0].id]; ok {
		base.treasury3M = &obs.value.Value
	}
	if obs, ok := cbr[keyRateSeries.id]; ok {
		base.keyRate = &obs.value.Value
	}
	base.setCurve(ofzCurve(bondsRead.bonds, today))

	resp := &apiv1.GetYieldRatesResponse{MinSizeUsd: filter.minSize.String()}
	if pools {
		if err := h.matchAssets(ctx, resp, h.addPools(resp, filter, reading, base)); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	for _, status := range append([]*apiv1.YieldSource{fredStatus, cbrSrc}, bondsRead.sources...) {
		if status != nil {
			// With nothing to serve there is no last known rate to mark.
			status.RefreshFailed = status.RefreshFailed && status.Available
			resp.Sources = append(resp.Sources, status)
		}
	}
	if treasuries {
		resp.Rates = append(resp.Rates, treasuryRates(fred, base)...)
	}
	if money {
		resp.Rates = append(resp.Rates, moneyMarketRates(cbr, base)...)
	}
	for _, kind := range []entity.YieldKind{entity.YieldKindOFZ, entity.YieldKindCorporate} {
		if filter.wants(kind) {
			resp.Rates = append(resp.Rates, bondRates(bondsRead.bonds, kind, today, base, h.yields.cfg.HighPremium)...)
		}
	}
	return connect.NewResponse(resp), nil
}

// addPools lists the pools of a reading, largest first, with the median of each
// kind asked for, and returns the listed ones in the order of resp.Rates. A nil reading means nothing is known of the source.
func (h *Handler) addPools(resp *apiv1.GetYieldRatesResponse, filter yieldFilter, reading *yieldReading, base riskFree) []observedPool {
	status := &apiv1.YieldSource{Source: yieldSourceName}
	resp.Sources = append(resp.Sources, status)
	if reading == nil {
		if h.yields.cfg.PoolsOff {
			turnOff(status)
			return nil
		}
		reason := unreadable
		status.UnavailableReason = &reason
		return nil
	}
	status.Available = true
	status.ReadAt = timestamppb.New(reading.readAt)
	status.RefreshFailed = reading.refreshFailed
	if reading.stakingUnread && filter.wants(entity.YieldKindLiquidStaking) {
		// No failed refresh: what is shown is as new as read_at says.
		status.UnreadKinds = []apiv1.YieldKind{apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING}
	}

	medians := map[entity.YieldKind]*decimal.Decimal{}
	for _, kind := range poolKinds {
		if !filter.wants(kind) {
			continue
		}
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
		rate := yieldRateToProto(p, h.yields.cfg, medians[p.Kind])
		riskFreeRate, basis := base.forTerm(p.Currency, 0) // a pool has no term
		rate.Premium = premium(p.Rate, riskFreeRate, basis)
		resp.Rates = append(resp.Rates, rate)
	}
	return listed
}

// readYields returns the current reading, or nil when nothing is known at all.
func (h *Handler) readYields(ctx context.Context) (*yieldReading, error) {
	recorded, err := h.yields.store.LatestYieldSnapshots(ctx, yieldMemoryDays)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read recorded yields: %w", err))
	}

	cache := h.yields.cache
	entry, known, fresh := cache.get(yieldSourceName)
	if fresh && entry.value.StakingUnread && cache.now().Sub(entry.readAt) >= yieldPartialTTL {
		cache.expire(yieldSourceName)
		fresh = false
	}
	var refreshFailed bool
	if !fresh {
		wait, cancel := ctx, func() {}
		if known || len(recorded) > 0 {
			wait, cancel = context.WithTimeout(ctx, yieldPatience)
		}
		defer cancel()
		read, err := cache.read(wait, yieldSourceName, "", h.fetchPools)
		switch {
		case err == nil:
			entry, known = read, true
		case ctx.Err() != nil:
			// The caller gave up; that says nothing about the source.
			return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
		case wait.Err() != nil:
			// The read goes on: this one has not failed, though the last one may have.
			refreshFailed = cache.failing(yieldSourceName, "")
		default:
			refreshFailed = true
		}
	}
	if known {
		return liveReading(entry, recorded, refreshFailed), nil
	}
	return recordedReading(recorded), nil
}

// fetchPools asks the source. It logs a failure itself: the callers may have stopped
// waiting for it.
func (h *Handler) fetchPools(ctx context.Context) (entity.YieldAnswer, error) {
	answer, err := h.yields.source.YieldPools(ctx)
	if err != nil {
		h.warnRead("yield refresh failed, serving the last known rates", err, "source", yieldSourceName)
		return answer, err
	}
	h.warnIncomplete(answer)
	return answer, nil
}

// warnIncomplete logs what an answer of the source of pools lacks.
func (h *Handler) warnIncomplete(a entity.YieldAnswer) {
	if h.log == nil {
		return
	}
	if a.ProtocolsError != "" {
		msg := "the list of protocols was not read, the last one tells staking pools"
		if a.StakingUnread {
			msg = "the list of protocols was not read, only staking pools already on record are known"
		}
		h.log.Warn(msg, "source", yieldSourceName, "error", a.ProtocolsError)
	}
	if len(a.Unreadable)+a.UnreadableProtocols > 0 {
		h.log.Warn("rows of the source of pools were passed over, malformed or without a size", "source", yieldSourceName,
			"pools", len(a.Unreadable), "first_pool_ids", a.Unreadable[:min(len(a.Unreadable), loggedPoolIDs)], "protocols", a.UnreadableProtocols)
	}
}

// liveReading is an answer of the source plus the pools it no longer lists.
func liveReading(entry cachedRead[entity.YieldAnswer], recorded []entity.YieldSnapshot, refreshFailed bool) *yieldReading {
	r := &yieldReading{readAt: entry.readAt, refreshFailed: refreshFailed, stakingUnread: entry.value.StakingUnread}
	present := make(map[string]bool, len(entry.value.Pools))
	for _, p := range withRecordedKinds(entry.value.Pools, recorded) {
		present[p.ID] = true
		r.pools = append(r.pools, observedPool{YieldPool: p, readAt: entry.readAt})
	}
	for _, s := range recorded {
		if !present[s.ID] {
			r.pools = append(r.pools, observedPool{YieldPool: s.YieldPool, readAt: s.RecordedAt, notFound: !entry.value.MayHold(s.ID)})
		}
	}
	return r
}

// recordedReading stands in for the source when it has not answered since the
// start: the newest recorded day is the last known list, and a pool recorded
// only before it had already gone. It is marked as not refreshed even while the
// first read is under way, since it holds the large pools only.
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

// poolKinds are the kinds DeFi pools come in.
var poolKinds = []entity.YieldKind{entity.YieldKindStablecoin, entity.YieldKindLiquidStaking}

// yieldKinds is every kind listed when none is named.
var yieldKinds = append(slices.Clone(poolKinds),
	entity.YieldKindTreasury, entity.YieldKindMoneyMarket, entity.YieldKindOFZ, entity.YieldKindCorporate)

type yieldFilter struct {
	kinds             []entity.YieldKind
	chains, protocols map[string]bool
	minSize           decimal.Decimal
}

func newYieldFilter(req *apiv1.GetYieldRatesRequest, defaultMinSize decimal.Decimal) (yieldFilter, error) {
	f := yieldFilter{
		kinds:     yieldKinds,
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

// wants reports whether a kind can be in the answer. Only pools have a chain and
// a protocol, so a filter on either leaves every other kind out.
func (f yieldFilter) wants(kind entity.YieldKind) bool {
	return slices.Contains(f.kinds, kind) &&
		(slices.Contains(poolKinds, kind) || len(f.chains)+len(f.protocols) == 0)
}

func (f yieldFilter) wantsPools() bool {
	return slices.ContainsFunc(poolKinds, f.wants)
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
	entity.YieldKindTreasury:      apiv1.YieldKind_YIELD_KIND_US_TREASURY,
	entity.YieldKindMoneyMarket:   apiv1.YieldKind_YIELD_KIND_MONEY_MARKET,
	entity.YieldKindOFZ:           apiv1.YieldKind_YIELD_KIND_OFZ,
	entity.YieldKindCorporate:     apiv1.YieldKind_YIELD_KIND_CORPORATE_BOND,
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
	// Lending is how many pools were recorded with their deposits and loans, and
	// LoansError why none could be.
	Lending    int
	LoansError string
	// Unclassified are large pools whose protocol the source does not describe.
	// They may be staking, and are neither listed nor recorded.
	Unclassified []string
	// StakingUnread: only staking pools recorded before are in today's record. A later
	// run of the day adds the others.
	StakingUnread bool
	// Raised and Ended count the alerts this run started and closed.
	Raised int
	Ended  int
}

// SnapshotYields records today's pools and raises and ends alerts from the record.
//
// Recorded are the pools at or above the size setting, and those that were within
// the last yieldMemoryDays. It always asks the source, since a cached answer may
// be from the day before, and writes and raises nothing when the source fails.
func (h *Handler) SnapshotYields(ctx context.Context) (YieldSnapshotReport, error) {
	var report YieldSnapshotReport
	if h.yields == nil {
		return report, errors.New("yield rates are not configured")
	}
	y := h.yields
	if y.cfg.PoolsOff {
		return report, errors.New("reading pools is turned off in the settings")
	}
	read, err := y.source.YieldPools(ctx)
	if err != nil {
		return report, fmt.Errorf("read yield pools: %w", err)
	}
	now := y.cache.now().UTC()
	y.cache.put(yieldSourceName, cachedRead[entity.YieldAnswer]{value: read, readAt: now})
	h.warnIncomplete(read)
	report.StakingUnread = read.StakingUnread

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
	for _, p := range withRecordedKinds(read.Pools, recorded) {
		if p.SizeUSD.LessThan(y.cfg.MinSizeUSD) && !slices.Contains(followed, p.ID) {
			continue
		}
		if p.Kind == entity.YieldKindUnknown {
			// Without the list of protocols this is any pool that is not a stablecoin's.
			if !read.StakingUnread {
				report.Unclassified = append(report.Unclassified, p.Protocol+" "+p.Symbol)
			}
			continue
		}
		rows = append(rows, entity.YieldSnapshot{YieldPool: p, Day: day, RecordedAt: now})
		if p.Kind == entity.YieldKindLiquidStaking && p.Coin != "" && !slices.Contains(coins, p.Coin) {
			coins = append(coins, p.Coin)
		}
	}
	report.Pools = len(rows)
	if gone := tokensWithoutPool(read.Pools); len(gone) > 0 && h.log != nil {
		attrs := []any{"coins", gone}
		if n := len(read.Unreadable); n > 0 {
			// Their pools may be among these.
			attrs = append(attrs, "rows_without_size_or_malformed", n)
		}
		h.log.Warn("the source names no pool of some yield-bearing tokens any more, their rate is not shown", attrs...)
	}

	// Without prices the rates are still worth a row; a later run of the day
	// replaces it.
	prices, err := y.source.CoinPrices(ctx, coins)
	if err != nil {
		report.PriceError = err.Error()
	}
	// Nor do they need the loans, and turned off, they are not asked for.
	var loans map[string]entity.PoolLoans
	if !y.cfg.DepositsOff {
		if loans, err = y.source.Loans(ctx); err != nil {
			report.LoansError = err.Error()
		}
	}
	for i := range rows {
		if l, ok := loans[rows[i].ID]; ok {
			rows[i].DepositsUSD, rows[i].LoansUSD = &l.Deposits, &l.Loans
			report.Lending++
		}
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
	// Checked on every run, whether or not it wrote a row, so that the next run of
	// the day repeats an update that failed.
	if report.Raised, report.Ended, err = y.updateAlerts(ctx, day, now, read); err != nil {
		return report, fmt.Errorf("the day is recorded, its alerts are not: %w", err)
	}
	return report, nil
}
