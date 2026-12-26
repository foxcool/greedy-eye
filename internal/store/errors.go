package store

import (
	"errors"
	"fmt"

	"github.com/foxcool/greedy-eye/internal/entity"
)

// Store error definitions.
var (
	ErrNotFound        = errors.New("not found")
	ErrInvalidArgument = errors.New("invalid argument")
	ErrConstraint      = errors.New("constraint violation")
	// ErrAlreadyExists: the row would be a second copy of something that must
	// exist once — the caller can find and use the first.
	ErrAlreadyExists = errors.New("already exists")
	// ErrArrivalConfirmed: the outflow is answered by an arrival its owner
	// confirmed, and whoever writes may not take that off.
	ErrArrivalConfirmed = errors.New("the owner of the portfolio confirmed what this came back as, so only they classify it anew")
	// ErrRuleChanged: the configuration of the rule is no longer the one the write
	// was decided on.
	ErrRuleChanged = errors.New("the rule was changed meanwhile, read it again")
	// ErrCorrupt: a stored document does not hold what its writer puts there.
	ErrCorrupt = errors.New("stored document is corrupt")
	// ErrUnreadable: the row exists, but its stored data cannot be read by
	// this instance. Lists leave such a row out; a read by id fails with this.
	ErrUnreadable = errors.New("account data unreadable")
	// ErrEmailTaken: a new user cannot be created, their email is stored under
	// another id. It is an ErrConstraint and names nobody.
	ErrEmailTaken = fmt.Errorf("%w: email belongs to another user", ErrConstraint)
)

// UnreadableAccountOf returns the row an ErrUnreadable read by id names: its
// open columns and the failure class. That is all of the error that may be
// shown; its text can quote decrypted bytes.
func UnreadableAccountOf(err error) (*entity.UnreadableAccount, bool) {
	var named interface {
		UnreadableAccount() *entity.UnreadableAccount
	}
	if !errors.As(err, &named) {
		return nil, false
	}
	return named.UnreadableAccount(), true
}

// ConstraintKind is which kind of integrity constraint refused a write.
type ConstraintKind string

const (
	ConstraintUnique     ConstraintKind = "unique"
	ConstraintForeignKey ConstraintKind = "foreign_key"
	ConstraintCheck      ConstraintKind = "check"
	ConstraintNotNull    ConstraintKind = "not_null"
	ConstraintExclusion  ConstraintKind = "exclusion"
	// ConstraintOther: an integrity violation of a code none of the above name.
	ConstraintOther ConstraintKind = "other"
)

// ConstraintError is a write the schema refused. It satisfies
// errors.Is(err, ErrConstraint), so callers that only need "refused" keep
// working; one that must tell a duplicate from a missing parent or a failed
// check reads Kind and Constraint via ConstraintOf.
type ConstraintError struct {
	Kind ConstraintKind
	// Code is the database's SQLSTATE, e.g. 23505.
	Code string
	// Constraint is the schema name of the constraint or index, when the
	// database reports one (a not-null violation names none).
	Constraint string
	// Message is the store's account of the refusal; Error() prefixes it with
	// ErrConstraint's text.
	Message string
	Cause   error
}

func (e *ConstraintError) Error() string { return ErrConstraint.Error() + ": " + e.Message }

func (e *ConstraintError) Unwrap() []error { return []error{ErrConstraint, e.Cause} }

// ConstraintOf returns the ConstraintError in err's chain.
func ConstraintOf(err error) (*ConstraintError, bool) {
	var ce *ConstraintError
	if !errors.As(err, &ce) {
		return nil, false
	}
	return ce, true
}
