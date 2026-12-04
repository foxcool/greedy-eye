package postgres

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/store"
)

func TestConstraintErrorfClassifiesBySQLSTATE(t *testing.T) {
	cases := []struct {
		code string
		want store.ConstraintKind
	}{
		{"23505", store.ConstraintUnique},
		{"23503", store.ConstraintForeignKey},
		{"23514", store.ConstraintCheck},
		{"23502", store.ConstraintNotNull},
		{"23P01", store.ConstraintExclusion},
		{"23001", store.ConstraintOther},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			pgErr := &pgconn.PgError{Code: tc.code, ConstraintName: "some_constraint", Message: "refused"}
			err := constraintErrorf(fmt.Errorf("exec: %w", pgErr), "row %d refused", 7)
			require.Error(t, err)
			assert.ErrorIs(t, err, store.ErrConstraint, "every class-23 refusal stays an ErrConstraint")

			ce, ok := store.ConstraintOf(fmt.Errorf("caller: %w", err))
			require.True(t, ok)
			assert.Equal(t, tc.want, ce.Kind)
			assert.Equal(t, tc.code, ce.Code)
			assert.Equal(t, "some_constraint", ce.Constraint)
			assert.Equal(t, "constraint violation: row 7 refused", err.Error())

			var cause *pgconn.PgError
			assert.ErrorAs(t, err, &cause, "the driver error stays reachable")
		})
	}
}

func TestConstraintErrorfIgnoresOtherErrors(t *testing.T) {
	for name, err := range map[string]error{
		"text mentions duplicate key": fmt.Errorf("upstream: %w",
			errors.New(`ERROR: duplicate key value violates unique constraint "x"`)),
		"serialization failure":             &pgconn.PgError{Code: "40001", Message: "could not serialize; constraint"},
		"sentinel without a database error": fmt.Errorf("%w: rewrapped", store.ErrConstraint),
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, constraintErrorf(err, "%v", err))
		})
	}
}
