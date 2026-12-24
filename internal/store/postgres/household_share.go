package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/jackc/pgx/v5"
)

// What may be shared (ADR-015, decision 2) has to hold for as long as the mark
// stands, so it is checked by the write that sets the mark and by every write
// that puts an account or a position somewhere else. Each of them takes
// lockSharing first and calls checkSharing last, in one transaction.

// SharePortfolio marks a portfolio of userID as shared with their household, or
// takes the mark off. A portfolio that is not theirs reads as missing. One that
// may not be shared, or whose owner is in no household, is refused with
// ErrConstraint.
func (s *PortfolioStore) SharePortfolio(ctx context.Context, userID, portfolioID string, shared bool) error {
	if !isValidUUID(userID) || !isValidUUID(portfolioID) {
		return fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		householdID, err := lockSharing(ctx, tx, userID)
		if err != nil {
			return err
		}
		var mark *string
		if shared {
			mark = householdID
		}
		tag, err := tx.Exec(ctx,
			"UPDATE portfolios SET household_id = $3, updated_at = NOW() WHERE id = $2 AND user_id = $1",
			userID, portfolioID, mark)
		if err != nil {
			return fmt.Errorf("failed to share portfolio: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: portfolio with ID %s", store.ErrNotFound, portfolioID)
		}
		if !shared {
			return nil
		}
		// After the portfolio: whose it is comes first, for a caller in no
		// household as for any other.
		if householdID == nil {
			return fmt.Errorf("%w: you are in no household", store.ErrConstraint)
		}
		return s.checkSharing(ctx, tx, userID, householdID, true)
	})
}

// lockSharing makes the writes that decide what a user shares wait for each
// other, and those of one household too: two members adding the same wallet at
// once must not both pass. It returns the user's household, nil when none.
//
// The user row covers a user who joins and shares while another write of theirs
// is under way. NO KEY, so the foreign keys of unrelated inserts do not wait.
// Taken in this order, user then household, and before any account or portfolio.
func lockSharing(ctx context.Context, tx pgx.Tx, userID string) (*string, error) {
	if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE", userID); err != nil {
		return nil, fmt.Errorf("failed to lock user: %w", err)
	}
	var householdID string
	err := tx.QueryRow(ctx, `
		SELECT h.id FROM households h JOIN household_members m ON m.household_id = h.id
		WHERE m.user_id = $1
		FOR UPDATE OF h`, userID).Scan(&householdID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to lock household: %w", err)
	}
	// Read again under the lock: the member may have been removed meanwhile.
	err = tx.QueryRow(ctx, "SELECT household_id FROM household_members WHERE user_id = $1", userID).Scan(&householdID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read household member: %w", err)
	}
	return &householdID, nil
}

// lockAccountSharing is lockSharing for the owner of an account.
func lockAccountSharing(ctx context.Context, tx pgx.Tx, accountID string) (userID string, householdID *string, err error) {
	err = tx.QueryRow(ctx, "SELECT user_id FROM accounts WHERE id = $1", accountID).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, nil // the write itself answers for a missing account
	}
	if err != nil {
		return "", nil, fmt.Errorf("failed to read account owner: %w", err)
	}
	householdID, err = lockSharing(ctx, tx, userID)
	return userID, householdID, err
}

// checkSharing refuses, with ErrConstraint, a state in which a shared portfolio
// of userID would show the household more than it holds or count money twice.
// The refusal names the user's own account; of the other member's it says only
// that it is in a portfolio they share, which the user may see.
//
// marking also refuses while an account in the shared portfolios cannot be read:
// it may be the same one. Other writes let that pass, or one broken row would
// stop every member from editing their accounts.
func (s *PortfolioStore) checkSharing(ctx context.Context, tx pgx.Tx, userID string, householdID *string, marking bool) error {
	if householdID == nil {
		return nil
	}
	var name string
	err := tx.QueryRow(ctx, `
		SELECT a.name
		FROM holdings h
		JOIN accounts a ON a.id = h.account_id
		JOIN portfolios hp ON hp.id = h.portfolio_id
		LEFT JOIN portfolios ap ON ap.id = a.portfolio_id
		WHERE a.user_id = $1 AND h.portfolio_id IS DISTINCT FROM a.portfolio_id
		  AND (hp.household_id IS NOT NULL OR ap.household_id IS NOT NULL)
		ORDER BY a.name LIMIT 1`, userID).Scan(&name)
	switch {
	case err == nil:
		return fmt.Errorf("%w: account %q has positions in different portfolios, and one of those is shared: "+
			"the ledger of the account would show them all", store.ErrConstraint, name)
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("failed to check positions of shared accounts: %w", err)
	}

	mine, theirs := map[string]string{}, map[string]bool{}
	rows, err := tx.Query(ctx, `
		SELECT `+prefixedAccountColumns("a")+`
		FROM accounts a JOIN portfolios p ON p.id = a.portfolio_id
		WHERE p.household_id = $1
		ORDER BY a.id`, *householdID)
	if err != nil {
		return fmt.Errorf("failed to read shared accounts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		a, err := s.scanAccount(rows)
		if marking && errors.Is(err, store.ErrUnreadable) {
			return fmt.Errorf("%w: an account in the shared portfolios cannot be read, so it may be one of yours", store.ErrConstraint)
		}
		if s.skipAndLogUnreadable(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to scan shared account: %w", err)
		}
		addIdentities(a, userID, mine, theirs)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to iterate shared accounts: %w", err)
	}
	for identity, account := range mine {
		if theirs[identity] {
			return fmt.Errorf("%w: account %q is already in a portfolio another member shares, so its money would count twice",
				store.ErrConstraint, account)
		}
	}
	return nil
}

func addIdentities(a *entity.Account, userID string, mine map[string]string, theirs map[string]bool) {
	for _, identity := range a.SourceIdentities() {
		if a.UserID == userID {
			mine[identity] = a.Name
		} else {
			theirs[identity] = true
		}
	}
}
