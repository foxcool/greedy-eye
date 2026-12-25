//go:build integration

package postgres

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

func (f *sharedFixture) marks(t *testing.T, u *entity.User, portfolioID string, inTotal, inRunway *bool) *apiv1.PortfolioMarks {
	t.Helper()
	resp, err := f.handler.SetPortfolioMarks(f.as(u), connect.NewRequest(&apiv1.SetPortfolioMarksRequest{PortfolioId: portfolioID, InTotal: inTotal, InRunway: inRunway}))
	require.NoError(t, err)
	return resp.Msg
}

// figures is everything the runway of a person is made of, without what is said
// in words: how an account is read is told to its owner only.
func (f *sharedFixture) figures(t *testing.T, u *entity.User) *apiv1.GetRunwayResponse {
	t.Helper()
	runway := f.runway(t, u, nil)
	runway.CalculatedAt, runway.Burn.Warnings, runway.Burn.Unread = nil, nil, nil
	for _, m := range runway.Burn.Months {
		m.Gaps = nil
	}
	return runway
}

func (f *sharedFixture) balance(t *testing.T, u *entity.User) *apiv1.GetHeatmapResponse {
	t.Helper()
	resp, err := f.analytics.GetHeatmap(f.as(u), connect.NewRequest(&apiv1.GetHeatmapRequest{
		Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE, QuoteAssetId: f.usd.ID, GroupBy: apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT}))
	require.NoError(t, err)
	resp.Msg.CalculatedAt = nil
	return resp.Msg
}

func requireEqual(t *testing.T, want, got proto.Message, name string) {
	t.Helper()
	require.True(t, proto.Equal(want, got), "%s\nwant %v\ngot  %v", name, want, got)
}

// A portfolio of one's own counts by excluded_from_totals until it is marked, each
// mark is for its own figures, and an old client that changes the flag is obeyed.
func TestMarks_OfOnesOwn(t *testing.T) {
	f := newSharedFixture(t)
	total := func() string { return f.figures(t, f.user).TotalValue }
	drawn := func() int { return len(f.balance(t, f.user).Nodes) }
	before, nodes := total(), drawn()

	got := f.marks(t, f.user, f.aside.ID, nil, new(true))
	assert.False(t, got.InTotal)
	assert.True(t, got.InRunway)
	withAside := total()
	assert.NotEqual(t, before, withAside)
	assert.Equal(t, nodes, drawn(), "the total is another mark")
	f.marks(t, f.user, f.aside.ID, new(true), new(false))
	assert.Equal(t, before, total())
	assert.Greater(t, drawn(), nodes)

	flag := func(excluded bool) {
		_, err := f.handler.UpdatePortfolio(f.as(f.user), connect.NewRequest(&apiv1.UpdatePortfolioRequest{
			Portfolio: &apiv1.Portfolio{Id: f.aside.ID, ExcludedFromTotals: excluded}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"excluded_from_totals"}}}))
		require.NoError(t, err)
	}
	flag(false)
	assert.Equal(t, withAside, total(), "an old client included it")
	f.marks(t, f.user, f.aside.ID, new(false), new(false))
	assert.Equal(t, before, total())
	flag(true)
	assert.Equal(t, before, total(), "and excluded it")
	assert.Equal(t, nodes, drawn())
	flag(false)
	assert.Equal(t, withAside, total(), "the mark made before both changes does not come back")

	f.marks(t, f.user, f.main.ID, new(false), new(false))
	f.marks(t, f.user, f.aside.ID, new(false), new(false))
	without := total()
	flag(false)
	assert.Equal(t, without, total(), "a client that writes the flag as it is changes nothing")
	flag(true)
	flag(false)
	assert.NotEqual(t, without, total())
	assert.False(t, f.ownMarks(t)[f.main.ID].InTotal, "the mark on another portfolio stays")

	// What the owner deleted they need not be told is gone.
	f.marks(t, f.user, f.aside.ID, new(true), new(true))
	_, err := f.handler.DeletePortfolio(f.as(f.user), connect.NewRequest(&apiv1.DeletePortfolioRequest{Id: f.aside.ID}))
	require.NoError(t, err)
	assert.Empty(t, f.figures(t, f.user).LostPortfolioIds)
}

