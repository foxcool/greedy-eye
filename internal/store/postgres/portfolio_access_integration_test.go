//go:build integration

package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// grant writes one row of portfolio_access as somebody's hand on the database
// would: what holds here holds for every writer.
func (f *ownerPair) grant(ctx context.Context, portfolioID string, userID *string, level string, hash []byte, open bool) error {
	_, err := f.pool.Exec(ctx, `
		INSERT INTO portfolio_access (id, portfolio_id, owner_id, user_id, level, code_hash, expires_at, created_at, accepted_at)
		VALUES ($1, $2, COALESCE((SELECT user_id FROM portfolios WHERE id = $2), $1), $3, $4, $5,
			CASE WHEN $6 THEN NOW() END, NOW(), CASE WHEN NOT $6 THEN NOW() END)`,
		uuid.NewString(), portfolioID, userID, level, hash, open)
	return err
}

func (f *ownerPair) accessRows(ctx context.Context, t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM portfolio_access").Scan(&n))
	return n
}

func requireRefused(t *testing.T, err error, code, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, code, pgErr.Code)
	assert.Equal(t, constraint, pgErr.ConstraintName)
}

func TestPortfolioAccess_WhatTheDatabaseRefuses(t *testing.T) {
	const missing, twice, check = "23503", "23505", "23514"
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	nobody, person, hash := uuid.NewString(), &f.stranger.ID, make([]byte, 32)

	requireRefused(t, f.grant(ctx, nobody, person, "view", nil, false), missing, "portfolio_access_portfolios")
	requireRefused(t, f.grant(ctx, f.theirs.ID, &nobody, "view", nil, false), missing, "portfolio_access_users")
	requireRefused(t, f.grant(ctx, f.theirs.ID, person, "own", nil, false), check, "portfolio_access_level")
	requireRefused(t, f.grant(ctx, f.theirs.ID, nil, "view", []byte("a plain code"), true), check, "portfolio_access_code_hash")
	// Neither a person nor a code, both, and a code that never expires.
	requireRefused(t, f.grant(ctx, f.theirs.ID, nil, "view", nil, true), check, "portfolio_access_person_or_code")
	requireRefused(t, f.grant(ctx, f.theirs.ID, person, "view", hash, true), check, "portfolio_access_person_or_code")
	requireRefused(t, f.grant(ctx, f.theirs.ID, nil, "view", hash, false), check, "portfolio_access_person_or_code")
	// A person who never took the code up, which grant does not write.
	_, err := f.pool.Exec(ctx, `INSERT INTO portfolio_access (id, portfolio_id, owner_id, user_id, level, created_at)
		VALUES ($1, $2, $3, $4, 'view', NOW())`, uuid.NewString(), f.theirs.ID, f.owner.ID, person)
	requireRefused(t, err, check, "portfolio_access_person_or_code")
	requireRefused(t, f.grant(ctx, f.theirs.ID, &f.owner.ID, "view", nil, false), check, "portfolio_access_not_the_owner")
	assert.Zero(t, f.accessRows(ctx, t))

	require.NoError(t, f.grant(ctx, f.theirs.ID, person, "view", nil, false))
	require.NoError(t, f.grant(ctx, f.theirs.ID, nil, "edit", hash, true), "a code beside a person")
	requireRefused(t, f.grant(ctx, f.theirs.ID, person, "edit", nil, false), twice, "portfolio_access_person")
	other := append(make([]byte, 31), 1)
	requireRefused(t, f.grant(ctx, f.theirs.ID, nil, "view", other, true), twice, "portfolio_access_open_code")
	requireRefused(t, f.grant(ctx, f.mine.ID, nil, "view", hash, true), twice, "portfolio_access_code")
}

func TestPortfolioAccess_GoesWithThePortfolioAndThePerson(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	third := createTestUser(t, NewUserStore(f.pool))
	require.NoError(t, f.grant(ctx, f.theirs.ID, &f.stranger.ID, "view", nil, false))
	require.NoError(t, f.grant(ctx, f.theirs.ID, nil, "view", make([]byte, 32), true))
	require.NoError(t, f.grant(ctx, f.mine.ID, &third.ID, "edit", nil, false))

	require.NoError(t, NewUserStore(f.pool).DeleteUser(ctx, third.ID))
	assert.Equal(t, 2, f.accessRows(ctx, t), "a deleted person has access to nothing")
	require.NoError(t, f.store.DeletePortfolio(ctx, f.theirs.ID))
	assert.Zero(t, f.accessRows(ctx, t), "and nobody to a deleted portfolio, an open code included")
}

