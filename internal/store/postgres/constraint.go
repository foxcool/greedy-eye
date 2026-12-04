package postgres

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/foxcool/greedy-eye/internal/store"
)

// integrityClass is the SQLSTATE class of integrity constraint violations.
const integrityClass = "23"

// SQLSTATE codes of the class, by kind.
var constraintKinds = map[string]store.ConstraintKind{
	uniqueViolation: store.ConstraintUnique,
	"23503":         store.ConstraintForeignKey,
	"23514":         store.ConstraintCheck,
	"23502":         store.ConstraintNotNull,
	"23P01":         store.ConstraintExclusion,
}

// constraintErrorf returns err as a *store.ConstraintError with the given
// message when the database refused the write under an integrity constraint,
// and nil for any other error. It reads the SQLSTATE of a *pgconn.PgError in
// the chain, never the error text: a driver, network or application error
// that merely mentions "duplicate key" is not a refusal.
func constraintErrorf(err error, format string, args ...any) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || !strings.HasPrefix(pgErr.Code, integrityClass) {
		return nil
	}
	kind, ok := constraintKinds[pgErr.Code]
	if !ok {
		kind = store.ConstraintOther
	}
	return &store.ConstraintError{
		Kind:       kind,
		Code:       pgErr.Code,
		Constraint: pgErr.ConstraintName,
		Message:    fmt.Sprintf(format, args...),
		Cause:      err,
	}
}
