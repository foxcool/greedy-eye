package portfolio

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	pkgstore "github.com/foxcool/greedy-eye/internal/store"
)

type fakeSourceHealth struct {
	report *entity.PriceSourceReport
	asked  string
}

func (f *fakeSourceHealth) PriceSourceHealth(_ context.Context, userID string) (*entity.PriceSourceReport, error) {
	f.asked = userID
	return f.report, nil
}

func healthAccount(id string, typ entity.AccountType) *entity.Account {
	return &entity.Account{ID: id, UserID: testUserID, Name: id, Type: typ}
}

func byAccount(resp *apiv1.GetAccountHealthResponse) map[string]*apiv1.AccountHealth {
	out := map[string]*apiv1.AccountHealth{}
	for _, a := range resp.Accounts {
		out[a.AccountId] = a
	}
	return out
}

func bySource(resp *apiv1.GetAccountHealthResponse) map[string]*apiv1.SourceHealth {
	out := map[string]*apiv1.SourceHealth{}
	for _, s := range resp.Sources {
		out[s.Provider] = s
	}
	return out
}

// healthFixture is one instance with every way an account goes inert, plus a
// shared source the caller does not own.
func healthFixture(t *testing.T) (*mockStore, *fakeSourceHealth, time.Time) {
	t.Helper()
	until := time.Now().Add(6 * time.Hour).UTC().Truncate(time.Second)
	since := time.Now().Add(-40 * 24 * time.Hour).UTC().Truncate(time.Second)

	store := newHealthStore()
	store.On("ListAccounts", mock.Anything, mock.MatchedBy(func(o ListAccountsOpts) bool {
		return o.UserID == testUserID
	})).Return([]*entity.Account{
		healthAccount("ok", entity.AccountTypeExchange),
		healthAccount("dot", entity.AccountTypeWallet),
		healthAccount("idle", entity.AccountTypeExchange),
		healthAccount("broken", entity.AccountTypeService),
		healthAccount("young", entity.AccountTypeService),
		healthAccount("old", entity.AccountTypeService),
	}, "", nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return([]*entity.SyncDeferral{
		{AccountID: "idle", Misses: 3, NextAttemptAt: until},
	}, nil)
	store.On("ListChainFailures", mock.Anything, "dot").Return([]*entity.ChainFailure{
		{AccountID: "dot", Chain: "hydration", Failures: 384, FailingSince: since, LastError: "subscan API status 404 for hydration"},
	}, nil)

	src := &fakeSourceHealth{report: &entity.PriceSourceReport{
		Sources: []entity.PriceSourceState{
			{Provider: "coingecko", AccountID: "system-cg", Unusable: true, Reason: "paused after repeated refusals", Until: until},
			{Provider: "moex"},
			{Provider: "binance", AccountID: "old", Unusable: true, Reason: "this deployment's share of the plan is spent for the period", Until: until},
			{Provider: "binance", AccountID: "young"},
		},
		Skipped: []entity.SkippedAccount{
			{Provider: "tinvest", AccountID: "broken", Kind: entity.SkipCannotBuild, Reason: "account unusable: root_ca is required"},
		},
	}}
	return store, src, until
}

// TestAccountHealthNamesEveryWayAnAccountGoesInert: each form of silence the
// log used to hold arrives as its own reason, and the state is the worst of
// them, decided here rather than by each client.
func TestAccountHealthNamesEveryWayAnAccountGoesInert(t *testing.T) {
	store, src, until := healthFixture(t)
	h := newHandler(store).WithPriceSourceHealth(src)

	resp, err := h.GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)
	got := byAccount(resp.Msg)

	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, got["ok"].State)
	assert.Empty(t, got["ok"].Reasons)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, got["young"].State, "the key behind a spent one is the one in use")
	assert.Empty(t, got["young"].Reasons)

	dot := got["dot"]
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, dot.State)
	require.Len(t, dot.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_CHAIN_FAILING, dot.Reasons[0].Kind)
	assert.Equal(t, "hydration", dot.Reasons[0].GetChain())
	assert.EqualValues(t, 384, dot.Reasons[0].Failures)
	assert.Contains(t, dot.Reasons[0].Message, "384")

	idle := got["idle"]
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, idle.State)
	require.Len(t, idle.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_SWEEP_DEFERRED, idle.Reasons[0].Kind)
	assert.Equal(t, until, idle.Reasons[0].Until.AsTime())

	broken := got["broken"]
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, broken.State)
	require.Len(t, broken.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_CANNOT_BUILD, broken.Reasons[0].Kind)

	old := got["old"]
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, old.State, "a spent key is still spent, whatever serves after it")
	require.Len(t, old.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_PAUSED, old.Reasons[0].Kind)

	assert.Equal(t, testUserID, src.asked)
}

