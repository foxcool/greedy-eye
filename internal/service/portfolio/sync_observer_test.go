package portfolio

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

func TestReportSyncOutcomes(t *testing.T) {
	answer := func(upserted int32, errs ...string) *connect.Response[apiv1.SyncAccountResponse] {
		return connect.NewResponse(&apiv1.SyncAccountResponse{HoldingsUpserted: upserted, Errors: errs})
	}
	for name, c := range map[string]struct {
		resp *connect.Response[apiv1.SyncAccountResponse]
		err  error
		want SyncOutcome
	}{
		"answered":              {resp: answer(3), want: SyncOK},
		"empty and content":     {resp: answer(0), want: SyncOK},
		"one chain failed":      {resp: answer(3, "polygon: 500"), want: SyncPartial},
		"success with a 401 in": {resp: answer(0, "status 401"), want: SyncNoFresher},
		"error":                 {err: errors.New("boom"), want: SyncFailed},
		"panic":                 {want: SyncFailed},
	} {
		t.Run(name, func(t *testing.T) {
			var got SyncOutcome
			h := newHandler(&mockStore{}).WithSyncObserver(func(_ entity.AccountType, o SyncOutcome, _ time.Duration) { got = o })
			h.reportSync(entity.AccountTypeWallet, time.Now(), &c.resp, &c.err)
			assert.Equal(t, c.want, got)
		})
	}
}

// The observer hears what SyncAccount really returned, once per sync.
func TestSyncAccountReportsToTheObserver(t *testing.T) {
	acct := testAccount(testAccountID)
	acct.Type = entity.AccountTypeWallet
	acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(acct, nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	ws := &mockWalletSyncer{}
	ws.On("SyncWallet", mock.Anything, "0xabc", []string{"eth"}).
		Return([]entity.WalletBalance{}, errors.New("moralis API status 401"))
	md := &mockMDClient{}
	md.On("FetchExternalPrices", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil)

	var got []string
	h := newHandler(s).WithMarketDataClient(md).WithWalletSyncer(ws).
		WithSyncObserver(func(k entity.AccountType, o SyncOutcome, _ time.Duration) {
			got = append(got, k.String()+":"+string(o))
		})
	_, err := h.SyncAccount(ctxWithUser(acct.UserID), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	assert.NoError(t, err)
	assert.Equal(t, []string{"wallet:no_fresher"}, got)

	// Refused before it started: no sync ran.
	disabled := time.Now()
	acct.DisabledAt = &disabled
	_, err = h.SyncAccount(context.WithoutCancel(ctxWithUser(acct.UserID)), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: testAccountID}))
	assert.Error(t, err)
	assert.Len(t, got, 1)
}