func (f *sharedFixture) ownMarks(t *testing.T) map[string]*apiv1.PortfolioMarks {
	t.Helper()
	list, err := f.handler.ListPortfolios(f.as(f.user), connect.NewRequest(&apiv1.ListPortfoliosRequest{}))
	require.NoError(t, err)
	out := map[string]*apiv1.PortfolioMarks{}
	for _, p := range list.Msg.Portfolios {
		out[p.Id] = p.Marks
	}
	return out
}

// What is spent is read over the portfolios whose money the runway counts, not
// over those of the total.
func TestMarks_SpendingGoesWithTheRunway(t *testing.T) {
	f := newSharedFixture(t)
	f.spend(t, f.cold.ID, "0xshop", "70", f.months[1].AddDate(0, 0, 9), "", "")
	report, burn := f.spent(t, f.user)
	money := f.figures(t, f.user).TotalValue

	f.marks(t, f.user, f.aside.ID, new(true), new(false))
	gotReport, gotBurn := f.spent(t, f.user)
	assert.Equal(t, report.Value, gotReport.Value)
	assert.Equal(t, burn.GetObservedMonthlyValue(), gotBurn.GetObservedMonthlyValue())
	assert.Equal(t, money, f.figures(t, f.user).TotalValue)

	f.marks(t, f.user, f.aside.ID, new(false), new(true))
	gotReport, gotBurn = f.spent(t, f.user)
	held, err := f.handler.GetLiquidity(f.as(f.user), connect.NewRequest(&apiv1.GetLiquidityRequest{QuoteAssetId: &f.usd.ID}))
	require.NoError(t, err)
	var names []string
	for _, p := range held.Msg.Portfolios {
		names = append(names, p.Name)
	}
	assert.Equal(t, []string{"main", "aside"}, names, "what the income and the budgets are asked for")
	assert.Equal(t, "607000", gotReport.Value)
	assert.NotEqual(t, burn.GetObservedMonthlyValue(), gotBurn.GetObservedMonthlyValue())
	assert.NotEqual(t, money, f.figures(t, f.user).TotalValue)
}

// The burn names to a guest the accounts of the portfolio, without the number a
// name was made of, and says nothing of the others, not even how many there are.
func TestBurn_AccountsAGuestIsTold(t *testing.T) {
	f := newSharedFixture(t)
	const number = "2000000001"
	account := func(name string, kind entity.AccountType, portfolioID string, data map[string]string) *entity.Account {
		a, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.user.ID, Name: name, Type: kind, PortfolioID: portfolioID, Data: data})
		require.NoError(t, err)
		return a
	}
	broker := account("Broker ("+number+")", entity.AccountTypeBroker, f.main.ID, map[string]string{entity.BrokerAccountDataKey: number})
	broken := account("broken inside", entity.AccountTypeWallet, f.main.ID, map[string]string{"address": "0xinside"})
	outside := account("broken outside", entity.AccountTypeWallet, f.aside.ID, map[string]string{"address": "0xoutside"})
	_, err := testDB.Pool.Exec(f.ctx, `UPDATE accounts SET data = '{"address": 1}' WHERE id = ANY($1)`, []string{broken.ID, outside.ID})
	require.NoError(t, err)

	burn := func(u *entity.User) (map[string]string, string) {
		t.Helper()
		resp, err := f.handler.GetBurn(f.as(u), connect.NewRequest(&apiv1.GetBurnRequest{QuoteAssetId: &f.usd.ID, PortfolioId: &f.main.ID}))
		require.NoError(t, err)
		named := map[string]string{}
		for _, u := range resp.Msg.Unread {
			named[u.AccountId] = u.AccountName
		}
		return named, strings.Join(resp.Msg.Warnings, "\n")
	}
	named, warnings := burn(f.user)
	assert.Equal(t, map[string]string{broker.ID: broker.Name, broken.ID: broken.Name}, named)
	assert.Contains(t, warnings, "2 accounts of the owner cannot be read")
	named, warnings = burn(f.partner)
	assert.Equal(t, map[string]string{broker.ID: "Broker", broken.ID: "account"}, named)
	assert.Contains(t, warnings, "not every address is known")
	assert.NotContains(t, warnings, "cannot be read")

	f.marks(t, f.partner, f.main.ID, nil, new(true))
	own := f.figures(t, f.partner) // the same over the partner's own set
	assert.NotContains(t, strings.Join(own.Notes, "\n"), "outside")
	_, mine := f.spent(t, f.partner)
	for _, u := range mine.Unread {
		assert.NotEqual(t, outside.ID, u.AccountId)
		assert.NotContains(t, u.AccountName, number)
	}
}

