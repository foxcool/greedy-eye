package analytics

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
)

const (
	known         = apiv1.RunwayStatus_RUNWAY_STATUS_KNOWN
	burnUnknown   = apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN
	incomeCovers  = apiv1.RunwayStatus_RUNWAY_STATUS_INCOME_COVERS
	zeroBurn      = apiv1.RunwayStatus_RUNWAY_STATUS_ZERO_BURN
	unpriced      = apiv1.RunwayStatus_RUNWAY_STATUS_UNPRICED
	beyondHorizon = apiv1.RunwayStatus_RUNWAY_STATUS_BEYOND_HORIZON
)

// TestSplitLiquidity_SixStates: only liquid is liquid, the four frozen states are
// locked, an empty one is neither, and the three sums make the total.
func TestSplitLiquidity_SixStates(t *testing.T) {
	money, err := splitLiquidity([]*apiv1.LiquidityValue{
		{Liquidity: "", Value: "100", StableValue: "100", UnpricedCount: 9, UnpricedStableCount: 9},
		{Liquidity: "liquid", Value: "20000", StableValue: "5000", UnpricedCount: 2, UnpricedStableCount: 1},
		{Liquidity: "staked", Value: "3000", StableValue: "3000", UnpricedCount: 9},
		{Liquidity: "unbonding", Value: "40000"},
		{Liquidity: "locked", Value: "500000"},
		{Liquidity: "vesting", Value: "6000000"},
	}, 2)
	require.NoError(t, err)
	assert.Equal(t, "200", money.liquid.String())
	assert.Equal(t, "65430", money.locked.String())
	assert.Equal(t, "1", money.unflagged.String())
	assert.Equal(t, "65631", money.total().String())
	assert.Equal(t, "50", money.liquidStable.String(), "a stable coin that is staked is not at hand")
	assert.Equal(t, uint32(2), money.unpriced)
	assert.Equal(t, uint32(1), money.unpricedStable)
	share, ok := money.stableShare()
	assert.True(t, ok)
	assert.Equal(t, "0.25", share.String())

	_, err = splitLiquidity([]*apiv1.LiquidityValue{{Liquidity: "liquid", Value: "n/a", StableValue: "0"}}, 2)
	assert.Error(t, err)
}

func TestSplitLiquidity_UnknownStateIsNotLiquid(t *testing.T) {
	money, err := splitLiquidity([]*apiv1.LiquidityValue{{Liquidity: "bonded", Value: "100", StableValue: "0"}}, 0)
	require.NoError(t, err)
	assert.True(t, money.liquid.IsZero())
	assert.Equal(t, "100", money.unflagged.String())
	_, ok := money.stableShare()
	assert.False(t, ok, "nothing is liquid, so there is no share of it")
}

