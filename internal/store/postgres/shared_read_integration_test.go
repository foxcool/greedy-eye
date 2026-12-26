//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

// sharedFixture is the runway fixture's owner and a partner who has view access
// to the owner's portfolio main.
type sharedFixture struct {
	*runwayFixture
	partner *entity.User
}

func newSharedFixture(t *testing.T) *sharedFixture {
	t.Helper()
	f := &sharedFixture{runwayFixture: newRunwayFixture(t), partner: createTestUser(t, NewUserStore(testDB.Pool))}
	f.gives(t, entity.AccessView)
	return f
}

func (f *sharedFixture) shares(t *testing.T, on bool) {
	t.Helper()
	if on {
		f.gives(t, entity.AccessView)
		return
	}
	require.NoError(t, f.store.RevokePortfolioAccess(f.ctx, f.user.ID, f.main.ID, f.partner.ID))
}

func (f *sharedFixture) gives(t *testing.T, level entity.AccessLevel) {
	t.Helper()
	if f.store.SetPortfolioAccessLevel(f.ctx, f.user.ID, f.main.ID, f.partner.ID, level) == nil {
		return // they have access already
	}
	require.NoError(t, f.store.InviteToPortfolio(f.ctx, f.user.ID, f.main.ID, level, code("in"), time.Now().Add(time.Hour)))
	_, err := f.store.AcceptPortfolioInvitation(f.ctx, f.partner.ID, code("in"), time.Now())
	require.NoError(t, err)
}

func (f *sharedFixture) as(u *entity.User) context.Context {
	return middleware.ContextWithUser(f.ctx, u)
}

func (f *sharedFixture) value(t *testing.T, u *entity.User) *apiv1.PortfolioValueResponse {
	t.Helper()
	resp, err := f.handler.CalculatePortfolioValue(f.as(u), connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{PortfolioId: f.main.ID, QuoteAssetId: f.usd.ID}))
	require.NoError(t, err)
	resp.Msg.CalculationTime = nil
	return resp.Msg
}

func (f *sharedFixture) heatmap(t *testing.T, u *entity.User) *apiv1.GetHeatmapResponse {
	t.Helper()
	resp, err := f.analytics.GetHeatmap(f.as(u), connect.NewRequest(&apiv1.GetHeatmapRequest{
		Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO, ScopeId: f.main.ID, QuoteAssetId: f.usd.ID,
		GroupBy: apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT}))
	require.NoError(t, err)
	resp.Msg.CalculatedAt = nil
	return resp.Msg
}

// thinPrice is a price of 1 in a market that takes a thousand units and not most of
// a million.
func (f *sharedFixture) thinPrice(t *testing.T, a *entity.Asset) {
	t.Helper()
	_, err := f.assets.CreatePrice(f.ctx, &entity.StoredPrice{SourceID: "test", AssetID: a.ID, BaseAssetID: f.usd.ID, Interval: "latest",
		Decimals: 8, Last: decimal.NewFromInt(1).Shift(8), Volume: decimal.NewNullDecimal(decimal.NewFromInt(1_000_000).Shift(8)), Timestamp: time.Now()})
	require.NoError(t, err)
}

// One portfolio is one number for both, also where the owner's position outside
// it decides: a market deep enough for the shared part and too thin for all the
// owner has. The partner holding a lot of the asset changes nothing.
func TestGuest_OneNumberForBoth(t *testing.T) {
	f := newSharedFixture(t)
	coin := createTestAsset(t, f.assets, "Shared coin")
	f.thinPrice(t, coin)
	f.hold(t, f.hot, coin, "1000", entity.LiquidityLiquid)
	same := func(name string) *apiv1.PortfolioValueResponse {
		t.Helper()
		owner, partner := f.value(t, f.user), f.value(t, f.partner)
		assert.True(t, proto.Equal(owner, partner), "%s\nowner   %v\npartner %v", name, owner, partner)
		ownerMap, partnerMap := f.heatmap(t, f.user), f.heatmap(t, f.partner)
		assert.True(t, proto.Equal(ownerMap, partnerMap), "%s\nowner   %v\npartner %v", name, ownerMap, partnerMap)
		return owner
	}
	deep := same("deep market")

	account, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.partner.ID, Name: "partner's", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	f.hold(t, account, coin, "900000", entity.LiquidityLiquid)
	assert.True(t, proto.Equal(deep, same("the partner's own position")))

	f.hold(t, f.manual, coin, "900000", entity.LiquidityLiquid)
	thin := same("too much of it elsewhere")
	assert.Equal(t, deep.Coverage.UnpricedCount+1, thin.Coverage.UnpricedCount)

	for _, u := range []*entity.User{f.user, f.partner} {
		resp, err := f.handler.ListUnpricedHoldings(f.as(u), connect.NewRequest(&apiv1.ListUnpricedHoldingsRequest{PortfolioId: &f.main.ID, QuoteAssetId: &f.usd.ID}))
		require.NoError(t, err)
		assert.Len(t, resp.Msg.Holdings, int(thin.Coverage.UnpricedCount), "the list explains the total")
	}
}

