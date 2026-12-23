//go:build integration

package postgres

import (
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/provider"
	"github.com/foxcool/greedy-eye/internal/service/credentials"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// priceKeyAccount is an account holding one CoinGecko key.
func priceKeyAccount(userID, key string) *entity.Account {
	return &entity.Account{
		UserID: userID, Name: "price key", Type: entity.AccountTypeService,
		Capabilities: []entity.AccountCapability{entity.CapabilityMarketData},
		Data:         map[string]string{credentials.DataProviderKey: "coingecko", "api_key": key},
	}
}

// unattendedKeys is the accounts behind the CoinGecko keys of work that runs
// for no user, in the order they are tried.
func unattendedKeys(t *testing.T, s *PortfolioStore) []string {
	t.Helper()
	inv, err := unattendedResolver(s).PriceInventoryFor(context.Background(), "")
	require.NoError(t, err)
	ids := []string{}
	for _, k := range inv.Keys["coingecko"] {
		ids = append(ids, k.AccountID)
	}
	return ids
}

func unattendedResolver(s *PortfolioStore) *credentials.Resolver {
	providers := provider.New(ratelimit.NewRegistry())
	return credentials.NewResolver(credentials.Config{
		Source:         s,
		PriceProviders: providers.PriceProviders(),
		MacroReaders:   providers.MacroReaders(),
	})
}

// TestUnattendedKeysDoNotDependOnOtherHolders: whose keys unattended work runs on
// does not depend on how many people hold one.
func TestUnattendedKeysDoNotDependOnOtherHolders(t *testing.T) {
	ctx := context.Background()
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)

	first := createTestUser(t, users)
	mine, err := s.CreateAccount(ctx, priceKeyAccount(first.ID, "k1"))
	require.NoError(t, err)
	require.Equal(t, []string{mine.ID}, unattendedKeys(t, s))

	second := createTestUser(t, users)
	_, err = s.CreateAccount(ctx, priceKeyAccount(second.ID, "k2"))
	require.NoError(t, err)

	assert.Equal(t, []string{mine.ID}, unattendedKeys(t, s))
}

// TestUnattendedReadersFollowTheOperator covers every reader unattended work
// resolves with no user: prices and the market ranking the catalogue sync asks
// for (CoinGecko), and macro series (FRED).
func TestUnattendedReadersFollowTheOperator(t *testing.T) {
	ctx := context.Background()
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	fred := func(userID, key string) *entity.Account {
		a := priceKeyAccount(userID, key)
		a.Data[credentials.DataProviderKey] = "fred"
		return a
	}

	first := createTestUser(t, users)
	for _, a := range []*entity.Account{priceKeyAccount(first.ID, "k1"), fred(first.ID, "f1")} {
		_, err := s.CreateAccount(ctx, a)
		require.NoError(t, err)
	}
	check := func(when string) {
		r := unattendedResolver(s)
		prices, err := r.PriceProvidersFor(ctx, "")
		require.NoError(t, err)
		assert.Len(t, prices["coingecko"], 1, when)
		rankers, err := r.MarketRankersFor(ctx, "")
		require.NoError(t, err)
		assert.Len(t, rankers, 1, when)
		macro, err := r.MacroReadersFor(ctx, "")
		require.NoError(t, err)
		assert.Contains(t, macro, "fred", when)
	}
	check("one holder")

	second := createTestUser(t, users)
	for _, a := range []*entity.Account{priceKeyAccount(second.ID, "k2"), fred(second.ID, "f2")} {
		_, err := s.CreateAccount(ctx, a)
		require.NoError(t, err)
	}
	check("two holders")
}

// TestUnattendedOperatorChoice: the choice is stored, replaced only by another
// choice, and outlives the user it named.
func TestUnattendedOperatorChoice(t *testing.T) {
	ctx := context.Background()
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	operator := func() string {
		id, _, err := s.UnattendedOperator(ctx)
		require.NoError(t, err)
		return id
	}

	first, second := createTestUser(t, users), createTestUser(t, users)
	theirs, err := s.CreateAccount(ctx, priceKeyAccount(second.ID, "k2"))
	require.NoError(t, err)
	id, at, err := s.UnattendedOperator(ctx)
	require.NoError(t, err)
	assert.Empty(t, id, "the only key belongs to one of two users: not the instance's to spend")
	assert.True(t, at.IsZero())
	assert.Empty(t, unattendedKeys(t, s))

	_, err = s.SetUnattendedOperator(ctx, second.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{theirs.ID}, unattendedKeys(t, s))

	_, err = s.SetUnattendedOperator(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first.ID, operator())
	assert.Empty(t, unattendedKeys(t, s))

	_, err = s.SetUnattendedOperator(ctx, uuid.NewString())
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, first.ID, operator(), "a refused choice changes nothing")

	// The chosen user leaves. The one who remains is now alone, and a new
	// account of theirs still does not make them the operator.
	require.NoError(t, users.DeleteUser(ctx, first.ID))
	_, err = s.CreateAccount(ctx, priceKeyAccount(second.ID, "k3"))
	require.NoError(t, err)
	id, at, err = s.UnattendedOperator(ctx)
	require.NoError(t, err)
	assert.Empty(t, id)
	assert.False(t, at.IsZero(), "nobody, by choice")
	assert.Empty(t, unattendedKeys(t, s))
}

