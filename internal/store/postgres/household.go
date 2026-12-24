package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Every method here takes the user who asks and finds the household by them, so
// there is no household id to get wrong. A user in none reads ErrNotFound.

// managerOrder is the order members are read in: the first manages the
// household (entity.Household.ManagerID).
const managerOrder = "m.joined_at, m.user_id"

// CreateHousehold starts a household with userID as its only member. A user who
// is in one already gets ErrAlreadyExists.
func (s *PortfolioStore) CreateHousehold(ctx context.Context, userID string) (*entity.Household, error) {
	if !isValidUUID(userID) {
		return nil, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO households (id, created_at) VALUES ($1, NOW())", id.String()); err != nil {
			return fmt.Errorf("failed to create household: %w", err)
		}
		return addMember(ctx, tx, id.String(), userID)
	})
	if err != nil {
		return nil, err
	}
	return s.HouseholdOf(ctx, userID)
}

// HouseholdOf returns the household the user is in, with its members.
func (s *PortfolioStore) HouseholdOf(ctx context.Context, userID string) (*entity.Household, error) {
	if !isValidUUID(userID) {
		return nil, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	return s.readHousehold(ctx, "h.id = (SELECT household_id FROM household_members WHERE user_id = $1)", userID)
}

// InvitedHousehold returns the household an unexpired invitation opens, for the
// invited person to see before joining. It uses nothing up.
func (s *PortfolioStore) InvitedHousehold(ctx context.Context, codeHash [sha256.Size]byte, now time.Time) (*entity.Household, error) {
	return s.readHousehold(ctx,
		"h.id = (SELECT household_id FROM household_invitations WHERE code_hash = $1 AND expires_at > $2)", codeHash[:], now)
}

func (s *PortfolioStore) readHousehold(ctx context.Context, where string, args ...any) (*entity.Household, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT h.id, h.created_at, m.user_id, u.name, m.joined_at
		FROM households h
		JOIN household_members m ON m.household_id = h.id
		JOIN users u ON u.id = m.user_id
		WHERE `+where+`
		ORDER BY `+managerOrder, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to read household: %w", err)
	}
	defer rows.Close()
	h := &entity.Household{}
	for rows.Next() {
		var m entity.HouseholdMember
		if err := rows.Scan(&h.ID, &h.CreatedAt, &m.UserID, &m.Name, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("failed to scan household: %w", err)
		}
		h.Members = append(h.Members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate household: %w", err)
	}
	if len(h.Members) == 0 {
		return nil, errNoHousehold
	}
	return h, nil
}

// errNoHousehold is one answer for a user in no household, a member of another
// one and a code that opens nothing: a caller cannot tell them apart.
var errNoHousehold = fmt.Errorf("%w: household", store.ErrNotFound)

// InviteToHousehold records the one open invitation of the household managerID
// manages; an earlier one stops working. A user who manages none, a mere member
// included, gets ErrNotFound.
func (s *PortfolioStore) InviteToHousehold(ctx context.Context, managerID string, codeHash [sha256.Size]byte, expiresAt time.Time) error {
	if !isValidUUID(managerID) {
		return fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		householdID, err := lockManaged(ctx, tx, managerID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO household_invitations (household_id, code_hash, created_at, expires_at)
			VALUES ($1, $2, NOW(), $3)
			ON CONFLICT (household_id) DO UPDATE
			SET code_hash = EXCLUDED.code_hash, created_at = EXCLUDED.created_at, expires_at = EXCLUDED.expires_at`,
			householdID, codeHash[:], expiresAt); err != nil {
			if cerr := constraintErrorf(err, "%v", err); cerr != nil {
				return cerr
			}
			return fmt.Errorf("failed to record invitation: %w", err)
		}
		return nil
	})
}

// JoinHousehold uses up an unexpired invitation and makes userID a member. A
// user who is in a household already gets ErrAlreadyExists, and the invitation
// stays open.
func (s *PortfolioStore) JoinHousehold(ctx context.Context, userID string, codeHash [sha256.Size]byte, now time.Time) (*entity.Household, error) {
	if !isValidUUID(userID) {
		return nil, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var householdID string
		// The household first, as everywhere here, so that joining and the last
		// member leaving wait for each other. The invitation is looked at again
		// by the delete, under the lock.
		err := tx.QueryRow(ctx, `
			SELECT id FROM households
			WHERE id = (SELECT household_id FROM household_invitations WHERE code_hash = $1)
			FOR UPDATE`, codeHash[:]).Scan(&householdID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoHousehold
		}
		if err != nil {
			return fmt.Errorf("failed to lock household: %w", err)
		}
		used, err := tx.Exec(ctx,
			"DELETE FROM household_invitations WHERE household_id = $1 AND code_hash = $2 AND expires_at > $3",
			householdID, codeHash[:], now)
		if err != nil {
			return fmt.Errorf("failed to use invitation: %w", err)
		}
		if used.RowsAffected() == 0 {
			return errNoHousehold
		}
		return addMember(ctx, tx, householdID, userID)
	})
	if err != nil {
		return nil, err
	}
	return s.HouseholdOf(ctx, userID)
}

// LeaveHousehold takes the user out of their household and makes their
// portfolios personal again. The open invitation of the household is closed. The
// last one out deletes the household.
func (s *PortfolioStore) LeaveHousehold(ctx context.Context, userID string) error {
	if !isValidUUID(userID) {
		return fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var householdID string
		err := tx.QueryRow(ctx, `
			SELECT h.id FROM households h JOIN household_members m ON m.household_id = h.id
			WHERE m.user_id = $1
			FOR UPDATE OF h`, userID).Scan(&householdID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoHousehold
		}
		if err != nil {
			return fmt.Errorf("failed to lock household: %w", err)
		}
		return dropMember(ctx, tx, householdID, userID)
	})
}

