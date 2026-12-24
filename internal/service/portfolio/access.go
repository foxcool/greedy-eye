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
	"unicode/utf8"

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

	// adminNotice is what a person is told before taking a code (ADR-015,
	// decision 7).
	adminNotice = "An administrator of this instance can see all your portfolios and accounts."
)

// AccessStore keeps who may open whose portfolio. What an owner does names the
// owner: a portfolio that is not theirs is store.ErrNotFound, as a missing one is.
type AccessStore interface {
	// PortfolioAccess returns the people with access and the open code, nil when
	// there is none.
	PortfolioAccess(ctx context.Context, ownerID, portfolioID string) ([]entity.PortfolioGuest, *entity.PortfolioInvitation, error)
	// InviteToPortfolio records the one open code of a portfolio;
	// store.ErrConstraint says why access to it may not be given.
	InviteToPortfolio(ctx context.Context, ownerID, portfolioID string, level entity.AccessLevel, codeHash [sha256.Size]byte, expiresAt time.Time) error
	WithdrawPortfolioInvitation(ctx context.Context, ownerID, portfolioID string) error
	// InvitedPortfolio is what an unexpired code opens.
	InvitedPortfolio(ctx context.Context, codeHash [sha256.Size]byte, now time.Time) (*entity.PortfolioInvitation, error)
	// AcceptPortfolioInvitation uses the code up and returns the portfolio's id;
	// store.ErrConstraint for its owner and for somebody who has access already.
	AcceptPortfolioInvitation(ctx context.Context, userID string, codeHash [sha256.Size]byte, now time.Time) (string, error)
	SetPortfolioAccessLevel(ctx context.Context, ownerID, portfolioID, userID string, level entity.AccessLevel) error
	RevokePortfolioAccess(ctx context.Context, ownerID, portfolioID, userID string) error
	// GiveUpPortfolioAccess is RevokePortfolioAccess by the person themselves.
	GiveUpPortfolioAccess(ctx context.Context, userID, portfolioID string) error

	// SharedPortfolio returns a portfolio of somebody else userID has access to,
	// with the level; store.ErrNotFound for any other, their own included.
	SharedPortfolio(ctx context.Context, userID, portfolioID string) (*entity.Portfolio, error)
	// SharedAccount says how an account of somebody else is open to userID, nil
	// when it is not. The account's data is not read.
	SharedAccount(ctx context.Context, userID, accountID string) (*entity.SharedAccount, error)
	// AccountsOpenBothWays returns the accounts of other people's portfolios userID
	// has access to, of those people only who have access to one of userID's;
	// partial says that some of them could not be read.
	AccountsOpenBothWays(ctx context.Context, userID string) (accounts []*entity.Account, partial bool, err error)
	// CategoriesUsedIn is the ids of the categories spending in the portfolio is
	// classified under.
	CategoriesUsedIn(ctx context.Context, portfolioID string) (map[string]bool, error)
}

func (h *Handler) ListPortfolioAccess(ctx context.Context, req *connect.Request[apiv1.ListPortfolioAccessRequest]) (*connect.Response[apiv1.ListPortfolioAccessResponse], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	guests, open, err := h.store.PortfolioAccess(ctx, user.ID, req.Msg.GetPortfolioId())
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &apiv1.ListPortfolioAccessResponse{}
	for _, g := range guests {
		out.Guests = append(out.Guests, &apiv1.PortfolioGuest{
			UserId: g.UserID, Name: g.Name, Level: accessLevelToProto(g.Level), AcceptedAt: timestamppb.New(g.AcceptedAt)})
	}
	if open != nil && open.ExpiresAt.After(time.Now()) {
		out.InvitationExpiresAt, out.InvitationLevel = timestamppb.New(open.ExpiresAt), accessLevelToProto(open.Level)
	}
	return connect.NewResponse(out), nil
}

func (h *Handler) CreatePortfolioInvitation(ctx context.Context, req *connect.Request[apiv1.CreatePortfolioInvitationRequest]) (*connect.Response[apiv1.PortfolioInvitation], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	level, err := accessLevelFromProto(req.Msg.GetLevel())
	if err != nil {
		return nil, err
	}
	raw := make([]byte, invitationCodeBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	code := codeEncoding.EncodeToString(raw)
	expiresAt := time.Now().Add(invitationTTL)
	if err := h.store.InviteToPortfolio(ctx, user.ID, req.Msg.GetPortfolioId(), level, hashCode(code), expiresAt); err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&apiv1.PortfolioInvitation{Code: code, ExpiresAt: timestamppb.New(expiresAt)}), nil
}