// TestAccountHealthKeepsUpstreamTextFromNonAdmins: upstream error text is
// somebody else's words and can describe somebody else's credential; only an
// admin gets it, and the server's phrase never carries it.
func TestAccountHealthKeepsUpstreamTextFromNonAdmins(t *testing.T) {
	store, src, _ := healthFixture(t)
	h := newHandler(store).WithPriceSourceHealth(src)

	resp, err := h.GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)
	for _, a := range resp.Msg.Accounts {
		for _, r := range a.Reasons {
			assert.Nil(t, r.Detail, "account %s reason %s", a.AccountId, r.Kind)
			assert.NotContains(t, r.Message, "root_ca")
			assert.NotContains(t, r.Message, "404")
		}
	}
	for _, s := range resp.Msg.Sources {
		for _, r := range s.Reasons {
			assert.Nil(t, r.Detail, "source %s", s.Provider)
		}
	}

	resp, err = h.GetAccountHealth(ctxWithAdmin(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)
	got := byAccount(resp.Msg)
	assert.Contains(t, got["broken"].Reasons[0].GetDetail(), "root_ca is required")
	assert.Contains(t, got["dot"].Reasons[0].GetDetail(), "404")
}

// TestAccountHealthNamesSharedSourcesBySlugOnly: the h8r5 shape. A shared
// CoinGecko pausing after refusals stopped every crypto price, and a user who
// does not own that account must still see it — by slug, never by the account
// behind it.
func TestAccountHealthNamesSharedSourcesBySlugOnly(t *testing.T) {
	store, src, until := healthFixture(t)
	h := newHandler(store).WithPriceSourceHealth(src)

	resp, err := h.GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)
	got := bySource(resp.Msg)

	cg := got["coingecko"]
	require.NotNil(t, cg)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, cg.State)
	require.Len(t, cg.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_PAUSED, cg.Reasons[0].Kind)
	assert.Equal(t, until, cg.Reasons[0].Until.AsTime())
	assert.NotContains(t, cg.Reasons[0].Message, "system-cg")

	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, got["moex"].State)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, got["binance"].State, "a spent key with another behind it does not make its provider unusable")
	assert.Empty(t, got["binance"].Reasons)
	assert.Len(t, resp.Msg.Sources, 4, "one entry per provider, not per key")

	tinvest := got["tinvest"]
	require.NotNil(t, tinvest, "a provider every account of which was passed over is a missing source")
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, tinvest.State)

	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, resp.Msg.SourcesState)
}

// TestAccountHealthPausedSourceMarksTheAccountServingIt: the owner of the
// credential sees the pause on the account itself, with the deadline.
func TestAccountHealthPausedSourceMarksTheAccountServingIt(t *testing.T) {
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	store := newHealthStore()
	store.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{
		healthAccount("cg", entity.AccountTypeService),
	}, "", nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return(nil, nil)
	src := &fakeSourceHealth{report: &entity.PriceSourceReport{Sources: []entity.PriceSourceState{
		{Provider: "coingecko", AccountID: "cg", Unusable: true, Reason: "this deployment's share of the plan is spent for the period", Until: until},
	}}}

	resp, err := newHandler(store).WithPriceSourceHealth(src).
		GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)

	cg := byAccount(resp.Msg)["cg"]
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, cg.State)
	require.Len(t, cg.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_PAUSED, cg.Reasons[0].Kind)
	assert.Equal(t, until, cg.Reasons[0].Until.AsTime())
}

// TestAccountHealthSourceWithEveryKeyPausedIsBackWithTheSoonest: the source
// comes back when its first key does, so that is the deadline it names.
func TestAccountHealthSourceWithEveryKeyPausedIsBackWithTheSoonest(t *testing.T) {
	soon := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	late := soon.Add(24 * time.Hour)
	store := newHealthStore()
	store.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{}, "", nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return(nil, nil)
	src := &fakeSourceHealth{report: &entity.PriceSourceReport{Sources: []entity.PriceSourceState{
		{Provider: "coingecko", AccountID: "a", Unusable: true, Reason: "paused", Until: late},
		{Provider: "coingecko", AccountID: "b", Unusable: true, Reason: "paused"},
		{Provider: "coingecko", AccountID: "c", Unusable: true, Reason: "spent", Until: soon},
	}}}

	resp, err := newHandler(store).WithPriceSourceHealth(src).
		GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)

	require.Len(t, resp.Msg.Sources, 1)
	cg := resp.Msg.Sources[0]
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, cg.State)
	require.Len(t, cg.Reasons, 1)
	assert.Equal(t, soon, cg.Reasons[0].Until.AsTime())
	assert.Contains(t, cg.Reasons[0].Message, "spent")
}

