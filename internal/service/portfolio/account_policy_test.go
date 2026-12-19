package portfolio

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

var refusedPolicyAmounts = []string{
	strings.Repeat("1", 200),
	strings.Repeat("1", 51),
	"0." + strings.Repeat("1", 37),
	"+5",
	"1.5E-5",
	"1E5",
	"1e-2000000000",
	"1e2000000000",
}

func TestCreateAccount_ValidatesPolicyAmount(t *testing.T) {
	for _, raw := range refusedPolicyAmounts {
		s := &mockStore{}
		s.On("CreateAccount", mock.Anything, mock.Anything).Return(testAccount(testAccountID), nil)
		_, err := newHandler(s).CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
			Account: &apiv1.Account{
				Name: "Trading",
				Data: map[string]string{"max_trade_amount": raw},
			},
		}))
		require.Error(t, err, "amount %q must be refused", raw)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "amount %q", raw)
		assert.Contains(t, err.Error(), "max_trade_amount", "amount %q", raw)
		s.AssertNotCalled(t, "CreateAccount", mock.Anything, mock.Anything)
	}

	s := &mockStore{}
	s.On("CreateAccount", mock.Anything, mock.Anything).Return(testAccount(testAccountID), nil)
	_, err := newHandler(s).CreateAccount(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateAccountRequest{
		Account: &apiv1.Account{
			Name: "Trading",
			Data: map[string]string{
				"max_trade_amount": strings.Repeat("1", 50) + "." + strings.Repeat("2", 36),
			},
		},
	}))
	require.NoError(t, err, "a bounded positive policy amount is accepted")
	s.AssertExpectations(t)
}

func TestUpdateAccount_ValidatesPolicyAmount(t *testing.T) {
	update := func(raw string) *connect.Request[apiv1.UpdateAccountRequest] {
		return connect.NewRequest(&apiv1.UpdateAccountRequest{
			Account: &apiv1.Account{
				Id:   testAccountID,
				Data: map[string]string{"max_trade_amount": raw},
			},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"data"}},
		})
	}

	for _, raw := range refusedPolicyAmounts {
		s := &mockStore{}
		s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
		s.On("UpdateAccount", mock.Anything, mock.Anything, mock.Anything).Return(testAccount(testAccountID), nil)
		_, err := newHandler(s).UpdateAccount(ctxWithUser(testUserID), update(raw))
		require.Error(t, err, "amount %q must be refused", raw)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "amount %q", raw)
		assert.Contains(t, err.Error(), "max_trade_amount", "amount %q", raw)
		s.AssertNotCalled(t, "UpdateAccount", mock.Anything, mock.Anything, mock.Anything)
	}

	stored := testAccount(testAccountID)
	stored.Data = map[string]string{
		"max_trade_amount": strings.Repeat("1", 50) + "." + strings.Repeat("2", 36),
	}
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("UpdateAccount", mock.Anything, mock.MatchedBy(func(a *entity.Account) bool {
		return a.Data["max_trade_amount"] == stored.Data["max_trade_amount"]
	}), []string{"data"}).Return(stored, nil)
	_, err := newHandler(s).UpdateAccount(ctxWithUser(testUserID), update(stored.Data["max_trade_amount"]))
	require.NoError(t, err, "a bounded positive policy amount is accepted")
	s.AssertExpectations(t)
}
