//go:build integration

package postgres

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/store"
)

// signIn makes a first request over the wire with the identity the edge sets,
// and returns the refusal and what was logged.
func signIn(t *testing.T, pool *pgxpool.Pool, id, email string) (*connect.Error, string) {
	t.Helper()
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewSettingsServiceHandler(apiv1connect.UnimplementedSettingsServiceHandler{},
		connect.WithInterceptors(middleware.UserProvisioningInterceptor(NewUserStore(pool), log))))
	server := httptest.NewServer(mux)
	defer server.Close()

	req := connect.NewRequest(&apiv1.GetSettingRequest{Key: "k"})
	req.Header().Set(middleware.HeaderUserID, id)
	req.Header().Set(middleware.HeaderUserEmail, email)
	_, err := apiv1connect.NewSettingsServiceClient(server.Client(), server.URL).GetSetting(context.Background(), req)
	var refusal *connect.Error
	require.ErrorAs(t, err, &refusal)
	return refusal, logged.String()
}

// usersTable is every row of the table, whole.
func usersTable(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var rows string
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT COALESCE(jsonb_agg(to_jsonb(u) ORDER BY id), '[]')::text FROM users u").Scan(&rows))
	return rows
}

func TestSignIn_EmailOfAnotherUser(t *testing.T) {
	pool := getTestPool(t)
	owner := createTestUser(t, NewUserStore(pool))
	before := usersTable(t, pool)

	refusal, logged := signIn(t, pool, uuid.NewString(), owner.Email)

	assert.Equal(t, connect.CodeFailedPrecondition, refusal.Code())
	assert.Equal(t, "this email already belongs to another account, contact the administrator", refusal.Message())
	assert.Contains(t, logged, "email belongs to another user")
	assert.NotContains(t, logged, owner.Email)
	assert.NotContains(t, logged, owner.ID)
	assert.Equal(t, before, usersTable(t, pool), "a refusal changes no row and adds none")
}

func TestSignIn_DatabaseFailureStaysInternal(t *testing.T) {
	getTestPool(t)
	pool, err := NewPool(context.Background(), testDB.connStr)
	require.NoError(t, err)
	pool.Close()

	refusal, _ := signIn(t, pool, uuid.NewString(), "new@example.com")

	assert.Equal(t, connect.CodeInternal, refusal.Code())
	assert.Equal(t, "user provisioning failed", refusal.Message())
}

// A row that is missing for another reason must not send the person to the
// administrator: the next request may well succeed.
func TestGetOrCreate_MissingRowIsNotATakenEmail(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		CREATE FUNCTION test_drop_insert() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END';
		CREATE TRIGGER test_drop_insert BEFORE INSERT ON users FOR EACH ROW EXECUTE FUNCTION test_drop_insert()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(ctx, "DROP TRIGGER test_drop_insert ON users; DROP FUNCTION test_drop_insert()")
		assert.NoError(t, err)
	})

	_, err = NewUserStore(pool).GetOrCreate(ctx, uuid.NewString(), "new@example.com")
	require.Error(t, err)
	assert.NotErrorIs(t, err, store.ErrEmailTaken)
}