// TestAccountHealthWithoutSourceHealthSaysUnknown: a handler that cannot ask
// the process that prices has nothing to say about sources, and "nothing to
// say" must not arrive as OK.
func TestAccountHealthWithoutSourceHealthSaysUnknown(t *testing.T) {
	store, _, _ := healthFixture(t)

	resp, err := newHandler(store).GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNKNOWN, resp.Msg.SourcesState)
	assert.Empty(t, resp.Msg.Sources)
	// What the store knows is still reported.
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, byAccount(resp.Msg)["dot"].State)
}

// TestAccountHealthOfAnotherUsersAccountIsNotFound: a named account goes
// through the same ownership check as GetAccount.
func TestAccountHealthOfAnotherUsersAccountIsNotFound(t *testing.T) {
	store := newHealthStore()
	store.On("GetAccount", mock.Anything, "theirs").Return(&entity.Account{ID: "theirs", UserID: testUserID2}, nil)

	_, err := newHandler(store).GetAccountHealth(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: proto.String("theirs")}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// TestAccountHealthOfANamedAccountReadsItsOwner: an admin naming somebody
// else's account gets that owner's deferrals and price registry, not their own.
func TestAccountHealthOfANamedAccountReadsItsOwner(t *testing.T) {
	store := newHealthStore()
	store.On("GetAccount", mock.Anything, "theirs").Return(&entity.Account{ID: "theirs", UserID: testUserID2, Type: entity.AccountTypeExchange}, nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID2, "theirs").Return(nil, nil)
	src := &fakeSourceHealth{report: &entity.PriceSourceReport{}}

	resp, err := newHandler(store).WithPriceSourceHealth(src).GetAccountHealth(ctxWithAdmin(testUserID),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: proto.String("theirs")}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Accounts, 1)
	assert.Equal(t, testUserID2, src.asked)
	store.AssertExpectations(t)
}

// TestAccountHealthPriceProblemDoesNotKillASyncingAccount: an exchange account
// that also declares market data, for a provider with no price adapter, still
// syncs balances. It is DEGRADED, and the provider is not a missing price
// source — it never was one.
func TestAccountHealthPriceProblemDoesNotKillASyncingAccount(t *testing.T) {
	store := newHealthStore()
	gate := healthAccount("gate", entity.AccountTypeExchange)
	gate.Capabilities = []entity.AccountCapability{entity.CapabilityPortfolioSync, entity.CapabilityMarketData}
	store.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{gate}, "", nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return(nil, nil)
	src := &fakeSourceHealth{report: &entity.PriceSourceReport{
		Sources: []entity.PriceSourceState{{Provider: "moex"}},
		Skipped: []entity.SkippedAccount{{Provider: "gateio", AccountID: "gate", Kind: entity.SkipNoAdapter}},
	}}

	resp, err := newHandler(store).WithPriceSourceHealth(src).
		GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)

	got := byAccount(resp.Msg)["gate"]
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, got.State)
	require.Len(t, got.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_NO_ADAPTER, got.Reasons[0].Kind)

	assert.NotContains(t, bySource(resp.Msg), "gateio")
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, resp.Msg.SourcesState)
}

// TestAccountHealthDisabledSourceIsAGapInTheAggregate: an account its owner
// stood down is a choice and reads DISABLED, but the price source it was the
// only server of is a gap — what only it priced goes unpriced — so
// sources_state must not read OK over it.
func TestAccountHealthDisabledSourceIsAGapInTheAggregate(t *testing.T) {
	since := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	off := healthAccount("off", entity.AccountTypeBroker)
	off.DisabledAt = &since

	store := newHealthStore()
	store.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{
		healthAccount("ok", entity.AccountTypeExchange), off,
	}, "", nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return(nil, nil)
	src := &fakeSourceHealth{report: &entity.PriceSourceReport{
		Sources: []entity.PriceSourceState{{Provider: "moex"}},
		Skipped: []entity.SkippedAccount{
			{Provider: "tinvest", AccountID: "off", Kind: entity.SkipDisabled, Reason: "disabled by its owner"},
		},
	}}

	resp, err := newHandler(store).WithPriceSourceHealth(src).
		GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)

	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DISABLED, byAccount(resp.Msg)["off"].State)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, byAccount(resp.Msg)["ok"].State,
		"a disabled neighbour does not colour another account")
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DISABLED, bySource(resp.Msg)["tinvest"].State,
		"the source itself still says why it is missing")
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, resp.Msg.SourcesState)
}

