//go:build integration

package postgres

import (
	"context"
	"crypto/sha256"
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

func code(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }

// couple is the owner pair with a third user, in no household yet.
type couple struct {
	*ownerPair
	ctx   context.Context
	third *entity.User
}

func newCouple(t *testing.T) *couple {
	t.Helper()
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	return &couple{ownerPair: f, ctx: ctx, third: createTestUser(t, NewUserStore(f.pool))}
}

// together puts the owner and then the stranger into one household.
func (f *couple) together(t *testing.T) *entity.Household {
	t.Helper()
	_, err := f.store.CreateHousehold(f.ctx, f.owner.ID)
	require.NoError(t, err)
	return f.join(t, f.owner, f.stranger)
}

func (f *couple) join(t *testing.T, manager, u *entity.User) *entity.Household {
	t.Helper()
	require.NoError(t, f.store.InviteToHousehold(f.ctx, manager.ID, code(u.ID), time.Now().Add(time.Hour)))
	h, err := f.store.JoinHousehold(f.ctx, u.ID, code(u.ID), time.Now())
	require.NoError(t, err)
	return h
}

func (f *couple) householdOf(t *testing.T, portfolioID string) string {
	t.Helper()
	p, err := f.store.GetPortfolio(f.ctx, portfolioID)
	require.NoError(t, err)
	return p.HouseholdID
}

func (f *couple) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	require.NoError(t, f.pool.QueryRow(f.ctx, "SELECT count(*) FROM "+table).Scan(&n))
	return n
}

func TestHousehold_OneAtMost(t *testing.T) {
	f := newCouple(t)
	h := f.together(t)
	require.Len(t, h.Members, 2)
	assert.Equal(t, f.owner.ID, h.ManagerID(), "the first in manages")
	assert.Equal(t, f.stranger.Name, h.Members[1].Name)

	_, err := f.store.CreateHousehold(f.ctx, f.stranger.ID)
	require.ErrorIs(t, err, store.ErrAlreadyExists)

	_, err = f.store.CreateHousehold(f.ctx, f.third.ID)
	require.NoError(t, err)
	require.NoError(t, f.store.InviteToHousehold(f.ctx, f.third.ID, code("other"), time.Now().Add(time.Hour)))
	_, err = f.store.JoinHousehold(f.ctx, f.stranger.ID, code("other"), time.Now())
	require.ErrorIs(t, err, store.ErrAlreadyExists)
	_, err = f.store.InvitedHousehold(f.ctx, code("other"), time.Now())
	require.NoError(t, err, "a refused join uses nothing up")
	assert.Equal(t, 2, f.count(t, "households"), "a refused create leaves no household")
}

func TestHousehold_InvitationWorksOnceAndExpires(t *testing.T) {
	f := newCouple(t)
	_, err := f.store.CreateHousehold(f.ctx, f.owner.ID)
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, f.store.InviteToHousehold(f.ctx, f.owner.ID, code("first"), now.Add(time.Hour)))

	_, err = f.store.JoinHousehold(f.ctx, f.stranger.ID, code("first"), now.Add(2*time.Hour))
	require.ErrorIs(t, err, store.ErrNotFound, "expired")
	_, err = f.store.InvitedHousehold(f.ctx, code("first"), now.Add(2*time.Hour))
	require.ErrorIs(t, err, store.ErrNotFound, "expired")

	require.NoError(t, f.store.InviteToHousehold(f.ctx, f.owner.ID, code("second"), now.Add(time.Hour)))
	_, err = f.store.JoinHousehold(f.ctx, f.stranger.ID, code("first"), now)
	require.ErrorIs(t, err, store.ErrNotFound, "replaced by the second")

	seen, err := f.store.InvitedHousehold(f.ctx, code("second"), now)
	require.NoError(t, err)
	require.Len(t, seen.Members, 1, "looking does not join")
	_, err = f.store.JoinHousehold(f.ctx, f.stranger.ID, code("second"), now)
	require.NoError(t, err)
	_, err = f.store.JoinHousehold(f.ctx, f.third.ID, code("second"), now)
	require.ErrorIs(t, err, store.ErrNotFound, "used")

	_, err = f.pool.Exec(f.ctx, `INSERT INTO household_invitations (household_id, code_hash, created_at, expires_at)
		SELECT id, 'plain code', NOW(), NOW() FROM households`)
	require.Error(t, err, "only a hash is stored")
}