// TestBuildRunway: every denominator that cannot be divided by gives a status
// and no number, and what the other lengths can still say, they say.
func TestBuildRunway(t *testing.T) {
	type want struct {
		status apiv1.RunwayStatus
		months string
	}
	held := liquiditySplit{liquid: dec("12000"), liquidStable: dec("3000")}
	for name, tc := range map[string]struct {
		money                             liquiditySplit
		burn                              string // empty: no figure applies
		income                            string
		withIncome, withoutIncome, stable want
	}{
		"burn over income":     {held, "2000", "1000", want{known, "12.0"}, want{known, "6.0"}, want{known, "1.5"}},
		"rounded down":         {held, "7", "0.01", want{beyondHorizon, ""}, want{beyondHorizon, ""}, want{known, "428.5"}},
		"burn unknown":         {held, "", "1000", want{burnUnknown, ""}, want{burnUnknown, ""}, want{burnUnknown, ""}},
		"zero burn":            {held, "0", "1000", want{zeroBurn, ""}, want{zeroBurn, ""}, want{zeroBurn, ""}},
		"zero burn, no income": {held, "0", "0", want{zeroBurn, ""}, want{zeroBurn, ""}, want{zeroBurn, ""}},
		"income equals burn":   {held, "2000", "2000", want{incomeCovers, ""}, want{known, "6.0"}, want{known, "1.5"}},
		"income over burn":     {held, "2000", "5000", want{incomeCovers, ""}, want{known, "6.0"}, want{known, "1.5"}},
		"a cent short":         {held, "2000", "1999.99", want{beyondHorizon, ""}, want{known, "6.0"}, want{known, "1.5"}},
		"exactly the horizon":  {held, "10", "0", want{known, "1200.0"}, want{known, "1200.0"}, want{known, "300.0"}},
		"past the horizon":     {held, "9.99", "0", want{beyondHorizon, ""}, want{beyondHorizon, ""}, want{known, "300.3"}},
		"income is negative":   {held, "2000", "-1000", want{known, "4.0"}, want{known, "6.0"}, want{known, "1.5"}},
		"nothing held":         {liquiditySplit{}, "2000", "0", want{known, "0.0"}, want{known, "0.0"}, want{known, "0.0"}},
		"more debt than money": {liquiditySplit{liquid: dec("-5000")}, "2000", "0", want{known, "0.0"}, want{known, "0.0"}, want{known, "0.0"}},
		"nothing priced":       {liquiditySplit{unpriced: 3, unpricedStable: 1}, "2000", "0", want{unpriced, ""}, want{unpriced, ""}, want{unpriced, ""}},
		"nothing priced, income covers": {liquiditySplit{unpriced: 3}, "2000", "2000",
			want{incomeCovers, ""}, want{unpriced, ""}, want{known, "0.0"}},
		"stable part not priced": {liquiditySplit{liquid: dec("12000"), unpriced: 1, unpricedStable: 1}, "2000", "0",
			want{known, "6.0"}, want{known, "6.0"}, want{unpriced, ""}},
	} {
		t.Run(name, func(t *testing.T) {
			var burn *decimal.Decimal
			if tc.burn != "" {
				burn = new(dec(tc.burn))
			}
			got := buildRunway(tc.money, burn, dec(tc.income))
			for which, pair := range map[string]struct {
				got  *apiv1.RunwayMonths
				want want
			}{
				"with income":    {got.withIncome, tc.withIncome},
				"without income": {got.withoutIncome, tc.withoutIncome},
				"stable only":    {got.stableOnly, tc.stable},
			} {
				assert.Equal(t, pair.want.status, pair.got.GetStatus(), which)
				assert.Equal(t, pair.want.months, pair.got.GetMonths(), which)
				assert.Equal(t, pair.want.status == known, pair.got.Months != nil, "%s: a number comes with KNOWN only", which)
			}
		})
	}
}

func TestIncomePeriod(t *testing.T) {
	// Already January in Moscow, still December in UTC.
	from, to := incomePeriod(time.Date(2027, 1, 1, 1, 0, 0, 0, time.FixedZone("MSK", 3*3600)))
	assert.Equal(t, time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC), from)
	assert.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), to)
}

func TestRunwayNotes(t *testing.T) {
	unread := []*apiv1.UnreadSpending{
		{AccountName: "exchange"},
		{AccountName: "aside", InExcludedPortfolio: true},
		{AccountName: "cold", Chain: "eth", InExcludedPortfolio: true},
	}
	notes := runwayNotes(liquiditySplit{liquid: dec("300"), liquidStable: dec("100")}, 5, unread, 0)
	require.Len(t, notes, 3)
	assert.Contains(t, notes[0], "33.3% of the liquid money is in currencies and listed stablecoins")
	assert.Contains(t, notes[1], "5 income event(s) have no price")
	assert.Contains(t, notes[1], "may be too low or too high")
	assert.Contains(t, notes[2], "does not see what is spent from: aside, cold on eth")
	assert.Empty(t, runwayNotes(liquiditySplit{}, 0, unread[:1], 0))
	assert.Len(t, runwayNotes(liquiditySplit{}, 0, nil, 2), 1)
}

