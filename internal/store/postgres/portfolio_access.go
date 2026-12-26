package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/marks"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The order of locks. What gives access (a code made or taken) or moves a position
// between portfolios takes the owner's row in users first (lockOwner), then the
// account, then the portfolio. What changes or ends access takes the portfolio
// alone (lockPortfolio). portfolio_access is read and written only after that. So accepting a code and
// withdrawing access go one after the other, and both orders end without
// access: a code accepted first leaves a row the withdrawal deletes, and a
// withdrawal that comes first deletes the code, which the acceptance looks for
// again once it has the lock.

// errNoInvitation is one answer for a code that is unknown, used or expired.
var errNoInvitation = fmt.Errorf("%w: invitation", store.ErrNotFound)

// PortfolioAccess returns who has access to a portfolio of ownerID, by when they
// took it up, and its open code. One that is not theirs reads as missing.
func (s *PortfolioStore) PortfolioAccess(ctx context.Context, ownerID, portfolioID string) ([]entity.PortfolioGuest, *entity.PortfolioInvitation, error) {
	if !isValidUUID(ownerID) || !isValidUUID(portfolioID) {
		return nil, nil, fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.name, x.level, x.user_id, COALESCE(u.name, ''), x.accepted_at, x.expires_at
		FROM portfolios p
		LEFT JOIN portfolio_access x ON x.portfolio_id = p.id
		LEFT JOIN users u ON u.id = x.user_id
		WHERE p.id = $1 AND p.user_id = $2
		ORDER BY x.accepted_at, x.id`, portfolioID, ownerID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read portfolio access: %w", err)
	}
	defer rows.Close()
	var (
		found  bool
		guests []entity.PortfolioGuest
		open   *entity.PortfolioInvitation
	)
	for rows.Next() {
		var (
			portfolioName, userName string
			level, userID           *string
			acceptedAt, expiresAt   *time.Time
		)
		if err := rows.Scan(&portfolioName, &level, &userID, &userName, &acceptedAt, &expiresAt); err != nil {
			return nil, nil, fmt.Errorf("failed to scan portfolio access: %w", err)
		}
		found = true
		switch {
		case level == nil: // no access given to anybody
		case userID == nil:
			open = &entity.PortfolioInvitation{PortfolioName: portfolioName, Level: entity.AccessLevel(*level), ExpiresAt: *expiresAt}
		default:
			guests = append(guests, entity.PortfolioGuest{UserID: *userID, Name: userName, Level: entity.AccessLevel(*level), AcceptedAt: *acceptedAt})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("failed to iterate portfolio access: %w", err)
	}
	if !found {
		return nil, nil, errNoPortfolio(portfolioID)
	}
	return guests, open, nil
}

func errNoPortfolio(id string) error {
	return fmt.Errorf("%w: portfolio with ID %s", store.ErrNotFound, id)
}

// InviteToPortfolio records the one open code of a portfolio of ownerID, in place
// of an earlier one. It is refused with ErrConstraint, naming the account, while one
// that touches the portfolio is split: see splitAccount.
func (s *PortfolioStore) InviteToPortfolio(ctx context.Context, ownerID, portfolioID string, level entity.AccessLevel, codeHash [sha256.Size]byte, expiresAt time.Time) error {
	if !isValidUUID(ownerID) || !isValidUUID(portfolioID) {
		return fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	if !level.Valid() {
		return fmt.Errorf("%w: unknown access level %q", store.ErrInvalidArgument, level)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("failed to generate ID: %w", err)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockOwner(ctx, tx, ownerID); err != nil {
			return err
		}
		if err := lockPortfolio(ctx, tx, portfolioID, ownerID); err != nil {
			return err
		}
		name, err := splitAccountOf(ctx, tx, portfolioID)
		if err != nil {
			return err
		}
		if name != "" {
			return errSplitAccount(name)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO portfolio_access (id, portfolio_id, owner_id, level, code_hash, expires_at, created_at)
			VALUES ($1, $2, $6, $3, $4, $5, NOW())
			ON CONFLICT (portfolio_id) WHERE user_id IS NULL DO UPDATE
			SET level = EXCLUDED.level, code_hash = EXCLUDED.code_hash, expires_at = EXCLUDED.expires_at, created_at = EXCLUDED.created_at`,
			id.String(), portfolioID, string(level), codeHash[:], expiresAt, ownerID); err != nil {
			if cerr := constraintErrorf(err, "%v", err); cerr != nil {
				return cerr
			}
			return fmt.Errorf("failed to record invitation: %w", err)
		}
		return nil
	})
}