// TestAccountHealthDisabledIsTheOwnersChoiceNotAFault: a stood-down account
// reports DISABLED and nothing else — a pending deferral or a failing chain
// on it describes work its owner turned off — and a source no account serves
// because one was disabled is DISABLED too.
func TestAccountHealthDisabledIsTheOwnersChoiceNotAFault(t *testing.T) {
	since := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	off := healthAccount("off", entity.AccountTypeWallet)
	off.DisabledAt = &since

	store := newHealthStore()
	store.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{
		healthAccount("ok", entity.AccountTypeExchange), off,
	}, "", nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return([]*entity.SyncDeferral{
		{AccountID: "off", Misses: 2, NextAttemptAt: time.Now().Add(time.Hour)},
	}, nil)
	src := &fakeSourceHealth{report: &entity.PriceSourceReport{
		Sources: []entity.PriceSourceState{{Provider: "moex"}},
		Skipped: []entity.SkippedAccount{
			{Provider: "alchemy", AccountID: "off", Kind: entity.SkipDisabled, Reason: "disabled by its owner"},
			{Provider: "alchemy", AccountID: "off-2", Kind: entity.SkipDisabled, Reason: "disabled by its owner"},
			{Provider: "tinvest", AccountID: "t1", Kind: entity.SkipDisabled, Reason: "disabled by its owner"},
			{Provider: "tinvest", AccountID: "t2", Kind: entity.SkipCannotBuild, Reason: "account unusable: root_ca is required"},
		},
	}}
	h := newHandler(store).WithPriceSourceHealth(src)

	resp, err := h.GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)

	got := byAccount(resp.Msg)["off"]
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DISABLED, got.State)
	require.Len(t, got.Reasons, 1, "no deferral or price reason on a disabled account")
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED, got.Reasons[0].Kind)
	assert.Equal(t, since, got.Reasons[0].Since.AsTime())
	store.AssertNotCalled(t, "ListChainFailures", mock.Anything, "off")

	sources := bySource(resp.Msg)
	require.NotNil(t, sources["alchemy"])
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DISABLED, sources["alchemy"].State)
	assert.Len(t, sources["alchemy"].Reasons, 1, "the disabled phrase is about the provider, said once")
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, sources["tinvest"].State,
		"a broken account beside a disabled one still reads as broken")

	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK,
		worse(apiv1.HealthState_HEALTH_STATE_OK, apiv1.HealthState_HEALTH_STATE_DISABLED),
		"worse ranks DISABLED below OK; only the sources_state fold lifts it")
}

// TestAccountHealthNamesAnUnreadableAccount: an account every list leaves out
// because its stored data cannot be read is reported to its owner as unusable,
// with the class of failure, rather than silently missing.
func TestAccountHealthNamesAnUnreadableAccount(t *testing.T) {
	store := newHealthStore()
	store.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{
		healthAccount("ok", entity.AccountTypeExchange),
	}, "", nil)
	store.On("ListUnreadableAccounts", mock.Anything, testUserID).Return([]*entity.UnreadableAccount{
		{ID: "lost", UserID: testUserID, Name: "lost key", Type: entity.AccountTypeWallet, Failure: entity.ReadFailureUndecryptable},
	}, nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return([]*entity.SyncDeferral(nil), nil)

	resp, err := newHandler(store).GetAccountHealth(ctxWithUser(testUserID), connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)

	accounts := byAccount(resp.Msg)
	require.Contains(t, accounts, "ok")
	got := accounts["lost"]
	require.NotNil(t, got, "the unreadable account must be reported, not missing")
	assert.Equal(t, "lost key", got.AccountName)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, got.State)
	require.Len(t, got.Reasons, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNREADABLE, got.Reasons[0].Kind)
	assert.Contains(t, got.Reasons[0].Message, string(entity.ReadFailureUndecryptable))
}

