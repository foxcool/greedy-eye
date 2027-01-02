package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/foxcool/greedy-eye/internal/entity"
	userservice "github.com/foxcool/greedy-eye/internal/service/user"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// UserStore implements user.Store using PostgreSQL.
type UserStore struct {
	pool *pgxpool.Pool
}

// Compile-time interface implementation check.
var _ userservice.Store = (*UserStore)(nil)

func NewUserStore(pool *pgxpool.Pool) *UserStore {
	return &UserStore{pool: pool}
}

// GetOrCreate returns an existing user by id or creates a new one using email as the name default.
//
// An empty email is stored as NULL: users.email is UNIQUE, so a second
// email-less user would collide on the empty string but not on NULL.
// entity.User.Email stays a plain string — every read maps NULL back to empty
// with COALESCE, so no caller has to know about the distinction.
//
// The first requests of a new user come several at once. The insert gives way to a
// row that conflicts on any index: with (id) alone, the loser of the race failed on
// the email the winner had just written. The row is then read by id and by nothing
// else. The auth service decides who a person is, and an email held under another
// id is another user, whose row is never the answer.
func (s *UserStore) GetOrCreate(ctx context.Context, id string, email string) (*entity.User, error) {
	if !isValidUUID(id) {
		return nil, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO users (id, email, name, preferences, created_at, updated_at)
		VALUES ($1, NULLIF($2::varchar, ''), $2, '{}', NOW(), NOW())
		ON CONFLICT DO NOTHING`,
		id, email,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to upsert user: %w", err)
	}

	var u entity.User
	err = s.pool.QueryRow(ctx, `
		SELECT id, COALESCE(email, ''), name, preferences, created_at, updated_at
		FROM users WHERE id = $1`, id,
	).Scan(&u.ID, &u.Email, &u.Name, &u.Preferences, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notCreated(ctx, id, email)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user after upsert: %w", err)
	}

	return &u, nil
}

// notCreated says why GetOrCreate left no row for id. The email is looked up, not
// assumed: the refusal is final for the person, and a row deleted in between is not.
func (s *UserStore) notCreated(ctx context.Context, id, email string) error {
	var taken bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE email = $1 AND id <> $2)`,
		email, id).Scan(&taken)
	if err != nil {
		return fmt.Errorf("failed to look up why user %s was not created: %w", id, err)
	}
	if taken {
		return fmt.Errorf("user %s cannot be created: %w", id, store.ErrEmailTaken)
	}
	return fmt.Errorf("user %s has no row after upsert", id)
}

func (s *UserStore) CreateUser(ctx context.Context, u *entity.User) (*entity.User, error) {
	if u == nil {
		return nil, fmt.Errorf("%w: user is required", store.ErrInvalidArgument)
	}
	if u.Email == "" {
		return nil, fmt.Errorf("%w: email is required", store.ErrInvalidArgument)
	}
	if u.Name == "" {
		return nil, fmt.Errorf("%w: name is required", store.ErrInvalidArgument)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	u.ID = id.String()

	prefsJSON := u.Preferences
	if prefsJSON == nil {
		prefsJSON = json.RawMessage("{}")
	}

	query := `
		INSERT INTO users (id, email, name, preferences, created_at, updated_at)
		VALUES ($1, $2, $3, $4, NOW(), NOW())
		RETURNING created_at, updated_at`

	err = s.pool.QueryRow(ctx, query,
		u.ID,
		u.Email,
		u.Name,
		prefsJSON,
	).Scan(&u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if cerr := constraintErrorf(err, "user with this email already exists"); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create user: %w", err)
	}

	return u, nil
}

func (s *UserStore) GetUser(ctx context.Context, id string) (*entity.User, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: user ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return nil, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}

	var u entity.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, COALESCE(email, ''), name, preferences, created_at, updated_at
		FROM users WHERE id = $1`, id,
	).Scan(&u.ID, &u.Email, &u.Name, &u.Preferences, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: user with ID %s", store.ErrNotFound, id)
		}
		return nil, fmt.Errorf("failed to get user: %w", err)
	}

	return &u, nil
}

func (s *UserStore) GetUserByEmail(ctx context.Context, email string) (*entity.User, error) {
	if email == "" {
		return nil, fmt.Errorf("%w: email is required", store.ErrInvalidArgument)
	}

	var u entity.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, COALESCE(email, ''), name, preferences, created_at, updated_at
		FROM users WHERE email = $1`, email,
	).Scan(&u.ID, &u.Email, &u.Name, &u.Preferences, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: user with email %s", store.ErrNotFound, email)
		}
		return nil, fmt.Errorf("failed to get user: %w", err)
	}

	return &u, nil
}