// Two people who count the same portfolios are given the same figures, whose ever
// they are, and money sent from one to the other is counted in neither.
func TestMarks_SameSetSameFigures(t *testing.T) {
	f, theirs, wallet := twoPeople(t, "0xPartner")
	f.opensBack(t, theirs)
	at := f.months[1].AddDate(0, 0, 9)
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE accounts SET portfolio_id = $1 WHERE id = $2", f.main.ID, f.manual.ID)
	require.NoError(t, err) // else it counts for the owner alone
	f.hold(t, wallet, f.usdt, "800", entity.LiquidityLiquid)
	f.earn(t, wallet, "60", at)
	f.spend(t, wallet.ID, "0xshop", "120", at, "", "")
	private, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.partner.ID, Name: "private"})
	require.NoError(t, err)
	f.spend(t, wallet.ID, "0xshop", "40", at, entity.ExpenseSpend, private.ID)
	f.spend(t, wallet.ID, "0xhot", "700", at, "", "")
	f.spend(t, f.hot.ID, "0xpartner", "900", at, "", "")

	alone := f.figures(t, f.user)
	f.marks(t, f.partner, f.main.ID, new(true), new(true))
	requireEqual(t, alone, f.figures(t, f.user), "the partner's mark is the partner's")
	f.marks(t, f.user, theirs.ID, new(true), new(true))

	owner, partner := f.figures(t, f.user), f.figures(t, f.partner)
	requireEqual(t, owner, partner, "runway")
	assert.NotEqual(t, alone.TotalValue, owner.TotalValue)
	assert.NotEqual(t, alone.IncomeNetValue, owner.IncomeNetValue)
	require.NotNil(t, owner.Burn.TransfersToOthers)
	assert.Equal(t, int32(2), owner.Burn.TransfersToOthers.Events)
	assert.Equal(t, "160000", owner.Burn.TransfersToOthers.Value)
	ownerReport, _ := f.spent(t, f.user)
	partnerReport, _ := f.spent(t, f.partner)
	assert.Equal(t, "616000", ownerReport.Value, "6000 and what was spent from the partner's")
	ownerReport.Unread, ownerReport.Gaps, partnerReport.Unread, partnerReport.Gaps = nil, nil, nil, nil // told to the owner only
	requireEqual(t, ownerReport, partnerReport, "spending")

	ownerMap, partnerMap := f.balance(t, f.user), f.balance(t, f.partner)
	assert.ElementsMatch(t, nodeKeys(ownerMap), nodeKeys(partnerMap))
	assert.InDelta(t, sumOfGroups(ownerMap), sumOfGroups(partnerMap), 0.01)
	assert.Contains(t, nodeKeys(partnerMap), f.hot.Name)
}

func nodeKeys(m *apiv1.GetHeatmapResponse) (out []string) {
	for _, n := range m.Nodes {
		out = append(out, n.Label)
	}
	return out
}

func sumOfGroups(m *apiv1.GetHeatmapResponse) (sum float64) {
	for _, n := range m.Nodes {
		if n.ParentId == "" {
			sum += n.Size
		}
	}
	return sum
}

// A market too thin for all the owner has is thin in everybody's figures, and one
// the partner alone is too big for is not in the owner's portfolio.
func TestMarks_MarketIsJudgedByEachOwner(t *testing.T) {
	f := newSharedFixture(t)
	f.marks(t, f.partner, f.main.ID, new(true), new(true))
	account, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.partner.ID, Name: "partner's", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	mine, theirs := f.coin(t, "Mine"), f.coin(t, "Theirs")
	f.hold(t, f.hot, mine, "1000", entity.LiquidityLiquid)
	f.hold(t, f.manual, mine, "900000", entity.LiquidityLiquid) // the owner's, elsewhere
	f.hold(t, f.hot, theirs, "1000", entity.LiquidityLiquid)
	f.hold(t, account, theirs, "900000", entity.LiquidityLiquid)
	f.hold(t, account, mine, "10", entity.LiquidityLiquid)
	unpriced := func(c *apiv1.ValuationCoverage) (out []string) {
		for _, u := range c.Unpriced {
			if u.Reason == apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET {
				out = append(out, u.HoldingId)
			}
		}
		return out
	}
	want := f.thinRows(t, map[string]*entity.Asset{f.hot.ID: mine, account.ID: theirs})
	assert.ElementsMatch(t, want, unpriced(f.figures(t, f.partner).Coverage), "liquidity")
	assert.ElementsMatch(t, want, unpriced(f.balance(t, f.partner).Coverage), "heatmap")
}

