//go:build integration

package postgres

import (
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
)

func (f *couple) wallet(t *testing.T, u *entity.User, portfolioID, name, address string) (*entity.Account, error) {
	t.Helper()
	return f.store.CreateAccount(f.ctx, &entity.Account{UserID: u.ID, Name: name, Type: entity.AccountTypeWallet,
		PortfolioID: portfolioID, Data: map[string]string{"address": address}})
}

func (f *couple) broker(t *testing.T, u *entity.User, portfolioID, name, provider, id string) (*entity.Account, error) {
	t.Helper()
	return f.store.CreateAccount(f.ctx, &entity.Account{UserID: u.ID, Name: name, Type: entity.AccountTypeBroker,
		PortfolioID: portfolioID, Data: map[string]string{"provider": provider, entity.BrokerAccountDataKey: id}})
}

func (f *couple) portfolio(t *testing.T, u *entity.User, name string) *entity.Portfolio {
	t.Helper()
	p, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: u.ID, Name: name})
	require.NoError(t, err)
	return p
}

// refused checks that sharing is refused with the caller's account named and
// nothing of the other member's.
func refused(t *testing.T, err error, names string, never ...string) {
	t.Helper()
	require.ErrorIs(t, err, store.ErrConstraint)
	assert.Contains(t, err.Error(), names)
	for _, n := range never {
		assert.NotContains(t, err.Error(), n)
	}
}

func TestShare_RefusesADoubleAccount(t *testing.T) {
	f := newCouple(t)
	f.together(t)
	_, err := f.wallet(t, f.owner, f.theirs.ID, "partner-wallet", "0xAbC")
	require.NoError(t, err)
	_, err = f.broker(t, f.owner, f.theirs.ID, "partner-broker", "tinvest", "77")
	require.NoError(t, err)
	personal := f.portfolio(t, f.owner, "partner-personal")
	_, err = f.wallet(t, f.owner, personal.ID, "partner-secret", "0xsecret")
	require.NoError(t, err)

	same, err := f.wallet(t, f.stranger, f.mine.ID, "same wallet", "0xother, 0xaBc")
	require.NoError(t, err)
	_, err = f.pool.Exec(f.ctx, "UPDATE accounts SET data = data - 'address' || jsonb_build_object('addresses', data->>'address') WHERE id = $1", same.ID)
	require.NoError(t, err)
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.stranger.ID, f.mine.ID, true), "the partner shares nothing yet")
	refused(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true), `"partner-wallet"`, "same wallet", "0x")
	assert.Empty(t, f.householdOf(t, f.theirs.ID), "a refused mark is not left behind")
	require.NoError(t, f.store.DeleteAccount(f.ctx, same.ID))
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true))

	// From here on both are shared, and the writes that would break it are refused.
	_, err = f.wallet(t, f.stranger, f.mine.ID, "new wallet", "0xABC")
	refused(t, err, `"new wallet"`, "partner-wallet", "0xABC", "0xAbC")
	_, err = f.broker(t, f.stranger, f.mine.ID, "new broker", "TInvest", "77")
	refused(t, err, `"new broker"`, "partner-broker")
	_, err = f.broker(t, f.stranger, f.mine.ID, "another broker", "other", "77")
	require.NoError(t, err, "the same number at another broker")

	own := f.portfolio(t, f.stranger, "own")
	moved, err := f.wallet(t, f.stranger, own.ID, "moved wallet", "0xabc")
	require.NoError(t, err, "a personal portfolio is nobody's business")
	_, err = f.store.UpdateAccount(f.ctx, &entity.Account{ID: moved.ID, PortfolioID: f.mine.ID}, []string{"portfolio_id"})
	refused(t, err, `"moved wallet"`, "partner-wallet")
	edited, err := f.wallet(t, f.stranger, f.mine.ID, "edited wallet", "0xfresh")
	require.NoError(t, err)
	_, err = f.store.UpdateAccount(f.ctx, &entity.Account{ID: edited.ID, Data: map[string]string{"address": "0xabc"}}, []string{"data"})
	refused(t, err, `"edited wallet"`, "partner-wallet")
	kept, err := f.store.GetAccount(f.ctx, edited.ID)
	require.NoError(t, err)
	assert.Equal(t, "0xfresh", kept.Data["address"], "a refused write is undone")

	_, err = f.wallet(t, f.stranger, f.mine.ID, "guess", "0xsecret")
	require.NoError(t, err, "the partner's personal address is not given away")
}

