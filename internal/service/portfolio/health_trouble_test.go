package portfolio

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

type troubledBroker struct {
	entity.BrokerSyncer
	trouble entity.ProviderTrouble
	failing bool
}

func (b troubledBroker) Trouble() (entity.ProviderTrouble, bool) { return b.trouble, b.failing }

type oneBrokerSource struct{ syncer entity.BrokerSyncer }

func (s oneBrokerSource) BrokerSyncerForAccount(*entity.Account) (entity.BrokerSyncer, error) {
	return s.syncer, nil
}

// TestAccountHealthNamesAFailingBroker: half of T-Invest's requests went
// unanswered while the source and the account both read OK.
func TestAccountHealthNamesAFailingBroker(t *testing.T) {
	since := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	trouble := entity.ProviderTrouble{Failed: 5, Total: 10, Since: since, LastError: "unexpected status 504"}
	broker := healthAccount("broker", entity.AccountTypeBroker)
	broker.Data = map[string]string{"provider": "tinvest"}

	health := func(failing, admin bool) *apiv1.GetAccountHealthResponse {
		store := newHealthStore()
		store.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{broker}, "", nil)
		store.On("ListSyncDeferrals", mock.Anything, testUserID, "").Return(nil, nil)
		store.On("ListLedgerCursors", mock.Anything, "broker").Return(nil, nil)
		state := entity.PriceSourceState{Provider: "tinvest", AccountID: "broker"}
		if failing {
			state.Trouble = &trouble
		}
		h := newHandler(store).
			WithPriceSourceHealth(&fakeSourceHealth{report: &entity.PriceSourceReport{Sources: []entity.PriceSourceState{state}}}).
			WithBrokerSyncerSource(oneBrokerSource{troubledBroker{trouble: trouble, failing: failing}})
		ctx := ctxWithUser(testUserID)
		if admin {
			ctx = ctxWithAdmin(testUserID)
		}
		resp, err := h.GetAccountHealth(ctx, connect.NewRequest(&apiv1.GetAccountHealthRequest{}))
		require.NoError(t, err)
		return resp.Msg
	}

	got := health(true, true)
	for _, where := range []struct {
		state   apiv1.HealthState
		reasons []*apiv1.HealthReason
	}{
		{got.Accounts[0].State, got.Accounts[0].Reasons},
		{got.Sources[0].State, got.Sources[0].Reasons},
	} {
		assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, where.state)
		require.Len(t, where.reasons, 1)
		r := where.reasons[0]
		assert.Equal(t, apiv1.HealthReasonKind_HEALTH_REASON_KIND_PROVIDER_FAILING, r.Kind)
		assert.Contains(t, r.Message, "5 of the last 10 requests to tinvest failed")
		assert.Equal(t, uint32(5), r.Failures)
		assert.Equal(t, since, r.Since.AsTime())
		assert.Contains(t, r.GetDetail(), "504")
	}
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, got.SourcesState)

	got = health(true, false)
	assert.Nil(t, got.Accounts[0].Reasons[0].Detail, "upstream text is for admins")
	assert.Nil(t, got.Sources[0].Reasons[0].Detail)

	got = health(false, true)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, got.Accounts[0].State)
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, got.Sources[0].State)
}

// TestSourceHealth_TheFirstUsableKeySpeaks: a failing key does not hand over to
// the next, so a healthy spare behind it changes nothing.
func TestSourceHealth_TheFirstUsableKeySpeaks(t *testing.T) {
	failing := &entity.ProviderTrouble{Failed: 2, Total: 2}
	state := func(keys ...entity.PriceSourceState) apiv1.HealthState {
		for i := range keys {
			keys[i].Provider = "tinvest"
		}
		return sourceHealth(&entity.PriceSourceReport{Sources: keys}, false)[0].State
	}
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_DEGRADED, state(entity.PriceSourceState{Trouble: failing}, entity.PriceSourceState{}))
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, state(entity.PriceSourceState{}, entity.PriceSourceState{Trouble: failing}))
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_OK, state(entity.PriceSourceState{Unusable: true}, entity.PriceSourceState{}))
	assert.Equal(t, apiv1.HealthState_HEALTH_STATE_UNUSABLE, state(entity.PriceSourceState{Unusable: true, Trouble: failing}))
}

// TestSourcesState_AKnownFaultOutranksAnUnheardSource: clients say only "unknown"
// when the whole is UNKNOWN, which must not cover a source that fails.
func TestSourcesState_AKnownFaultOutranksAnUnheardSource(t *testing.T) {
	ok, unknown, degraded := apiv1.HealthState_HEALTH_STATE_OK, apiv1.HealthState_HEALTH_STATE_UNKNOWN, apiv1.HealthState_HEALTH_STATE_DEGRADED
	assert.Equal(t, unknown, worse(ok, unknown))
	assert.Equal(t, degraded, worse(unknown, degraded))
	assert.Equal(t, degraded, worse(degraded, unknown))
}