// A market is weighed against what counts anywhere for the owner of a portfolio,
// so a paper portfolio is left out by its marks as it is by the flag, one marked to
// count is weighed though it has the flag, and everybody is given one answer.
func TestMarks_DepthGoesByTheOwnersMarks(t *testing.T) {
	f := newSharedFixture(t)
	thin := func(c *apiv1.ValuationCoverage) (n int) {
		for _, u := range c.Unpriced {
			if u.Reason == apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET {
				n++
			}
		}
		return n
	}

	// Flagged, and marked to count: a million units is not worth a million.
	flagged := f.coin(t, "Flagged")
	f.hold(t, f.cold, flagged, "900000", entity.LiquidityLiquid)
	before := f.figures(t, f.user)
	drawn := sumOfGroups(f.balance(t, f.user))
	assert.Zero(t, thin(before.Coverage))
	f.marks(t, f.user, f.aside.ID, new(true), new(true))
	got, shown := f.figures(t, f.user), f.balance(t, f.user)
	assert.Equal(t, 1, thin(got.Coverage), "liquidity")
	assert.Equal(t, 1, thin(shown.Coverage), "heatmap")
	assert.InDelta(t, drawn+6000, sumOfGroups(shown), 0.01, "its stablecoins and not the coin")
	f.marks(t, f.user, f.aside.ID, new(true), new(false))
	assert.Equal(t, 1, thin(f.balance(t, f.user).Coverage), "marked for the total alone")
	f.marks(t, f.user, f.aside.ID, new(false), new(true))
	assert.Equal(t, 1, thin(f.figures(t, f.user).Coverage), "marked for the runway alone")

	// Not flagged, and marked not to count: it takes no value from the real one.
	paper, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: "paper"})
	require.NoError(t, err)
	model, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.user.ID, Name: "model", Type: entity.AccountTypeManual, PortfolioID: paper.ID})
	require.NoError(t, err)
	coin := f.coin(t, "Modelled")
	f.hold(t, model, coin, "900000", entity.LiquidityLiquid)
	f.hold(t, f.hot, coin, "100", entity.LiquidityLiquid)
	f.marks(t, f.partner, f.main.ID, new(true), new(true))
	real := func(want int, name string) {
		t.Helper()
		owner, guest := f.value(t, f.user), f.value(t, f.partner)
		assert.Equal(t, want, thin(owner.Coverage), name)
		assert.Equal(t, owner.TotalValueAmount, guest.TotalValueAmount, name)
		assert.Equal(t, want, thin(guest.Coverage), name)
		assert.Equal(t, want, thin(f.figures(t, f.partner).Coverage), name)
		assert.Equal(t, want, thin(f.balance(t, f.partner).Coverage), name)
		assert.Equal(t, want, thin(f.heatmap(t, f.user).Coverage), name)
	}
	real(1, "it counts")
	f.marks(t, f.user, paper.ID, new(false), new(false))
	real(0, "it counts nowhere")
	f.marks(t, f.user, paper.ID, new(true), new(false))
	real(1, "in the total")
	f.marks(t, f.user, paper.ID, new(false), new(true))
	real(1, "in the runway")
	f.marks(t, f.user, paper.ID, new(false), new(false))

	// Marks nobody can read: a guest's total still answers, with nothing in it that
	// may be too large to sell. The flag is no better guide: one with the flag may be
	// marked to count.
	f.hold(t, f.hot, flagged, "100", entity.LiquidityLiquid)
	_, err = testDB.Pool.Exec(f.ctx, `UPDATE user_settings SET value = '{"newer": 1}' WHERE user_id = $1 AND key = 'portfolio_marks.v1'`, f.user.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, thin(f.value(t, f.partner).Coverage))
}

