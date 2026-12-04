//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// ownerPair is two users, each with a portfolio and an account in it.
type ownerPair struct {
	pool                    *pgxpool.Pool
	store                   *PortfolioStore
	owner, stranger         *entity.User
	theirs, mine            *entity.Portfolio // owner's, stranger's
	theirAccount, myAccount *entity.Account
	asset                   *entity.Asset
}

func newOwnerPair(ctx context.Context, t *testing.T) *ownerPair {
	t.Helper()
	pool := getTestPool(t)
	s := NewPortfolioStore(pool)
	users := NewUserStore(pool)
	f := &ownerPair{pool: pool, store: s, owner: createTestUser(t, users), stranger: createTestUser(t, users)}

	var err error
	f.theirs, err = s.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.owner.ID, Name: "owner's"})
	require.NoError(t, err)
	f.mine, err = s.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.stranger.ID, Name: "stranger's"})
	require.NoError(t, err)
	f.theirAccount, err = s.CreateAccount(ctx, &entity.Account{
		UserID: f.owner.ID, Name: "owner's", Type: entity.AccountTypeManual, PortfolioID: f.theirs.ID,
	})
	require.NoError(t, err)
	f.myAccount, err = s.CreateAccount(ctx, &entity.Account{
		UserID: f.stranger.ID, Name: "stranger's", Type: entity.AccountTypeManual, PortfolioID: f.mine.ID,
	})
	require.NoError(t, err)
	f.asset, err = NewMarketDataStore(pool).CreateAsset(ctx, &entity.Asset{
		Symbol: "OWN" + strconv.FormatInt(time.Now().UnixNano(), 36), Name: "Owner pair", Type: entity.AssetTypeCryptocurrency,
	})
	require.NoError(t, err)
	return f
}

func (f *ownerPair) holding(accountID, portfolioID string) *entity.Holding {
	return entitytest.Holding(entity.Holding{
		AssetID: f.asset.ID, AccountID: accountID, PortfolioID: portfolioID,
		Amount: decimal.RequireFromString("1"), Decimals: 8,
	}, entitytest.HoldingState{Source: entity.SourceManual})
}

func requireFKViolation(t *testing.T, err error, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "want a database refusal, got %v", err)
	require.Equal(t, "23503", pgErr.Code, "want a foreign key violation, got %v", err)
	require.Equal(t, constraint, pgErr.ConstraintName)
}

// The handler refuses a portfolio of another owner, but the holding must stay
// in its account owner's portfolio for every writer, so the schema refuses it too.
func TestHoldingRefusesAnotherOwnersPortfolio(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)

	t.Run("store insert", func(t *testing.T) {
		_, err := f.store.CreateHolding(ctx, f.holding(f.myAccount.ID, f.theirs.ID))
		require.ErrorIs(t, err, store.ErrConstraint)
		require.ErrorContains(t, err, "holdings_portfolios_holdings")
	})

	insert := `
		INSERT INTO holdings (id, created_at, updated_at, amount, decimals, account_id, asset_id, user_id, portfolio_id)
		VALUES ($1, NOW(), NOW(), 1, 8, $2, $3, $4, $5)`

	t.Run("raw insert", func(t *testing.T) {
		_, err := f.pool.Exec(ctx, insert, uuid.Must(uuid.NewV7()).String(), f.myAccount.ID, f.asset.ID, f.stranger.ID, f.theirs.ID)
		requireFKViolation(t, err, "holdings_portfolios_holdings")
	})

	// Claiming the portfolio owner as the holding's owner moves the refusal
	// to the account key: user_id cannot be chosen apart from the account.
	t.Run("raw insert naming the portfolio owner", func(t *testing.T) {
		_, err := f.pool.Exec(ctx, insert, uuid.Must(uuid.NewV7()).String(), f.myAccount.ID, f.asset.ID, f.owner.ID, f.theirs.ID)
		requireFKViolation(t, err, "holdings_accounts_holdings")
	})

	t.Run("update", func(t *testing.T) {
		h, err := f.store.CreateHolding(ctx, f.holding(f.myAccount.ID, f.mine.ID))
		require.NoError(t, err)

		_, err = f.pool.Exec(ctx, `UPDATE holdings SET portfolio_id = $2 WHERE id = $1`, h.ID, f.theirs.ID)
		requireFKViolation(t, err, "holdings_portfolios_holdings")

		h.PortfolioID = f.theirs.ID
		_, err = f.store.UpdateHolding(ctx, h, []string{"portfolio_id"})
		requireFKViolation(t, err, "holdings_portfolios_holdings")
		// A refusal the caller can answer, not an internal fault.
		require.ErrorIs(t, err, store.ErrConstraint)
		ce, ok := store.ConstraintOf(err)
		require.True(t, ok)
		require.Equal(t, store.ConstraintForeignKey, ce.Kind)
	})
}

