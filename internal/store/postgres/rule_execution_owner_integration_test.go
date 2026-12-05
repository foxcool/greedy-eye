//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func (f *ownerPair) rule(ctx context.Context, t *testing.T, userID, portfolioID string) *entity.Rule {
	t.Helper()
	r, err := NewAutomationStore(f.pool).CreateRule(ctx, &entity.Rule{
		Name: "dca", RuleType: "dca", Status: entity.RuleStatusActive,
		UserID: userID, PortfolioID: portfolioID, Configuration: json.RawMessage(`{}`),
	})
	require.NoError(t, err)
	return r
}

// An execution belongs to its rule's owner and names only that owner's
// portfolio, for every writer.
func TestRuleExecutionRefusesAnotherOwner(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	s := NewAutomationStore(f.pool)
	myRule := f.rule(ctx, t, f.stranger.ID, f.mine.ID)

	exec := func(userID, portfolioID string) *entity.RuleExecution {
		return &entity.RuleExecution{
			RuleID: myRule.ID, UserID: userID, PortfolioID: portfolioID,
			Status: entity.ExecutionStatusPending, StartedAt: time.Now(),
		}
	}

	t.Run("store insert naming another owner's portfolio", func(t *testing.T) {
		_, err := s.CreateRuleExecution(ctx, exec("", f.theirs.ID))
		require.ErrorIs(t, err, store.ErrConstraint)
		require.ErrorContains(t, err, "rule_executions_portfolios")
	})

	t.Run("store insert naming another owner", func(t *testing.T) {
		_, err := s.CreateRuleExecution(ctx, exec(f.owner.ID, f.theirs.ID))
		require.ErrorIs(t, err, store.ErrConstraint)
		require.ErrorContains(t, err, "rule_executions_rules")
	})

	insert := `
		INSERT INTO rule_executions (id, rule_id, portfolio_id, user_id, status, created_transaction_ids, affected_holding_ids, started_at)
		VALUES ($1, $2, $3, $4, 'pending', '[]', '[]', NOW())`

	t.Run("raw insert", func(t *testing.T) {
		_, err := f.pool.Exec(ctx, insert, uuid.Must(uuid.NewV7()).String(), myRule.ID, f.theirs.ID, f.stranger.ID)
		requireFKViolation(t, err, "rule_executions_portfolios")
		_, err = f.pool.Exec(ctx, insert, uuid.Must(uuid.NewV7()).String(), myRule.ID, f.theirs.ID, f.owner.ID)
		requireFKViolation(t, err, "rule_executions_rules")
	})

	// A NULL owner would switch both composite keys off.
	t.Run("raw insert without an owner", func(t *testing.T) {
		_, err := f.pool.Exec(ctx, insert, uuid.Must(uuid.NewV7()).String(), myRule.ID, f.theirs.ID, nil)
		require.Error(t, err)
		require.ErrorIs(t, constraintErrorf(err, "refused"), store.ErrConstraint)
	})

	t.Run("update", func(t *testing.T) {
		e, err := s.CreateRuleExecution(ctx, exec("", f.mine.ID))
		require.NoError(t, err, "the same-owner path still works")
		require.Equal(t, f.stranger.ID, e.UserID, "the owner comes from the rule")

		_, err = f.pool.Exec(ctx, `UPDATE rule_executions SET portfolio_id = $2 WHERE id = $1`, e.ID, f.theirs.ID)
		requireFKViolation(t, err, "rule_executions_portfolios")
		_, err = f.pool.Exec(ctx, `UPDATE rule_executions SET user_id = $2, portfolio_id = NULL WHERE id = $1`, e.ID, f.owner.ID)
		requireFKViolation(t, err, "rule_executions_rules")
	})
}

// Deleting a portfolio keeps the executions that name it, outside any
// portfolio and still with their owner, as the old SET NULL did.
func TestDeletePortfolioDetachesItsRuleExecutions(t *testing.T) {
	ctx := context.Background()
	f := newOwnerPair(ctx, t)
	s := NewAutomationStore(f.pool)

	// The rule lives in another portfolio of the same owner; the execution
	// still names the one being deleted, as after a rule was moved.
	other, err := f.store.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.stranger.ID, Name: "other"})
	require.NoError(t, err)
	r := f.rule(ctx, t, f.stranger.ID, other.ID)
	e, err := s.CreateRuleExecution(ctx, &entity.RuleExecution{
		RuleID: r.ID, PortfolioID: f.mine.ID, Status: entity.ExecutionStatusCompleted, StartedAt: time.Now(),
	})
	require.NoError(t, err)

	require.NoError(t, f.store.DeletePortfolio(ctx, f.mine.ID))

	got, err := s.GetRuleExecution(ctx, e.ID)
	require.NoError(t, err)
	require.Empty(t, got.PortfolioID)
	require.Equal(t, f.stranger.ID, got.UserID)
}

// lastBeforeExecutionOwner is the migration just before the one that ties
// rule_executions to their owner's keys.
const lastBeforeExecutionOwner = "20261204070200"

// TestMigrationBackfillsExecutionOwner covers the UPDATE in the migration,
// which the store tests cannot reach: their tables are empty when it runs.
func TestMigrationBackfillsExecutionOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	projectRoot, err := findProjectRoot()
	require.NoError(t, err)
	connStr, terminate := startScratchPostgres(ctx, t)
	defer terminate()

	require.NoError(t, applyMigrations(ctx, projectRoot, connStr, "--to-version", lastBeforeExecutionOwner))
	pool, err := pgxpool.New(ctx, connStr)
	require.NoError(t, err)
	defer pool.Close()

	userID, portfolioID, ruleID, execID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users (id, email, name, preferences, created_at, updated_at) VALUES ($1, $2, 'u', '{}', NOW(), NOW())`, []any{userID, userID + "@test.com"}},
		{`INSERT INTO portfolios (id, user_id, name, data, created_at, updated_at) VALUES ($1, $2, 'p', '{}', NOW(), NOW())`, []any{portfolioID, userID}},
		{`INSERT INTO rules (id, user_id, portfolio_id, name, rule_type, status, configuration, created_at, updated_at) VALUES ($1, $2, $3, 'r', 'dca', 'active', '{}', NOW(), NOW())`, []any{ruleID, userID, portfolioID}},
		{`INSERT INTO rule_executions (id, rule_id, portfolio_id, status, created_transaction_ids, affected_holding_ids, started_at) VALUES ($1, $2, $3, 'completed', '[]', '[]', NOW())`, []any{execID, ruleID, portfolioID}},
	} {
		_, err := pool.Exec(ctx, q.sql, q.args...)
		require.NoError(t, err, q.sql)
	}

	require.NoError(t, applyMigrations(ctx, projectRoot, connStr))

	var got string
	require.NoError(t, pool.QueryRow(ctx, "SELECT user_id FROM rule_executions WHERE id = $1", execID).Scan(&got))
	require.Equal(t, userID, got)
}