// A portfolio its owner counts nowhere is not thereby worth what no market would
// pay: whoever asks for its value, or counts it, has it weighed with itself. That
// goes for the marks and for the flag of one never marked, and a position has one
// price whatever it is asked for with.
func TestMarks_DepthOfAPortfolioThatCountsNowhere(t *testing.T) {
	f := newSharedFixture(t)
	big, small := f.coin(t, "Big"), f.coin(t, "Small")
	f.hold(t, f.hot, big, "900000", entity.LiquidityLiquid)
	f.hold(t, f.hot, small, "30000", entity.LiquidityLiquid)
	f.hold(t, f.cold, small, "30000", entity.LiquidityLiquid)
	f.marks(t, f.partner, f.main.ID, new(true), new(true))
	thin := func(c *apiv1.ValuationCoverage) (n int) {
		for _, u := range c.Unpriced {
			if u.Reason == apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET {
				n++
			}
		}
		return n
	}
	type sums struct {
		total, liquid, value string
		drawn, alone         float64
	}
	of := func(name string) sums {
		t.Helper()
		owner, guest := f.value(t, f.user), f.value(t, f.partner)
		assert.Equal(t, owner.TotalValueAmount, guest.TotalValueAmount, name)
		runway, drawn := f.figures(t, f.partner), f.balance(t, f.partner)
		mine, theirs := f.heatmap(t, f.user), f.heatmap(t, f.partner)
		assert.InDelta(t, sumOfGroups(mine), sumOfGroups(theirs), 0.01, name)
		for what, c := range map[string]*apiv1.ValuationCoverage{"value": owner.Coverage, "guest's value": guest.Coverage,
			"runway": runway.Coverage, "total": drawn.Coverage, "map": mine.Coverage, "guest's map": theirs.Coverage} {
			assert.Equal(t, 1, thin(c), "%s: %s", name, what)
		}
		return sums{runway.TotalValue, runway.LiquidValue, owner.TotalValueAmount, sumOfGroups(drawn), sumOfGroups(mine)}
	}
	counted := of("counted by its owner")
	f.marks(t, f.user, f.main.ID, new(false), new(false))
	assert.Equal(t, counted, of("counted nowhere by its owner"))

	// The flag of a portfolio nobody marked says no more.
	_, err := f.settings.SetSetting(f.owner(), connect.NewRequest(&apiv1.SetSettingRequest{Key: "portfolio_marks.v1", Value: `{}`}))
	require.NoError(t, err)
	_, err = testDB.Pool.Exec(f.ctx, "UPDATE portfolios SET excluded_from_totals = true WHERE id = $1", f.main.ID)
	require.NoError(t, err)
	assert.Equal(t, counted, of("flagged and never marked"))

	// Two that count nowhere are each weighed alone, asked for together or not.
	require.NoError(t, f.store.InviteToPortfolio(f.ctx, f.user.ID, f.aside.ID, entity.AccessView, code("aside"), time.Now().Add(time.Hour)))
	_, err = f.store.AcceptPortfolioInvitation(f.ctx, f.partner.ID, code("aside"), time.Now())
	require.NoError(t, err)
	f.marks(t, f.partner, f.aside.ID, new(true), new(true))
	assert.Equal(t, 1, thin(f.figures(t, f.partner).Coverage), "small is priced in both")
	assert.Equal(t, 1, thin(f.balance(t, f.partner).Coverage))
	assert.Equal(t, 1, thin(f.value(t, f.partner).Coverage))
	assert.Equal(t, 1, thin(f.runway(t, f.user, new(true)).Coverage), "and to the owner, who asks for all they have")
	// Counted by the owner, both are money to sell, and together too much of it.
	f.marks(t, f.user, f.main.ID, new(true), nil)
	f.marks(t, f.user, f.aside.ID, new(true), nil)
	assert.Equal(t, 3, thin(f.figures(t, f.partner).Coverage))
	assert.Equal(t, 2, thin(f.value(t, f.partner).Coverage))
}

