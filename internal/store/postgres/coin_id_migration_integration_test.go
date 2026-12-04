//go:build integration

package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// lastBeforeOneCoinID is the migration just before the one that lower-cases
// coin-id sources and adds the one-id-per-asset index. Data written by an
// older release exists only at this version, so the UPDATE is tested from here.
const lastBeforeOneCoinID = "20261128050356"

// TestMigrationLowerCasesCoinIDSources covers the UPDATE in the one-coin-id
// migration, which the store tests cannot reach: their tables are empty when
// the migration runs.
func TestMigrationLowerCasesCoinIDSources(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	projectRoot, err := findProjectRoot()
	if err != nil {
		t.Fatalf("find project root: %v", err)
	}

	t.Run("legacy spellings are normalised", func(t *testing.T) {
		connStr, terminate := startScratchPostgres(ctx, t)
		defer terminate()

		conn := migrateToLegacy(ctx, t, projectRoot, connStr)

		// source as written -> source after the migration. Only the coin-id
		// namespaces are rewritten; other sources keep their spelling.
		want := map[string]string{
			"CoinGecko":    "coingecko",
			" coingecko ":  "coingecko",
			"CMC":          "cmc",
			"  Cmc ":       "cmc",
			"coingecko":    "coingecko",
			"Binance":      "Binance",
			" CoinGeckoX ": " CoinGeckoX ",
		}
		refs := map[string]string{} // ref -> source as written
		i := 0
		for source := range want {
			ref := "ref-" + string(rune('a'+i))
			i++
			seedExternalRef(ctx, t, conn, "SYM"+ref, source, ref)
			refs[ref] = source
		}

		if err := applyMigrations(ctx, projectRoot, connStr); err != nil {
			t.Fatalf("applying the rest of the migrations: %v", err)
		}

		for ref, written := range refs {
			var got string
			if err := conn.QueryRow(ctx,
				`SELECT source FROM asset_external_refs WHERE ref = $1`, ref,
			).Scan(&got); err != nil {
				t.Fatalf("read back %q: %v", ref, err)
			}
			if got != want[written] {
				t.Errorf("source %q became %q, want %q", written, got, want[written])
			}
		}
	})

	t.Run("a pair that collides after lower-casing fails the migration", func(t *testing.T) {
		connStr, terminate := startScratchPostgres(ctx, t)
		defer terminate()

		conn := migrateToLegacy(ctx, t, projectRoot, connStr)
		seedExternalRef(ctx, t, conn, "AAA", "CoinGecko", "x")
		seedExternalRef(ctx, t, conn, "BBB", "coingecko", "x")

		err := applyMigrations(ctx, projectRoot, connStr)
		if err == nil {
			t.Fatal("migration succeeded over (CoinGecko, x) + (coingecko, x); want a unique violation")
		}
		if !strings.Contains(err.Error(), "asset_external_ref_source_ref") {
			t.Errorf("failure does not name the colliding index: %v", err)
		}

		// The file runs in one transaction: nothing is half-rewritten, so an
		// operator can merge the pair by hand and re-run.
		var mixed int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM asset_external_refs WHERE source = 'CoinGecko'`,
		).Scan(&mixed); err != nil {
			t.Fatalf("count legacy rows: %v", err)
		}
		if mixed != 1 {
			t.Errorf("legacy row count after the failed migration = %d, want 1 (rolled back)", mixed)
		}
	})
}

// migrateToLegacy brings a scratch database to the last version before the
// one-coin-id migration and returns a connection to it.
func migrateToLegacy(ctx context.Context, t *testing.T, projectRoot, connStr string) *pgx.Conn {
	t.Helper()

	if err := applyMigrations(ctx, projectRoot, connStr, "--to-version", lastBeforeOneCoinID); err != nil {
		t.Fatalf("applying migrations up to %s: %v", lastBeforeOneCoinID, err)
	}

	conn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	return conn
}

// seedExternalRef writes an asset and one external ref the way an older
// release could have: with the source spelled as given.
func seedExternalRef(ctx context.Context, t *testing.T, conn *pgx.Conn, symbol, source, ref string) {
	t.Helper()

	if _, err := conn.Exec(ctx, `
		WITH a AS (
			INSERT INTO assets (id, created_at, updated_at, symbol, name, type, tags)
			VALUES (gen_random_uuid(), now(), now(), $1, $1, 'cryptocurrency', '[]')
			RETURNING id
		)
		INSERT INTO asset_external_refs (id, created_at, asset_id, source, ref)
		SELECT gen_random_uuid(), now(), a.id, $2, $3 FROM a`,
		symbol, source, ref,
	); err != nil {
		t.Fatalf("seed (%q, %q): %v", source, ref, err)
	}
}