// Sharing changes no figure of anybody's own.
func TestGuest_MineStaysMine(t *testing.T) {
	f := newSharedFixture(t)
	mine := func(u *entity.User) []proto.Message {
		runway := f.runway(t, u, boolp(true))
		runway.CalculatedAt = nil
		liquidity, err := f.handler.GetLiquidity(f.as(u), connect.NewRequest(&apiv1.GetLiquidityRequest{QuoteAssetId: &f.usd.ID}))
		require.NoError(t, err)
		portfolios, err := f.handler.ListPortfolios(f.as(u), connect.NewRequest(&apiv1.ListPortfoliosRequest{}))
		require.NoError(t, err)
		for _, p := range portfolios.Msg.Portfolios {
			p.UpdatedAt = nil
		}
		holdings, err := f.handler.ListHoldings(f.as(u), connect.NewRequest(&apiv1.ListHoldingsRequest{}))
		require.NoError(t, err)
		balance, err := f.analytics.GetHeatmap(f.as(u), connect.NewRequest(&apiv1.GetHeatmapRequest{Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE, QuoteAssetId: f.usd.ID}))
		require.NoError(t, err)
		balance.Msg.CalculatedAt = nil
		return []proto.Message{runway, liquidity.Msg, portfolios.Msg, holdings.Msg, balance.Msg}
	}
	for _, u := range []*entity.User{f.user, f.partner} {
		f.gives(t, entity.AccessEdit)
		shared := mine(u)
		f.shares(t, false)
		for i, alone := range mine(u) {
			assert.True(t, proto.Equal(alone, shared[i]), "%T\nalone  %v\nshared %v", alone, alone, shared[i])
		}
	}
}

// Access goes with the next request, whatever ended it.
func TestGuest_EndsAtOnce(t *testing.T) {
	f := newSharedFixture(t)
	f.handler = f.handler.WithMarketDataClient(marketdata.NewHandler(f.assets, slog.New(slog.DiscardHandler)))
	reads := func() (portfolio connect.Code, events, listed int) {
		t.Helper()
		as := f.as(f.partner)
		_, err := f.handler.GetPortfolio(as, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: f.main.ID}))
		if err != nil {
			portfolio = connect.CodeOf(err)
		}
		ledger, err := f.handler.ListLedger(as, connect.NewRequest(&apiv1.ListLedgerRequest{AccountId: f.hot.ID}))
		require.NoError(t, err)
		list, err := f.handler.ListPortfolios(as, connect.NewRequest(&apiv1.ListPortfoliosRequest{SharedWithMe: true}))
		require.NoError(t, err)
		return portfolio, len(ledger.Msg.Events), len(list.Msg.Portfolios)
	}
	open := func(name string) {
		t.Helper()
		refusal, events, listed := reads()
		assert.Zero(t, refusal, name)
		assert.NotZero(t, events, name)
		assert.Equal(t, 1, listed, name)
	}
	closed := func(name string) {
		t.Helper()
		refusal, events, listed := reads()
		assert.Equal(t, connect.CodeNotFound, refusal, name)
		assert.Zero(t, events, name)
		assert.Zero(t, listed, name)
	}
	open("given")
	f.shares(t, false)
	closed("withdrawn")
	f.shares(t, true)
	open("given again")
	require.NoError(t, f.store.GiveUpPortfolioAccess(f.ctx, f.partner.ID, f.main.ID))
	closed("given up")
	f.shares(t, true)

	// An account that leaves the portfolio takes its ledger with it.
	_, err := f.store.UpdateAccount(f.ctx, &entity.Account{ID: f.hot.ID, PortfolioID: f.aside.ID}, []string{"portfolio_id"})
	require.NoError(t, err)
	_, events, _ := reads()
	assert.Zero(t, events)
}