func TestHoldingInItsOwnersPortfolio(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)

	h, err := f.store.CreateHolding(ctx, f.holding(f.myAccount.ID, ""))
	require.NoError(t, err)

	var userID string
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT user_id FROM holdings WHERE id = $1", h.ID).Scan(&userID))
	require.Equal(t, f.stranger.ID, userID, "the owner comes from the account")

	h.PortfolioID = f.mine.ID
	got, err := f.store.UpdateHolding(ctx, h, []string{"portfolio_id"})
	require.NoError(t, err)
	require.Equal(t, f.mine.ID, got.PortfolioID)
}

// Deleting a portfolio leaves the holdings stamped with it in place, outside
// any portfolio, as the old SET NULL did.
func TestDeletePortfolioDetachesItsHoldings(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)

	// A holding of an account outside the portfolio, stamped with it by hand.
	loose, err := f.store.CreateAccount(ctx, &entity.Account{UserID: f.stranger.ID, Name: "loose", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	h, err := f.store.CreateHolding(ctx, f.holding(loose.ID, f.mine.ID))
	require.NoError(t, err)

	require.NoError(t, f.store.DeletePortfolio(ctx, f.mine.ID))

	got, err := f.store.GetHolding(ctx, h.ID)
	require.NoError(t, err)
	require.Empty(t, got.PortfolioID)
}

func TestDeleteAccountWithHoldingsUnderOwnerKey(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)

	h, err := f.store.CreateHolding(ctx, f.holding(f.myAccount.ID, f.mine.ID))
	require.NoError(t, err)

	require.NoError(t, f.store.DeleteAccountWithHoldings(ctx, f.myAccount.ID))
	_, err = f.store.GetHolding(ctx, h.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	empty, err := f.store.CreateAccount(ctx, &entity.Account{UserID: f.owner.ID, Name: "empty", Type: entity.AccountTypeManual, PortfolioID: f.theirs.ID})
	require.NoError(t, err)
	require.NoError(t, f.store.DeleteAccount(ctx, empty.ID))
}

// A rule acts on its owner's portfolio only, for every writer.
func TestRuleRefusesAnotherOwnersPortfolio(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	rules := NewAutomationStore(f.pool)

	rule := func(userID, portfolioID string) *entity.Rule {
		return &entity.Rule{
			Name: "dca", RuleType: "dca", Status: entity.RuleStatusActive,
			UserID: userID, PortfolioID: portfolioID, Configuration: json.RawMessage(`{}`),
		}
	}

	t.Run("insert", func(t *testing.T) {
		_, err := rules.CreateRule(ctx, rule(f.stranger.ID, f.theirs.ID))
		require.ErrorIs(t, err, store.ErrConstraint)
		require.ErrorContains(t, err, "rules_portfolios_rules")
	})

	t.Run("update", func(t *testing.T) {
		r, err := rules.CreateRule(ctx, rule(f.stranger.ID, f.mine.ID))
		require.NoError(t, err, "the same-owner path still works")

		_, err = f.pool.Exec(ctx, `UPDATE rules SET portfolio_id = $2 WHERE id = $1`, r.ID, f.theirs.ID)
		requireFKViolation(t, err, "rules_portfolios_rules")
		_, err = f.pool.Exec(ctx, `UPDATE rules SET user_id = $2 WHERE id = $1`, r.ID, f.owner.ID)
		requireFKViolation(t, err, "rules_portfolios_rules")
	})
}

// lastBeforeHoldingOwner is the migration just before the one that adds
// holdings.user_id; rows written by an older release exist only there.
const lastBeforeHoldingOwner = "20261203190338"

// TestMigrationBackfillsHoldingOwner covers the UPDATE in the migration, which
// the store tests cannot reach: their tables are empty when it runs.
func TestMigrationBackfillsHoldingOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	projectRoot, err := findProjectRoot()
	require.NoError(t, err)
	connStr, terminate := startScratchPostgres(ctx, t)
	defer terminate()

	require.NoError(t, applyMigrations(ctx, projectRoot, connStr, "--to-version", lastBeforeHoldingOwner))
	pool, err := pgxpool.New(ctx, connStr)
	require.NoError(t, err)
	defer pool.Close()

	userID, portfolioID, accountID, assetID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users (id, email, name, preferences, created_at, updated_at) VALUES ($1, $2, 'u', '{}', NOW(), NOW())`, []any{userID, userID + "@test.com"}},
		{`INSERT INTO portfolios (id, user_id, name, data, created_at, updated_at) VALUES ($1, $2, 'p', '{}', NOW(), NOW())`, []any{portfolioID, userID}},
		{`INSERT INTO accounts (id, created_at, updated_at, name, type, data, user_id, portfolio_id) VALUES ($1, NOW(), NOW(), 'a', 'manual', '{}', $2, $3)`, []any{accountID, userID, portfolioID}},
		{`INSERT INTO assets (id, created_at, updated_at, symbol, name, type, tags) VALUES ($1, NOW(), NOW(), 'BKF', 'Backfill', 'cryptocurrency', '[]')`, []any{assetID}},
		{`INSERT INTO holdings (id, created_at, updated_at, amount, decimals, account_id, asset_id, portfolio_id) VALUES (gen_random_uuid(), NOW(), NOW(), 1, 8, $1, $2, $3)`, []any{accountID, assetID, portfolioID}},
	} {
		_, err := pool.Exec(ctx, q.sql, q.args...)
		require.NoError(t, err, q.sql)
	}

	require.NoError(t, applyMigrations(ctx, projectRoot, connStr))

	var got string
	require.NoError(t, pool.QueryRow(ctx, "SELECT user_id FROM holdings WHERE account_id = $1", accountID).Scan(&got))
	require.Equal(t, userID, got)
}

// A holding moved into the portfolio while it is being deleted is detached
// with the rest, not left to fail the delete on the foreign key.
func TestDeletePortfolioDetachesAHoldingWrittenConcurrently(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)

	loose, err := f.store.CreateAccount(ctx, &entity.Account{UserID: f.stranger.ID, Name: "loose", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	h, err := f.store.CreateHolding(ctx, f.holding(loose.ID, ""))
	require.NoError(t, err)

	writer, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = writer.Rollback(ctx) }()
	_, err = writer.Exec(ctx, `UPDATE holdings SET portfolio_id = $2 WHERE id = $1`, h.ID, f.mine.ID)
	require.NoError(t, err)

	done := make(chan struct{})
	var deleteErr error
	go func() {
		defer close(done)
		deleteErr = f.store.DeletePortfolio(ctx, f.mine.ID)
	}()
	waitOnLockOrDone(t, done)
	require.NoError(t, writer.Commit(ctx))
	waitFor(t, done, "delete")

	require.NoError(t, deleteErr)
	got, err := f.store.GetHolding(ctx, h.ID)
	require.NoError(t, err)
	require.Empty(t, got.PortfolioID)
}
