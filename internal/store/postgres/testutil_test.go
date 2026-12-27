//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

var testDB *TestDB

// TestMain sets up and tears down the test environment.
func TestMain(m *testing.M) {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx := context.Background()

	var err error
	testDB, err = NewTestDB(ctx)
	if err != nil {
		log.Error("Failed to create test database", "error", err)
		os.Exit(1)
	}

	code := m.Run()

	testDB.Close(ctx)
	os.Exit(code)
}

// getTestPool returns the shared test connection pool after truncating tables.
// Tables are truncated in order respecting foreign key constraints.
func getTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	// Truncate in order: child tables first (those with foreign keys to others).
	testDB.MustTruncate(t,
		"documents",
		"sources",
		"rule_executions",
		"rules",
		"ledger_legs",
		"ledger_events",
		"holdings",
		"prices",
		"price_fetch_attempts",
		"market_ranking_snapshots",
		"yield_pool_snapshots",
		"yield_rate_history",
		"yield_history_reads",
		"yield_alerts",
		"payout_schedules",
		"provider_usage",
		"portfolios",
		"accounts",
		"planned_expenses",
		"expense_categories",
		"asset_external_refs",
		"assets",
		"user_settings",
		"unattended_operator",
		"users",
	)

	// The truncation cascades the expense categories away, the system top level
	// included, so put the migration's seed back: tests read it as the shared
	// top level (see the seed in the expense_classification migration).
	if err := seedSystemCategories(context.Background(), testDB.Pool); err != nil {
		t.Fatalf("seed system expense categories: %v", err)
	}

	return testDB.Pool
}

// seedSystemCategories restores the eight top-level categories the migration
// seeds. Their ids and names must match that migration.
func seedSystemCategories(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO expense_categories (id, user_id, parent_id, name, created_at, updated_at) VALUES
			('0192f000-0000-7000-8000-000000000001', NULL, NULL, 'Fiat / cash',   NOW(), NOW()),
			('0192f000-0000-7000-8000-000000000002', NULL, NULL, 'Housing',       NOW(), NOW()),
			('0192f000-0000-7000-8000-000000000003', NULL, NULL, 'Food',          NOW(), NOW()),
			('0192f000-0000-7000-8000-000000000004', NULL, NULL, 'Transport',     NOW(), NOW()),
			('0192f000-0000-7000-8000-000000000005', NULL, NULL, 'Subscriptions', NOW(), NOW()),
			('0192f000-0000-7000-8000-000000000006', NULL, NULL, 'Travel',        NOW(), NOW()),
			('0192f000-0000-7000-8000-000000000007', NULL, NULL, 'Health',        NOW(), NOW()),
			('0192f000-0000-7000-8000-000000000008', NULL, NULL, 'Other',         NOW(), NOW())
		ON CONFLICT (id) DO NOTHING`)
	return err
}