func TestHousehold_OneCodeLetsOnePersonIn(t *testing.T) {
	f := newCouple(t)
	_, err := f.store.CreateHousehold(f.ctx, f.owner.ID)
	require.NoError(t, err)
	require.NoError(t, f.store.InviteToHousehold(f.ctx, f.owner.ID, code("one"), time.Now().Add(time.Hour)))

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, u := range []*entity.User{f.stranger, f.third} {
		wg.Go(func() { _, errs[i] = f.store.JoinHousehold(f.ctx, u.ID, code("one"), time.Now()) })
	}
	wg.Wait()
	if errs[0] != nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	require.NoError(t, errs[0])
	require.ErrorIs(t, errs[1], store.ErrNotFound)
	assert.Equal(t, 2, f.count(t, "household_members"))
}

// The mark holds for every writer: the database refuses a household the owner is
// not in.
func TestHousehold_DatabaseRefusesAForeignMark(t *testing.T) {
	f := newCouple(t)
	h := f.together(t)
	p, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.third.ID, Name: "third's"})
	require.NoError(t, err)
	_, err = f.pool.Exec(f.ctx, "UPDATE portfolios SET household_id = $1 WHERE id = $2", h.ID, p.ID)
	requireFKViolation(t, err, "portfolios_household_members")

	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true))
	_, err = f.pool.Exec(f.ctx, "DELETE FROM household_members WHERE user_id = $1", f.owner.ID)
	requireFKViolation(t, err, "portfolios_household_members")
}

func TestHousehold_LeavingMakesPortfoliosPersonal(t *testing.T) {
	f := newCouple(t)
	h := f.together(t)
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true))
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.stranger.ID, f.mine.ID, true))
	require.Equal(t, h.ID, f.householdOf(t, f.theirs.ID))

	require.NoError(t, f.store.LeaveHousehold(f.ctx, f.owner.ID))
	assert.Empty(t, f.householdOf(t, f.theirs.ID))
	assert.Equal(t, h.ID, f.householdOf(t, f.mine.ID), "the other's mark stays")
	_, err := f.store.HouseholdOf(f.ctx, f.owner.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	left, err := f.store.HouseholdOf(f.ctx, f.stranger.ID)
	require.NoError(t, err)
	assert.Equal(t, f.stranger.ID, left.ManagerID(), "the next in line manages")

	require.NoError(t, f.store.InviteToHousehold(f.ctx, f.stranger.ID, code("open"), time.Now().Add(time.Hour)))
	require.NoError(t, f.store.LeaveHousehold(f.ctx, f.stranger.ID))
	assert.Empty(t, f.householdOf(t, f.mine.ID))
	for _, table := range []string{"households", "household_members", "household_invitations"} {
		assert.Zero(t, f.count(t, table), "the last one out: %s", table)
	}
	require.ErrorIs(t, f.store.LeaveHousehold(f.ctx, f.stranger.ID), store.ErrNotFound)
}

// Whoever goes, and whoever wrote the invitation, no code from before opens the
// household again.
func TestHousehold_LeavingClosesTheInvitation(t *testing.T) {
	tests := map[string]struct {
		leave func(f *couple) error
		gone  func(f *couple) *entity.User
		left  func(f *couple) *entity.User // manages afterwards
	}{
		"the manager who wrote it": {
			leave: func(f *couple) error { return f.store.LeaveHousehold(f.ctx, f.owner.ID) },
			gone:  func(f *couple) *entity.User { return f.owner },
			left:  func(f *couple) *entity.User { return f.stranger },
		},
		"a member": {
			leave: func(f *couple) error { return f.store.LeaveHousehold(f.ctx, f.stranger.ID) },
			gone:  func(f *couple) *entity.User { return f.stranger },
			left:  func(f *couple) *entity.User { return f.owner },
		},
		"a member the manager removed": {
			leave: func(f *couple) error { return f.store.RemoveHouseholdMember(f.ctx, f.owner.ID, f.stranger.ID) },
			gone:  func(f *couple) *entity.User { return f.stranger },
			left:  func(f *couple) *entity.User { return f.owner },
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newCouple(t)
			f.together(t)
			require.NoError(t, f.store.InviteToHousehold(f.ctx, f.owner.ID, code("old"), time.Now().Add(time.Hour)))
			require.NoError(t, tc.leave(f))

			for _, u := range []*entity.User{tc.gone(f), f.third} {
				_, err := f.store.JoinHousehold(f.ctx, u.ID, code("old"), time.Now())
				require.ErrorIs(t, err, store.ErrNotFound)
			}
			_, err := f.store.InvitedHousehold(f.ctx, code("old"), time.Now())
			require.ErrorIs(t, err, store.ErrNotFound)
			assert.Len(t, f.join(t, tc.left(f), tc.gone(f)).Members, 2, "invited anew, they return")
		})
	}
}

