// Package defillama reads DeFi yield rates from DefiLlama's open data service.
// The service needs no key.
//
// Only pools exposed to a single token are returned, in two kinds: stablecoin
// pools and liquid staking tokens. Liquidity pools are left out, since their
// stated rate ignores the loss a price move causes.
package defillama

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/foxcool/greedy-eye/internal/adapter/internal/urlerr"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
)

// ProviderName is the slug the service is named by in answers and budgets.
const ProviderName = "defillama"

const (
	defaultPoolsURL     = "https://yields.llama.fi"
	defaultProtocolsURL = "https://api.llama.fi"
	defaultCoinsURL     = "https://coins.llama.fi"

	// requestTimeout covers one answer, body included: the pools are about
	// 12 MB unpacked and the protocols about 10 MB.
	requestTimeout = 60 * time.Second
	// protocolsTimeout covers the list of protocols, which the pools can do without.
	protocolsTimeout = 15 * time.Second
	// maxBadRows is how many rows with a field of a wrong type are passed over in one
	// answer. More of them mean that the format has changed.
	maxBadRows = 20
	// defaultMaxBytes caps an unpacked body at roughly four times today's
	// largest. A larger one is refused, not cut.
	defaultMaxBytes = 48 << 20
	// maxCoinPriceAge is how old a coin price may be and still be paired with a
	// pool size read now.
	maxCoinPriceAge = 6 * time.Hour
)

// Config holds client configuration. The URLs select the hosts; they exist for
// tests replaying recorded answers and are never read from account data.
type Config struct {
	PoolsURL     string
	ProtocolsURL string
	CoinsURL     string
	// MaxBytes caps an unpacked answer. Zero uses the default.
	MaxBytes int64
	// Transport, when set, replaces the client's HTTP transport. The shared
	// provider rate budget (internal/adapter/ratelimit) is injected here.
	Transport http.RoundTripper
}

// Client talks to the DefiLlama API.
type Client struct {
	poolsURL     string
	protocolsURL string
	coinsURL     string
	maxBytes     int64
	httpClient   *http.Client
	now          func() time.Time

	protocolsTimeout time.Duration
	// lastCategories is the last list of protocols that was read.
	lastCategories atomic.Pointer[map[string]string]
}

// NewClient creates a DefiLlama client.
func NewClient(cfg Config) *Client {
	base := func(configured, fallback string) string {
		if configured == "" {
			return fallback
		}
		return strings.TrimSuffix(configured, "/")
	}
	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	return &Client{
		poolsURL:     base(cfg.PoolsURL, defaultPoolsURL),
		protocolsURL: base(cfg.ProtocolsURL, defaultProtocolsURL),
		coinsURL:     base(cfg.CoinsURL, defaultCoinsURL),
		maxBytes:     maxBytes,
		httpClient:   &http.Client{Timeout: requestTimeout, Transport: cfg.Transport},
		now:          time.Now,

		protocolsTimeout: protocolsTimeout,
	}
}

// number is a JSON number read as an exact decimal. A null, a non-number and a
// number of absurd magnitude all read as missing: one bad field must not cost
// the other pools their rates.
type number struct{ value *decimal.Decimal }

func (n *number) UnmarshalJSON(b []byte) error {
	n.value = nil
	if len(b) > maxNumberLen {
		return nil
	}
	d, err := amount.ParseProvider(strings.Trim(string(b), `"`))
	if err != nil || d.Exponent() < -40 || d.Abs().GreaterThan(maxNumber) {
		return nil
	}
	n.value = &d
	return nil
}

var maxNumber = decimal.New(1, 15)

const maxNumberLen = 64

// lenient is a row of a list. A malformed one is marked bad and keeps the fields that
// could be read: it must not cost the other rows theirs.
type lenient[T any] struct {
	row T
	bad bool
}

func (l *lenient[T]) UnmarshalJSON(b []byte) error {
	l.bad = json.Unmarshal(b, &l.row) != nil
	return nil
}