// RemoveHouseholdMember is LeaveHousehold for somebody else, by the manager of
// their household. Anyone else gets ErrNotFound, and so does a memberID outside
// it. The manager leaves by LeaveHousehold.
func (s *PortfolioStore) RemoveHouseholdMember(ctx context.Context, managerID, memberID string) error {
	if !isValidUUID(managerID) || !isValidUUID(memberID) {
		return fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	if managerID == memberID {
		return fmt.Errorf("%w: a manager leaves the household rather than removing themselves", store.ErrInvalidArgument)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		householdID, err := lockManaged(ctx, tx, managerID)
		if err != nil {
			return err
		}
		return dropMember(ctx, tx, householdID, memberID)
	})
}

// SharePortfolio marks a portfolio of userID as shared with their household, or
// takes the mark off. A portfolio that is not theirs reads as missing; one
// marked by a user in no household is refused with ErrConstraint.
func (s *PortfolioStore) SharePortfolio(ctx context.Context, userID, portfolioID string, shared bool) error {
	if !isValidUUID(userID) || !isValidUUID(portfolioID) {
		return fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var householdID *string
		if shared {
			// Locked before the portfolio, in the order dropMember takes them.
			err := tx.QueryRow(ctx,
				"SELECT household_id FROM household_members WHERE user_id = $1 FOR KEY SHARE", userID).Scan(&householdID)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: the owner is in no household", store.ErrConstraint)
			}
			if err != nil {
				return fmt.Errorf("failed to read household member: %w", err)
			}
		}
		tag, err := tx.Exec(ctx,
			"UPDATE portfolios SET household_id = $3, updated_at = NOW() WHERE id = $2 AND user_id = $1",
			userID, portfolioID, householdID)
		if err != nil {
			return fmt.Errorf("failed to share portfolio: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: portfolio with ID %s", store.ErrNotFound, portfolioID)
		}
		return nil
	})
}

// lockManaged locks the household managerID manages and returns its id.
func lockManaged(ctx context.Context, tx pgx.Tx, managerID string) (string, error) {
	var householdID, first string
	err := tx.QueryRow(ctx, `
		SELECT h.id FROM households h JOIN household_members m ON m.household_id = h.id
		WHERE m.user_id = $1
		FOR UPDATE OF h`, managerID).Scan(&householdID)
	if err == nil {
		// Read after the lock: the order may have changed while it was awaited.
		err = tx.QueryRow(ctx,
			"SELECT m.user_id FROM household_members m WHERE m.household_id = $1 ORDER BY "+managerOrder+" LIMIT 1",
			householdID).Scan(&first)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("failed to lock household: %w", err)
	}
	if err != nil || first != managerID {
		return "", errNoHousehold
	}
	return householdID, nil
}

func addMember(ctx context.Context, tx pgx.Tx, householdID, userID string) error {
	// clock_timestamp, not NOW: a transaction that waited for the household must
	// not claim to have joined before the one it waited for.
	_, err := tx.Exec(ctx, `
		INSERT INTO household_members (user_id, household_id, joined_at)
		VALUES ($1, $2, clock_timestamp())`, userID, householdID)
	if err == nil {
		return nil
	}
	if ce, ok := store.ConstraintOf(constraintErrorf(err, "%v", err)); ok {
		if ce.Kind == store.ConstraintUnique {
			return fmt.Errorf("%w: the user is in a household", store.ErrAlreadyExists)
		}
		return ce
	}
	return fmt.Errorf("failed to add household member: %w", err)
}

// dropMember makes a member's portfolios personal, removes the member, closes the
// open invitation, and deletes the household when nobody is left. The invitation
// goes whoever wrote it: the one who left may know the code, and must not come
// back, or let somebody in, without being invited anew. The caller holds the
// household.
func dropMember(ctx context.Context, tx pgx.Tx, householdID, userID string) error {
	// Locked before the portfolios are unmarked: a mark being written holds this
	// row through its foreign key, so it is waited for and then seen, and a later
	// one waits and fails the key.
	err := tx.QueryRow(ctx,
		"SELECT user_id FROM household_members WHERE household_id = $1 AND user_id = $2 FOR UPDATE",
		householdID, userID).Scan(new(string))
	if errors.Is(err, pgx.ErrNoRows) {
		return errNoHousehold
	}
	if err != nil {
		return fmt.Errorf("failed to lock household member: %w", err)
	}
	for _, step := range []struct{ what, sql string }{
		{"unshare portfolios", "UPDATE portfolios SET household_id = NULL, updated_at = NOW() WHERE household_id = $1 AND user_id = $2"},
		{"remove household member", "DELETE FROM household_members WHERE household_id = $1 AND user_id = $2"},
	} {
		if _, err := tx.Exec(ctx, step.sql, householdID, userID); err != nil {
			return fmt.Errorf("failed to %s: %w", step.what, err)
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM household_invitations WHERE household_id = $1", householdID); err != nil {
		return fmt.Errorf("failed to close invitation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM households h
		WHERE h.id = $1 AND NOT EXISTS (SELECT 1 FROM household_members WHERE household_id = h.id)`, householdID); err != nil {
		return fmt.Errorf("failed to delete empty household: %w", err)
	}
	return nil
}