// A portfolio that counts nowhere is weighed with the money that does, and not only
// with itself: each half is small enough for the market, and the two are not.
func TestMarks_DepthOfTheUncountedWithTheCounted(t *testing.T) {
	f := newSharedFixture(t)
	coin := f.coin(t, "Halves")
	f.hold(t, f.hot, coin, "30000", entity.LiquidityLiquid)
	f.hold(t, f.cold, coin, "30000", entity.LiquidityLiquid) // aside has the flag
	want := f.thinRows(t, map[string]*entity.Asset{f.cold.ID: coin})
	thin := func(c *apiv1.ValuationCoverage) (out []string) {
		for _, u := range c.Unpriced {
			if u.Reason == apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET {
				out = append(out, u.HoldingId)
			}
		}
		return out
	}
	value := func(id string) *apiv1.ValuationCoverage {
		resp, err := f.handler.CalculatePortfolioValue(f.owner(), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: id, QuoteAssetId: f.usd.ID}))
		require.NoError(t, err)
		return resp.Msg.Coverage
	}
	assert.Equal(t, want, thin(value(f.aside.ID)), "value")
	assert.Empty(t, thin(value(f.main.ID)), "the counted one is weighed without it")
	drawn, err := f.analytics.GetHeatmap(f.owner(), connect.NewRequest(&apiv1.GetHeatmapRequest{
		Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO, ScopeId: f.aside.ID, QuoteAssetId: f.usd.ID}))
	require.NoError(t, err)
	assert.Equal(t, want, thin(drawn.Msg.Coverage), "heatmap")
}

// What is asked for by where it counts has no other scope.
func TestListHoldings_OmitUncountedAlone(t *testing.T) {
	f := newSharedFixture(t)
	for name, req := range map[string]*apiv1.ListHoldingsRequest{
		"in my total": {OmitUncounted: true, InMyTotal: true}, "of a portfolio": {OmitUncounted: true, PortfolioId: &f.main.ID},
	} {
		_, err := f.handler.ListHoldings(f.owner(), connect.NewRequest(req))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
	}
}

// coin is an asset whose market takes a thousand units and not a million.
func (f *sharedFixture) coin(t *testing.T, name string) *entity.Asset {
	t.Helper()
	a := createTestAsset(t, f.assets, name)
	f.thinPrice(t, a)
	return a
}

func (f *sharedFixture) thinRows(t *testing.T, byAccount map[string]*entity.Asset) (out []string) {
	t.Helper()
	for account, asset := range byAccount {
		var id string
		require.NoError(t, testDB.Pool.QueryRow(f.ctx, "SELECT id FROM holdings WHERE account_id = $1 AND asset_id = $2", account, asset.ID).Scan(&id))
		out = append(out, id)
	}
	return out
}

// Access that ends takes the portfolio out of the figures and says so, until the
// person takes the mark off; access given anew starts unmarked.
func TestMarks_AccessEnds(t *testing.T) {
	f := newSharedFixture(t)
	alone := f.figures(t, f.partner)
	shared := func() *apiv1.ListPortfoliosResponse {
		resp, err := f.handler.ListPortfolios(f.as(f.partner), connect.NewRequest(&apiv1.ListPortfoliosRequest{SharedWithMe: true}))
		require.NoError(t, err)
		return resp.Msg
	}
	assert.True(t, proto.Equal(&apiv1.PortfolioMarks{}, shared().Portfolios[0].Marks), "opened and not counted")
	f.marks(t, f.partner, f.main.ID, new(true), new(true))
	assert.NotEqual(t, alone.TotalValue, f.figures(t, f.partner).TotalValue)

	lost := func(name string) {
		t.Helper()
		runway := f.runway(t, f.partner, nil)
		assert.Equal(t, alone.TotalValue, runway.TotalValue, name)
		assert.Equal(t, []string{f.main.ID}, runway.LostPortfolioIds, name)
		assert.Contains(t, runway.Notes[0], "no longer open to you", name)
		report, burn := f.spent(t, f.partner)
		assert.Equal(t, runway.LostPortfolioIds, report.LostPortfolioIds, name)
		assert.Contains(t, burn.Warnings[0], "no longer open to you", name)
		assert.Equal(t, runway.LostPortfolioIds, f.balance(t, f.partner).LostPortfolioIds, name)
		assert.Equal(t, runway.LostPortfolioIds, shared().LostFromTotal, name)
	}
	f.shares(t, false)
	lost("withdrawn")
	f.gives(t, entity.AccessView)
	lost("given anew")
	assert.False(t, shared().Portfolios[0].Marks.InRunway)
	f.gives(t, entity.AccessEdit)
	f.marks(t, f.partner, f.main.ID, nil, new(true))
	f.gives(t, entity.AccessView)
	assert.Empty(t, f.figures(t, f.partner).LostPortfolioIds, "another level is the same access")
	assert.NotEqual(t, alone.TotalValue, f.figures(t, f.partner).TotalValue)

	f.shares(t, false)
	refused := func(req *apiv1.SetPortfolioMarksRequest) {
		t.Helper()
		_, err := f.handler.SetPortfolioMarks(f.as(f.partner), connect.NewRequest(req))
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	}
	refused(&apiv1.SetPortfolioMarksRequest{PortfolioId: f.main.ID, InRunway: new(true)})
	f.marks(t, f.partner, f.main.ID, new(false), new(false))
	requireEqual(t, alone, f.figures(t, f.partner), "nothing is left of it")
	refused(&apiv1.SetPortfolioMarksRequest{PortfolioId: f.main.ID, InRunway: new(false)})
}