// The last member leaves while another joins: either the join came first and
// they are left in it, or the household is gone and the code opens nothing.
func TestHousehold_JoiningWhileTheLastOneLeaves(t *testing.T) {
	f := newCouple(t)
	for range 20 {
		_, err := f.store.CreateHousehold(f.ctx, f.owner.ID)
		require.NoError(t, err)
		require.NoError(t, f.store.InviteToHousehold(f.ctx, f.owner.ID, code("last"), time.Now().Add(time.Hour)))
		var joinErr, leaveErr error
		var wg sync.WaitGroup
		wg.Go(func() { _, joinErr = f.store.JoinHousehold(f.ctx, f.stranger.ID, code("last"), time.Now()) })
		wg.Go(func() { leaveErr = f.store.LeaveHousehold(f.ctx, f.owner.ID) })
		wg.Wait()
		require.NoError(t, leaveErr)
		if joinErr != nil {
			require.ErrorIs(t, joinErr, store.ErrNotFound)
			require.Zero(t, f.count(t, "households"))
			continue
		}
		h, err := f.store.HouseholdOf(f.ctx, f.stranger.ID)
		require.NoError(t, err)
		require.Len(t, h.Members, 1)
		require.NoError(t, f.store.LeaveHousehold(f.ctx, f.stranger.ID))
	}
}

// Somebody who waited for the household joined after the one they waited for,
// though their transaction began first: the order decides who manages.
func TestHousehold_JoinedAtIsAfterTheWait(t *testing.T) {
	f := newCouple(t)
	h, err := f.store.CreateHousehold(f.ctx, f.owner.ID)
	require.NoError(t, err)
	require.NoError(t, f.store.InviteToHousehold(f.ctx, f.owner.ID, code("wait"), time.Now().Add(time.Hour)))

	tx, err := f.pool.Begin(f.ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(f.ctx) }()
	_, err = tx.Exec(f.ctx, "SELECT 1 FROM households WHERE id = $1 FOR UPDATE", h.ID)
	require.NoError(t, err)
	joined := make(chan error, 1)
	go func() {
		_, err := f.store.JoinHousehold(f.ctx, f.stranger.ID, code("wait"), time.Now())
		joined <- err
	}()
	require.Eventually(t, func() bool { return f.count(t, "pg_locks WHERE NOT granted") > 0 }, 10*time.Second, 10*time.Millisecond)
	_, err = tx.Exec(f.ctx,
		"INSERT INTO household_members (user_id, household_id, joined_at) VALUES ($1, $2, clock_timestamp())", f.third.ID, h.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(f.ctx))
	require.NoError(t, <-joined)

	h, err = f.store.HouseholdOf(f.ctx, f.owner.ID)
	require.NoError(t, err)
	require.Len(t, h.Members, 3)
	assert.Equal(t, f.third.ID, h.Members[1].UserID)
	assert.Equal(t, f.stranger.ID, h.Members[2].UserID)
}

