//go:build integration

package postgres

import (
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

func (f *sharedFixture) valueOf(t *testing.T, u *entity.User, portfolioID string) *apiv1.PortfolioValueResponse {
	t.Helper()
	resp, err := f.handler.CalculatePortfolioValue(f.as(u), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: portfolioID, QuoteAssetId: f.usd.ID}))
	require.NoError(t, err)
	return resp.Msg
}

// myIncome is the income of what the person counts, over the period the runway of
// the same person took.
func (f *sharedFixture) myIncome(t *testing.T, u *entity.User, includeExcluded *bool) (*apiv1.GetIncomeReportResponse, *apiv1.GetRunwayResponse) {
	t.Helper()
	runway := f.runway(t, u, includeExcluded)
	resp, err := f.handler.GetIncomeReport(f.as(u), connect.NewRequest(&apiv1.GetIncomeReportRequest{
		QuoteAssetId: &f.usd.ID, From: runway.IncomeFrom, To: runway.IncomeTo, IncludeExcludedPortfolios: includeExcluded}))
	require.NoError(t, err)
	return resp.Msg, runway
}

func cents(t *testing.T, raw string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(raw, 10, 64)
	require.NoError(t, err)
	return n
}

func countedIDs(portfolios []*apiv1.CountedPortfolio) []string {
	out := []string{}
	for _, p := range portfolios {
		out = append(out, p.Id)
	}
	return out
}

// A person's total is the map of their balance, and the portfolios they marked with
// the accounts outside any, whoever the portfolios belong to.
func TestMyTotal_IsTheBalanceAndTheSumOfItsParts(t *testing.T) {
	f := newSharedFixture(t)
	const outsideOwner = 100_00 // the manual account of the owner, in no portfolio
	account, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.partner.ID, Name: "partner's", Type: entity.AccountTypeManual})
	require.NoError(t, err)

	check := func(name string, u *entity.User, outside int64, want ...*entity.Portfolio) {
		t.Helper()
		got := f.valueOf(t, u, "")
		drawn := f.balance(t, u)
		assert.InDelta(t, sumOfGroups(drawn)*100, cents(t, got.TotalValueAmount), 0.5, "%s: the map", name)
		sum, ids := outside, []string{}
		var priced, unpriced, excluded uint32
		for _, p := range want {
			one := f.valueOf(t, u, p.ID)
			sum, ids = sum+cents(t, one.TotalValueAmount), append(ids, p.ID)
			priced, unpriced, excluded = priced+one.Coverage.PricedCount, unpriced+one.Coverage.UnpricedCount, excluded+one.ExcludedCount
			assert.Empty(t, one.Portfolios, "%s: one portfolio names itself", name)
			assert.Equal(t, p.ID, one.PortfolioId, name)
		}
		if outside > 0 {
			priced++
		}
		assert.Equal(t, sum, cents(t, got.TotalValueAmount), "%s: the parts", name)
		assert.Equal(t, []uint32{priced, unpriced, excluded},
			[]uint32{got.Coverage.PricedCount, got.Coverage.UnpricedCount, got.ExcludedCount}, "%s: coverage", name)
		assert.Equal(t, drawn.Coverage.UnpricedCount, got.Coverage.UnpricedCount, name)
		assert.ElementsMatch(t, ids, countedIDs(got.Portfolios), name)
		assert.Empty(t, got.PortfolioId, name)
		assert.Empty(t, got.LostPortfolioIds, name)
	}
	check("owner", f.user, outsideOwner, f.main)
	f.marks(t, f.user, f.aside.ID, new(true), nil)
	check("the excluded one marked", f.user, outsideOwner, f.main, f.aside)
	f.marks(t, f.user, f.main.ID, new(false), nil)
	check("a mark taken off", f.user, outsideOwner, f.aside)

	check("nothing at all", f.partner, 0)
	f.hold(t, account, f.usdt, "40", entity.LiquidityLiquid)
	check("open and not marked", f.partner, 40_00)
	f.marks(t, f.partner, f.main.ID, nil, new(true))
	check("marked for the runway alone", f.partner, 40_00)
	f.marks(t, f.partner, f.main.ID, new(true), nil)
	check("guest", f.partner, 40_00, f.main)

	// What has no price is named with its portfolio: a guest's own position in the
	// same asset may well have one.
	unpriced := f.valueOf(t, f.partner, "").Coverage.Unpriced
	require.Len(t, unpriced, 1)
	assert.Equal(t, f.main.ID, unpriced[0].PortfolioId)

	f.shares(t, false)
	got := f.valueOf(t, f.partner, "")
	assert.Equal(t, "4000", got.TotalValueAmount, "access withdrawn")
	assert.Equal(t, []string{f.main.ID}, got.LostPortfolioIds)
	assert.Empty(t, got.Portfolios)
	report, runway := f.myIncome(t, f.partner, nil)
	assert.Equal(t, "0", report.NetValue)
	assert.Equal(t, []string{f.main.ID}, report.LostPortfolioIds)
	assert.Equal(t, runway.LostPortfolioIds, report.LostPortfolioIds)
}

