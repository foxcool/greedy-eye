package portfolio

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/store"
)

const (
	invitationTTL = 48 * time.Hour
	// invitationCodeBytes of randomness make a code nobody finds by trying; the
	// attempt limit is there so that trying is also refused and not merely
	// hopeless.
	invitationCodeBytes = 16

	codeAttempts      = 10
	codeAttemptWindow = time.Hour

	// adminNotice is what a person is told before joining a household and again
	// before sharing a portfolio (ADR-015, decision 7).
	adminNotice = "An administrator of this instance can see all your portfolios and accounts, including the ones you do not share."
)

var errNotManager = connect.NewError(connect.CodePermissionDenied,
	errors.New("only the member who has been in the household longest may do this"))

// HouseholdStore keeps households. Each method finds the household by the user
// who asks; one who is in none, or does not manage it where that is needed, gets
// store.ErrNotFound.
type HouseholdStore interface {
	// CreateHousehold is store.ErrAlreadyExists for a user who is in one.
	CreateHousehold(ctx context.Context, userID string) (*entity.Household, error)
	HouseholdOf(ctx context.Context, userID string) (*entity.Household, error)
	// InvitedHousehold is the household an unexpired invitation opens.
	InvitedHousehold(ctx context.Context, codeHash [sha256.Size]byte, now time.Time) (*entity.Household, error)
	InviteToHousehold(ctx context.Context, managerID string, codeHash [sha256.Size]byte, expiresAt time.Time) error
	WithdrawHouseholdInvitation(ctx context.Context, managerID string) error
	// JoinHousehold is store.ErrAlreadyExists for a user who is in one.
	JoinHousehold(ctx context.Context, userID string, codeHash [sha256.Size]byte, now time.Time) (*entity.Household, error)
	LeaveHousehold(ctx context.Context, userID string) error
	RemoveHouseholdMember(ctx context.Context, managerID, memberID string) error
	// SharePortfolio marks or unmarks a portfolio of userID; store.ErrConstraint
	// says why it may not be shared.
	SharePortfolio(ctx context.Context, userID, portfolioID string, shared bool) error
}

func (h *Handler) CreateHousehold(ctx context.Context, _ *connect.Request[apiv1.CreateHouseholdRequest]) (*connect.Response[apiv1.Household], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return householdAnswer(user)(h.store.CreateHousehold(ctx, user.ID))
}

func (h *Handler) GetHousehold(ctx context.Context, _ *connect.Request[apiv1.GetHouseholdRequest]) (*connect.Response[apiv1.Household], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return householdAnswer(user)(h.store.HouseholdOf(ctx, user.ID))
}

func (h *Handler) CreateHouseholdInvitation(ctx context.Context, _ *connect.Request[apiv1.CreateHouseholdInvitationRequest]) (*connect.Response[apiv1.HouseholdInvitation], error) {
	user, err := h.householdManager(ctx)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, invitationCodeBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	code := codeEncoding.EncodeToString(raw)
	expiresAt := time.Now().Add(invitationTTL)
	if err := h.store.InviteToHousehold(ctx, user.ID, hashCode(code), expiresAt); err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&apiv1.HouseholdInvitation{Code: code, ExpiresAt: timestamppb.New(expiresAt)}), nil
}

func (h *Handler) WithdrawHouseholdInvitation(ctx context.Context, _ *connect.Request[apiv1.WithdrawHouseholdInvitationRequest]) (*connect.Response[emptypb.Empty], error) {
	user, err := h.householdManager(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.store.WithdrawHouseholdInvitation(ctx, user.ID); err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&emptypb.Empty{}), nil
}

func (h *Handler) PreviewHouseholdInvitation(ctx context.Context, req *connect.Request[apiv1.PreviewHouseholdInvitationRequest]) (*connect.Response[apiv1.HouseholdInvitationPreview], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	invited, err := h.useCode(ctx, user, func(now time.Time) (*entity.Household, error) {
		return h.store.InvitedHousehold(ctx, hashCode(req.Msg.GetCode()), now)
	})
	if err != nil {
		return nil, err
	}
	out := &apiv1.HouseholdInvitationPreview{ExpiresAt: timestamppb.New(invited.InvitationExpiresAt), AdminNotice: adminNotice}
	for _, m := range invited.Members {
		out.MemberNames = append(out.MemberNames, m.Name)
	}
	return connect.NewResponse(out), nil
}

