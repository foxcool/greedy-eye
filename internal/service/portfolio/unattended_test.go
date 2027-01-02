package portfolio

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/credentials"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
)

func TestUnattendedOperatorIsAnAdminsChoice(t *testing.T) {
	const chosen = "0190a3a0-0000-7000-8000-00000000000a"
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s := &mockStore{}
	s.On("UnattendedOperator", mock.Anything).Return(chosen, at, nil)
	s.On("SetUnattendedOperator", mock.Anything, chosen).Return(at, nil).Once()
	s.On("SetUnattendedOperator", mock.Anything, "").Return(at, nil).Once()
	h := newHandler(s)
	get := connect.NewRequest(&apiv1.GetUnattendedOperatorRequest{})
	set := func(ctx context.Context, userID string, nobody bool) (string, error) {
		resp, err := h.SetUnattendedOperator(ctx, connect.NewRequest(&apiv1.SetUnattendedOperatorRequest{UserId: userID, Nobody: nobody}))
		if err != nil {
			return "", err
		}
		return resp.Msg.UserId, nil
	}

	for ctx, code := range map[context.Context]connect.Code{
		ctxWithUser(testUserID): connect.CodePermissionDenied,
		context.Background():    connect.CodeUnauthenticated,
	} {
		_, err := h.GetUnattendedOperator(ctx, get)
		assert.Equal(t, code, connect.CodeOf(err))
		_, err = set(ctx, testUserID, false)
		assert.Equal(t, code, connect.CodeOf(err))
	}

	admin := ctxWithAdmin(testUserID)
	resp, err := h.GetUnattendedOperator(admin, get)
	require.NoError(t, err)
	assert.Equal(t, chosen, resp.Msg.UserId)
	assert.Equal(t, at, resp.Msg.ChosenAt.AsTime())

	_, err = set(admin, "", false)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a forgotten user is not a choice of nobody")
	_, err = set(admin, chosen, true)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	got, err := set(admin, chosen, false)
	require.NoError(t, err)
	assert.Equal(t, chosen, got)
	got, err = set(admin, "", true)
	require.NoError(t, err)
	assert.Empty(t, got)
	s.AssertExpectations(t)
}

// twoHolders is a source of accounts by owner, with the unattended operator.
type twoHolders struct {
	accounts []*entity.Account
	operator string
}

func (h twoHolders) ListUserAccountsByCapability(_ context.Context, userID string, _ entity.AccountCapability) ([]*entity.Account, error) {
	var out []*entity.Account
	for _, a := range h.accounts {
		if a.UserID == userID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (h twoHolders) ListSystemAccountsByCapability(context.Context, entity.AccountCapability) ([]*entity.Account, error) {
	var out []*entity.Account
	for _, a := range h.accounts {
		if len(a.SystemScopes) > 0 {
			out = append(out, a)
		}
	}
	return out, nil
}

func (h twoHolders) UnattendedOperator(context.Context) (string, time.Time, error) {
	return h.operator, time.Time{}, nil
}

func (h twoHolders) ListCapabilityOwners(context.Context, entity.AccountCapability) ([]string, error) {
	return nil, nil
}

// TestAccountHealthSaysAKeyIsNotUsedForPrices: an exchange account scheduled
// prices leave out still syncs its balances, so it carries the reason and stays
// OK. The owner and an admin asking about the account read the same.
func TestAccountHealthSaysAKeyIsNotUsedForPrices(t *testing.T) {
	const operator = "0190a3a0-0000-7000-8000-00000000000a"
	exchange := func(id, owner string, scopes ...entity.AccountCapability) *entity.Account {
		a := healthAccount(id, entity.AccountTypeExchange)
		a.UserID = owner
		a.Capabilities = []entity.AccountCapability{entity.CapabilityPortfolioSync, entity.CapabilityMarketData}
		a.SystemScopes = scopes
		a.Data = map[string]string{credentials.DataProviderKey: "binance", "api_key": "k-" + id}
		return a
	}
	const unused, used = testAccountID, "0190a3a0-0000-7000-8000-0000000000b2"
	for name, src := range map[string]twoHolders{
		"another user's account": {operator: operator, accounts: []*entity.Account{
			exchange(used, operator), exchange(unused, testUserID),
		}},
		"the operator's second key beside a shared one": {operator: testUserID, accounts: []*entity.Account{
			exchange(used, testUserID, entity.CapabilityMarketData), exchange(unused, testUserID),
		}},
	} {
		for caller, ctx := range map[string]context.Context{
			"owner": ctxWithUser(testUserID),
			"admin": ctxWithAdmin("0190a3a0-0000-7000-8000-0000000000ad"),
		} {
			t.Run(name+"/"+caller, func(t *testing.T) {
				resolver := credentials.NewResolver(credentials.Config{
					Source: src,
					PriceProviders: map[string]credentials.PriceProviderFactory{
						"binance": func(*entity.Account) (marketdata.PriceProvider, error) { return namedPrices{}, nil },
					},
				})
				id := unused
				store := newHealthStore()
				store.On("GetAccount", mock.Anything, id).Return(src.accounts[1], nil)
				store.On("ListSyncDeferrals", mock.Anything, testUserID, id).Return(nil, nil)
				resp, err := newHandler(store).WithPriceSourceHealth(resolver).
					GetAccountHealth(ctx, connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: &id}))
				require.NoError(t, err)

				got := byAccount(resp.Msg)[id]
				assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, got.State, "its balances sync as before")
				require.Len(t, got.Reasons, 1)
				assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_NOT_UNATTENDED, got.Reasons[0].Kind)
				assert.Equal(t, "scheduled price updates do not use this binance account unless an administrator chooses it",
					got.Reasons[0].Message)
				assert.Nil(t, got.Reasons[0].Detail)
				assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNKNOWN, resp.Msg.SourcesState, "nobody has asked the key in use yet")
			})
		}
	}
}

// namedPrices is a price provider nothing is asked of.
type namedPrices struct{ marketdata.PriceProvider }

// TestSharedAccountKeepsItsProvider: an admin shared a key of one provider, so
// its owner may rotate the key and not point it at another.
func TestSharedAccountKeepsItsProvider(t *testing.T) {
	shared := testAccount(testAccountID)
	shared.Type = entity.AccountTypeService
	shared.Capabilities = []entity.AccountCapability{entity.CapabilityMarketData}
	shared.SystemScopes = shared.Capabilities
	shared.Data = map[string]string{"provider": "coingecko", "api_key": "old"}
	update := func(ctx context.Context, provider string) error {
		s := &mockStore{}
		s.On("GetAccount", mock.Anything, testAccountID).Return(shared, nil)
		s.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{shared}, "", nil)
		s.On("ListUnreadableAccounts", mock.Anything, mock.Anything).Return(nil, nil)
		s.On("UpdateAccount", mock.Anything, mock.Anything, []string{"data"}).Return(shared, nil)
		_, err := newHandler(s).UpdateAccount(ctx, connect.NewRequest(&apiv1.UpdateAccountRequest{
			Account:    &apiv1.Account{Id: testAccountID, Data: map[string]string{"provider": provider, "api_key": "new"}},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data"}},
		}))
		return err
	}

	require.NoError(t, update(ctxWithUser(testUserID), "coingecko"))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(update(ctxWithUser(testUserID), "binance")))
	require.NoError(t, update(ctxWithAdmin(testUserID), "binance"))
}