// A portfolio handed over by SQL takes its access along, and not to somebody who
// would then have access to a portfolio of their own.
func TestPortfolioAccess_FollowsTheOwner(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	third := createTestUser(t, NewUserStore(f.pool))
	p, err := f.store.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.owner.ID, Name: "handed over"})
	require.NoError(t, err)
	require.NoError(t, f.grant(ctx, p.ID, &f.stranger.ID, "view", nil, false))
	handOver := func(to string) error {
		_, err := f.pool.Exec(ctx, "UPDATE portfolios SET user_id = $2 WHERE id = $1", p.ID, to)
		return err
	}
	requireRefused(t, handOver(f.stranger.ID), "23514", "portfolio_access_not_the_owner")
	require.NoError(t, handOver(third.ID))
	var owner string
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT owner_id FROM portfolio_access WHERE portfolio_id = $1", p.ID).Scan(&owner))
	assert.Equal(t, third.ID, owner)
}

func code(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }

func (f *ownerPair) invites(ctx context.Context, t *testing.T, level entity.AccessLevel, c string) {
	t.Helper()
	require.NoError(t, f.store.InviteToPortfolio(ctx, f.owner.ID, f.theirs.ID, level, code(c), time.Now().Add(time.Hour)))
}

func (f *ownerPair) accepts(ctx context.Context, u *entity.User, c string) error {
	_, err := f.store.AcceptPortfolioInvitation(ctx, u.ID, code(c), time.Now())
	return err
}

func (f *ownerPair) levelOf(ctx context.Context, t *testing.T, u *entity.User) entity.AccessLevel {
	t.Helper()
	p, err := f.store.SharedPortfolio(ctx, u.ID, f.theirs.ID)
	if errors.Is(err, store.ErrNotFound) {
		return ""
	}
	require.NoError(t, err)
	return p.Access
}

func TestPortfolioAccess_CodeWorksOnceAndExpires(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	third := createTestUser(t, NewUserStore(f.pool))
	f.invites(ctx, t, entity.AccessView, "first")
	_, err := f.store.AcceptPortfolioInvitation(ctx, f.stranger.ID, code("first"), time.Now().Add(2*time.Hour))
	require.ErrorIs(t, err, store.ErrNotFound, "expired")
	_, err = f.store.InvitedPortfolio(ctx, code("first"), time.Now().Add(2*time.Hour))
	require.ErrorIs(t, err, store.ErrNotFound, "expired")
	require.ErrorIs(t, f.accepts(ctx, f.owner, "first"), store.ErrConstraint, "one's own portfolio")

	f.invites(ctx, t, entity.AccessView, "second")
	require.ErrorIs(t, f.accepts(ctx, f.stranger, "first"), store.ErrNotFound, "replaced")
	seen, err := f.store.InvitedPortfolio(ctx, code("second"), time.Now())
	require.NoError(t, err)
	assert.Equal(t, f.theirs.Name, seen.PortfolioName)
	assert.Empty(t, f.levelOf(ctx, t, f.stranger), "looking gives nothing")
	require.NoError(t, f.accepts(ctx, f.stranger, "second"))
	assert.Equal(t, entity.AccessView, f.levelOf(ctx, t, f.stranger))
	require.ErrorIs(t, f.accepts(ctx, third, "second"), store.ErrNotFound, "used")

	// A code is for somebody new: it changes no level and is not used up.
	f.invites(ctx, t, entity.AccessEdit, "third")
	err = f.accepts(ctx, f.stranger, "third")
	require.ErrorIs(t, err, store.ErrConstraint)
	assert.Contains(t, err.Error(), "its owner changes the level")
	assert.Equal(t, entity.AccessView, f.levelOf(ctx, t, f.stranger))
	set := func(owner, u *entity.User, level entity.AccessLevel) error {
		return f.store.SetPortfolioAccessLevel(ctx, owner.ID, f.theirs.ID, u.ID, level)
	}
	require.NoError(t, set(f.owner, f.stranger, entity.AccessEdit))
	assert.Equal(t, entity.AccessEdit, f.levelOf(ctx, t, f.stranger))
	require.ErrorIs(t, set(f.owner, third, entity.AccessEdit), store.ErrNotFound, "no access to change")
	require.ErrorIs(t, set(f.stranger, f.stranger, entity.AccessView), store.ErrNotFound, "not their portfolio")
	require.ErrorIs(t, set(f.owner, f.stranger, "own"), store.ErrInvalidArgument)
	guests, open, err := f.store.PortfolioAccess(ctx, f.owner.ID, f.theirs.ID)
	require.NoError(t, err)
	assert.NotNil(t, open)
	require.Len(t, guests, 1)
	assert.Equal(t, f.stranger.ID, guests[0].UserID)
	require.NoError(t, f.accepts(ctx, third, "third"), "the code is still there for somebody else")
	third = createTestUser(t, NewUserStore(f.pool))

	f.invites(ctx, t, entity.AccessView, "withdrawn")
	require.NoError(t, f.store.WithdrawPortfolioInvitation(ctx, f.owner.ID, f.theirs.ID))
	require.NoError(t, f.store.WithdrawPortfolioInvitation(ctx, f.owner.ID, f.theirs.ID), "nothing open is nothing to do")
	require.ErrorIs(t, f.accepts(ctx, third, "withdrawn"), store.ErrNotFound)
}