// The spending and the burn of one portfolio are the same for whoever may read it,
// marked or not, and nothing personal of theirs is in them.
func TestSpendingOfOnePortfolio(t *testing.T) {
	f := newSharedFixture(t)
	at := f.months[1].AddDate(0, 0, 9)
	f.spend(t, f.hot.ID, "0xshop", "30", at, "", "")
	f.spend(t, f.manual.ID, "0xshop", "60", at, entity.ExpenseSpend, f.food)
	f.marks(t, f.user, f.main.ID, new(false), new(false))
	of := func(u *entity.User) (*apiv1.GetSpendingReportResponse, *apiv1.GetBurnResponse) {
		t.Helper()
		from, to := f.window()
		report, err := f.handler.GetSpendingReport(f.as(u), connect.NewRequest(&apiv1.GetSpendingReportRequest{From: from, To: to, QuoteAssetId: &f.usd.ID, PortfolioId: &f.main.ID}))
		require.NoError(t, err)
		burn, err := f.handler.GetBurn(f.as(u), connect.NewRequest(&apiv1.GetBurnRequest{QuoteAssetId: &f.usd.ID, PortfolioId: &f.main.ID}))
		require.NoError(t, err)
		return report.Msg, burn.Msg
	}
	report, burn := of(f.user)
	assert.Equal(t, "603000", report.Value, "without the account outside the portfolio")
	assert.Equal(t, "100500", burn.GetMonthlyValue())
	guestReport, guestBurn := of(f.partner)
	assert.Empty(t, report.Unread)
	assert.Empty(t, report.Gaps)
	requireEqual(t, report, guestReport, "report")
	requireEqual(t, burn, guestBurn, "burn")

	// How far the account is read is told to its owner.
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE ledger_cursors SET covered_until = $1 WHERE account_id = $2", f.months[3], f.hot.ID)
	require.NoError(t, err)
	_, burn = of(f.user)
	_, guestBurn = of(f.partner)
	assert.Equal(t, burn.CoveredMonths, guestBurn.CoveredMonths)
	assert.Contains(t, burn.Months[5].Gaps[0], "read only up to")
	require.Len(t, guestBurn.Months[5].Gaps, 1)
	assert.NotContains(t, guestBurn.Months[5].Gaps[0], "read")
}

// The marks are one setting, and marking two portfolios at once keeps both.
func TestMarks_AtOnce(t *testing.T) {
	f := newSharedFixture(t)
	var ids []string
	for range 12 {
		p, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: "one of many"})
		require.NoError(t, err)
		ids = append(ids, p.ID)
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { f.marks(t, f.user, id, new(false), nil) })
	}
	wg.Wait()
	list, err := f.handler.ListPortfolios(f.as(f.user), connect.NewRequest(&apiv1.ListPortfoliosRequest{}))
	require.NoError(t, err)
	for _, p := range list.Msg.Portfolios {
		if slices.Contains(ids, p.Id) {
			assert.False(t, p.Marks.InTotal)
			assert.True(t, p.Marks.InRunway)
		}
	}
}

// pausedSettings holds a write of the marks until release is closed or a while has
// passed, and says when one has begun.
type pausedSettings struct {
	portfolio.SettingsClient
	begun, release chan struct{}
}