// WithdrawPortfolioInvitation closes the open code of a portfolio of ownerID;
// none being open is not an error.
func (s *PortfolioStore) WithdrawPortfolioInvitation(ctx context.Context, ownerID, portfolioID string) error {
	if !isValidUUID(ownerID) || !isValidUUID(portfolioID) {
		return fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockPortfolio(ctx, tx, portfolioID, ownerID); err != nil {
			return err
		}
		return closeInvitation(ctx, tx, portfolioID)
	})
}

func closeInvitation(ctx context.Context, tx pgx.Tx, portfolioID string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM portfolio_access WHERE portfolio_id = $1 AND user_id IS NULL", portfolioID); err != nil {
		return fmt.Errorf("failed to close invitation: %w", err)
	}
	return nil
}

// InvitedPortfolio is what an unexpired code opens. It uses nothing up.
func (s *PortfolioStore) InvitedPortfolio(ctx context.Context, codeHash [sha256.Size]byte, now time.Time) (*entity.PortfolioInvitation, error) {
	var out entity.PortfolioInvitation
	err := s.pool.QueryRow(ctx, `
		SELECT p.name, u.name, x.level, x.expires_at
		FROM portfolio_access x JOIN portfolios p ON p.id = x.portfolio_id JOIN users u ON u.id = p.user_id
		WHERE x.code_hash = $1 AND x.expires_at > $2`, codeHash[:], now).
		Scan(&out.PortfolioName, &out.OwnerName, &out.Level, &out.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoInvitation
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read invitation: %w", err)
	}
	return &out, nil
}

// AcceptPortfolioInvitation uses up an unexpired code: its row becomes userID's.
// Refused with ErrConstraint, the code staying open: the owner, somebody who has
// access already, and anybody while an account of the portfolio is split, which
// may have come about since the code was made.
func (s *PortfolioStore) AcceptPortfolioInvitation(ctx context.Context, userID string, codeHash [sha256.Size]byte, now time.Time) (string, error) {
	if !isValidUUID(userID) {
		return "", fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	var portfolioID string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Whose locks to take. The code is looked at again under them.
		var ownerID string
		err := tx.QueryRow(ctx, "SELECT portfolio_id, owner_id FROM portfolio_access WHERE code_hash = $1", codeHash[:]).Scan(&portfolioID, &ownerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoInvitation
		}
		if err != nil {
			return fmt.Errorf("failed to read invitation: %w", err)
		}
		if err := lockOwner(ctx, tx, ownerID); err != nil {
			return err
		}
		if err := lockPortfolio(ctx, tx, portfolioID, ownerID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errNoInvitation
			}
			return err
		}
		var open, has bool
		err = tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM portfolio_access WHERE code_hash = $1 AND expires_at > $2),
			       EXISTS (SELECT 1 FROM portfolio_access WHERE portfolio_id = $3 AND user_id = $4)`,
			codeHash[:], now, portfolioID, userID).Scan(&open, &has)
		if err != nil {
			return fmt.Errorf("failed to read invitation: %w", err)
		}
		switch {
		case !open:
			return errNoInvitation
		case ownerID == userID:
			return fmt.Errorf("%w: the portfolio is your own", store.ErrConstraint)
		case has:
			return fmt.Errorf("%w: you have access to this portfolio already; its owner changes the level", store.ErrConstraint)
		}
		split, err := splitAccountOf(ctx, tx, portfolioID)
		if err != nil {
			return err
		}
		if split != "" {
			// The account may lie in another portfolio, which is the owner's to know.
			return fmt.Errorf("%w: access to this portfolio cannot be given now; ask its owner to make a new code, which says why", store.ErrConstraint)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE portfolio_access SET user_id = $2, accepted_at = NOW(), code_hash = NULL, expires_at = NULL
			WHERE code_hash = $1`, codeHash[:], userID); err != nil {
			if cerr := constraintErrorf(err, "%v", err); cerr != nil {
				return cerr
			}
			return fmt.Errorf("failed to give access: %w", err)
		}
		return nil
	})
	return portfolioID, err
}