// TestAccountHealthOfANamedUnreadableAccount: naming an unreadable account
// reports it as the list does, for its owner only — its owner is read off the
// owner's own list, since the row itself cannot be read.
func TestAccountHealthOfANamedUnreadableAccount(t *testing.T) {
	unreadableErr := fmt.Errorf("failed to get account: %w", pkgstore.ErrUnreadable)
	lost := &entity.UnreadableAccount{ID: "lost", UserID: testUserID, Name: "lost key", Type: entity.AccountTypeWallet,
		Failure: entity.ReadFailureKeyConflict}

	store := newHealthStore()
	store.On("GetAccount", mock.Anything, "lost").Return(nil, unreadableErr)
	store.On("GetAccount", mock.Anything, "theirs").Return(nil, unreadableErr)
	store.On("ListUnreadableAccounts", mock.Anything, testUserID).Return([]*entity.UnreadableAccount{lost}, nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "lost").Return([]*entity.SyncDeferral(nil), nil)

	resp, err := newHandler(store).GetAccountHealth(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: proto.String("lost")}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Accounts, 1)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNREADABLE, resp.Msg.Accounts[0].Reasons[0].Kind)
	assert.Contains(t, resp.Msg.Accounts[0].Reasons[0].Message, string(entity.ReadFailureKeyConflict))

	_, err = newHandler(store).GetAccountHealth(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: proto.String("theirs")}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "an unreadable account not on the caller's list is not theirs to diagnose")
	assert.NotContains(t, err.Error(), "unreadable", "the read error is not the caller's to see")

	failing := newHealthStore()
	failing.On("GetAccount", mock.Anything, "lost").Return(nil, unreadableErr)
	failing.On("ListUnreadableAccounts", mock.Anything, testUserID).Return(nil, errors.New("connection reset"))
	_, err = newHandler(failing).GetAccountHealth(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: proto.String("lost")}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection reset", "a failed lookup is reported, not read as somebody else's account")
}

// TestAccountHealthOfAnUnreadableAccountForAnAdmin: an admin diagnosing another
// user's unreadable account gets it reported with that owner's deferrals, not
// NotFound for missing from the admin's own list; and the row is looked up once.
func TestAccountHealthOfAnUnreadableAccountForAnAdmin(t *testing.T) {
	lost := entity.UnreadableAccount{ID: "lost", UserID: testUserID, Name: "lost key", Type: entity.AccountTypeWallet,
		Failure: entity.ReadFailureUndecryptable}

	store := newHealthStore()
	store.On("GetAccount", mock.Anything, "lost").Return(nil,
		fmt.Errorf("failed to get account: %w", &namedReadError{account: lost, text: "cipher: message authentication failed"}))
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "lost").Return([]*entity.SyncDeferral(nil), nil)

	resp, err := newHandler(store).GetAccountHealth(ctxWithAdmin(testUserID2),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: proto.String("lost")}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Accounts, 1)
	assert.Equal(t, "lost key", resp.Msg.Accounts[0].AccountName)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNREADABLE, resp.Msg.Accounts[0].Reasons[0].Kind)
	assert.Contains(t, resp.Msg.Accounts[0].Reasons[0].Message, string(entity.ReadFailureUndecryptable))
	store.AssertNotCalled(t, "ListUnreadableAccounts", mock.Anything, mock.Anything)

	// A store whose error does not name the row: the owner's list is read once.
	unnamed := newHealthStore()
	unnamed.On("GetAccount", mock.Anything, "lost").Return(nil, fmt.Errorf("failed to get account: %w", pkgstore.ErrUnreadable))
	unnamed.On("ListUnreadableAccounts", mock.Anything, testUserID).Return([]*entity.UnreadableAccount{&lost}, nil)
	unnamed.On("ListSyncDeferrals", mock.Anything, testUserID, "lost").Return([]*entity.SyncDeferral(nil), nil)
	_, err = newHandler(unnamed).GetAccountHealth(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: proto.String("lost")}))
	require.NoError(t, err)
	unnamed.AssertNumberOfCalls(t, "ListUnreadableAccounts", 1)
}