// lastBeforeUnattendedOperator is the migration just before the one that
// records whose accounts unattended work runs on.
const lastBeforeUnattendedOperator = "20261223124611"

// TestMigrationRecordsTheOperator covers the upgrade, which the store tests
// cannot reach: their tables are empty when the migration runs.
func TestMigrationRecordsTheOperator(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	projectRoot, err := findProjectRoot()
	require.NoError(t, err)

	// One database at the old version, copied for each case.
	connStr, terminate := startScratchPostgres(ctx, t)
	defer terminate()
	require.NoError(t, applyMigrations(ctx, projectRoot, connStr, "--to-version", lastBeforeUnattendedOperator))
	server, err := url.Parse(connStr)
	require.NoError(t, err)
	inDatabase := func(name string) string {
		u := *server
		u.Path = "/" + name
		return u.String()
	}
	admin, err := pgx.Connect(ctx, inDatabase("postgres"))
	require.NoError(t, err)
	defer func() { _ = admin.Close(context.Background()) }()

	const a, b = "0190a3a0-0000-7000-8000-00000000000a", "0190a3a0-0000-7000-8000-00000000000b"
	type key struct {
		user       string
		capability string
		disabled   bool
	}
	market := string(entity.CapabilityMarketData)
	for i, c := range []struct {
		name  string
		users []string
		keys  []key
		want  string
	}{
		{"one holder among several users", []string{a, b}, []key{{a, market, false}, {a, market, false}}, a},
		{"another holder's key is disabled", []string{a, b}, []key{{a, market, false}, {b, market, true}}, a},
		{"another user holds a key of another kind", []string{a, b},
			[]key{{a, market, false}, {b, string(entity.CapabilityOnchainLookup), false}}, a},
		{"the only holder's key is disabled", []string{a, b}, []key{{b, market, true}}, b},
		{"one user with no key yet", []string{a}, nil, a},
		{"two holders", []string{a, b}, []key{{a, market, false}, {b, market, false}}, ""},
		{"several users and no key", []string{a, b}, nil, ""},
		{"empty instance", nil, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			database := fmt.Sprintf("case_%d", i)
			_, err := admin.Exec(ctx, "CREATE DATABASE "+database+" TEMPLATE atlas_dev")
			require.NoError(t, err)
			connStr := inDatabase(database)
			conn, err := pgx.Connect(ctx, connStr)
			require.NoError(t, err)
			defer func() { _ = conn.Close(context.Background()) }()
			for _, id := range c.users {
				_, err := conn.Exec(ctx, `INSERT INTO users (id, email, name, preferences, created_at, updated_at)
					VALUES ($1, $2, 'u', '{}', NOW(), NOW())`, id, id+"@test.com")
				require.NoError(t, err)
			}
			for _, k := range c.keys {
				_, err := conn.Exec(ctx, `INSERT INTO accounts
					(id, user_id, name, type, data, capabilities, created_at, updated_at, disabled_at)
					VALUES ($1, $2, 'key', 'service', '{"provider": "coingecko", "api_key": "k"}',
						jsonb_build_array($3::text), NOW(), NOW(), CASE WHEN $4 THEN NOW() END)`,
					uuid.NewString(), k.user, k.capability, k.disabled)
				require.NoError(t, err)
			}

			require.NoError(t, applyMigrations(ctx, projectRoot, connStr))

			pool, err := NewPool(ctx, connStr)
			require.NoError(t, err)
			defer pool.Close()
			s := NewPortfolioStore(pool)
			got, _, err := s.UnattendedOperator(ctx)
			require.NoError(t, err)
			assert.Equal(t, c.want, got)

			// The upgraded instance goes on pricing with the same keys, with no
			// step by hand.
			enabled := false
			for _, k := range c.keys {
				enabled = enabled || (k.user == c.want && !k.disabled)
			}
			assert.Equal(t, enabled, len(unattendedKeys(t, s)) > 0)
		})
	}
}