// A guest names the owner's categories, as the ledger is classified under them,
// and may not ask for shared portfolios of a named user.
func TestGuest_ReadsWhatIsShown(t *testing.T) {
	f := newSharedFixture(t)
	private, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.user.ID, Name: "private"})
	require.NoError(t, err)
	theirs, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.partner.ID, Name: "theirs"})
	require.NoError(t, err)
	elsewhere, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.user.ID, Name: "elsewhere"})
	require.NoError(t, err)
	spent := f.spend(t, f.hot.ID, "0xshop", "1", f.months[0], entity.ExpenseSpend, private.ID)
	pageSize := int32(1000)
	resp, err := f.handler.ListLedger(f.as(f.partner), connect.NewRequest(&apiv1.ListLedgerRequest{AccountId: f.hot.ID, PageSize: &pageSize}))
	require.NoError(t, err)
	got := map[string]string{}
	for _, e := range resp.Msg.Events {
		got[e.Id] = e.GetCategoryId()
		assert.Equal(t, "sync", e.Source)
	}
	assert.Equal(t, private.ID, got[spent.ID])
	named := func(portfolioID *string) []string {
		t.Helper()
		list, err := f.handler.ListExpenseCategories(f.as(f.partner), connect.NewRequest(&apiv1.ListExpenseCategoriesRequest{PortfolioId: portfolioID}))
		require.NoError(t, err)
		var ids []string
		for _, c := range list.Msg.Categories {
			ids = append(ids, c.Id)
		}
		return ids
	}
	unused, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.user.ID, Name: "unused"})
	require.NoError(t, err)
	child, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.user.ID, Name: "child", ParentID: unused.ID})
	require.NoError(t, err)
	viewed := named(&f.main.ID)
	assert.Contains(t, viewed, private.ID)
	assert.Contains(t, viewed, f.food, "a system one")
	assert.NotContains(t, viewed, unused.ID)
	f.spend(t, f.hot.ID, "0xshop", "1", f.months[0], entity.ExpenseSpend, child.ID)
	assert.Subset(t, named(&f.main.ID), []string{child.ID, unused.ID}, "a used one with its parent")
	for _, id := range named(&f.main.ID) {
		assert.NotEqual(t, theirs.ID, id)
	}
	f.spend(t, f.cold.ID, "0xshop", "1", f.months[0], entity.ExpenseSpend, elsewhere.ID)
	assert.NotContains(t, named(&f.main.ID), elsewhere.ID, "used in another portfolio")
	f.gives(t, entity.AccessEdit)
	assert.Contains(t, named(&f.main.ID), elsewhere.ID, "an editor picks from all")
	assert.NotContains(t, named(nil), private.ID)
	_, err = f.handler.ListExpenseCategories(f.as(f.partner), connect.NewRequest(&apiv1.ListExpenseCategoriesRequest{PortfolioId: &f.aside.ID}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// The free-form data of a portfolio holds what the owner put there.
	_, err = f.store.UpdatePortfolio(f.ctx, &entity.Portfolio{ID: f.main.ID, Description: "note", Data: map[string]json.RawMessage{"note": []byte(`"x"`)}}, []string{"description", "data"})
	require.NoError(t, err)
	for u, whole := range map[*entity.User]bool{f.user: true, f.partner: false} {
		p, err := f.handler.GetPortfolio(f.as(u), connect.NewRequest(&apiv1.GetPortfolioRequest{Id: f.main.ID}))
		require.NoError(t, err)
		assert.Equal(t, "note", p.Msg.GetDescription())
		assert.Equal(t, whole, len(p.Msg.Data) > 0)
	}

	_, err = f.handler.ListPortfolios(f.as(f.partner), connect.NewRequest(&apiv1.ListPortfoliosRequest{SharedWithMe: true, UserId: &f.user.ID}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// An administrator given access is told so: the role lets them read, and edit is
// what lets them change target shares.
func TestGuest_WhoIsAnAdmin(t *testing.T) {
	f := newSharedFixture(t)
	read := func() *apiv1.Portfolio {
		t.Helper()
		admin := *f.partner
		admin.Roles = []string{"admin"}
		p, err := f.handler.GetPortfolio(f.as(&admin), connect.NewRequest(&apiv1.GetPortfolioRequest{Id: f.main.ID}))
		require.NoError(t, err)
		return p.Msg
	}
	f.gives(t, entity.AccessEdit)
	assert.Equal(t, apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT, read().Access)
	assert.NotEmpty(t, read().OwnerName)
	f.shares(t, false)
	assert.Equal(t, apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_UNSPECIFIED, read().Access)
	assert.Empty(t, read().OwnerName, "the role alone does not say whose it is by name")
}

// Whoever a portfolio is opened to is told whose it is, without the address of an
// owner who gave no name; on one's own there is nothing to tell.
func TestGuest_IsToldTheOwnersName(t *testing.T) {
	f := newSharedFixture(t)
	of := func(u *entity.User, shared bool) map[string]string {
		t.Helper()
		list, err := f.handler.ListPortfolios(f.as(u), connect.NewRequest(&apiv1.ListPortfoliosRequest{SharedWithMe: shared}))
		require.NoError(t, err)
		out := map[string]string{}
		for _, p := range list.Msg.Portfolios {
			one, err := f.handler.GetPortfolio(f.as(u), connect.NewRequest(&apiv1.GetPortfolioRequest{Id: p.Id}))
			require.NoError(t, err)
			assert.Equal(t, p.OwnerName, one.Msg.OwnerName, "a list and a single read")
			out[p.Id] = p.OwnerName
		}
		return out
	}
	for name, want := range map[string]string{"Anna": "Anna", "anna@example.com": "a…@example.com"} {
		_, err := testDB.Pool.Exec(f.ctx, "UPDATE users SET name = $2 WHERE id = $1", f.user.ID, name)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{f.main.ID: want}, of(f.partner, true))
		assert.Equal(t, map[string]string{f.main.ID: "", f.aside.ID: ""}, of(f.user, false))
	}
}

// A position that names no portfolio is in its account's: a guest sees it and is
// given the total its owner is.
func TestGuest_SeesPositionsWithoutAPortfolio(t *testing.T) {
	f := newSharedFixture(t)
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE holdings SET portfolio_id = NULL WHERE account_id = $1", f.hot.ID)
	require.NoError(t, err)
	owner := f.value(t, f.user)
	require.NotEqual(t, "0", owner.TotalValueAmount)
	assert.True(t, proto.Equal(owner, f.value(t, f.partner)))
	holdings, err := f.handler.ListHoldings(f.as(f.partner), connect.NewRequest(&apiv1.ListHoldingsRequest{PortfolioId: &f.main.ID}))
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(holdings.Msg.Holdings, func(h *apiv1.Holding) bool { return h.AccountId == f.hot.ID }))
	f.shares(t, false)
	f.gives(t, entity.AccessView) // nothing here is split
}

// twoPeople is the shared fixture where the partner has a portfolio with a wallet
// of their own, at an address the owner pays to.
func twoPeople(t *testing.T, address string) (f *sharedFixture, theirs *entity.Portfolio, wallet *entity.Account) {
	t.Helper()
	f = newSharedFixture(t)
	theirs, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.partner.ID, Name: "partner's"})
	require.NoError(t, err)
	wallet, err = f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.partner.ID, Name: "partner's", Type: entity.AccountTypeWallet,
		PortfolioID: theirs.ID, Data: map[string]string{"address": address, "chain": "bsc"}})
	require.NoError(t, err)
	return f, theirs, wallet
}