// TestUnconfirmedReason: a row the latest snapshot did not write and did not
// zero keeps its last amount silently. example.eth carried a sold WBTC that
// way for weeks; the account looked healthy throughout.
func TestUnconfirmedReason(t *testing.T) {
	at := func(d int) *time.Time { v := time.Date(2026, 10, d, 6, 30, 0, 0, time.UTC); return &v }
	row := func(id string, synced *time.Time, amount string) *entity.Holding {
		return entitytest.Holding(entity.Holding{ID: id, Amount: decimal.RequireFromString(amount), SyncedAt: synced}, entitytest.HoldingState{Source: entity.SourceSync})
	}
	excluded := row("scam", at(1), "6106")
	excluded.SetExcluded(true, entity.ExclusionUnrecorded)
	manual := entitytest.Holding(entity.Holding{ID: "manual", Amount: decimal.RequireFromString("5"), UpdatedAt: *at(1)}, entitytest.HoldingState{Source: entity.SourceManual})

	stored := (*entity.Holding).Excluded

	r := unconfirmedReason([]*entity.Holding{
		row("dai", at(22), "200"),
		row("wbtc", at(4), "1145109"),
		row("ftw", at(1), "1000"),
		row("gone", at(2), "0"),
		excluded,
		manual,
	}, stored, time.Time{})
	require.NotNil(t, r)
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNCONFIRMED_POSITIONS, r.Kind)
	assert.Equal(t, uint32(2), r.Failures, "wbtc and ftw; zeroed, quarantined and manual rows are not this")
	assert.Equal(t, *at(1), r.Since.AsTime())
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, stateOf(r))

	assert.Nil(t, unconfirmedReason([]*entity.Holding{row("dai", at(22), "200"), row("eth", at(22), "1")}, stored, time.Time{}),
		"every row from the latest snapshot")
	assert.Nil(t, unconfirmedReason([]*entity.Holding{manual}, stored, *at(23)), "never synced, nothing to compare against")

	// A sync that wrote nothing moves no stamp; only its attempt shows it ran.
	only := []*entity.Holding{row("ftw", at(22), "1000")}
	assert.Nil(t, unconfirmedReason(only, stored, *at(21)), "confirmed since that attempt")
	r = unconfirmedReason(only, stored, *at(23))
	require.NotNil(t, r)
	assert.Equal(t, uint32(1), r.Failures)
	assert.Equal(t, *at(22), r.Since.AsTime())
}

// TestAccountHealth_UnconfirmedFollowsTheCurrentVerdict: a position a verdict
// took out of the sums since the last sync does not age its account, and one a
// verdict put back does. The verdicts of every account are read in one call.
func TestAccountHealth_UnconfirmedFollowsTheCurrentVerdict(t *testing.T) {
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)
	row := func(id string, synced time.Time, state entitytest.HoldingState) *entity.Holding {
		state.Source = entity.SourceSync
		return entitytest.Holding(entity.Holding{ID: id, AssetID: id, Amount: decimal.NewFromInt(1), SyncedAt: &synced}, state)
	}
	byQuarantine := entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByQuarantine}
	byUser := entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByUser}
	held := map[string][]*entity.Holding{
		"condemned": {row("eth", now, entitytest.HoldingState{}), row("scam", old, entitytest.HoldingState{})},
		"cleared":   {row("eth", now, entitytest.HoldingState{}), row("freed", old, byQuarantine)},
		"aside":     {row("eth", now, entitytest.HoldingState{}), row("dust", old, byUser)},
	}

	store := &mockStore{}
	var accounts []*entity.Account
	for id, rows := range held {
		accounts = append(accounts, healthAccount(id, entity.AccountTypeExchange))
		store.On("ListHoldings", mock.Anything, mock.MatchedBy(func(o ListHoldingsOpts) bool { return o.AccountID == id })).Return(rows, "", nil)
	}
	store.On("ListAccounts", mock.Anything, mock.Anything).Return(accounts, "", nil)
	store.On("ListUnreadableAccounts", mock.Anything, testUserID).Return([]*entity.UnreadableAccount(nil), nil)
	store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return([]*entity.SyncDeferral(nil), nil)
	md := &batchedVerdicts{mockMDClient: &mockMDClient{}, scam: "scam"}

	resp, err := newHandler(store).WithMarketDataClient(md).GetAccountHealth(ctxWithUser(testUserID),
		connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
	require.NoError(t, err)
	got := byAccount(resp.Msg)
	assert.Empty(t, got["condemned"].Reasons, "a scam's age is not the account's")
	require.Len(t, got["cleared"].Reasons, 1, "a position back in the total ages the account again")
	assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNCONFIRMED_POSITIONS, got["cleared"].Reasons[0].Kind)
	assert.Empty(t, got["aside"].Reasons, "a person's exclusion stands whatever the verdict")
	assert.Len(t, md.batches, 1, "one verdict read for all accounts")
}

// newHealthStore is a store whose accounts hold no positions, so the
// unconfirmed-positions reason stays out of tests about other reasons.
func newHealthStore() *mockStore {
	store := &mockStore{}
	store.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding(nil), "", nil).Maybe()
	return store
}