// Whoever goes, no code from before lets anybody in again.
func TestPortfolioAccess_EndClosesTheCode(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	for name, end := range map[string]func() error{
		"revoked":  func() error { return f.store.RevokePortfolioAccess(ctx, f.owner.ID, f.theirs.ID, f.stranger.ID) },
		"given up": func() error { return f.store.GiveUpPortfolioAccess(ctx, f.stranger.ID, f.theirs.ID) },
	} {
		f.invites(ctx, t, entity.AccessEdit, "in")
		require.NoError(t, f.accepts(ctx, f.stranger, "in"), name)
		f.invites(ctx, t, entity.AccessEdit, "old")
		require.NoError(t, end(), name)
		assert.Empty(t, f.levelOf(ctx, t, f.stranger), name)
		require.ErrorIs(t, f.accepts(ctx, f.stranger, "old"), store.ErrNotFound, name)
		require.ErrorIs(t, end(), store.ErrNotFound, name)
	}
}

// Two people with one code, and a person taking a code while being shown out:
// one gets in, and nobody stays in after the owner's word.
func TestPortfolioAccess_AtOnce(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	third := createTestUser(t, NewUserStore(f.pool))
	for range 15 {
		f.invites(ctx, t, entity.AccessView, "one")
		var a, b error
		var wg sync.WaitGroup
		wg.Go(func() { a = f.accepts(ctx, f.stranger, "one") })
		wg.Go(func() { b = f.accepts(ctx, third, "one") })
		wg.Wait()
		if a != nil {
			a, b = b, a
		}
		require.NoError(t, a)
		require.ErrorIs(t, b, store.ErrNotFound)
		_, err := f.pool.Exec(ctx, "DELETE FROM portfolio_access")
		require.NoError(t, err)

		f.invites(ctx, t, entity.AccessView, "in")
		require.NoError(t, f.accepts(ctx, f.stranger, "in"))
		f.invites(ctx, t, entity.AccessEdit, "again")
		wg.Go(func() { a = f.accepts(ctx, f.stranger, "again") })
		wg.Go(func() { b = f.store.RevokePortfolioAccess(ctx, f.owner.ID, f.theirs.ID, f.stranger.ID) })
		wg.Wait()
		require.NoError(t, b)
		require.Error(t, a)
		require.Empty(t, f.levelOf(ctx, t, f.stranger))
		require.ErrorIs(t, f.accepts(ctx, f.stranger, "again"), store.ErrNotFound)
	}
}