// opensBack gives the owner access to the partner's portfolio.
func (f *sharedFixture) opensBack(t *testing.T, theirs *entity.Portfolio) {
	t.Helper()
	require.NoError(t, f.store.InviteToPortfolio(f.ctx, f.partner.ID, theirs.ID, entity.AccessView, code("back"), time.Now().Add(time.Hour)))
	_, err := f.store.AcceptPortfolioInvitation(f.ctx, f.user.ID, code("back"), time.Now())
	require.NoError(t, err)
}

// window is the months the fixture's spending is in.
func (f *sharedFixture) window() (from, to *timestamppb.Timestamp) {
	return timestamppb.New(f.months[0]), timestamppb.New(f.months[len(f.months)-1].AddDate(0, 1, 0))
}

func (f *sharedFixture) spent(t *testing.T, u *entity.User) (*apiv1.GetSpendingReportResponse, *apiv1.GetBurnResponse) {
	t.Helper()
	from, to := f.window()
	report, err := f.handler.GetSpendingReport(f.as(u), connect.NewRequest(&apiv1.GetSpendingReportRequest{QuoteAssetId: &f.usd.ID, From: from, To: to}))
	require.NoError(t, err)
	burn, err := f.handler.GetBurn(f.as(u), connect.NewRequest(&apiv1.GetBurnRequest{QuoteAssetId: &f.usd.ID}))
	require.NoError(t, err)
	return report.Msg, burn.Msg
}

// Somebody who opens their portfolio to the owner and puts the address of a shop
// into it takes nothing out of the owner's spending: not while access goes one
// way, and never what the owner classified. What it does take out is said.
func TestAccess_NobodyElseChangesMySpending(t *testing.T) {
	f, theirs, _ := twoPeople(t, "0xSHOP")
	f.shares(t, false)
	at := f.months[1].AddDate(0, 0, 9)
	unclassified := f.spend(t, f.hot.ID, "0xshop", "500", at, "", "")
	same := func(name string) {
		t.Helper()
		report, burn := f.spent(t, f.user)
		assert.Equal(t, "650000", report.Value, name)
		assert.Nil(t, report.TransfersToOthers, name)
		assert.Nil(t, burn.TransfersToOthers, name)
	}
	same("no access at all")
	f.opensBack(t, theirs)
	same("the partner opened theirs")

	f.gives(t, entity.AccessView)
	report, burn := f.spent(t, f.user)
	assert.Equal(t, "600000", report.Value, "what the owner classified stands")
	for _, left := range []*apiv1.TransfersToOthers{report.TransfersToOthers, burn.TransfersToOthers} {
		requireEqual(t, &apiv1.TransfersToOthers{Events: 1, Value: "50000", Latest: []*apiv1.TransferToOther{{
			EventId: unclassified.ID, AccountId: f.hot.ID, ExecutedAt: timestamppb.New(at), Counterparty: "0xshop", Value: new("50000")}}}, left, "left out")
	}

	// The owner may say it was spending after all.
	resp, err := f.handler.ClassifyOutflows(f.as(f.user), connect.NewRequest(&apiv1.ClassifyOutflowsRequest{DryRun: new(false),
		Classifications: []*apiv1.OutflowClassification{{EventId: unclassified.ID, Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND, CategoryId: &f.food}}}))
	require.NoError(t, err)
	require.Nil(t, resp.Msg.Items[0].Error)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, resp.Msg.Items[0].Kind)
	same("classified")
}

// Money sent between two people whose portfolios are open to each other is
// spending of neither, and is again once one of them closes theirs.
func TestAccess_TransferBetweenTwoPeople(t *testing.T) {
	f, theirs, wallet := twoPeople(t, "0xPartner")
	toPartner := f.spend(t, f.hot.ID, "0xpartner", "1", f.months[0], "", "")
	toOwner := f.spend(t, wallet.ID, "0xhot", "1", f.months[0], "", "")
	unclassified := func(u *entity.User, accountID, eventID string) (listed bool, warnings []string) {
		t.Helper()
		resp, err := f.handler.ListUnclassifiedOutflows(f.as(u), connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{AccountId: &accountID}))
		require.NoError(t, err)
		return slices.ContainsFunc(resp.Msg.Outflows, func(o *apiv1.Outflow) bool { return o.Event.Id == eventID }), resp.Msg.Warnings
	}
	check := func(name string, spending bool) {
		t.Helper()
		for _, c := range []struct {
			u              *entity.User
			account, event string
		}{{f.user, f.hot.ID, toPartner.ID}, {f.partner, f.hot.ID, toPartner.ID}, {f.partner, wallet.ID, toOwner.ID}} {
			listed, warnings := unclassified(c.u, c.account, c.event)
			assert.Equal(t, spending, listed, name)
			assert.Empty(t, warnings, name)
		}
	}
	check("one way", true)
	f.opensBack(t, theirs)
	check("both ways", false)

	// An account that cannot be read leaves a gap; nobody but its owner is told
	// whose or how many.
	breaks := func(accountID string) {
		_, err := testDB.Pool.Exec(f.ctx, `UPDATE accounts SET data = '{"address": 1}' WHERE id = $1`, accountID)
		require.NoError(t, err)
	}
	breaks(wallet.ID)
	for _, u := range []*entity.User{f.user, f.partner} {
		listed, warnings := unclassified(u, f.hot.ID, toPartner.ID)
		assert.True(t, listed)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "not every address is known")
	}
	breaks(f.cold.ID)
	_, warnings := unclassified(f.partner, f.hot.ID, toPartner.ID)
	require.Len(t, warnings, 1, "the guest")
	assert.Contains(t, warnings[0], "not every address is known")

	f.shares(t, false)
	listed, _ := unclassified(f.user, f.hot.ID, toPartner.ID)
	assert.True(t, listed, "closed")
}