type poolRow struct {
	ID         string   `json:"pool"`
	Chain      string   `json:"chain"`
	Project    string   `json:"project"`
	Symbol     string   `json:"symbol"`
	Meta       string   `json:"poolMeta"`
	Stablecoin bool     `json:"stablecoin"`
	Exposure   string   `json:"exposure"`
	Size       number   `json:"tvlUsd"`
	Rate       number   `json:"apy"`
	Base       number   `json:"apyBase"`
	Reward     number   `json:"apyReward"`
	Mean30d    number   `json:"apyMean30d"`
	Underlying []string `json:"underlyingTokens"`
}

// YieldPools reads every single-token pool in scope, whatever its size.
//
// It takes two answers, the pools and the protocols with their categories. The second
// only tells staking pools from the rest, so without it the last list read stands in,
// and before the first one the answer says StakingUnread. An answer with no pool of a
// kind that could be told is refused: it would read as if those pools had disappeared.
func (c *Client) YieldPools(ctx context.Context) (entity.YieldAnswer, error) {
	var out entity.YieldAnswer
	categories, bad, err := c.categories(ctx)
	switch {
	case ctx.Err() != nil:
		return out, fmt.Errorf("defillama: protocols: %w", ctx.Err())
	case err == nil:
		c.lastCategories.Store(&categories)
		out.UnreadableProtocols = bad
	default:
		out.ProtocolsError = err.Error()
		if last := c.lastCategories.Load(); last != nil {
			categories = *last
		} else {
			out.StakingUnread = true
		}
	}
	var doc struct {
		Status string             `json:"status"`
		Data   []lenient[poolRow] `json:"data"`
	}
	if err := c.get(ctx, c.poolsURL+"/pools", &doc); err != nil {
		return entity.YieldAnswer{}, fmt.Errorf("defillama: pools: %w", err)
	}
	if doc.Status != "success" {
		return entity.YieldAnswer{}, fmt.Errorf("defillama: pools: status %q", doc.Status)
	}

	count := map[entity.YieldKind]int{}
	inScope, malformed, incomplete := 0, 0, 0
	for _, r := range doc.Data {
		row := r.row
		if row.Exposure != "single" && (!r.bad || row.Exposure != "") {
			continue
		}
		inScope++
		// A negative size is no size: it would also fail the daily record, and
		// every other pool of that day with it.
		if r.bad || row.ID == "" || row.Size.value == nil || row.Size.value.IsNegative() {
			if r.bad {
				malformed++
			} else {
				incomplete++
			}
			out.Unreadable = append(out.Unreadable, row.ID)
			continue
		}
		kind, ok := kindOf(row, categories)
		if !ok {
			continue
		}
		count[kind]++
		out.Pools = append(out.Pools, row.pool(kind))
	}
	switch {
	case malformed > maxBadRows:
		return entity.YieldAnswer{}, fmt.Errorf("defillama: pools: %d rows are malformed", malformed)
	case 2*incomplete > inScope:
		// A few pools without a size are the publisher's gaps; most of them, a field renamed.
		return entity.YieldAnswer{}, fmt.Errorf("defillama: pools: %d of %d rows have no id or size", incomplete, inScope)
	}
	for _, kind := range []entity.YieldKind{entity.YieldKindStablecoin, entity.YieldKindLiquidStaking} {
		if count[kind] == 0 && (kind != entity.YieldKindLiquidStaking || !out.StakingUnread) {
			return entity.YieldAnswer{}, fmt.Errorf("defillama: the answer has no %s pool", kind)
		}
	}
	return out, nil
}

func (row poolRow) pool(kind entity.YieldKind) entity.YieldPool {
	p := entity.YieldPool{
		ID:          row.ID,
		Kind:        kind,
		Chain:       row.Chain,
		Protocol:    row.Project,
		Symbol:      row.Symbol,
		Note:        row.Meta,
		SizeUSD:     *row.Size.value,
		Rate:        row.Rate.value,
		BaseRate:    row.Base.value,
		RewardRate:  row.Reward.value,
		MeanRate30d: row.Mean30d.value,
		OnlyCoin:    len(row.Underlying) == 1 && coinOf(row) != "",
	}
	switch kind {
	case entity.YieldKindStablecoin:
		p.Currency = pegCurrency(row.Symbol)
		// Recorded only when it is the one coin: nothing is priced by it, and the
		// record does not say how many there were.
		if p.OnlyCoin {
			p.Coin = coinOf(row)
		}
	case entity.YieldKindLiquidStaking, entity.YieldKindUnknown:
		// An unknown pool may yet be recognised by its earlier record.
		p.Coin = coinOf(row)
	}
	return p
}