// Taking a code waits for the owner's word that is being written, and then finds
// the code gone: it does not answer that access was given.
func TestPortfolioAccess_AcceptWaitsForTheOwner(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	f.invites(ctx, t, entity.AccessView, "in")
	accepted := make(chan error, 1)
	err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		require.NoError(t, lockPortfolio(ctx, tx, f.theirs.ID, f.owner.ID))
		require.NoError(t, closeInvitation(ctx, tx, f.theirs.ID))
		go func() { accepted <- f.accepts(ctx, f.stranger, "in") }()
		select {
		case err := <-accepted:
			t.Errorf("a code was taken while it was being withdrawn: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, <-accepted, store.ErrNotFound)
	assert.Empty(t, f.levelOf(ctx, t, f.stranger))
}

// A stranger to a portfolio learns and changes nothing by its id.
func TestPortfolioAccess_SecondUser(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	f.invites(ctx, t, entity.AccessView, "open")
	_, _, err := f.store.PortfolioAccess(ctx, f.stranger.ID, f.theirs.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.ErrorIs(t, f.store.InviteToPortfolio(ctx, f.stranger.ID, f.theirs.ID, entity.AccessEdit, code("x"), time.Now().Add(time.Hour)), store.ErrNotFound)
	require.ErrorIs(t, f.store.WithdrawPortfolioInvitation(ctx, f.stranger.ID, f.theirs.ID), store.ErrNotFound)
	require.ErrorIs(t, f.store.RevokePortfolioAccess(ctx, f.stranger.ID, f.theirs.ID, f.owner.ID), store.ErrNotFound)
	require.ErrorIs(t, f.store.SetPortfolioAccessLevel(ctx, f.stranger.ID, f.theirs.ID, f.owner.ID, entity.AccessView), store.ErrNotFound)
	require.ErrorIs(t, f.store.GiveUpPortfolioAccess(ctx, f.stranger.ID, f.theirs.ID), store.ErrNotFound)
	require.NoError(t, f.accepts(ctx, f.stranger, "open"), "the code is still open")
}

// The ledger follows the account, so an account may not have positions in two
// portfolios while somebody may see one of them.
func TestPortfolioAccess_RefusesASplitAccount(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	personal, err := f.store.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.owner.ID, Name: "personal"})
	require.NoError(t, err)
	refused := func(err error) {
		t.Helper()
		require.ErrorIs(t, err, store.ErrConstraint)
		assert.Contains(t, err.Error(), f.theirAccount.Name)
	}
	invite := func(portfolioID string) error {
		return f.store.InviteToPortfolio(ctx, f.owner.ID, portfolioID, entity.AccessView, code("in"), time.Now().Add(time.Hour))
	}
	move := func(h *entity.Holding, portfolioID string) error {
		_, err := f.store.UpdateHolding(ctx, &entity.Holding{ID: h.ID, PortfolioID: portfolioID}, []string{"portfolio_id"})
		return err
	}
	hld, err := f.store.CreateHolding(ctx, f.holding(f.theirAccount.ID, personal.ID))
	require.NoError(t, err, "nobody has access yet")
	refused(invite(f.theirs.ID))
	refused(invite(personal.ID))
	require.NoError(t, move(hld, ""))
	require.NoError(t, invite(f.theirs.ID))

	refused(move(hld, personal.ID)) // an open code counts
	require.NoError(t, f.accepts(ctx, f.stranger, "in"))
	refused(move(hld, personal.ID))
	_, err = f.store.CreateHolding(ctx, f.holding(f.theirAccount.ID, personal.ID))
	refused(err)

	// Another account of the same owner is not held to it.
	other, err := f.store.CreateAccount(ctx, &entity.Account{UserID: f.owner.ID, Name: "other", Type: entity.AccountTypeManual, PortfolioID: personal.ID})
	require.NoError(t, err)
	third, err := f.store.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.owner.ID, Name: "third"})
	require.NoError(t, err)
	_, err = f.store.CreateHolding(ctx, f.holding(other.ID, third.ID))
	require.NoError(t, err)
	// But it may not be moved in as it is.
	_, err = f.store.UpdateAccount(ctx, &entity.Account{ID: other.ID, PortfolioID: f.theirs.ID}, []string{"portfolio_id"})
	require.ErrorIs(t, err, store.ErrConstraint)

	require.NoError(t, f.store.RevokePortfolioAccess(ctx, f.owner.ID, f.theirs.ID, f.stranger.ID))
	require.NoError(t, move(hld, personal.ID), "nobody has access any more")
}