func TestHousehold_OnlyTheManagerInvitesAndRemoves(t *testing.T) {
	f := newCouple(t)
	f.together(t)
	f.join(t, f.owner, f.third)
	later := time.Now().Add(time.Hour)

	require.ErrorIs(t, f.store.InviteToHousehold(f.ctx, f.stranger.ID, code("x"), later), store.ErrNotFound)
	require.ErrorIs(t, f.store.RemoveHouseholdMember(f.ctx, f.stranger.ID, f.third.ID), store.ErrNotFound)
	require.ErrorIs(t, f.store.RemoveHouseholdMember(f.ctx, f.stranger.ID, f.owner.ID), store.ErrNotFound)
	require.ErrorIs(t, f.store.RemoveHouseholdMember(f.ctx, f.owner.ID, f.owner.ID), store.ErrInvalidArgument)

	require.NoError(t, f.store.SharePortfolio(f.ctx, f.stranger.ID, f.mine.ID, true))
	require.NoError(t, f.store.RemoveHouseholdMember(f.ctx, f.owner.ID, f.stranger.ID))
	assert.Empty(t, f.householdOf(t, f.mine.ID))
	require.ErrorIs(t, f.store.RemoveHouseholdMember(f.ctx, f.owner.ID, f.stranger.ID), store.ErrNotFound, "no longer in it")
}

// Somebody outside the household finds nothing in it and changes nothing.
func TestHousehold_SecondUser(t *testing.T) {
	f := newCouple(t)
	h := f.together(t)
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true))

	_, err := f.store.HouseholdOf(f.ctx, f.third.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.store.InvitedHousehold(f.ctx, code("guess"), time.Now())
	require.ErrorIs(t, err, store.ErrNotFound)
	require.ErrorIs(t, f.store.InviteToHousehold(f.ctx, f.third.ID, code("x"), time.Now().Add(time.Hour)), store.ErrNotFound)
	require.ErrorIs(t, f.store.RemoveHouseholdMember(f.ctx, f.third.ID, f.stranger.ID), store.ErrNotFound)
	require.ErrorIs(t, f.store.LeaveHousehold(f.ctx, f.third.ID), store.ErrNotFound)

	own, err := f.store.CreatePortfolio(f.ctx, &entity.Portfolio{UserID: f.third.ID, Name: "third's"})
	require.NoError(t, err)
	require.ErrorIs(t, f.store.SharePortfolio(f.ctx, f.third.ID, own.ID, true), store.ErrConstraint, "in no household")
	assert.Empty(t, f.householdOf(t, own.ID))

	// Another's portfolio is missing to anyone, a member of the household too.
	for _, u := range []*entity.User{f.third, f.stranger} {
		require.ErrorIs(t, f.store.SharePortfolio(f.ctx, u.ID, f.theirs.ID, false), store.ErrNotFound)
	}
	assert.Equal(t, h.ID, f.householdOf(t, f.theirs.ID))
}

// The mark alone opens nothing: reading a shared portfolio comes with the RPCs
// that check for it.
func TestHousehold_MarkOpensNothingYet(t *testing.T) {
	f := newCouple(t)
	f.together(t)
	require.NoError(t, f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true))
	h := portfolio.NewHandler(f.store, slog.New(slog.DiscardHandler))
	as := middleware.ContextWithUser(f.ctx, f.stranger)

	_, err := h.GetPortfolio(as, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: f.theirs.ID}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	list, err := h.ListPortfolios(as, connect.NewRequest(&apiv1.ListPortfoliosRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.Portfolios, 1)
	assert.Equal(t, f.mine.ID, list.Msg.Portfolios[0].Id)
}

// Marking and leaving at once end in one of two states, never in an error of the
// database or a mark left behind.
func TestHousehold_MarkingWhileLeaving(t *testing.T) {
	f := newCouple(t)
	for range 20 {
		_, err := f.store.CreateHousehold(f.ctx, f.owner.ID)
		require.NoError(t, err)
		var shareErr, leaveErr error
		var wg sync.WaitGroup
		wg.Go(func() { shareErr = f.store.SharePortfolio(f.ctx, f.owner.ID, f.theirs.ID, true) })
		wg.Go(func() { leaveErr = f.store.LeaveHousehold(f.ctx, f.owner.ID) })
		wg.Wait()
		require.NoError(t, leaveErr)
		if shareErr != nil {
			require.ErrorIs(t, shareErr, store.ErrConstraint)
		}
		require.Empty(t, f.householdOf(t, f.theirs.ID))
	}
}