// runwayPortfolio answers the calls GetRunway makes and records how it asked.
type runwayPortfolio struct {
	PortfolioClient
	portfolios []*apiv1.Portfolio
	accounts   []*apiv1.Account
	liquidity  *apiv1.GetLiquidityResponse
	burn       *apiv1.GetBurnResponse
	income     map[string]string // net value by portfolio or account id

	asked           []string // whose income was read
	includeExcluded []bool   // the flag of each call that has one
	quotes          []string
	period          [2]time.Time
}

func (p *runwayPortfolio) ListPortfolios(_ context.Context, req *connect.Request[apiv1.ListPortfoliosRequest]) (*connect.Response[apiv1.ListPortfoliosResponse], error) {
	if req.Msg.GetSharedWithMe() {
		return connect.NewResponse(&apiv1.ListPortfoliosResponse{}), nil
	}
	// One portfolio a page, so a reader of the first page alone loses the rest.
	i := 0
	for i < len(p.portfolios) && req.Msg.PageToken != nil && p.portfolios[i].Id != req.Msg.GetPageToken() {
		i++
	}
	resp := &apiv1.ListPortfoliosResponse{}
	if i < len(p.portfolios) {
		resp.Portfolios = p.portfolios[i : i+1]
	}
	if i+1 < len(p.portfolios) {
		resp.NextPageToken = p.portfolios[i+1].Id
	}
	return connect.NewResponse(resp), nil
}

func (p *runwayPortfolio) ListAccounts(context.Context, *connect.Request[apiv1.ListAccountsRequest]) (*connect.Response[apiv1.ListAccountsResponse], error) {
	return connect.NewResponse(&apiv1.ListAccountsResponse{Accounts: p.accounts}), nil
}

func (p *runwayPortfolio) GetLiquidity(_ context.Context, req *connect.Request[apiv1.GetLiquidityRequest]) (*connect.Response[apiv1.GetLiquidityResponse], error) {
	p.includeExcluded = append(p.includeExcluded, req.Msg.GetIncludeExcludedPortfolios())
	p.quotes = append(p.quotes, req.Msg.GetQuoteAssetId())
	return connect.NewResponse(p.liquidity), nil
}

func (p *runwayPortfolio) GetBurn(_ context.Context, req *connect.Request[apiv1.GetBurnRequest]) (*connect.Response[apiv1.GetBurnResponse], error) {
	p.includeExcluded = append(p.includeExcluded, req.Msg.GetIncludeExcludedPortfolios())
	p.quotes = append(p.quotes, req.Msg.GetQuoteAssetId())
	return connect.NewResponse(p.burn), nil
}

func (p *runwayPortfolio) GetIncomeReport(_ context.Context, req *connect.Request[apiv1.GetIncomeReportRequest]) (*connect.Response[apiv1.GetIncomeReportResponse], error) {
	id := req.Msg.GetPortfolioId() + req.Msg.GetAccountId()
	p.asked = append(p.asked, id)
	p.quotes = append(p.quotes, req.Msg.GetQuoteAssetId())
	p.period = [2]time.Time{req.Msg.From.AsTime(), req.Msg.To.AsTime()}
	resp := &apiv1.GetIncomeReportResponse{ValueDecimals: 2, NetValue: "0"}
	// One event with two unpriced assets, listed once for each.
	if net, ok := p.income[id]; ok {
		resp.NetValue, resp.Unvalued = net, []*apiv1.UnvaluedIncome{{EventId: id, AssetId: "a"}, {EventId: id, AssetId: "b"}}
	}
	return connect.NewResponse(resp), nil
}

