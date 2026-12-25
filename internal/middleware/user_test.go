package middleware

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"testing"

	"connectrpc.com/connect"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// --- Mock UserProvisioner ---

type mockProvisioner struct {
	mock.Mock
}

func (m *mockProvisioner) GetOrCreate(ctx context.Context, id string, email string) (*entity.User, error) {
	args := m.Called(ctx, id, email)
	if v := args.Get(0); v != nil {
		return v.(*entity.User), args.Error(1)
	}
	return nil, args.Error(1)
}

// --- Helpers ---

func newLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

type mockRequest struct {
	connect.AnyRequest
	headers http.Header
}

func (r *mockRequest) Header() http.Header {
	return r.headers
}

func (r *mockRequest) Spec() connect.Spec {
	return connect.Spec{Procedure: "/test.Service/Method"}
}

func captureNext(captured *context.Context) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if captured != nil {
			*captured = ctx
		}
		return nil, nil
	}
}

// --- Tests ---

func TestUserProvisioningInterceptor_MissingHeader(t *testing.T) {
	prov := &mockProvisioner{}
	interceptor := UserProvisioningInterceptor(prov, newLogger())

	req := &mockRequest{headers: http.Header{}}
	fn := interceptor(captureNext(nil))
	_, err := fn(context.Background(), req)

	require.Error(t, err)
	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeUnauthenticated, connectErr.Code())
	prov.AssertNotCalled(t, "GetOrCreate")
}

func TestUserProvisioningInterceptor_HappyPath(t *testing.T) {
	const userID = "01932d35-6a1e-7000-8000-000000000001"
	const email = "user@example.com"

	expectedUser := &entity.User{ID: userID, Email: email, Name: email}

	prov := &mockProvisioner{}
	prov.On("GetOrCreate", mock.Anything, userID, email).Return(expectedUser, nil)

	interceptor := UserProvisioningInterceptor(prov, newLogger())

	req := &mockRequest{headers: http.Header{
		"X-User-Id":    []string{userID},
		"X-User-Email": []string{email},
	}}

	var capturedCtx context.Context
	fn := interceptor(captureNext(&capturedCtx))
	_, err := fn(context.Background(), req)

	require.NoError(t, err)
	prov.AssertExpectations(t)

	u, ok := UserFromContext(capturedCtx)
	require.True(t, ok)
	assert.Equal(t, userID, u.ID)
	assert.Equal(t, email, u.Email)
}

func TestUserProvisioningInterceptor_Roles(t *testing.T) {
	const userID = "01932d35-6a1e-7000-8000-000000000003"

	prov := &mockProvisioner{}
	prov.On("GetOrCreate", mock.Anything, userID, "").Return(&entity.User{ID: userID}, nil)

	interceptor := UserProvisioningInterceptor(prov, newLogger())

	for header, want := range map[string][]string{
		"":                nil,
		"admin":           {"admin"},
		"admin, operator": {"admin", "operator"},
		" , admin ,":      {"admin"},
	} {
		req := &mockRequest{headers: http.Header{"X-User-Id": []string{userID}}}
		if header != "" {
			req.headers.Set("X-User-Roles", header)
		}

		var capturedCtx context.Context
		fn := interceptor(captureNext(&capturedCtx))
		_, err := fn(context.Background(), req)
		require.NoError(t, err, header)

		u, ok := UserFromContext(capturedCtx)
		require.True(t, ok, header)
		assert.Equal(t, want, u.Roles, header)
	}
}

func TestUserProvisioningInterceptor_ExpectedUser(t *testing.T) {
	const userID = "01932d35-6a1e-7000-8000-000000000005"

	for name, tc := range map[string]struct {
		expected string
		refused  bool
	}{
		"not said":     {},
		"the same":     {expected: userID},
		"another user": {expected: "01932d35-6a1e-7000-8000-000000000006", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			prov := &mockProvisioner{}
			prov.On("GetOrCreate", mock.Anything, userID, "").Return(&entity.User{ID: userID}, nil)
			// No email: only the id tells who it is.
			req := &mockRequest{headers: http.Header{"X-User-Id": []string{userID}}}
			if tc.expected != "" {
				req.headers.Set("X-Expected-User-Id", tc.expected)
			}

			var handled context.Context
			_, err := UserProvisioningInterceptor(prov, newLogger())(captureNext(&handled))(context.Background(), req)

			if tc.refused {
				assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
				assert.Nil(t, handled, "a refused call must not reach the handler")
				prov.AssertNotCalled(t, "GetOrCreate", mock.Anything, mock.Anything, mock.Anything)
				return
			}
			require.NoError(t, err)
			u, ok := UserFromContext(handled)
			require.True(t, ok)
			assert.Equal(t, userID, u.ID)
		})
	}
}

func TestUserProvisioningInterceptor_EmailTaken(t *testing.T) {
	const userID = "01932d35-6a1e-7000-8000-000000000004"
	const email = "taken@example.com"

	prov := &mockProvisioner{}
	prov.On("GetOrCreate", mock.Anything, userID, email).
		Return(nil, fmt.Errorf("user %s cannot be created: %w", userID, store.ErrEmailTaken))

	var logged bytes.Buffer
	interceptor := UserProvisioningInterceptor(prov, slog.New(slog.NewTextHandler(&logged, nil)))
	req := &mockRequest{headers: http.Header{
		"X-User-Id":    []string{userID},
		"X-User-Email": []string{email},
	}}
	_, err := interceptor(captureNext(nil))(context.Background(), req)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeFailedPrecondition, connectErr.Code())
	assert.Equal(t, "this email already belongs to another account, contact the administrator", connectErr.Message())
	assert.Contains(t, logged.String(), "email belongs to another user")
	assert.NotContains(t, logged.String(), email)
}

func TestUserProvisioningInterceptor_StoreError(t *testing.T) {
	const userID = "01932d35-6a1e-7000-8000-000000000002"

	prov := &mockProvisioner{}
	prov.On("GetOrCreate", mock.Anything, userID, "").Return(nil, assert.AnError)

	interceptor := UserProvisioningInterceptor(prov, newLogger())

	req := &mockRequest{headers: http.Header{
		"X-User-Id": []string{userID},
	}}

	fn := interceptor(captureNext(nil))
	_, err := fn(context.Background(), req)

	require.Error(t, err)
	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeInternal, connectErr.Code())
	assert.Equal(t, "user provisioning failed", connectErr.Message())
	prov.AssertExpectations(t)
}