// Of an account outside the portfolio a guest learns not even the id, and of one
// inside not the number its name was made of.
func TestGuest_AccountsAreHidden(t *testing.T) {
	f := newSharedFixture(t)
	const number = "2000000001"
	_, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.user.ID, Name: "Broker · Main (" + number + ")", Type: entity.AccountTypeBroker,
		PortfolioID: f.main.ID, Data: map[string]string{entity.BrokerAccountDataKey: number}})
	require.NoError(t, err)
	list, err := f.handler.ListAccounts(f.as(f.partner), connect.NewRequest(&apiv1.ListAccountsRequest{PortfolioId: &f.main.ID}))
	require.NoError(t, err)
	var names []string
	for _, a := range list.Msg.Accounts {
		names = append(names, a.Name)
	}
	assert.Contains(t, names, "Broker · Main")
	assert.NotContains(t, strings.Join(names, "\n"), number)

	left, err := f.store.CreateHolding(f.ctx, entitytest.Holding(entity.Holding{AssetID: f.usdt.ID, AccountID: f.cold.ID, PortfolioID: f.main.ID}, entitytest.HoldingState{Source: entity.SourceSync}))
	require.NoError(t, err)
	for u, want := range map[*entity.User]string{f.user: f.cold.ID, f.partner: ""} {
		holdings, err := f.handler.ListHoldings(f.as(u), connect.NewRequest(&apiv1.ListHoldingsRequest{PortfolioId: &f.main.ID}))
		require.NoError(t, err)
		i := slices.IndexFunc(holdings.Msg.Holdings, func(h *apiv1.Holding) bool { return h.Id == left.ID })
		require.GreaterOrEqual(t, i, 0)
		assert.Equal(t, want, holdings.Msg.Holdings[i].AccountId)
	}
	f.heatmap(t, f.partner) // it is drawn without the account
}

// A sync cannot be refused, so a position it fills again goes where the account
// is while somebody would see the account split, and stays where it was otherwise.
func TestPortfolioAccess_SyncDoesNotSplit(t *testing.T) {
	f := newSharedFixture(t)
	empty, err := f.store.CreateHolding(f.ctx, entitytest.Holding(entity.Holding{AssetID: f.usdt.ID, AccountID: f.hot.ID, PortfolioID: f.aside.ID}, entitytest.HoldingState{Source: entity.SourceSync}))
	require.NoError(t, err)
	sync := func(units int64) string {
		t.Helper()
		require.NoError(t, f.store.InHoldingsTx(f.ctx, func(w portfolio.HoldingWriter) error {
			_, err := w.UpdateHolding(f.ctx, &entity.Holding{ID: empty.ID, Amount: decimal.NewFromInt(units)}, []string{"amount"})
			return err
		}))
		got, err := f.store.GetHolding(f.ctx, empty.ID)
		require.NoError(t, err)
		return got.PortfolioID
	}
	f.shares(t, false)
	assert.Equal(t, f.aside.ID, sync(5), "nobody else sees either")
	assert.Equal(t, f.aside.ID, sync(0))
	f.gives(t, entity.AccessView)
	assert.Equal(t, f.aside.ID, sync(0), "nothing is there")
	before := f.figures(t, f.user).TotalValue
	drawn := sumOfGroups(f.balance(t, f.user))
	assert.Equal(t, f.main.ID, sync(5_000_000))
	assert.Equal(t, before, f.figures(t, f.user).TotalValue, "it was excluded from totals where it was")
	assert.InDelta(t, drawn, sumOfGroups(f.balance(t, f.user)), 0.001)
	got, err := f.store.GetHolding(f.ctx, empty.ID)
	require.NoError(t, err)
	assert.True(t, got.Excluded())
	assert.Equal(t, entity.ExcludedByUser, got.ExcludedSource())

	// One from a portfolio that counts goes on counting.
	other, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: "other"})
	require.NoError(t, err)
	_, err = testDB.Pool.Exec(f.ctx, "UPDATE holdings SET portfolio_id = $2, amount = 0, excluded = false, excluded_source = '' WHERE id = $1", empty.ID, other.ID)
	require.NoError(t, err)
	assert.Equal(t, f.main.ID, sync(5_000_000))
	assert.NotEqual(t, before, f.figures(t, f.user).TotalValue)
	got, err = f.store.GetHolding(f.ctx, empty.ID)
	require.NoError(t, err)
	assert.False(t, got.Excluded())

	// What counts is the owner's mark, when there is one, and not the flag.
	for _, tc := range []struct {
		name              string
		from              *entity.Portfolio
		inTotal, inRunway bool
	}{
		{"excluded and marked to count", f.aside, true, true},
		{"excluded and marked for the total alone", f.aside, true, false},
		{"excluded and marked for the runway alone", f.aside, false, true},
		{"not excluded and marked not to count", other, false, false},
	} {
		f.marks(t, f.user, tc.from.ID, &tc.inTotal, &tc.inRunway)
		_, err = testDB.Pool.Exec(f.ctx, "UPDATE holdings SET portfolio_id = $2, amount = 0, excluded = false, excluded_source = '' WHERE id = $1", empty.ID, tc.from.ID)
		require.NoError(t, err)
		assert.Equal(t, f.main.ID, sync(5_000_000), tc.name)
		got, err = f.store.GetHolding(f.ctx, empty.ID)
		require.NoError(t, err)
		assert.Equal(t, !tc.inTotal && !tc.inRunway, got.Excluded(), tc.name)
	}
}