// stakingCategories are the publisher's categories whose protocols issue a
// token for staked coins. Restaking tokens stand for staked coins too.
var stakingCategories = map[string]bool{
	"Liquid Staking":   true,
	"Liquid Restaking": true,
}

// protocolAliases maps a protocol name the pools still use to the one the
// protocol list now has. The pools carry no other key to join on.
var protocolAliases = map[string]string{
	"lido": "lido-liquid-staking",
}

// kindOf decides which kind a single-token pool is; ok is false when it is
// neither.
//
// Staking is recognised by the category of the protocol that runs the pool, not
// by the token's symbol: a lending market holding wstETH shows the same symbol
// and pays a lending rate.
func kindOf(row poolRow, categories map[string]string) (kind entity.YieldKind, ok bool) {
	if row.Stablecoin {
		return entity.YieldKindStablecoin, true
	}
	slug := row.Project
	if alias, renamed := protocolAliases[slug]; renamed {
		slug = alias
	}
	category, known := categories[slug]
	if !known {
		return entity.YieldKindUnknown, true
	}
	return entity.YieldKindLiquidStaking, stakingCategories[category]
}

type protocolRow struct {
	Slug     string `json:"slug"`
	Category string `json:"category"`
}

// categories reads every protocol's category, keyed by its slug, and counts the
// malformed rows it passed over. A list that names no staking protocol is refused:
// by it every staking pool would be something else.
//
// It has a short limit of its own, and its refusal does not hold up the pools, which
// come from another host.
func (c *Client) categories(ctx context.Context) (out map[string]string, bad int, err error) {
	ctx, cancel := context.WithTimeout(ratelimit.WithOwnBackoff(ctx), c.protocolsTimeout)
	defer cancel()
	var rows []lenient[protocolRow]
	if err := c.get(ctx, c.protocolsURL+"/protocols", &rows); err != nil {
		return nil, 0, fmt.Errorf("defillama: protocols: %w", err)
	}
	out = make(map[string]string, len(rows))
	staking := false
	for _, r := range rows {
		if r.bad {
			bad++
			continue
		}
		out[r.row.Slug] = r.row.Category
		staking = staking || stakingCategories[r.row.Category]
	}
	switch {
	case bad > maxBadRows:
		return nil, 0, fmt.Errorf("defillama: protocols: %d rows are malformed", bad)
	case !staking:
		return nil, 0, errors.New("defillama: protocols: the list has no staking protocol")
	}
	return out, bad, nil
}

// CoinPrices reads the current dollar price of coins named as in
// entity.YieldPool.Coin. A coin the publisher has no recent price for is
// absent from the result.
func (c *Client) CoinPrices(ctx context.Context, coins []string) (map[string]decimal.Decimal, error) {
	out := make(map[string]decimal.Decimal, len(coins))
	if len(coins) == 0 {
		return out, nil
	}
	escaped := make([]string, len(coins))
	for i, coin := range coins {
		escaped[i] = url.PathEscape(coin)
	}
	var doc struct {
		Coins map[string]struct {
			Price     number `json:"price"`
			Timestamp int64  `json:"timestamp"`
		} `json:"coins"`
	}
	if err := c.get(ctx, c.coinsURL+"/prices/current/"+strings.Join(escaped, ","), &doc); err != nil {
		return nil, fmt.Errorf("defillama: coin prices: %w", err)
	}
	oldest := c.now().Add(-maxCoinPriceAge)
	for coin, p := range doc.Coins {
		if p.Price.value == nil || !p.Price.value.IsPositive() || time.Unix(p.Timestamp, 0).Before(oldest) {
			continue
		}
		out[coin] = *p.Price.value
	}
	return out, nil
}