func (h *Handler) JoinHousehold(ctx context.Context, req *connect.Request[apiv1.JoinHouseholdRequest]) (*connect.Response[apiv1.Household], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	// Before the code is looked at, so the refusal says nothing about it.
	if err := acknowledged(req.Msg.GetAdminAccessAcknowledged()); err != nil {
		return nil, err
	}
	joined, err := h.useCode(ctx, user, func(now time.Time) (*entity.Household, error) {
		return h.store.JoinHousehold(ctx, user.ID, hashCode(req.Msg.GetCode()), now)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(householdToProto(joined, user.ID)), nil
}

func (h *Handler) LeaveHousehold(ctx context.Context, _ *connect.Request[apiv1.LeaveHouseholdRequest]) (*connect.Response[emptypb.Empty], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.store.LeaveHousehold(ctx, user.ID); err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&emptypb.Empty{}), nil
}

func (h *Handler) RemoveHouseholdMember(ctx context.Context, req *connect.Request[apiv1.RemoveHouseholdMemberRequest]) (*connect.Response[apiv1.Household], error) {
	user, err := h.householdManager(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.store.RemoveHouseholdMember(ctx, user.ID, req.Msg.GetUserId()); err != nil {
		return nil, toConnectError(err)
	}
	return householdAnswer(user)(h.store.HouseholdOf(ctx, user.ID))
}

func (h *Handler) SharePortfolio(ctx context.Context, req *connect.Request[apiv1.SharePortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	// Before the portfolio is looked at, as in JoinHousehold.
	if _, err := signedIn(ctx); err != nil {
		return nil, err
	}
	if err := acknowledged(req.Msg.GetAdminAccessAcknowledged()); err != nil {
		return nil, err
	}
	return h.markPortfolio(ctx, req.Msg.GetPortfolioId(), true)
}

func (h *Handler) UnsharePortfolio(ctx context.Context, req *connect.Request[apiv1.UnsharePortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	return h.markPortfolio(ctx, req.Msg.GetPortfolioId(), false)
}

// markPortfolio is scoped by the caller and not by EnsureOwner: to share is the
// owner's own consent, which an administrator cannot give for them.
func (h *Handler) markPortfolio(ctx context.Context, portfolioID string, shared bool) (*connect.Response[apiv1.Portfolio], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.store.SharePortfolio(ctx, user.ID, portfolioID, shared); err != nil {
		return nil, toConnectError(err)
	}
	p, err := h.store.GetPortfolio(ctx, portfolioID)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(portfolioToProto(p)), nil
}

func signedIn(ctx context.Context) (*entity.User, error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	return user, nil
}

func acknowledged(read bool) error {
	if !read {
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the notice is not acknowledged: "+adminNotice+" Show it to the person and set admin_access_acknowledged once they have read it"))
	}
	return nil
}

// householdManager is the caller when they manage their household. Somebody in
// none gets NotFound; a member who does not manage knows the household and is
// told why.
func (h *Handler) householdManager(ctx context.Context) (*entity.User, error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	household, err := h.store.HouseholdOf(ctx, user.ID)
	if err != nil {
		return nil, toConnectError(err)
	}
	if household.ManagerID() != user.ID {
		return nil, errNotManager
	}
	return user, nil
}

// useCode runs open, which looks a code up, for a caller who may try one: in no
// household, and not over the attempt limit. Both are settled before the code is
// looked at, so neither answer says whether it was right.
func (h *Handler) useCode(ctx context.Context, user *entity.User, open func(now time.Time) (*entity.Household, error)) (*entity.Household, error) {
	switch _, err := h.store.HouseholdOf(ctx, user.ID); {
	case err == nil:
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("you are in a household; leave it first"))
	case !errors.Is(err, store.ErrNotFound):
		return nil, toConnectError(err)
	}
	now := time.Now()
	if !h.codeTries.take(user.ID, now) {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("too many wrong invitation codes; try again later"))
	}
	household, err := open(now)
	if !errors.Is(err, store.ErrNotFound) {
		h.codeTries.giveBack(user.ID)
	}
	if err != nil {
		return nil, toConnectError(err)
	}
	return household, nil
}

// attemptLimit counts wrong codes per user. An attempt is counted before the
// code is looked up and given back when it was not wrong, so attempts made at
// once cannot slip past the limit together.
//
// shortcut: kept in memory, so each process counts for itself and a restart
// forgets; keep it in the database if a code ever gets short enough to guess.
type attemptLimit struct {
	mu    sync.Mutex
	users map[string]attempts
}

type attempts struct {
	count int
	until time.Time
}

func (l *attemptLimit) take(userID string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, a := range l.users {
		if !now.Before(a.until) {
			delete(l.users, id)
		}
	}
	a, ok := l.users[userID]
	if !ok {
		a.until = now.Add(codeAttemptWindow)
	}
	if a.count >= codeAttempts {
		return false
	}
	a.count++
	if l.users == nil {
		l.users = map[string]attempts{}
	}
	l.users[userID] = a
	return true
}

func (l *attemptLimit) giveBack(userID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a, ok := l.users[userID]; ok && a.count > 0 {
		a.count--
		l.users[userID] = a
	}
}

var codeEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// hashCode is what is stored and looked up for a code. A malformed code has a
// hash like any other and opens nothing.
func hashCode(code string) [sha256.Size]byte {
	return sha256.Sum256([]byte(strings.ToUpper(strings.Join(strings.Fields(code), ""))))
}

// householdAnswer turns what a store method returned into a response to user.
func householdAnswer(user *entity.User) func(*entity.Household, error) (*connect.Response[apiv1.Household], error) {
	return func(household *entity.Household, err error) (*connect.Response[apiv1.Household], error) {
		if err != nil {
			return nil, toConnectError(err)
		}
		return connect.NewResponse(householdToProto(household, user.ID)), nil
	}
}

func householdToProto(household *entity.Household, callerID string) *apiv1.Household {
	out := &apiv1.Household{ManagerUserId: household.ManagerID(), AdminNotice: adminNotice}
	for _, m := range household.Members {
		out.Members = append(out.Members, &apiv1.HouseholdMember{UserId: m.UserID, Name: m.Name, JoinedAt: timestamppb.New(m.JoinedAt)})
	}
	if callerID == household.ManagerID() && household.InvitationExpiresAt.After(time.Now()) {
		out.InvitationExpiresAt = timestamppb.New(household.InvitationExpiresAt)
	}
	return out
}