// The total is one sum rounded once. Portfolios that each round up add to more, by
// less than a cent for each.
func TestMyTotal_IsRoundedOnce(t *testing.T) {
	f := newSharedFixture(t)
	before := cents(t, f.valueOf(t, f.partner, "").TotalValueAmount)
	var parts int64
	const n = 3
	for range n {
		p, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.partner.ID, Name: "small"})
		require.NoError(t, err)
		a, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.partner.ID, Name: "small", Type: entity.AccountTypeManual, PortfolioID: p.ID})
		require.NoError(t, err)
		f.hold(t, a, f.usdt, "0.006", entity.LiquidityLiquid)
		parts += cents(t, f.valueOf(t, f.partner, p.ID).TotalValueAmount)
	}
	got := cents(t, f.valueOf(t, f.partner, "").TotalValueAmount) - before
	assert.Equal(t, int64(3), parts, "each is a cent")
	assert.Equal(t, int64(2), got, "0.018 together")
	assert.LessOrEqual(t, parts-got, int64(n))
	assert.InDelta(t, sumOfGroups(f.balance(t, f.partner))*100, got, 0.5)
}

// The income of what a person counts is the income their runway is made of, in one
// report, however many portfolios and people it is over.
func TestMyIncome_IsTheIncomeOfTheRunway(t *testing.T) {
	f := newSharedFixture(t)
	at := f.months[1].AddDate(0, 0, 9)
	f.earn(t, f.manual, "7", at) // outside any portfolio
	f.income(t, f.hot, f.ghost, entity.LedgerIn, "50", at)
	sumOf := func(u *entity.User, portfolios ...*entity.Portfolio) (sum int64) {
		t.Helper()
		_, runway := f.myIncome(t, u, nil)
		for _, p := range portfolios {
			one, err := f.handler.GetIncomeReport(f.as(u), connect.NewRequest(&apiv1.GetIncomeReportRequest{
				PortfolioId: &p.ID, QuoteAssetId: &f.usd.ID, From: runway.IncomeFrom, To: runway.IncomeTo}))
			require.NoError(t, err)
			assert.Empty(t, one.Msg.Portfolios)
			sum += cents(t, one.Msg.NetValue)
		}
		return sum
	}
	check := func(name string, u *entity.User, includeExcluded *bool, outside int64, want ...*entity.Portfolio) {
		t.Helper()
		report, runway := f.myIncome(t, u, includeExcluded)
		assert.Equal(t, runway.IncomeNetValue, report.NetValue, name)
		assert.Equal(t, outside+sumOf(u, want...), cents(t, report.NetValue), name)
		ids := []string{}
		for _, p := range want {
			ids = append(ids, p.ID)
		}
		assert.ElementsMatch(t, ids, countedIDs(report.Portfolios), name)
		assert.Equal(t, includeExcluded != nil, report.IncludesExcludedPortfolios, name)
		events := map[string]bool{}
		for _, e := range report.Unvalued {
			events[e.EventId] = true
		}
		assert.Equal(t, runway.UnvaluedIncomeEvents, int32(len(events)), name)
		if slices.Contains(want, f.main) {
			assert.Len(t, events, 1, name)
		}
	}
	check("owner", f.user, nil, 7_00, f.main)
	check("owner, all they have", f.user, new(true), 7_00, f.main, f.aside)
	f.marks(t, f.user, f.main.ID, nil, new(false))
	check("a mark taken off", f.user, nil, 7_00)
	check("a mark taken off, all they have", f.user, new(true), 7_00, f.main, f.aside)

	check("nothing at all", f.partner, nil, 0)
	f.marks(t, f.partner, f.main.ID, new(true), nil)
	check("marked for the total alone", f.partner, nil, 0)
	f.marks(t, f.partner, f.main.ID, nil, new(true))
	check("guest", f.partner, nil, 0, f.main)
	check("guest, all they have", f.partner, new(true), 0, f.main)
}