func (s *UserStore) UpdateUser(ctx context.Context, u *entity.User, fields []string) (*entity.User, error) {
	if u == nil || u.ID == "" {
		return nil, fmt.Errorf("%w: user with ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(u.ID) {
		return nil, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}

	setClauses := []string{"updated_at = NOW()"}
	args := []any{u.ID}
	argIdx := 2

	for _, field := range fields {
		switch field {
		case "email":
			setClauses = append(setClauses, fmt.Sprintf("email = NULLIF($%d::varchar, '')", argIdx))
			args = append(args, u.Email)
			argIdx++
		case "name":
			setClauses = append(setClauses, fmt.Sprintf("name = $%d", argIdx))
			args = append(args, u.Name)
			argIdx++
		case "preferences":
			setClauses = append(setClauses, fmt.Sprintf("preferences = $%d", argIdx))
			args = append(args, u.Preferences)
			argIdx++
		}
	}

	query := fmt.Sprintf(`
		UPDATE users SET %s
		WHERE id = $1
		RETURNING id, COALESCE(email, ''), name, preferences, created_at, updated_at`,
		strings.Join(setClauses, ", "))

	var result entity.User
	err := s.pool.QueryRow(ctx, query, args...).Scan(
		&result.ID, &result.Email, &result.Name, &result.Preferences, &result.CreatedAt, &result.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: user with ID %s", store.ErrNotFound, u.ID)
		}
		if cerr := constraintErrorf(err, "email already exists"); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to update user: %w", err)
	}

	return &result, nil
}

func (s *UserStore) DeleteUser(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: user ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}

	result, err := s.pool.Exec(ctx, "DELETE FROM users WHERE id = $1", id)
	if err != nil {
		if cerr := constraintErrorf(err, "cannot delete user due to existing dependencies"); cerr != nil {
			return cerr
		}
		return fmt.Errorf("failed to delete user: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: user with ID %s", store.ErrNotFound, id)
	}

	return nil
}

func (s *UserStore) ListUsers(ctx context.Context, opts userservice.ListUsersOpts) ([]*entity.User, string, error) {
	limit := pageLimit(opts.PageSize)

	args := []any{}
	argIdx := 1
	whereClauses := []string{}

	if opts.PageToken != "" {
		after, err := parseIDPageToken(opts.PageToken)
		if err != nil {
			return nil, "", err
		}
		whereClauses = append(whereClauses, fmt.Sprintf("id > $%d", argIdx))
		args = append(args, after)
		argIdx++
	}

	whereClause := ""
	if len(whereClauses) > 0 {
		whereClause = "WHERE " + strings.Join(whereClauses, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT id, COALESCE(email, ''), name, preferences, created_at, updated_at
		FROM users %s ORDER BY id LIMIT $%d`,
		whereClause, argIdx)
	args = append(args, limit+1)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list users: %w", err)
	}
	defer rows.Close()

	users := make([]*entity.User, 0, limit)
	for rows.Next() {
		var u entity.User
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.Preferences, &u.CreatedAt, &u.UpdatedAt); err != nil {
			return nil, "", fmt.Errorf("failed to scan user: %w", err)
		}
		users = append(users, &u)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate users: %w", err)
	}

	var nextPageToken string
	if len(users) > limit {
		lastItem := users[limit-1]
		users = users[:limit]
		nextPageToken = idPageToken(lastItem.ID)
	}

	return users, nextPageToken, nil
}