// What moves out of a portfolio that counts nowhere stays out for good: a verdict
// that kept the position out as well takes nothing with it when it is lifted.
func TestPortfolioAccess_SyncKeepsOutWhatAVerdictHeld(t *testing.T) {
	for _, source := range []entity.ExclusionSource{entity.ExcludedByQuarantine, entity.ExcludedByProvider, entity.ExclusionUnrecorded} {
		t.Run("by "+string(source), func(t *testing.T) {
			f := newSharedFixture(t)
			coin := createTestAsset(t, f.assets, "Held")
			f.price(t, coin.ID, "test", "1", time.Now())
			verdict := func(v string) {
				_, err := testDB.Pool.Exec(f.ctx, "UPDATE assets SET identity_verdict = $2 WHERE id = $1", coin.ID, v)
				require.NoError(t, err)
			}
			verdict("scam")
			h, err := f.store.CreateHolding(f.ctx, entitytest.Holding(entity.Holding{AssetID: coin.ID, AccountID: f.hot.ID, PortfolioID: f.aside.ID, Decimals: 6},
				entitytest.HoldingState{Source: entity.SourceSync, Excluded: true, ExcludedSource: source}))
			require.NoError(t, err)
			before := f.runway(t, f.user, nil).TotalValue
			f.fill(t, h.ID, "5000")
			assert.Equal(t, before, f.runway(t, f.user, nil).TotalValue)
			verdict("legit")
			assert.Equal(t, before, f.runway(t, f.user, nil).TotalValue, "the verdict is lifted")
			got, err := f.store.GetHolding(f.ctx, h.ID)
			require.NoError(t, err)
			assert.Equal(t, f.main.ID, got.PortfolioID)
			assert.False(t, got.ReleasableBySync(), "nor does the next sync let it in")
		})
	}

	// From one that counts, the verdict alone holds it.
	f := newSharedFixture(t)
	other, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: "other"})
	require.NoError(t, err)
	h, err := f.store.CreateHolding(f.ctx, entitytest.Holding(entity.Holding{AssetID: f.usdt.ID, AccountID: f.hot.ID, PortfolioID: other.ID, Decimals: 6},
		entitytest.HoldingState{Source: entity.SourceSync, Excluded: true, ExcludedSource: entity.ExcludedByQuarantine}))
	require.NoError(t, err)
	f.fill(t, h.ID, "5000")
	got, err := f.store.GetHolding(f.ctx, h.ID)
	require.NoError(t, err)
	assert.Equal(t, entity.ExcludedByQuarantine, got.ExcludedSource())
}

// fill writes the amount of a position as a sync does.
func (f *sharedFixture) fill(t *testing.T, holdingID, units string) {
	t.Helper()
	require.NoError(t, f.store.InHoldingsTx(f.ctx, func(w portfolio.HoldingWriter) error {
		_, err := w.UpdateHolding(f.ctx, &entity.Holding{ID: holdingID, Amount: decimal.RequireFromString(units).Shift(6)}, []string{"amount"})
		return err
	}))
}

// opens leaves a code open on a portfolio of the owner's: somebody may see it.
func (f *sharedFixture) opens(t *testing.T, p *entity.Portfolio) {
	t.Helper()
	require.NoError(t, f.store.InviteToPortfolio(f.ctx, f.user.ID, p.ID, entity.AccessView, code(p.Name), time.Now().Add(time.Hour)))
}