// What stands in the way of giving access is an account that touches the portfolio
// and has a position elsewhere, not an account elsewhere, an empty position, or
// one that names no portfolio and so is in its account's.
func TestPortfolioAccess_WhatIsNotSplit(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	portfolio := func(name string) string {
		p, err := f.store.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.owner.ID, Name: name})
		require.NoError(t, err)
		return p.ID
	}
	personal, third := portfolio("personal"), portfolio("third")
	other, err := f.store.CreateAccount(ctx, &entity.Account{UserID: f.owner.ID, Name: "other", Type: entity.AccountTypeManual, PortfolioID: personal})
	require.NoError(t, err)
	_, err = f.store.CreateHolding(ctx, f.holding(other.ID, third))
	require.NoError(t, err)
	_, err = f.store.CreateHolding(ctx, f.holding(f.theirAccount.ID, ""))
	require.NoError(t, err)
	sold, err := f.store.CreateHolding(ctx, f.holding(f.theirAccount.ID, personal))
	require.NoError(t, err)
	amount := func(units int64) error {
		_, err := f.store.UpdateHolding(ctx, &entity.Holding{ID: sold.ID, Amount: decimal.NewFromInt(units)}, []string{"amount"})
		return err
	}
	require.NoError(t, amount(0))
	f.invites(ctx, t, entity.AccessView, "in")
	require.ErrorIs(t, amount(1), store.ErrConstraint, "it would split the account now")

	// Written past the store between the code and its use, as a sync would.
	fill := func(units int64) {
		_, err := f.pool.Exec(ctx, "UPDATE holdings SET amount = $2 WHERE id = $1", sold.ID, units)
		require.NoError(t, err)
	}
	fill(1)
	err = f.accepts(ctx, f.stranger, "in")
	require.ErrorIs(t, err, store.ErrConstraint)
	assert.NotContains(t, err.Error(), f.theirAccount.Name, "the account is the owner's to know of")
	fill(0)
	require.NoError(t, f.accepts(ctx, f.stranger, "in"), "the code was not used up")
}

