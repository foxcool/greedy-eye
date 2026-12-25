package middleware

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"connectrpc.com/connect"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// errEmailTaken is shown to the person as is, so it names nothing of the other account.
var errEmailTaken = errors.New("this email already belongs to another account, contact the administrator")

// UserProvisioner creates or retrieves a user by their external ID.
type UserProvisioner interface {
	GetOrCreate(ctx context.Context, id string, email string) (*entity.User, error)
}

type contextKey string

const userContextKey contextKey = "user"

// Identity headers the edge injects and a sibling service forwards.
const (
	HeaderUserID    = "X-User-Id"
	HeaderUserEmail = "X-User-Email"
	HeaderUserRoles = "X-User-Roles"
)

// HeaderExpectedUserID is sent by the client itself: whom the page shows. Tabs
// share one session, so a tab may not know yet that somebody else has signed
// in. The header only refuses and grants nothing, so it needs no trust.
const HeaderExpectedUserID = "X-Expected-User-Id"

// UserFromContext retrieves the provisioned user from the request context.
func UserFromContext(ctx context.Context) (*entity.User, bool) {
	u, ok := ctx.Value(userContextKey).(*entity.User)
	return u, ok
}

// ContextWithUser injects a user into the context. Intended for tests and
// trusted in-process callers (e.g. the background scheduler).
func ContextWithUser(ctx context.Context, user *entity.User) context.Context {
	return context.WithValue(ctx, userContextKey, user)
}

// UserProvisioningInterceptor reads X-User-Id, X-User-Email and X-User-Roles
// from request headers, lazily provisions the user in the local DB, and
// injects it into the context. Roles are per-request and never persisted —
// the auth service (psina) owns them. A request made for another user than the
// signed-in one (X-Expected-User-Id) is refused before anything is read or written.
func UserProvisioningInterceptor(users UserProvisioner, log *slog.Logger) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			userID := req.Header().Get(HeaderUserID)
			if userID == "" && ServiceCaller(ctx) {
				// A background job of a sibling service acts for no user.
				return next(ctx, req)
			}
			if userID == "" {
				return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("missing X-User-Id header"))
			}

			if expected := req.Header().Get(HeaderExpectedUserID); expected != "" && expected != userID {
				// Unauthenticated makes the client ask who is signed in now.
				return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("another user is signed in"))
			}

			email := req.Header().Get(HeaderUserEmail)

			user, err := users.GetOrCreate(ctx, userID, email)
			if err != nil {
				log.Error("user provisioning failed", slog.String("user_id", userID), slog.Any("error", err))
				if errors.Is(err, store.ErrEmailTaken) {
					return nil, connect.NewError(connect.CodeFailedPrecondition, errEmailTaken)
				}
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("user provisioning failed"))
			}

			user.Roles = parseRoles(req.Header().Get(HeaderUserRoles))

			ctx = context.WithValue(ctx, userContextKey, user)
			return next(ctx, req)
		}
	}
}

// EnsureOwner hides entities the caller doesn't own: unless the caller is the
// owner or an admin, it reports CodeNotFound (not PermissionDenied) so foreign
// IDs are indistinguishable from missing ones.
func EnsureOwner(ctx context.Context, ownerID string) error {
	user, ok := UserFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("user not found in context"))
	}
	if user.ID != ownerID && !user.IsAdmin() {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("not found"))
	}
	return nil
}

// parseRoles splits the comma-joined X-User-Roles header value.
func parseRoles(header string) []string {
	if header == "" {
		return nil
	}
	var roles []string
	for r := range strings.SplitSeq(header, ",") {
		if r = strings.TrimSpace(r); r != "" {
			roles = append(roles, r)
		}
	}
	return roles
}