// The other way the money leaves the owner's sums, and the log says so.
func TestPortfolioAccess_SyncSaysWhatLeavesTheSums(t *testing.T) {
	f := newSharedFixture(t)
	other, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: "other"})
	require.NoError(t, err)
	f.opens(t, f.aside)
	alone := map[string]*entity.Portfolio{}
	for name, inTotal := range map[string]bool{"total": true, "runway": false} {
		p, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: name})
		require.NoError(t, err)
		f.marks(t, f.user, p.ID, new(inTotal), new(!inTotal))
		f.opens(t, p)
		alone[name] = p
	}
	in := func(p *entity.Portfolio) string {
		a, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.user.ID, Name: "in " + p.Name, Type: entity.AccountTypeManual, PortfolioID: p.ID})
		require.NoError(t, err)
		return a.ID
	}
	inTotalAlone, inRunwayAlone := in(alone["total"]), in(alone["runway"])
	var log strings.Builder
	f.store.log = slog.New(slog.NewTextHandler(&log, nil))
	for _, tc := range []struct {
		name          string
		account, from string
		excluded      entity.ExclusionSource
		said          string
	}{
		{"into one that does not count", f.cold.ID, f.main.ID, "", "left_total=true left_runway=true"},
		{"into one that counts in the runway alone", inRunwayAlone, f.main.ID, "", "left_total=true left_runway=false"},
		{"into one that counts in the total alone", inTotalAlone, f.main.ID, "", "left_total=false left_runway=true"},
		{"from the total alone into the runway alone", inRunwayAlone, alone["total"].ID, "", "left_total=true left_runway=false"},
		{"from the total alone into one that counts", f.hot.ID, alone["total"].ID, "", ""},
		{"into one that counts", f.hot.ID, other.ID, "", ""},
		{"out of one that does not count", f.hot.ID, f.aside.ID, "", ""},
		{"excluded by a person", f.cold.ID, f.main.ID, entity.ExcludedByUser, ""},
		{"excluded by a verdict", f.cold.ID, f.main.ID, entity.ExcludedByQuarantine, ""},
	} {
		log.Reset()
		coin := createTestAsset(t, f.assets, "Moved "+tc.name)
		h, err := f.store.CreateHolding(f.ctx, entitytest.Holding(entity.Holding{AssetID: coin.ID, AccountID: tc.account, PortfolioID: tc.from, Decimals: 6},
			entitytest.HoldingState{Source: entity.SourceSync, Excluded: tc.excluded != "", ExcludedSource: tc.excluded}))
		require.NoError(t, err)
		f.fill(t, h.ID, "5000")
		got, err := f.store.GetHolding(f.ctx, h.ID)
		require.NoError(t, err)
		require.NotEqual(t, tc.from, got.PortfolioID, tc.name)
		if tc.said == "" {
			assert.Empty(t, log.String(), tc.name)
			continue
		}
		assert.Contains(t, log.String(), "left the owner's sums", tc.name)
		assert.Contains(t, log.String(), h.ID, tc.name)
		assert.Contains(t, log.String(), tc.said, tc.name)
	}
}

// unpriced walks the list of unpriced positions a row at a time.
func (f *sharedFixture) unpriced(t *testing.T, u *entity.User, inRunway bool) []*apiv1.UnpricedHolding {
	t.Helper()
	var out []*apiv1.UnpricedHolding
	want := apiv1.UnpricedScope_UNPRICED_SCOPE_MY_TOTAL
	if inRunway {
		want = apiv1.UnpricedScope_UNPRICED_SCOPE_MY_RUNWAY
	}
	for token := (*string)(nil); ; {
		resp, err := f.handler.ListUnpricedHoldings(f.as(u), connect.NewRequest(&apiv1.ListUnpricedHoldingsRequest{
			InMyRunway: inRunway, QuoteAssetId: &f.usd.ID, PageSize: new(int32(1)), PageToken: token}))
		require.NoError(t, err)
		require.LessOrEqual(t, len(resp.Msg.Holdings), 1)
		assert.Equal(t, want, resp.Msg.Scope)
		out = append(out, resp.Msg.Holdings...)
		if resp.Msg.NextPageToken == "" {
			return out
		}
		require.Less(t, len(out), 100, "the walk must end")
		token = &resp.Msg.NextPageToken
	}
}

