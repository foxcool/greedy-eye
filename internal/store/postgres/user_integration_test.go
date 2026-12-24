//go:build integration

package postgres

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/foxcool/greedy-eye/internal/entity"
	userservice "github.com/foxcool/greedy-eye/internal/service/user"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A client that sets only X-User-Id provisions with an empty email. Two such
// users must coexist: users_email_key is UNIQUE, and only NULL escapes it.
func TestGetOrCreateWithoutEmailStoresNull(t *testing.T) {
	pool := getTestPool(t)
	s := NewUserStore(pool)
	ctx := context.Background()

	first := uuid.Must(uuid.NewV7()).String()
	second := uuid.Must(uuid.NewV7()).String()

	for _, id := range []string{first, second} {
		u, err := s.GetOrCreate(ctx, id, "")
		require.NoError(t, err, "second user without an email must provision")
		assert.Equal(t, id, u.ID)
		assert.Empty(t, u.Email)

		var isNull bool
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT email IS NULL FROM users WHERE id = $1", id).Scan(&isNull))
		assert.True(t, isNull, "an empty email must be stored as NULL, not ''")
	}

	// Every read path tolerates the NULL.
	got, err := s.GetUser(ctx, first)
	require.NoError(t, err)
	assert.Empty(t, got.Email)

	listed, _, err := s.ListUsers(ctx, userservice.ListUsersOpts{})
	require.NoError(t, err)
	assert.Len(t, listed, 2)
}

func TestGetOrCreateWithEmailKeepsIt(t *testing.T) {
	pool := getTestPool(t)
	s := NewUserStore(pool)
	ctx := context.Background()

	id := uuid.Must(uuid.NewV7()).String()
	u, err := s.GetOrCreate(ctx, id, "a@example.com")
	require.NoError(t, err)
	assert.Equal(t, "a@example.com", u.Email)

	byEmail, err := s.GetUserByEmail(ctx, "a@example.com")
	require.NoError(t, err)
	assert.Equal(t, id, byEmail.ID)
}

func TestUpdateUserClearingEmailStoresNull(t *testing.T) {
	pool := getTestPool(t)
	s := NewUserStore(pool)
	ctx := context.Background()

	a := createTestUser(t, s)
	b := createTestUser(t, s)

	for _, u := range []string{a.ID, b.ID} {
		a2 := *a
		a2.ID, a2.Email = u, ""
		got, err := s.UpdateUser(ctx, &a2, []string{"email"})
		require.NoError(t, err, "clearing the email of a second user must not collide")
		assert.Empty(t, got.Email)
	}
}

// atOnce calls GetOrCreate for every id at the same moment, with one email.
func atOnce(s *UserStore, email string, ids ...string) ([]*entity.User, []error) {
	users, errs := make([]*entity.User, len(ids)), make([]error, len(ids))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			<-start
			users[i], errs[i] = s.GetOrCreate(context.Background(), id, email)
		})
	}
	close(start)
	wg.Wait()
	return users, errs
}

// A page sends several requests at once, and all of a new user's first ones get
// the one row.
func TestGetOrCreate_FirstRequestsAtOnce(t *testing.T) {
	s := NewUserStore(getTestPool(t))
	for range 30 {
		id := uuid.Must(uuid.NewV7()).String()
		users, errs := atOnce(s, id+"@test.local", slices.Repeat([]string{id}, 8)...)
		for i := range users {
			require.NoError(t, errs[i])
			assert.Equal(t, id, users[i].ID)
			assert.Equal(t, id+"@test.local", users[i].Email)
			assert.Equal(t, users[0].CreatedAt, users[i].CreatedAt)
		}
	}
}

// An email says nothing about who a person is: whoever comes with the email of
// another user is refused, one after the other or at once, and is never given
// the other's row.
func TestGetOrCreate_EmailOfAnotherUser(t *testing.T) {
	ctx := context.Background()
	s := NewUserStore(getTestPool(t))
	newID := func() string { return uuid.Must(uuid.NewV7()).String() }

	owner := createTestUser(t, s)
	stranger := newID()
	got, err := s.GetOrCreate(ctx, stranger, owner.Email)
	require.ErrorIs(t, err, store.ErrConstraint)
	assert.Nil(t, got)
	assert.NotContains(t, err.Error(), owner.Email)
	_, err = s.GetUser(ctx, stranger)
	require.ErrorIs(t, err, store.ErrNotFound)
	again, err := s.GetOrCreate(ctx, owner.ID, owner.Email)
	require.NoError(t, err)
	assert.Equal(t, owner, again)

	for range 30 {
		ids := []string{newID(), newID(), newID(), newID()}
		users, errs := atOnce(s, ids[0]+"@test.local", ids...)
		created := 0
		for i := range users {
			if errs[i] != nil {
				require.ErrorIs(t, errs[i], store.ErrConstraint)
				assert.Nil(t, users[i])
				continue
			}
			created++
			assert.Equal(t, ids[i], users[i].ID, "nobody is given somebody else")
		}
		assert.Equal(t, 1, created)
	}
}