// A paper the catalogue lacks is named with its broker to the owner of the event
// and without to a guest, also when both are in one report.
func TestMyIncome_NamesNoBrokerOfOthers(t *testing.T) {
	f, theirs, wallet := twoPeople(t, "0xPartner")
	f.handler = f.handler.WithIncomePayerRefs(map[string]portfolio.IncomePayerRefFunc{
		"test": func(json.RawMessage) (string, error) { return "FIGI", nil }})
	f.earn(t, wallet, "60", f.months[1].AddDate(0, 0, 9))
	_, err := testDB.Pool.Exec(f.ctx, `UPDATE ledger_events SET income_kind = 'dividend', raw = '{"operation": {"x": 1}}' WHERE kind = 'income'`)
	require.NoError(t, err)
	f.marks(t, f.partner, f.main.ID, nil, new(true))
	report, _ := f.myIncome(t, f.partner, nil)
	assert.ElementsMatch(t, []string{theirs.ID, f.main.ID}, countedIDs(report.Portfolios))
	got := map[string]int32{}
	for _, p := range report.UnresolvedPayers {
		assert.Equal(t, "FIGI", p.Ref)
		got[p.RefSource] = p.Events
	}
	assert.Equal(t, map[string]int32{"test": 1, "": 4}, got)
}

// An administrator is given their own figures and not everybody's, and an id that
// is wrong is refused and does not become everything.
func TestMyFigures_WhoAndWhat(t *testing.T) {
	f := newSharedFixture(t)
	admin := f.otherUser(t)
	assert.Equal(t, "0", f.valueOf(t, admin, "").TotalValueAmount)
	report, _ := f.myIncome(t, admin, new(true))
	assert.True(t, proto.Equal(&apiv1.GetIncomeReportResponse{QuoteAssetId: f.usd.ID, ValueDecimals: 2, GrossValue: "0", TaxValue: "0", NetValue: "0",
		IncludesExcludedPortfolios: true}, report), "%v", report)

	from, to := timestamppb.New(f.months[0]), timestamppb.New(time.Now())
	for _, u := range []*entity.User{f.user, admin} {
		for id, want := range map[string]connect.Code{
			"00000000-0000-4000-8000-000000000001": connect.CodeNotFound, "main": connect.CodeInvalidArgument, " ": connect.CodeInvalidArgument,
		} {
			_, err := f.handler.CalculatePortfolioValue(f.as(u), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: id, QuoteAssetId: f.usd.ID}))
			assert.Equal(t, want, connect.CodeOf(err), "value: %q: %v", id, err)
			for _, req := range []*apiv1.GetIncomeReportRequest{{PortfolioId: &id}, {AccountId: &id}} {
				req.From, req.To, req.QuoteAssetId = from, to, &f.usd.ID
				_, err = f.handler.GetIncomeReport(f.as(u), connect.NewRequest(req))
				assert.Equal(t, want, connect.CodeOf(err), "income: %q: %v", id, err)
			}
		}
		for name, req := range map[string]*apiv1.GetIncomeReportRequest{
			"both": {PortfolioId: &f.main.ID, AccountId: &f.hot.ID}, "an empty portfolio": {PortfolioId: new("")}, "an empty account": {AccountId: new("")},
		} {
			req.From, req.To, req.QuoteAssetId = from, to, &f.usd.ID
			_, err := f.handler.GetIncomeReport(f.as(u), connect.NewRequest(req))
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
		}
	}
}
