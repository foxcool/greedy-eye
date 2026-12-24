//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/entity"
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
