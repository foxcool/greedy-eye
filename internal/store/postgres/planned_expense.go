package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const plannedExpenseColumns = `id, user_id, planned_on, amount, currency_asset_id, category_id, note, created_at, updated_at`

// CreatePlannedExpense writes one plan. That the category is one the owner may
// name is the caller's check: the foreign key only says it exists.
func (s *PortfolioStore) CreatePlannedExpense(ctx context.Context, p *entity.PlannedExpense) (*entity.PlannedExpense, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	created, err := scanPlannedExpense(s.pool.QueryRow(ctx, `
		INSERT INTO planned_expenses (`+plannedExpenseColumns+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW(), NOW())
		RETURNING `+plannedExpenseColumns,
		id.String(), p.UserID, p.Date, p.Amount, p.CurrencyAssetID, p.CategoryID, p.Note))
	return created, plannedExpenseError("create", id.String(), err)
}

// GetPlannedExpense reads one plan of the user.
func (s *PortfolioStore) GetPlannedExpense(ctx context.Context, userID, id string) (*entity.PlannedExpense, error) {
	if !isValidUUID(id) {
		return nil, fmt.Errorf("%w: invalid planned expense ID format", store.ErrInvalidArgument)
	}
	p, err := scanPlannedExpense(s.pool.QueryRow(ctx, `
		SELECT `+plannedExpenseColumns+` FROM planned_expenses WHERE id = $1 AND user_id = $2`, id, userID))
	return p, plannedExpenseError("get", id, err)
}

// UpdatePlannedExpense writes the named fields only, so two updates of different
// fields do not undo each other.
func (s *PortfolioStore) UpdatePlannedExpense(ctx context.Context, p *entity.PlannedExpense, fields []string) (*entity.PlannedExpense, error) {
	if !isValidUUID(p.ID) {
		return nil, fmt.Errorf("%w: invalid planned expense ID format", store.ErrInvalidArgument)
	}
	updated, err := scanPlannedExpense(s.pool.QueryRow(ctx, `
		UPDATE planned_expenses SET
			planned_on        = CASE WHEN 'date' = ANY($3::text[]) THEN $4::date ELSE planned_on END,
			amount            = CASE WHEN 'amount' = ANY($3::text[]) THEN $5::numeric ELSE amount END,
			currency_asset_id = CASE WHEN 'currency_asset_id' = ANY($3::text[]) THEN $6::uuid ELSE currency_asset_id END,
			category_id       = CASE WHEN 'category_id' = ANY($3::text[]) THEN $7::uuid ELSE category_id END,
			note              = CASE WHEN 'note' = ANY($3::text[]) THEN $8::text ELSE note END,
			updated_at        = NOW()
		WHERE id = $1 AND user_id = $2
		RETURNING `+plannedExpenseColumns,
		p.ID, p.UserID, fields, p.Date, p.Amount, nullableString(p.CurrencyAssetID), nullableString(p.CategoryID), p.Note))
	return updated, plannedExpenseError("update", p.ID, err)
}

// DeletePlannedExpense removes one plan of the user.
func (s *PortfolioStore) DeletePlannedExpense(ctx context.Context, userID, id string) error {
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid planned expense ID format", store.ErrInvalidArgument)
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM planned_expenses WHERE id = $1 AND user_id = $2`, id, userID)
	if err == nil && tag.RowsAffected() == 0 {
		err = pgx.ErrNoRows
	}
	return plannedExpenseError("delete", id, err)
}

// ListPlannedExpenses returns every plan of the user, by date.
func (s *PortfolioStore) ListPlannedExpenses(ctx context.Context, userID string) ([]*entity.PlannedExpense, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+plannedExpenseColumns+` FROM planned_expenses WHERE user_id = $1 ORDER BY planned_on, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to list planned expenses: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*entity.PlannedExpense, error) {
		return scanPlannedExpense(row)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan planned expenses: %w", err)
	}
	return out, nil
}

// plannedExpenseError names a failure. The missing row reads the same whether
// the plan does not exist or is another user's.
func plannedExpenseError(what, id string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: planned expense %s", store.ErrNotFound, id)
	}
	if cerr := constraintErrorf(err, "%s planned expense: %v", what, err); cerr != nil {
		return cerr
	}
	return fmt.Errorf("failed to %s planned expense: %w", what, err)
}

func scanPlannedExpense(row rowScanner) (*entity.PlannedExpense, error) {
	p := &entity.PlannedExpense{}
	if err := row.Scan(&p.ID, &p.UserID, &p.Date, &p.Amount, &p.CurrencyAssetID, &p.CategoryID, &p.Note,
		&p.CreatedAt, &p.UpdatedAt); err != nil {
		return nil, err
	}
	return p, nil
}