func TestShare_RefusesAnAccountSplitBetweenPortfolios(t *testing.T) {
	f := newCouple(t)
	f.together(t)
	personal := f.portfolio(t, f.owner, "personal")
	hld, err := f.store.CreateHolding(f.ctx, f.holding(f.theirAccount.ID, personal.ID))
	require.NoError(t, err)
	name := fmt.Sprintf("%q", f.theirAccount.Name)

	refused(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true), name)
	refused(t, f.store.SharePortfolio(f.ctx, f.owner.ID, personal.ID, true), name)
	hld.PortfolioID = ""
	_, err = f.store.UpdateHolding(f.ctx, hld, []string{"portfolio_id"})
	require.NoError(t, err)
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true))

	hld.PortfolioID = personal.ID
	_, err = f.store.UpdateHolding(f.ctx, hld, []string{"portfolio_id"})
	refused(t, err, name)
	_, err = f.store.CreateHolding(f.ctx, f.holding(f.theirAccount.ID, personal.ID))
	refused(t, err, name)
	outside, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: f.owner.ID, Name: "outside", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	_, err = f.store.CreateHolding(f.ctx, f.holding(outside.ID, f.theirs.ID))
	refused(t, err, `"outside"`)

	// The whole account may go, its positions with it.
	_, err = f.store.CreateHolding(f.ctx, f.holding(f.theirAccount.ID, f.theirs.ID))
	require.NoError(t, err)
	_, err = f.store.UpdateAccount(f.ctx, &entity.Account{ID: f.theirAccount.ID, PortfolioID: personal.ID}, []string{"portfolio_id"})
	require.NoError(t, err)

	// Nobody outside a household is held to any of it.
	_, err = f.store.CreateHolding(f.ctx, f.holding(f.theirAccount.ID, f.theirs.ID))
	refused(t, err, name)
	require.NoError(t, f.store.LeaveHousehold(f.ctx, f.owner.ID))
	_, err = f.store.CreateHolding(f.ctx, f.holding(f.theirAccount.ID, f.theirs.ID))
	require.NoError(t, err)
}

// Two members add the same wallet at the same moment: one of them is refused.
func TestShare_SameWalletAtOnce(t *testing.T) {
	f := newCouple(t)
	f.together(t)
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true))
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.stranger.ID, f.mine.ID, true))
	for i := range 20 {
		address := fmt.Sprintf("0x%d", i)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		wg.Go(func() { _, errs[0] = f.wallet(t, f.owner, f.theirs.ID, "a", address) })
		wg.Go(func() { _, errs[1] = f.wallet(t, f.stranger, f.mine.ID, "b", address) })
		wg.Wait()
		if errs[0] != nil {
			errs[0], errs[1] = errs[1], errs[0]
		}
		require.NoError(t, errs[0])
		require.ErrorIs(t, errs[1], store.ErrConstraint)
	}
}

// A portfolio kept out of totals may be shared; the two flags do not touch.
func TestShare_PortfolioOutsideTotals(t *testing.T) {
	f := newCouple(t)
	h := f.together(t)
	p, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.owner.ID, Name: "paper", ExcludedFromTotals: true})
	require.NoError(t, err)
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, p.ID, true))
	got, err := f.store.GetPortfolio(f.ctx, p.ID)
	require.NoError(t, err)
	assert.True(t, got.ExcludedFromTotals)
	assert.Equal(t, h.ID, got.HouseholdID)
}

