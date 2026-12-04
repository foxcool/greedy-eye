//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// requireConstraint asserts err is a refusal of the given kind by the named
// constraint, still recognisable as ErrConstraint.
func requireConstraint(t *testing.T, err error, kind store.ConstraintKind, code, name string) {
	t.Helper()
	require.ErrorIs(t, err, store.ErrConstraint)
	ce, ok := store.ConstraintOf(err)
	require.True(t, ok, "a database refusal carries its class: %v", err)
	assert.Equal(t, kind, ce.Kind)
	assert.Equal(t, code, ce.Code)
	assert.Equal(t, name, ce.Constraint)
}

func TestConstraintUniqueViolation(t *testing.T) {
	s := NewUserStore(getTestPool(t))
	ctx := context.Background()

	_, err := s.CreateUser(ctx, &entity.User{Email: "dup@example.com", Name: "first"})
	require.NoError(t, err)
	_, err = s.CreateUser(ctx, &entity.User{Email: "dup@example.com", Name: "second"})
	requireConstraint(t, err, store.ConstraintUnique, "23505", "users_email_key")
	assert.Equal(t, "constraint violation: user with this email already exists", err.Error(),
		"the store's message is kept; the driver text stays out of it")
}

func TestConstraintForeignKeyViolation(t *testing.T) {
	s := NewMarketDataStore(getTestPool(t))

	_, err := s.CreateAssetExternalRef(context.Background(), &entity.AssetExternalRef{
		AssetID: uuid.Must(uuid.NewV7()).String(), Source: entity.SourceCoinGecko, Ref: "bitcoin",
	})
	requireConstraint(t, err, store.ConstraintForeignKey, "23503", "asset_external_refs_assets")
}

func TestConstraintCheckViolation(t *testing.T) {
	s := NewNewsStore(getTestPool(t))

	_, err := s.CreateNewsSource(context.Background(), &entity.NewsSource{
		Kind: entity.NewsSourceRSS, URL: "https://example.com/feed", Name: "negative",
		Enabled: true, Cron: "*/30 * * * *", Weight: -1,
	})
	requireConstraint(t, err, store.ConstraintCheck, "23514", "sources_weight_not_negative")
}