func newRunwayPortfolio() *runwayPortfolio {
	inPortfolio := "main"
	return &runwayPortfolio{
		portfolios: []*apiv1.Portfolio{
			{Id: "main", Marks: &apiv1.PortfolioMarks{InRunway: true}},
			{Id: "aside", ExcludedFromTotals: true, Marks: &apiv1.PortfolioMarks{InTotal: true}},
			{Id: "stocks", Marks: &apiv1.PortfolioMarks{InRunway: true}}},
		accounts: []*apiv1.Account{
			{Id: "wallet", PortfolioId: &inPortfolio, Type: apiv1.AccountType_ACCOUNT_TYPE_WALLET},
			{Id: "loose", Type: apiv1.AccountType_ACCOUNT_TYPE_WALLET},
			{Id: "key", Type: apiv1.AccountType_ACCOUNT_TYPE_SERVICE},
		},
		liquidity: &apiv1.GetLiquidityResponse{
			ValueDecimals: 2, ExcludedCount: 4, ExcludedValue: "77",
			ByLiquidity: []*apiv1.LiquidityValue{
				{Liquidity: "", Value: "5000", StableValue: "0"},
				{Liquidity: "liquid", Value: "1000000", StableValue: "400000"},
				{Liquidity: "staked", Value: "200000", StableValue: "0"},
			},
			Coverage: &apiv1.ValuationCoverage{UnpricedCount: 1, PricesAsOf: timestamppb.New(time.Unix(1, 0))},
		},
		burn: &apiv1.GetBurnResponse{
			ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_OBSERVED, MonthlyValue: new("200000"),
			ObservedMonthlyValue: new("200000"), CoveredMonths: 4, ObservedUnclassifiedShare: new("0.3000"),
			ObservedParValue: new("100"), Unread: []*apiv1.UnreadSpending{{AccountName: "exchange"}},
		},
		// Four months of income came to 3600 and 600: a year's sum, not a rate.
		income: map[string]string{"main": "360000", "aside": "600000", "loose": "240000"},
	}
}

func getRunway(t *testing.T, p *runwayPortfolio, req *apiv1.GetRunwayRequest) *apiv1.GetRunwayResponse {
	t.Helper()
	md := &fakeMD{assets: map[string]*apiv1.Asset{"USD": {Id: "usd-id"}, "EUR": {Id: "eur-id"}}}
	h := NewHandler(p, testLogger()).WithMarketDataClient(md)
	h.now = func() time.Time { return time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC) }
	ctx := middleware.ContextWithUser(context.Background(), &entity.User{ID: "u1"})
	resp, err := h.GetRunway(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	return resp.Msg
}

// TestGetRunway_Terms: the income of a year is divided by twelve whatever part
// of it paid, over every portfolio in totals and the accounts outside any, and
// the burn and the footer are passed through as they came.
func TestGetRunway_Terms(t *testing.T) {
	p := newRunwayPortfolio()
	got := getRunway(t, p, &apiv1.GetRunwayRequest{})

	assert.Equal(t, []string{"main", "stocks", "loose"}, p.asked)
	assert.Equal(t, [2]time.Time{
		time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}, p.period)
	assert.Equal(t, p.period, [2]time.Time{got.IncomeFrom.AsTime(), got.IncomeTo.AsTime()})
	assert.Equal(t, "600000", got.IncomeNetValue)
	assert.Equal(t, "50000", got.MonthlyIncomeValue, "6000 over twelve months")
	assert.Equal(t, int32(2), got.UnvaluedIncomeEvents, "main and loose, each once")

	assert.Equal(t, "1205000", got.TotalValue)
	assert.Equal(t, "1000000", got.LiquidValue)
	assert.Equal(t, "200000", got.LockedValue)
	assert.Equal(t, "5000", got.UnflaggedValue)
	assert.Equal(t, "400000", got.LiquidStableValue)
	assert.Equal(t, "0.4000", got.GetLiquidStableShare())
	assert.Equal(t, "6.6", got.Months.GetMonths(), "10000 / (2000 - 500), rounded down")
	assert.Equal(t, "5.0", got.MonthsWithoutIncome.GetMonths())
	assert.Equal(t, "2.0", got.StableMonths.GetMonths())

	assert.Same(t, p.burn, got.Burn)
	assert.Same(t, p.liquidity.Coverage, got.Coverage)
	assert.Equal(t, uint32(4), got.ExcludedCount)
	assert.Equal(t, "77", got.ExcludedValue)
	assert.False(t, got.IncludesExcludedPortfolios)
	for _, q := range p.quotes {
		assert.Equal(t, "usd-id", q, "every term in one currency")
	}
}

