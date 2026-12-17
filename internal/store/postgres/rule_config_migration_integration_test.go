//go:build integration

package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lastBeforeCanonicalRuleIDs is the migration just before the one that
// rewrites rule configuration ids canonical.
const lastBeforeCanonicalRuleIDs = "20261212110929"

// countRulesToCanonicalise is the read-only count an operator runs before the
// migration: rules holding a JSON string, value or key, in a UUID spelling
// other than the canonical one. An object whose keys would collide once
// canonical is counted but keeps its keys, so this is an upper bound.
const countRulesToCanonicalise = `
WITH strings AS (
  SELECT r.id, s #>> '{}' AS s
  FROM rules r, jsonb_path_query(r.configuration, 'strict $.**') AS s
  WHERE jsonb_typeof(s) = 'string'
  UNION ALL
  SELECT r.id, k #>> '{}'
  FROM rules r, jsonb_path_query(r.configuration, 'strict $.** ? (@.type() == "object").keyvalue().key') AS k
)
SELECT count(DISTINCT id) FROM strings
WHERE (s ~ '^([uU][rR][nN]:[uU][uU][iI][dD]:)?[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
    OR s ~ '^\{[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\}$'
    OR s ~ '^[0-9a-fA-F]{32}$')
  AND s !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'`

// TestMigrationCanonicalisesRuleConfigIDs covers the backfill, which the store
// tests cannot reach: their tables are empty when the migration runs.
func TestMigrationCanonicalisesRuleConfigIDs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	projectRoot, err := findProjectRoot()
	require.NoError(t, err)
	connStr, terminate := startScratchPostgres(ctx, t)
	defer terminate()
	require.NoError(t, applyMigrations(ctx, projectRoot, connStr, "--to-version", lastBeforeCanonicalRuleIDs))
	conn, err := pgx.Connect(ctx, connStr)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()

	userID, portfolioID := uuid.NewString(), uuid.NewString()
	_, err = conn.Exec(ctx, `INSERT INTO users (id, email, name, preferences, created_at, updated_at)
		VALUES ($1, $2, 'u', '{}', NOW(), NOW())`, userID, userID+"@test.com")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO portfolios (id, user_id, name, data, created_at, updated_at)
		VALUES ($1, $2, 'p', '{}', NOW(), NOW())`, portfolioID, userID)
	require.NoError(t, err)

	const id = "0190a3a0-0000-7000-8000-00000000abcd"
	up := strings.ToUpper(id)
	bare := strings.ReplaceAll(up, "-", "")
	// configuration as written -> configuration after the migration.
	cases := []struct{ name, before, after string }{
		{"upper case", `{"asset_id": "` + up + `"}`, `{"asset_id": "` + id + `"}`},
		{"braced, urn, no hyphens, nested",
			`{"a": "{` + up + `}", "b": ["URN:UUID:` + id + `"], "c": {"d": [{"e": "` + bare + `"}]}}`,
			`{"a": "` + id + `", "b": ["` + id + `"], "c": {"d": [{"e": "` + id + `"}]}}`},
		{"key", `{"by_asset": {"` + up + `": 1}}`, `{"by_asset": {"` + id + `": 1}}`},
		{"colliding keys keep their spelling",
			`{"m": {"` + id + `": 1, "` + up + `": "` + up + `"}}`,
			`{"m": {"` + id + `": 1, "` + up + `": "` + id + `"}}`},
	}
	untouched := []struct{ name, config string }{
		{"canonical", `{"asset_id": "` + id + `", "quote_amount": "10"}`},
		{"not ids", `{"asset_id": "BTC", "n": 1.50, "f": false, "z": null, "e": {}, "l": []}`},
		{"id inside text", `{"note": "buy ` + up + ` weekly"}`},
		{"wrapped", `{"w": "(` + up + `)"}`},
		{"partial hyphens", `{"h": "` + strings.Replace(up, "-", "", 1) + `"}`},
	}
	insert := func(config string) string {
		ruleID := uuid.NewString()
		_, err := conn.Exec(ctx, `INSERT INTO rules (id, user_id, portfolio_id, name, rule_type, status, configuration, created_at, updated_at)
			VALUES ($1, $2, $3, 'r', 'dca', 'active', $4::jsonb, '2026-01-01', '2026-01-01')`,
			ruleID, userID, portfolioID, config)
		require.NoError(t, err)
		return ruleID
	}
	changed := map[string]string{}
	for _, c := range cases {
		changed[insert(c.before)] = c.after
	}
	kept := map[string]string{}
	for _, c := range untouched {
		kept[insert(c.config)] = c.config
	}

	var counted int
	require.NoError(t, conn.QueryRow(ctx, countRulesToCanonicalise).Scan(&counted))
	assert.Equal(t, len(cases), counted, "the read-only count names the rows the migration changes")

	require.NoError(t, applyMigrations(ctx, projectRoot, connStr))

	check := func(ruleID, want string, rewritten bool) {
		t.Helper()
		var equal, touched bool
		require.NoError(t, conn.QueryRow(ctx,
			`SELECT configuration = $2::jsonb, updated_at > '2026-01-01' FROM rules WHERE id = $1`,
			ruleID, want).Scan(&equal, &touched))
		assert.True(t, equal, "configuration of %s is not %s", ruleID, want)
		assert.Equal(t, rewritten, touched, "updated_at of %s", ruleID)
	}
	for ruleID, want := range changed {
		check(ruleID, want, true)
	}
	for ruleID, want := range kept {
		check(ruleID, want, false)
	}
	require.NoError(t, conn.QueryRow(ctx, countRulesToCanonicalise).Scan(&counted))
	assert.Equal(t, 1, counted, "only the object with colliding keys is left")
	var helpers int
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT count(*) FROM pg_proc WHERE proname LIKE 'rule_config_canonical_%'`).Scan(&helpers))
	assert.Zero(t, helpers, "the migration drops its helper functions")
}