// Without a portfolio the list has a row for every position the total, or the
// runway, says has no price: whoever asks and whatever they marked. A position of
// somebody else is judged by what they hold and not by what the caller does.
func TestListUnpriced_ExplainsTheCount(t *testing.T) {
	f := newSharedFixture(t)
	coin := createTestAsset(t, f.assets, "Thin for one")
	f.thinPrice(t, coin)
	f.hold(t, f.hot, coin, "900000", entity.LiquidityLiquid)
	f.hold(t, f.cold, f.ghost, "3", entity.LiquidityLiquid)
	f.hold(t, f.manual, f.ghost, "5", entity.LiquidityLiquid)
	account, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.partner.ID, Name: "partner's", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	f.hold(t, account, coin, "1000", entity.LiquidityLiquid)
	f.hold(t, account, f.ghost, "1", entity.LiquidityLiquid)

	check := func(name string, u *entity.User, inTotal, inRunway int) {
		t.Helper()
		total, runway := f.unpriced(t, u, false), f.unpriced(t, u, true)
		assert.Len(t, total, int(f.balance(t, u).Coverage.UnpricedCount), "%s: the total", name)
		assert.Len(t, total, int(f.valueOf(t, u, "").Coverage.UnpricedCount), "%s: the total in one answer", name)
		assert.Len(t, runway, int(f.runway(t, u, nil).Coverage.UnpricedCount), "%s: the runway", name)
		assert.Len(t, total, inTotal, "%s: the total", name)
		assert.Len(t, runway, inRunway, "%s: the runway", name)
	}
	check("owner", f.user, 3, 3)
	check("guest who counts nothing of it", f.partner, 1, 1)
	f.marks(t, f.partner, f.main.ID, new(true), new(false))
	check("guest who counts it in the total", f.partner, 3, 1)
	f.marks(t, f.partner, f.main.ID, new(false), new(true))
	check("guest who counts it in the runway", f.partner, 1, 3)
	f.marks(t, f.user, f.main.ID, new(false), new(false))
	check("owner who counts it nowhere", f.user, 1, 1)
	f.marks(t, f.user, f.aside.ID, new(true), new(false))
	check("owner who counts the other in the total", f.user, 2, 1)
	f.shares(t, false)
	check("guest it is closed to", f.partner, 1, 1)

	_, err = f.handler.ListUnpricedHoldings(f.as(f.user), connect.NewRequest(&apiv1.ListUnpricedHoldingsRequest{PortfolioId: &f.main.ID, InMyRunway: true}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	named, err := f.handler.ListUnpricedHoldings(f.as(f.user), connect.NewRequest(&apiv1.ListUnpricedHoldingsRequest{PortfolioId: &f.main.ID, QuoteAssetId: &f.usd.ID}))
	require.NoError(t, err)
	assert.Equal(t, apiv1.UnpricedScope_UNPRICED_SCOPE_PORTFOLIO, named.Msg.Scope)
	assert.Len(t, named.Msg.Holdings, 2, "asked for by name, whatever the marks say")
}

// Money sent to somebody whose portfolio is open to the owner, and theirs to them,
// is no swap, whatever arrived meanwhile.
func TestAccess_TransferToAnotherIsNoSwap(t *testing.T) {
	f, theirs, _ := twoPeople(t, "0xPartner")
	at := f.months[4].AddDate(0, 0, 9)
	sent := f.spend(t, f.hot.ID, "0xpartner", "500", at, "", "")
	f.arrive(t, f.hot.ID, "polygon", "495", at.Add(time.Minute))
	found := f.candidates(t, f.user)
	require.Len(t, found, 1)
	require.Equal(t, sent.ID, found[0].Outflow.EventId)
	f.opensBack(t, theirs)
	assert.Empty(t, f.candidates(t, f.user))
}

// Marks this version cannot read do not stop a sync. The position it moves is left
// out of the sums and counted as such, so neither the owner nor a guest who counts
// the portfolio gets money in their total unawares.
func TestPortfolioAccess_SyncWithUnreadableMarks(t *testing.T) {
	f := newSharedFixture(t)
	f.marks(t, f.partner, f.main.ID, new(true), new(true))
	other, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.user.ID, Name: "other"})
	require.NoError(t, err)
	for name, from := range map[string]*entity.Portfolio{"a portfolio that is excluded": f.aside, "one that is not": other} {
		asset := createTestAsset(t, f.assets, "Refilled "+name)
		f.price(t, asset.ID, "test", "1", time.Now())
		empty, err := f.store.CreateHolding(f.ctx, entitytest.Holding(entity.Holding{AssetID: asset.ID, AccountID: f.hot.ID, PortfolioID: from.ID}, entitytest.HoldingState{Source: entity.SourceSync}))
		require.NoError(t, err)
		before := f.figures(t, f.partner)
		_, err = testDB.Pool.Exec(f.ctx, `INSERT INTO user_settings (user_id, key, value, updated_at) VALUES ($1, 'portfolio_marks.v1', '{"portfolios": {}, "newer": 1}', NOW())
			ON CONFLICT (user_id, key) DO UPDATE SET value = EXCLUDED.value`, f.user.ID)
		require.NoError(t, err)

		require.NoError(t, f.store.InHoldingsTx(f.ctx, func(w portfolio.HoldingWriter) error {
			_, err := w.UpdateHolding(f.ctx, &entity.Holding{ID: empty.ID, Amount: decimal.NewFromInt(5000)}, []string{"amount"})
			return err
		}), name)
		got, err := f.store.GetHolding(f.ctx, empty.ID)
		require.NoError(t, err)
		assert.Equal(t, "5000", got.Amount.String(), name)
		assert.Equal(t, f.main.ID, got.PortfolioID, name)
		assert.True(t, got.Excluded(), name)
		after := f.figures(t, f.partner)
		assert.Equal(t, before.TotalValue, after.TotalValue, name)
		assert.Equal(t, before.ExcludedCount+1, after.ExcludedCount, name)

		_, err = f.settings.SetSetting(f.as(f.user), connect.NewRequest(&apiv1.SetSettingRequest{Key: "portfolio_marks.v1", Value: `{}`}))
		require.NoError(t, err)
		assert.Equal(t, before.ExcludedCount+1, f.runway(t, f.partner, nil).ExcludedCount, name)
	}
}

// A guest is told of a paper the catalogue lacks and not of the broker its
// namespace is named after.
func TestGuest_IncomeNamesNoBroker(t *testing.T) {
	f := newSharedFixture(t)
	f.handler = f.handler.WithIncomePayerRefs(map[string]portfolio.IncomePayerRefFunc{
		"test": func(json.RawMessage) (string, error) { return "FIGI", nil }})
	_, err := testDB.Pool.Exec(f.ctx, `UPDATE ledger_events SET income_kind = 'dividend', raw = '{"operation": {"x": 1}}' WHERE kind = 'income' AND account_id = $1`, f.hot.ID)
	require.NoError(t, err)
	for u, want := range map[*entity.User]string{f.user: "test", f.partner: ""} {
		resp, err := f.handler.GetIncomeReport(f.as(u), connect.NewRequest(&apiv1.GetIncomeReportRequest{PortfolioId: &f.main.ID, QuoteAssetId: &f.usd.ID,
			From: timestamppb.New(f.months[0]), To: timestamppb.New(time.Now())}))
		require.NoError(t, err)
		require.Len(t, resp.Msg.UnresolvedPayers, 1)
		assert.Equal(t, "FIGI", resp.Msg.UnresolvedPayers[0].Ref)
		assert.Equal(t, want, resp.Msg.UnresolvedPayers[0].RefSource)
	}
}