// Giving access waits for a position being moved, though neither touches a row
// of the other: both take the owner's row first.
func TestPortfolioAccess_WaitsForAMove(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	personal, err := f.store.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.owner.ID, Name: "personal"})
	require.NoError(t, err)
	hld, err := f.store.CreateHolding(ctx, f.holding(f.theirAccount.ID, f.theirs.ID))
	require.NoError(t, err)

	invited := make(chan error, 1)
	err = f.store.placeHolding(ctx, f.theirAccount.ID, func(tx pgx.Tx) error {
		go func() {
			invited <- f.store.InviteToPortfolio(ctx, f.owner.ID, f.theirs.ID, entity.AccessView, code("in"), time.Now().Add(time.Hour))
		}()
		select {
		case err := <-invited:
			t.Errorf("access was given while the position was being moved: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		return updateHolding(ctx, tx, &entity.Holding{ID: hld.ID, PortfolioID: personal.ID}, []string{"portfolio_id"})
	})
	require.NoError(t, err)
	require.ErrorIs(t, <-invited, store.ErrConstraint)
}

// An editor classifies by the owner's addresses and under the owner's categories;
// a viewer changes nothing.
func TestGuest_ClassifiesSpending(t *testing.T) {
	f := newSharedFixture(t)
	event := f.spend(t, f.hot.ID, "0xshop", "1", f.months[0], "", "")
	toSelf := f.spend(t, f.hot.ID, "0xcold", "1", f.months[0], "", "")
	private, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.user.ID, Name: "private"})
	require.NoError(t, err)
	theirs, err := f.store.CreateExpenseCategory(f.ctx, &entity.ExpenseCategory{UserID: f.partner.ID, Name: "theirs"})
	require.NoError(t, err)
	classify := func(eventID, categoryID string) *apiv1.OutflowClassificationResult {
		t.Helper()
		resp, err := f.handler.ClassifyOutflows(f.as(f.partner), connect.NewRequest(&apiv1.ClassifyOutflowsRequest{DryRun: new(false),
			Classifications: []*apiv1.OutflowClassification{{EventId: eventID, Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND, CategoryId: &categoryID}}}))
		require.NoError(t, err)
		return resp.Msg.Items[0]
	}
	assert.Contains(t, classify(event.ID, f.food).GetError(), "not edit")
	assert.Empty(t, f.event(t, event.ID).ExpenseKind)

	f.gives(t, entity.AccessEdit)
	assert.Contains(t, classify(event.ID, theirs.ID).GetError(), "category not found")
	require.Nil(t, classify(event.ID, private.ID).Error)
	assert.Equal(t, private.ID, f.event(t, event.ID).CategoryID)
	require.Nil(t, classify(event.ID, f.food).Error)
	assert.Equal(t, f.food, f.event(t, event.ID).CategoryID)
	assert.Equal(t, apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER, classify(toSelf.ID, f.food).Kind, "an address of the owner's")

	// What the owner confirmed as a swap stays confirmed.
	swapped := f.spend(t, f.hot.ID, "0xbridge", "1", f.months[0], "", "")
	_, err = testDB.Pool.Exec(f.ctx, "UPDATE ledger_events SET expense_kind = 'own_transfer', arrival_event_id = $2, arrival_confirmed_at = NOW() WHERE id = $1", swapped.ID, toSelf.ID)
	require.NoError(t, err)
	assert.Contains(t, classify(swapped.ID, f.food).GetError(), "only they classify it anew")
	assert.Equal(t, toSelf.ID, f.event(t, swapped.ID).ArrivalEventID)

	outside := f.spend(t, f.cold.ID, "0xshop", "1", f.months[0], "", "")
	assert.Contains(t, classify(outside.ID, f.food).GetError(), "not found", "an account of another portfolio")
}

// The owner confirms what came back while an editor classifies the outflow: the
// editor read it before, and still does not take the arrival off.
func TestGuest_ClassifiesWhileTheOwnerConfirms(t *testing.T) {
	for name, kind := range map[string]apiv1.ExpenseKind{
		"as spending":        apiv1.ExpenseKind_EXPENSE_KIND_SPEND,
		"as an own transfer": apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER,
	} {
		t.Run(name, func(t *testing.T) {
			f := newSharedFixture(t)
			f.gives(t, entity.AccessEdit)
			sent := f.spend(t, f.hot.ID, "0xbridge", "1", f.months[0], "", "")
			came := f.arrive(t, f.hot.ID, "polygon", "1", f.months[0].Add(time.Minute))
			item := &apiv1.OutflowClassification{EventId: sent.ID, Kind: kind}
			if kind == apiv1.ExpenseKind_EXPENSE_KIND_SPEND {
				item.CategoryId = &f.food
			}

			tx, err := testDB.Pool.Begin(f.ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(f.ctx) }()
			_, err = tx.Exec(f.ctx, "UPDATE ledger_events SET expense_kind = 'own_transfer', arrival_event_id = $2, arrival_confirmed_at = NOW() WHERE id = $1", sent.ID, came.ID)
			require.NoError(t, err)
			var resp *connect.Response[apiv1.ClassifyOutflowsResponse]
			var refusal error
			done := make(chan struct{})
			go func() {
				defer close(done)
				resp, refusal = f.handler.ClassifyOutflows(f.as(f.partner), connect.NewRequest(&apiv1.ClassifyOutflowsRequest{
					DryRun: new(false), Classifications: []*apiv1.OutflowClassification{item}}))
			}()
			waitOnLockOrDone(t, done)
			requireStillRunning(t, done, "the editor's write has to wait for the owner's")
			require.NoError(t, tx.Commit(f.ctx))
			<-done
			require.NoError(t, refusal)
			assert.Contains(t, resp.Msg.Items[0].GetError(), "only they classify it anew")
			got := f.event(t, sent.ID)
			assert.Equal(t, came.ID, got.ArrivalEventID)
			assert.Equal(t, entity.ExpenseOwnTransfer, got.ExpenseKind)
		})
	}
}