func (s *pausedSettings) SetSetting(ctx context.Context, req *connect.Request[apiv1.SetSettingRequest]) (*connect.Response[apiv1.SetSettingResponse], error) {
	close(s.begun)
	select {
	case <-s.release:
	case <-time.After(300 * time.Millisecond):
	}
	return s.SettingsClient.SetSetting(ctx, req)
}

// A mark is written with all the others, as they were read. A flag that changes in
// between waits, or the mark it drops would be written back, and hold again once an
// earlier version of the server changes the flag back.
func TestMarks_FlagChangesDuringAWrite(t *testing.T) {
	f := newSharedFixture(t)
	f.marks(t, f.user, f.aside.ID, new(true), new(true))
	paused := &pausedSettings{SettingsClient: f.settings, begun: make(chan struct{}), release: make(chan struct{})}
	handler := f.handler.WithSettingsClient(paused)
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := handler.SetPortfolioMarks(f.as(f.user), connect.NewRequest(&apiv1.SetPortfolioMarksRequest{PortfolioId: f.main.ID, InTotal: new(false)}))
		assert.NoError(t, err)
	})
	<-paused.begun
	_, err := handler.UpdatePortfolio(f.as(f.user), connect.NewRequest(&apiv1.UpdatePortfolioRequest{
		Portfolio: &apiv1.Portfolio{Id: f.aside.ID}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"excluded_from_totals"}}}))
	require.NoError(t, err)
	close(paused.release)
	wg.Wait()
	// Changed back by a server from before the marks, which deletes none.
	_, err = testDB.Pool.Exec(f.ctx, "UPDATE portfolios SET excluded_from_totals = true WHERE id = $1", f.aside.ID)
	require.NoError(t, err)
	list, err := f.handler.ListPortfolios(f.as(f.user), connect.NewRequest(&apiv1.ListPortfoliosRequest{}))
	require.NoError(t, err)
	for _, p := range list.Msg.Portfolios {
		switch p.Id {
		case f.aside.ID:
			assert.False(t, p.Marks.InTotal, "excluded, and the mark from before is gone")
		case f.main.ID:
			assert.False(t, p.Marks.InTotal, "the mark being written is kept")
		}
	}
}

// An administrator reads every portfolio by its id, and counts none by the role.
func TestMarks_NotByTheRole(t *testing.T) {
	f := newSharedFixture(t)
	admin := *f.partner
	admin.Roles = []string{"admin"}
	set := func(id string) error {
		_, err := f.handler.SetPortfolioMarks(f.as(&admin), connect.NewRequest(&apiv1.SetPortfolioMarksRequest{PortfolioId: id, InTotal: new(true)}))
		return err
	}
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(set(f.aside.ID)))
	require.NoError(t, set(f.main.ID), "given by its owner")
}

// An arrival outside a portfolio is no guest's to know of, so the answer about
// the portfolio does not count it, for its owner either; the owner's own figures
// do.
func TestSpendingOfOnePortfolio_SwapThatCameBackElsewhere(t *testing.T) {
	f := newSharedFixture(t)
	at := f.months[4].AddDate(0, 0, 9)
	swaps := func(u *entity.User, portfolioID *string) int32 {
		t.Helper()
		from, to := f.window()
		resp, err := f.handler.GetSpendingReport(f.as(u), connect.NewRequest(&apiv1.GetSpendingReportRequest{From: from, To: to, QuoteAssetId: &f.usd.ID, PortfolioId: portfolioID}))
		require.NoError(t, err)
		return resp.Msg.PossibleSwaps.GetEvents()
	}
	f.spend(t, f.hot.ID, "0xbridge", "500", at, "", "")
	f.arrive(t, f.cold.ID, "polygon", "495", at.Add(time.Minute))
	f.marks(t, f.partner, f.main.ID, nil, new(true))
	assert.Equal(t, int32(1), swaps(f.user, nil))
	assert.Zero(t, swaps(f.user, &f.main.ID))
	assert.Zero(t, swaps(f.partner, &f.main.ID))
	assert.Zero(t, swaps(f.partner, nil))

	f.spend(t, f.hot.ID, "0xbridge", "300", at.Add(time.Hour), "", "")
	f.arrive(t, f.hot.ID, "polygon", "297", at.Add(time.Hour+time.Minute))
	assert.Equal(t, int32(1), swaps(f.partner, &f.main.ID), "inside it, it is told")
}