// SetPortfolioAccessLevel changes the level of somebody who has access to a
// portfolio of ownerID.
func (s *PortfolioStore) SetPortfolioAccessLevel(ctx context.Context, ownerID, portfolioID, userID string, level entity.AccessLevel) error {
	if !isValidUUID(ownerID) || !isValidUUID(portfolioID) || !isValidUUID(userID) {
		return fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	if !level.Valid() {
		return fmt.Errorf("%w: unknown access level %q", store.ErrInvalidArgument, level)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockPortfolio(ctx, tx, portfolioID, ownerID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "UPDATE portfolio_access SET level = $3 WHERE portfolio_id = $1 AND user_id = $2", portfolioID, userID, string(level))
		if err != nil {
			return fmt.Errorf("failed to change access: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return errNoPortfolio(portfolioID)
		}
		return nil
	})
}

// RevokePortfolioAccess takes away userID's access to a portfolio of ownerID.
func (s *PortfolioStore) RevokePortfolioAccess(ctx context.Context, ownerID, portfolioID, userID string) error {
	if !isValidUUID(ownerID) || !isValidUUID(portfolioID) || !isValidUUID(userID) {
		return fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	return s.endAccess(ctx, portfolioID, ownerID, userID)
}

// GiveUpPortfolioAccess is RevokePortfolioAccess by the person themselves.
func (s *PortfolioStore) GiveUpPortfolioAccess(ctx context.Context, userID, portfolioID string) error {
	if !isValidUUID(userID) || !isValidUUID(portfolioID) {
		return fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	return s.endAccess(ctx, portfolioID, "", userID)
}

// endAccess removes a person's row and closes the open code with it: the one who
// goes may know the code, and must not come back by it. An empty ownerID is not
// checked.
func (s *PortfolioStore) endAccess(ctx context.Context, portfolioID, ownerID, userID string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockPortfolio(ctx, tx, portfolioID, ownerID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "DELETE FROM portfolio_access WHERE portfolio_id = $1 AND user_id = $2", portfolioID, userID)
		if err != nil {
			return fmt.Errorf("failed to end access: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return errNoPortfolio(portfolioID)
		}
		return closeInvitation(ctx, tx, portfolioID)
	})
}

// lockPortfolio makes the changes of one portfolio's access wait for each other.
// A portfolio that is not ownerID's reads as missing; an empty ownerID is not
// checked. NO KEY, so that a position being written does not wait.
func lockPortfolio(ctx context.Context, tx pgx.Tx, portfolioID, ownerID string) error {
	err := tx.QueryRow(ctx, "SELECT id FROM portfolios WHERE id = $1 AND ($2 = '' OR user_id::text = $2) FOR NO KEY UPDATE",
		portfolioID, ownerID).Scan(new(string))
	if errors.Is(err, pgx.ErrNoRows) {
		return errNoPortfolio(portfolioID)
	}
	if err != nil {
		return fmt.Errorf("failed to lock portfolio: %w", err)
	}
	return nil
}

// SharedPortfolio returns a portfolio of somebody else userID has access to, with
// the level. Any other, their own included, is ErrNotFound.
func (s *PortfolioStore) SharedPortfolio(ctx context.Context, userID, portfolioID string) (*entity.Portfolio, error) {
	if !isValidUUID(userID) || !isValidUUID(portfolioID) {
		return nil, fmt.Errorf("%w: invalid ID format", store.ErrInvalidArgument)
	}
	var level entity.AccessLevel
	var since time.Time
	var ownerName string
	err := s.pool.QueryRow(ctx, `
		SELECT x.level, x.accepted_at, u.name FROM portfolio_access x JOIN users u ON u.id = x.owner_id
		WHERE x.portfolio_id = $1 AND x.user_id = $2`, portfolioID, userID).Scan(&level, &since, &ownerName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoPortfolio(portfolioID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read portfolio access: %w", err)
	}
	p, err := s.GetPortfolio(ctx, portfolioID)
	if err != nil {
		return nil, err
	}
	p.Access, p.AccessSince, p.OwnerName = level, since, ownerName
	return p, nil
}

// SharedAccount says through which portfolio an account of somebody else is open
// to userID, nil when it is not. It reads no account data, so an account that
// cannot be decrypted still has a ledger to show.
func (s *PortfolioStore) SharedAccount(ctx context.Context, userID, accountID string) (*entity.SharedAccount, error) {
	if !isValidUUID(userID) || !isValidUUID(accountID) {
		return nil, nil // a malformed id is answered by the read that follows
	}
	var out entity.SharedAccount
	err := s.pool.QueryRow(ctx, `
		SELECT a.user_id, x.portfolio_id, x.level
		FROM accounts a JOIN portfolio_access x ON x.portfolio_id = a.portfolio_id
		WHERE a.id = $1 AND x.user_id = $2 AND a.user_id <> $2`, accountID, userID).Scan(&out.OwnerID, &out.PortfolioID, &out.Level)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read shared account: %w", err)
	}
	return &out, nil
}

// AccountsOpenBothWays returns the accounts in portfolios of other people userID
// has access to, where the owner has access to a portfolio of userID too, and
// whether some of them could not be read.
func (s *PortfolioStore) AccountsOpenBothWays(ctx context.Context, userID string) (accounts []*entity.Account, partial bool, err error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM accounts
		WHERE portfolio_id IN (SELECT portfolio_id FROM portfolio_access WHERE user_id = $1
			AND owner_id IN (SELECT user_id FROM portfolio_access WHERE owner_id = $1))
		ORDER BY id`, accountColumns), userID)
	if err != nil {
		return nil, false, fmt.Errorf("failed to list shared accounts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		a, err := s.scanAccount(rows)
		var unreadable *unreadableAccountError
		if errors.As(err, &unreadable) {
			partial = true
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("failed to scan account: %w", err)
		}
		accounts = append(accounts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("failed to iterate shared accounts: %w", err)
	}
	return accounts, partial, nil
}

// CategoriesUsedIn is the ids of the categories spending in the portfolio is
// classified under.
func (s *PortfolioStore) CategoriesUsedIn(ctx context.Context, portfolioID string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT e.category_id::text FROM ledger_events e JOIN accounts a ON a.id = e.account_id
		WHERE a.portfolio_id = $1 AND e.category_id IS NOT NULL`, portfolioID)
	if err != nil {
		return nil, fmt.Errorf("failed to list used categories: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("failed to list used categories: %w", err)
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// lockOwner makes giving access and moving positions of one owner wait for each
// other: each looks at what the other writes. NO KEY, so the foreign keys of
// unrelated inserts do not wait. Taken before any account or portfolio.
func lockOwner(ctx context.Context, tx pgx.Tx, userID string) error {
	if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE", userID); err != nil {
		return fmt.Errorf("failed to lock user: %w", err)
	}
	return nil
}

func lockAccountOwner(ctx context.Context, tx pgx.Tx, accountID string) error {
	var userID string
	err := tx.QueryRow(ctx, "SELECT user_id FROM accounts WHERE id = $1", accountID).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the write itself answers for a missing account
	}
	if err != nil {
		return fmt.Errorf("failed to read account owner: %w", err)
	}
	return lockOwner(ctx, tx, userID)
}

// splitAccount is the condition on a holding h and its account a under which the
// ledger, which follows the account, shows the moves of a position that lies in
// another portfolio (ADR-015, decision 8). A position that names no portfolio is
// in its account's, as ListHoldings reads it; an empty one is not there.
const splitAccount = "h.amount <> 0 AND h.portfolio_id IS NOT NULL AND h.portfolio_id IS DISTINCT FROM a.portfolio_id"

// splitIsSeen is the condition on the same rows that somebody else may see one of
// the two portfolios. A code still open counts as access given.
const splitIsSeen = `EXISTS (SELECT 1 FROM portfolio_access x
	WHERE x.portfolio_id IN (h.portfolio_id, a.portfolio_id) AND (x.user_id IS NOT NULL OR x.expires_at > NOW()))`

// joinSplitPosition puts a position a sync or an import has filled where it was
// into its account's portfolio, if it would otherwise split the account in
// somebody's sight. Those writes cannot be refused, and a new position goes there
// anyway. One from a portfolio that counts nowhere for its owner is left out of the
// sums there, as if by hand, also when a verdict or a provider keeps it out already:
// theirs is lifted with its reason. The move is not the owner's, so it must not add
// to what they have.
//
// It can take away: moved into a portfolio that does not count where its own did, in
// the total, the runway or both, a position is gone from that sum and in no count of
// what was left out of it. The log says so, but for one that is excluded and so was
// in none.
//
// When the owner's marks cannot be read, after a rollback say, the sync goes on and
// the position is left out: an answer counts what it left out, while one put into
// the sums by mistake would be in the owner's and in every guest's without a word.
//
// shortcut: a position has one flag and a portfolio two marks, so one from a
// portfolio marked for the total or the runway alone counts wherever its new one
// does; give positions marks of their own if that is ever noticed.
func (t *holdingTx) joinSplitPosition(ctx context.Context, holdingID string) error {
	var ownerID, wasIn, goesTo string
	var wasExcluded, goesToExcluded, keptOut bool
	err := t.tx.QueryRow(ctx, `
		SELECT was.user_id, was.id, was.excluded_from_totals, COALESCE(goes.id::text, ''), COALESCE(goes.excluded_from_totals, false), h.excluded
		FROM holdings h JOIN accounts a ON a.id = h.account_id JOIN portfolios was ON was.id = h.portfolio_id
		LEFT JOIN portfolios goes ON goes.id = a.portfolio_id
		WHERE h.id = $1 AND `+splitAccount+` AND `+splitIsSeen, holdingID).Scan(&ownerID, &wasIn, &wasExcluded, &goesTo, &goesToExcluded, &keptOut)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to check position: %w", err)
	}
	from, err := ownerMark(ctx, t.tx, ownerID, wasIn, wasExcluded)
	if errors.Is(err, errUnreadableMarks) {
		t.log.WarnContext(ctx, "position left out of the sums: the owner's portfolio marks cannot be read",
			"holding_id", holdingID, "portfolio_id", wasIn, "error", err)
	} else if err != nil {
		return err
	}
	if from.Counted() && !keptOut && goesTo != "" { // what is in no portfolio always counts
		to, err := ownerMark(ctx, t.tx, ownerID, goesTo, goesToExcluded)
		if err != nil {
			return err
		}
		leftTotal, leftRunway := from.InTotal && !to.InTotal, from.InRunway && !to.InRunway
		if leftTotal || leftRunway {
			t.log.WarnContext(ctx, "position left the owner's sums: its account is in a portfolio that does not count there",
				"holding_id", holdingID, "from_portfolio_id", wasIn, "portfolio_id", goesTo, "left_total", leftTotal, "left_runway", leftRunway)
		}
	}
	_, err = t.tx.Exec(ctx, `
		UPDATE holdings h SET portfolio_id = a.portfolio_id,
			excluded = h.excluded OR $2,
			excluded_source = CASE WHEN $2 THEN $3 ELSE h.excluded_source END
		FROM accounts a WHERE h.id = $1 AND a.id = h.account_id`,
		holdingID, !from.Counted(), string(entity.ExcludedByUser))
	if err != nil {
		return fmt.Errorf("failed to place position: %w", err)
	}
	return nil
}

// errUnreadableMarks is a stored setting this version cannot read.
var errUnreadableMarks = errors.New("portfolio marks cannot be read")

// ownerMark is where a portfolio of the user's own counts for them: nowhere beside
// errUnreadableMarks.
//
// shortcut: a setting of another domain, as in UpdatePortfolio.
func ownerMark(ctx context.Context, tx pgx.Tx, userID, portfolioID string, excluded bool) (marks.Mark, error) {
	var raw []byte
	err := tx.QueryRow(ctx, "SELECT value FROM user_settings WHERE user_id = $1 AND key = $2", userID, marks.SettingKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return marks.Marks(nil).Own(portfolioID, excluded), nil
	}
	if err != nil {
		return marks.Mark{}, fmt.Errorf("failed to read portfolio marks: %w", err)
	}
	stored, err := marks.Parse(raw)
	if err != nil {
		return marks.Mark{}, fmt.Errorf("%w: %w", errUnreadableMarks, err)
	}
	return stored.Own(portfolioID, excluded), nil
}

// UncountedPortfolios is the user's own portfolios that count nowhere for them:
// what is in those is not money they have. None when their marks cannot be read:
// a market is then weighed against everything they hold, which leaves a position
// out and says so, where the other way round would value one no market can take.
func (s *PortfolioStore) UncountedPortfolios(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT p.id, p.excluded_from_totals, u.value
		FROM portfolios p LEFT JOIN user_settings u ON u.user_id = p.user_id AND u.key = $2
		WHERE p.user_id = $1`, userID, marks.SettingKey)
	if err != nil {
		return nil, fmt.Errorf("failed to list portfolios that count: %w", err)
	}
	defer rows.Close()
	out := []string{}
	var stored marks.Marks
	for first := true; rows.Next(); first = false {
		var id string
		var excluded bool
		var raw []byte
		if err := rows.Scan(&id, &excluded, &raw); err != nil {
			return nil, fmt.Errorf("failed to scan portfolio that counts: %w", err)
		}
		if first && raw != nil { // the same on every row
			if stored, err = marks.Parse(raw); err != nil {
				s.log.WarnContext(ctx, "markets are weighed against all a user holds: their portfolio marks cannot be read",
					"user_id", userID, "error", err)
				return []string{}, nil
			}
		}
		if !stored.Own(id, excluded).Counted() {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// splitAccountOf names a split account that is in the portfolio or has a position
// there; "" when there is none. Called under lockOwner.
func splitAccountOf(ctx context.Context, tx pgx.Tx, portfolioID string) (string, error) {
	return oneSplitAccount(tx.QueryRow(ctx, `
		SELECT a.name FROM holdings h JOIN accounts a ON a.id = h.account_id
		WHERE `+splitAccount+` AND $1 IN (h.portfolio_id, a.portfolio_id)
		ORDER BY a.name LIMIT 1`, portfolioID))
}

func oneSplitAccount(row pgx.Row) (name string, err error) {
	err = row.Scan(&name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("failed to check positions: %w", err)
	}
	return name, nil
}

// refuseSplitAccount refuses, with ErrConstraint, to leave an account split when
// somebody else may see one of its portfolios. Called after the write, in its
// transaction and under lockOwner.
func refuseSplitAccount(ctx context.Context, tx pgx.Tx, accountID string) error {
	name, err := oneSplitAccount(tx.QueryRow(ctx, `
		SELECT a.name FROM holdings h JOIN accounts a ON a.id = h.account_id
		WHERE a.id = $1 AND `+splitAccount+` AND `+splitIsSeen+`
		LIMIT 1`, accountID))
	if err != nil {
		return err
	}
	if name != "" {
		return errSplitAccount(name)
	}
	return nil
}

func errSplitAccount(name string) error {
	return fmt.Errorf("%w: account %q has positions in different portfolios, so its ledger would show "+
		"somebody with access to one of them the moves of the other", store.ErrConstraint, name)
}