func (h *Handler) WithdrawPortfolioInvitation(ctx context.Context, req *connect.Request[apiv1.WithdrawPortfolioInvitationRequest]) (*connect.Response[emptypb.Empty], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return emptyAnswer(h.store.WithdrawPortfolioInvitation(ctx, user.ID, req.Msg.GetPortfolioId()))
}

func (h *Handler) PreviewPortfolioInvitation(ctx context.Context, req *connect.Request[apiv1.PreviewPortfolioInvitationRequest]) (*connect.Response[apiv1.PortfolioInvitationPreview], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	var invited *entity.PortfolioInvitation
	err = h.useCode(user.ID, func(now time.Time) (err error) {
		invited, err = h.store.InvitedPortfolio(ctx, hashCode(req.Msg.GetCode()), now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.PortfolioInvitationPreview{
		PortfolioName: invited.PortfolioName, OwnerName: withoutAddress(invited.OwnerName),
		Level: accessLevelToProto(invited.Level), ExpiresAt: timestamppb.New(invited.ExpiresAt), AdminNotice: adminNotice,
	}), nil
}

func (h *Handler) AcceptPortfolioInvitation(ctx context.Context, req *connect.Request[apiv1.AcceptPortfolioInvitationRequest]) (*connect.Response[apiv1.Portfolio], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	// Before the code is looked at, so the refusal says nothing about it.
	if !req.Msg.GetAdminAccessAcknowledged() {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the notice is not acknowledged: "+adminNotice+" Show it to the person and set admin_access_acknowledged once they have read it"))
	}
	var portfolioID string
	err = h.useCode(user.ID, func(now time.Time) (err error) {
		portfolioID, err = h.store.AcceptPortfolioInvitation(ctx, user.ID, hashCode(req.Msg.GetCode()), now)
		return err
	})
	if err != nil {
		return nil, err
	}
	p, err := h.store.SharedPortfolio(ctx, user.ID, portfolioID)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(portfolioForGuest(p)), nil
}

func (h *Handler) SetPortfolioAccessLevel(ctx context.Context, req *connect.Request[apiv1.SetPortfolioAccessLevelRequest]) (*connect.Response[emptypb.Empty], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	level, err := accessLevelFromProto(req.Msg.GetLevel())
	if err != nil {
		return nil, err
	}
	return emptyAnswer(h.store.SetPortfolioAccessLevel(ctx, user.ID, req.Msg.GetPortfolioId(), req.Msg.GetUserId(), level))
}

func (h *Handler) RevokePortfolioAccess(ctx context.Context, req *connect.Request[apiv1.RevokePortfolioAccessRequest]) (*connect.Response[emptypb.Empty], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return emptyAnswer(h.store.RevokePortfolioAccess(ctx, user.ID, req.Msg.GetPortfolioId(), req.Msg.GetUserId()))
}

func (h *Handler) GiveUpPortfolioAccess(ctx context.Context, req *connect.Request[apiv1.GiveUpPortfolioAccessRequest]) (*connect.Response[emptypb.Empty], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return emptyAnswer(h.store.GiveUpPortfolioAccess(ctx, user.ID, req.Msg.GetPortfolioId()))
}

func emptyAnswer(err error) (*connect.Response[emptypb.Empty], error) {
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&emptypb.Empty{}), nil
}

func signedIn(ctx context.Context) (*entity.User, error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	return user, nil
}

// useCode runs open, which looks a code up, for a user who is not over the
// attempt limit. That is settled before the code is looked at, so being over it
// does not say whether the code was right.
func (h *Handler) useCode(userID string, open func(now time.Time) error) error {
	now := time.Now()
	if !h.codeTries.take(userID, now) {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("too many wrong invitation codes; try again later"))
	}
	err := open(now)
	if !errors.Is(err, store.ErrNotFound) {
		h.codeTries.giveBack(userID)
	}
	if err != nil {
		return toConnectError(err)
	}
	return nil
}

// withoutAddress is a name fit for somebody else: who has a code, or has access
// to a portfolio of the user. A user who gave
// no name is called by their email address, of which the first letter and the
// domain are enough to recognise who invites.
func withoutAddress(name string) string {
	at := strings.LastIndex(name, "@")
	if at <= 0 {
		return name
	}
	_, first := utf8.DecodeRuneInString(name)
	return name[:first] + "…" + name[at:]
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
