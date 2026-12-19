package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// CreateExpenseCategory writes one expense category: a top level (no parent) or
// a subcategory of an existing top level. The unique indexes refuse a repeated
// name under the same owner and parent.
func (s *PortfolioStore) CreateExpenseCategory(ctx context.Context, c *entity.ExpenseCategory) (*entity.ExpenseCategory, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: expense category is required", store.ErrInvalidArgument)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	if c.UserID != "" && !isValidUUID(c.UserID) {
		return nil, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	if c.ParentID != "" && !isValidUUID(c.ParentID) {
		return nil, fmt.Errorf("%w: invalid parent ID format", store.ErrInvalidArgument)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	c.ID = id.String()

	err = s.pool.QueryRow(ctx, `
		INSERT INTO expense_categories (id, user_id, parent_id, name, created_at, updated_at)
		VALUES ($1, $2, $3, $4, NOW(), NOW())
		RETURNING created_at, updated_at`,
		c.ID, nullableString(c.UserID), nullableString(c.ParentID), c.Name,
	).Scan(&c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
			return nil, fmt.Errorf("%w: expense category %q", store.ErrAlreadyExists, c.Name)
		}
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create expense category: %w", err)
	}
	return c, nil
}

// GetExpenseCategory reads one category by id.
func (s *PortfolioStore) GetExpenseCategory(ctx context.Context, id string) (*entity.ExpenseCategory, error) {
	if !isValidUUID(id) {
		return nil, fmt.Errorf("%w: invalid category ID format", store.ErrInvalidArgument)
	}
	c, err := scanExpenseCategory(s.pool.QueryRow(ctx, `
		SELECT id, user_id, parent_id, name, created_at, updated_at
		FROM expense_categories WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: expense category %s", store.ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get expense category: %w", err)
	}
	return c, nil
}

// ListExpenseCategories returns the system categories and the user's own,
// top-level rows (no parent) before subcategories, and each of those two groups
// by name. It does not group a subcategory under its parent: the reader does
// that from parent_id.
func (s *PortfolioStore) ListExpenseCategories(ctx context.Context, userID string) ([]*entity.ExpenseCategory, error) {
	if userID != "" && !isValidUUID(userID) {
		return nil, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, parent_id, name, created_at, updated_at
		FROM expense_categories
		WHERE user_id IS NULL OR user_id = $1
		ORDER BY parent_id NULLS FIRST, name, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to list expense categories: %w", err)
	}
	defer rows.Close()

	var out []*entity.ExpenseCategory
	for rows.Next() {
		c, err := scanExpenseCategory(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan expense category: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate expense categories: %w", err)
	}
	return out, nil
}

// scanExpenseCategory scans one category row. The package's rowScanner (see
// marketdata.go) accepts a pgx.Row or pgx.Rows.
func scanExpenseCategory(row rowScanner) (*entity.ExpenseCategory, error) {
	c := &entity.ExpenseCategory{}
	var userID, parentID *string
	if err := row.Scan(&c.ID, &userID, &parentID, &c.Name, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	if userID != nil {
		c.UserID = *userID
	}
	if parentID != nil {
		c.ParentID = *parentID
	}
	return c, nil
}
