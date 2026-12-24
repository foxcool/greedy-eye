//go:build smoke

package smoke_test

import (
	"context"
	"testing"
)

// resetDB truncates all tables to give each test a clean state.
// Uses a direct DB connection — the same database the running backend writes to,
// which TestMain requires to be a disposable *_smoke one.
func resetDB(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{
		"rule_executions",
		"rules",
		"ledger_legs",
		"ledger_events",
		"holdings",
		"prices",
		"portfolios",
		"households",
		"accounts",
		"assets",
		"users",
	} {
		if _, err := dbPool.Exec(ctx, "TRUNCATE TABLE "+table+" CASCADE"); err != nil {
			t.Fatalf("truncate %s: %v", table, err)
		}
	}
}