// Loans reads the deposits and loans of every pool that lends, by pool id.
//
// The pools' own answer does not say which of them lend, and their protocol's
// category does not either: under "Lending" one protocol states a pool's size as
// deposits less loans and another as deposits. An answer in which nobody has
// borrowed anything is refused: it would pass for a world without lending.
func (c *Client) Loans(ctx context.Context) (map[string]entity.PoolLoans, error) {
	var rows []struct {
		ID       string `json:"pool"`
		Deposits number `json:"totalSupplyUsd"`
		Loans    number `json:"totalBorrowUsd"`
	}
	if err := c.get(ctx, c.poolsURL+"/lendBorrow", &rows); err != nil {
		return nil, fmt.Errorf("defillama: loans: %w", err)
	}
	out := make(map[string]entity.PoolLoans, len(rows))
	lent := false
	for _, r := range rows {
		if r.ID == "" || r.Deposits.value == nil || r.Loans.value == nil ||
			!r.Deposits.value.IsPositive() || r.Loans.value.IsNegative() {
			continue
		}
		lent = lent || r.Loans.value.IsPositive()
		out[r.ID] = entity.PoolLoans{Deposits: *r.Deposits.value, Loans: *r.Loans.value}
	}
	if !lent {
		return nil, errors.New("defillama: the answer has no pool with loans")
	}
	return out, nil
}

// moment is a time that reads as zero when it is missing or malformed: one bad row
// must not cost a pool its other days.
type moment struct{ time.Time }

func (m *moment) UnmarshalJSON(b []byte) error {
	// A failed parse leaves the zero time.
	m.Time, _ = time.Parse(time.RFC3339, strings.Trim(string(b), `"`))
	return nil
}

// chartRow is one reading of a pool's past.
type chartRow struct {
	At   moment `json:"timestamp"`
	Base number `json:"apyBase"`
}

// RateHistory reads the base rate of a pool for each past day the publisher states
// one, oldest first. The day under way is left out: its rate still changes.
//
// A pool the publisher does not know is entity.ErrNoRateHistory; it answers with an
// empty list for one. A refusal does not hold up the client's other requests: the
// caller is expected to pause.
func (c *Client) RateHistory(ctx context.Context, poolID string) ([]entity.DailyRate, error) {
	var doc struct {
		Status string     `json:"status"`
		Data   []chartRow `json:"data"`
	}
	err := c.get(ratelimit.WithOwnBackoff(ctx), c.poolsURL+"/chart/"+url.PathEscape(poolID), &doc)
	switch {
	case errors.Is(err, statusError(http.StatusNotFound)), err == nil && doc.Status == "success" && len(doc.Data) == 0:
		return nil, fmt.Errorf("defillama: chart: %w", entity.ErrNoRateHistory)
	case err != nil:
		return nil, fmt.Errorf("defillama: chart: %w", err)
	case doc.Status != "success":
		return nil, fmt.Errorf("defillama: chart: status %q", doc.Status)
	}
	today := c.now().UTC().Truncate(24 * time.Hour)
	latest := map[time.Time]chartRow{}
	dated := false
	for _, row := range doc.Data {
		if row.At.IsZero() {
			continue
		}
		dated = true
		day := row.At.UTC().Truncate(24 * time.Hour)
		if row.Base.value != nil && day.Before(today) && !row.At.Before(latest[day].At.Time) {
			latest[day] = row
		}
	}
	if !dated {
		return nil, errors.New("defillama: chart: no row has a readable time")
	}
	out := make([]entity.DailyRate, 0, len(latest))
	for _, day := range slices.SortedFunc(maps.Keys(latest), time.Time.Compare) {
		out = append(out, entity.DailyRate{Day: day, BaseRate: *latest[day].Base.value})
	}
	return out, nil
}

// statusError is an answer other than 200.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("status %d", int(e)) }

// get reads one JSON answer into dst, bounded in size and time.
func (c *Client) get(ctx context.Context, target string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", urlerr.Strip(err))
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return urlerr.Strip(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return statusError(resp.StatusCode)
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, c.maxBytes)).Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return fmt.Errorf("answer is larger than %d bytes", tooLarge.Limit)
		}
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}