// TestGetRunway_IncludesExcludedPortfolios: the flag reaches the liquid money,
// the burn and the income, and the answer says it did.
func TestGetRunway_IncludesExcludedPortfolios(t *testing.T) {
	p := newRunwayPortfolio()
	got := getRunway(t, p, &apiv1.GetRunwayRequest{QuoteAssetId: new("EUR"), IncludeExcludedPortfolios: new(true)})
	assert.Equal(t, []bool{true, true}, p.includeExcluded)
	assert.Equal(t, []string{"main", "aside", "stocks", "loose"}, p.asked)
	assert.Equal(t, "1200000", got.IncomeNetValue)
	assert.True(t, got.IncludesExcludedPortfolios)
	assert.Equal(t, "eur-id", got.QuoteAssetId)
	assert.Equal(t, "eur-id", p.quotes[0])
}

// TestGetRunway_BurnUnknownKeepsTheTerms: with no burn there is no number, and
// everything else is still told.
func TestGetRunway_BurnUnknownKeepsTheTerms(t *testing.T) {
	p := newRunwayPortfolio()
	p.burn = &apiv1.GetBurnResponse{ValueDecimals: 2, Source: apiv1.BurnSource_BURN_SOURCE_UNKNOWN, ObservedUnknownReason: "too few months"}
	got := getRunway(t, p, &apiv1.GetRunwayRequest{})
	assert.Equal(t, burnUnknown, got.Months.GetStatus())
	assert.Nil(t, got.Months.Months)
	assert.Equal(t, "1000000", got.LiquidValue)
	assert.Equal(t, "200000", got.LockedValue)
	assert.Equal(t, "50000", got.MonthlyIncomeValue)
	assert.Equal(t, "too few months", got.Burn.GetObservedUnknownReason())
}

func TestGetRunway_NeedsAUser(t *testing.T) {
	h := NewHandler(newRunwayPortfolio(), testLogger()).WithMarketDataClient(&fakeMD{})
	_, err := h.GetRunway(context.Background(), connect.NewRequest(&apiv1.GetRunwayRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

// TestEachPage: every page is read once, and a cursor that cannot make progress
// is an error rather than an endless walk or a sum over a part.
func TestEachPage(t *testing.T) {
	type page struct {
		next string
		rows int
	}
	for name, tc := range map[string]struct {
		pages   []page
		wantErr bool
	}{
		"one page":             {[]page{{"", 2}}, false},
		"nothing at all":       {[]page{{"", 0}}, false},
		"an empty last page":   {[]page{{"a", 2}, {"", 0}}, false},
		"three pages":          {[]page{{"a", 2}, {"b", 2}, {"", 1}}, false},
		"a repeated cursor":    {[]page{{"a", 2}, {"a", 2}}, true},
		"a cursor and no rows": {[]page{{"a", 2}, {"b", 0}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			err := eachPage(func(token *string) (string, int, error) {
				require.Less(t, reads, len(tc.pages), "read past the end")
				if reads == 0 {
					assert.Nil(t, token)
				} else {
					assert.Equal(t, tc.pages[reads-1].next, *token)
				}
				p := tc.pages[reads]
				reads++
				return p.next, p.rows, nil
			})
			assert.Equal(t, tc.wantErr, err != nil, "%v", err)
			assert.Len(t, tc.pages, reads)
		})
	}
}
