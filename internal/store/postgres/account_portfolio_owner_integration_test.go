//go:build integration

package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// The handler refuses a portfolio of another owner, but the account must stay
// in its owner's portfolio for every writer, so the schema refuses it too.
func TestAccountRefusesAnotherOwnersPortfolio(t *testing.T) {
	pool := getTestPool(t)
	s := NewPortfolioStore(pool)
	users := NewUserStore(pool)
	ctx := context.Background()

	owner := createTestUser(t, users)
	stranger := createTestUser(t, users)
	theirs, err := s.CreatePortfolio(ctx, &entity.Portfolio{UserID: owner.ID, Name: "owner's"})
	require.NoError(t, err)
	mine, err := s.CreatePortfolio(ctx, &entity.Portfolio{UserID: stranger.ID, Name: "stranger's"})
	require.NoError(t, err)

	requireOwnerFKViolation := func(t *testing.T, err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "want a database refusal, got %v", err)
		require.Equal(t, "23503", pgErr.Code, "want a foreign key violation, got %v", err)
		require.Equal(t, "accounts_portfolios_account", pgErr.ConstraintName)
	}

	t.Run("insert", func(t *testing.T) {
		_, err := pool.Exec(ctx, `
			INSERT INTO accounts (id, created_at, updated_at, name, type, data, user_id, portfolio_id)
			VALUES ($1, NOW(), NOW(), 'cross', 'manual', '{}', $2, $3)`,
			uuid.Must(uuid.NewV7()).String(), stranger.ID, theirs.ID)
		requireOwnerFKViolation(t, err)
	})

	t.Run("update", func(t *testing.T) {
		account, err := s.CreateAccount(ctx, &entity.Account{
			UserID: stranger.ID, Name: "own", Type: entity.AccountTypeManual, PortfolioID: mine.ID,
		})
		require.NoError(t, err)

		_, err = pool.Exec(ctx, `UPDATE accounts SET portfolio_id = $2 WHERE id = $1`, account.ID, theirs.ID)
		requireOwnerFKViolation(t, err)
	})
}

// Deleting a portfolio leaves its accounts in place, outside any portfolio.
func TestDeletePortfolioDetachesItsAccounts(t *testing.T) {
	pool := getTestPool(t)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, NewUserStore(pool))
	p, err := s.CreatePortfolio(ctx, &entity.Portfolio{UserID: user.ID, Name: "going"})
	require.NoError(t, err)
	account, err := s.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "staying", Type: entity.AccountTypeManual, PortfolioID: p.ID,
	})
	require.NoError(t, err)

	require.NoError(t, s.DeletePortfolio(ctx, p.ID))

	got, err := s.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.Empty(t, got.PortfolioID)
	require.Equal(t, user.ID, got.UserID)
}

// An account written into the portfolio while it is being deleted is detached
// with the rest, not left to fail the delete on the foreign key.
func TestDeletePortfolioDetachesAnAccountWrittenConcurrently(t *testing.T) {
	pool := getTestPool(t)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, NewUserStore(pool))
	p, err := s.CreatePortfolio(ctx, &entity.Portfolio{UserID: user.ID, Name: "going"})
	require.NoError(t, err)

	writer, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = writer.Rollback(ctx) }()
	accountID := uuid.Must(uuid.NewV7()).String()
	_, err = writer.Exec(ctx, `
		INSERT INTO accounts (id, created_at, updated_at, name, type, data, user_id, portfolio_id)
		VALUES ($1, NOW(), NOW(), 'late', 'manual', '{}', $2, $3)`,
		accountID, user.ID, p.ID)
	require.NoError(t, err)

	done := make(chan struct{})
	var deleteErr error
	go func() {
		defer close(done)
		deleteErr = s.DeletePortfolio(ctx, p.ID)
	}()
	waitOnLockOrDone(t, done)
	require.NoError(t, writer.Commit(ctx))
	waitFor(t, done, "delete")

	require.NoError(t, deleteErr)
	got, err := s.GetAccount(ctx, accountID)
	require.NoError(t, err)
	require.Empty(t, got.PortfolioID)
}