func TestShare_UnreadableAccount(t *testing.T) {
	f := newCouple(t)
	f.together(t)
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true))
	_, err := f.pool.Exec(f.ctx, `UPDATE accounts SET data = '{"enc":"broken"}' WHERE id = $1`, f.theirAccount.ID)
	require.NoError(t, err)
	refused(t, f.store.SharePortfolio(f.ctx, f.stranger.ID, f.mine.ID, true), "cannot be read", f.theirAccount.ID)
	_, err = f.wallet(t, f.owner, f.theirs.ID, "still works", "0x1")
	require.NoError(t, err, "one broken row stops nobody's edits")
}

// TestHouseholdRPCs is the life of a household through the handler.
func TestHouseholdRPCs(t *testing.T) {
	f := newCouple(t)
	h := portfolio.NewHandler(f.store, slog.New(slog.DiscardHandler))
	owner, stranger := middleware.ContextWithUser(f.ctx, f.owner), middleware.ContextWithUser(f.ctx, f.stranger)
	invite := func() string {
		resp, err := h.CreateHouseholdInvitation(owner, connect.NewRequest(&apiv1.CreateHouseholdInvitationRequest{}))
		require.NoError(t, err)
		return resp.Msg.Code
	}
	join := func(code string) error {
		_, err := h.JoinHousehold(stranger, connect.NewRequest(&apiv1.JoinHouseholdRequest{Code: code, AdminAccessAcknowledged: true}))
		return err
	}

	_, err := h.CreateHousehold(owner, connect.NewRequest(&apiv1.CreateHouseholdRequest{}))
	require.NoError(t, err)
	withdrawn := invite()
	_, err = h.WithdrawHouseholdInvitation(owner, connect.NewRequest(&apiv1.WithdrawHouseholdInvitationRequest{}))
	require.NoError(t, err)
	_, err = h.WithdrawHouseholdInvitation(owner, connect.NewRequest(&apiv1.WithdrawHouseholdInvitationRequest{}))
	require.NoError(t, err, "nothing open is nothing to do")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(join(withdrawn)))

	code := invite()
	seen, err := h.PreviewHouseholdInvitation(stranger, connect.NewRequest(&apiv1.PreviewHouseholdInvitationRequest{Code: code}))
	require.NoError(t, err)
	assert.Equal(t, []string{f.owner.Name}, seen.Msg.MemberNames)
	assert.NotEmpty(t, seen.Msg.AdminNotice)
	assert.True(t, seen.Msg.ExpiresAt.AsTime().After(time.Now()))
	require.NoError(t, join(code))
	require.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(join(code)))

	shared, err := h.SharePortfolio(stranger, connect.NewRequest(&apiv1.SharePortfolioRequest{PortfolioId: f.mine.ID, AdminAccessAcknowledged: true}))
	require.NoError(t, err)
	assert.True(t, shared.Msg.SharedWithHousehold)
	// Not even an administrator marks it for its owner.
	admin := middleware.ContextWithUser(f.ctx, &entity.User{ID: f.owner.ID, Roles: []string{"admin"}})
	_, err = h.UnsharePortfolio(admin, connect.NewRequest(&apiv1.UnsharePortfolioRequest{PortfolioId: f.mine.ID}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	personal, err := h.UnsharePortfolio(stranger, connect.NewRequest(&apiv1.UnsharePortfolioRequest{PortfolioId: f.mine.ID}))
	require.NoError(t, err)
	assert.False(t, personal.Msg.SharedWithHousehold)

	left, err := h.RemoveHouseholdMember(owner, connect.NewRequest(&apiv1.RemoveHouseholdMemberRequest{UserId: f.stranger.ID}))
	require.NoError(t, err)
	assert.Len(t, left.Msg.Members, 1)
	_, err = h.GetHousehold(stranger, connect.NewRequest(&apiv1.GetHouseholdRequest{}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "gone with the next request")
	_, err = h.LeaveHousehold(owner, connect.NewRequest(&apiv1.LeaveHouseholdRequest{}))
	require.NoError(t, err)
	assert.Zero(t, f.count(t, "households"))
}
