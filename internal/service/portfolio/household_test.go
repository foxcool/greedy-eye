package portfolio

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// oneHousehold is a household managed by "manager" with "member" in it, and at
// most one open code. A method a test does not expect is a nil call.
type oneHousehold struct {
	Store
	mu      sync.Mutex
	code    [sha256.Size]byte
	expires time.Time
	looked  int
}

func (s *oneHousehold) household() *entity.Household {
	return &entity.Household{Members: []entity.HouseholdMember{{UserID: "manager", Name: "M"}, {UserID: "member", Name: "N"}}, InvitationExpiresAt: s.expires}
}

func (s *oneHousehold) HouseholdOf(_ context.Context, userID string) (*entity.Household, error) {
	if userID != "manager" && userID != "member" {
		return nil, store.ErrNotFound
	}
	return s.household(), nil
}

func (s *oneHousehold) InviteToHousehold(_ context.Context, _ string, hash [sha256.Size]byte, expiresAt time.Time) error {
	s.code, s.expires = hash, expiresAt
	return nil
}

func (s *oneHousehold) InvitedHousehold(_ context.Context, hash [sha256.Size]byte, _ time.Time) (*entity.Household, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.looked++
	if hash != s.code {
		return nil, store.ErrNotFound
	}
	return s.household(), nil
}

func (s *oneHousehold) JoinHousehold(ctx context.Context, _ string, hash [sha256.Size]byte, now time.Time) (*entity.Household, error) {
	return s.InvitedHousehold(ctx, hash, now)
}

func invite(t *testing.T, h *Handler) string {
	t.Helper()
	resp, err := h.CreateHouseholdInvitation(ctxWithUser("manager"), connect.NewRequest(&apiv1.CreateHouseholdInvitationRequest{}))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(48*time.Hour), resp.Msg.ExpiresAt.AsTime(), time.Minute)
	return resp.Msg.Code
}

func preview(h *Handler, user, code string) error {
	_, err := h.PreviewHouseholdInvitation(ctxWithUser(user), connect.NewRequest(&apiv1.PreviewHouseholdInvitationRequest{Code: code}))
	return err
}

func TestHousehold_Code(t *testing.T) {
	s := &oneHousehold{}
	h := newHandler(s)
	code := invite(t, h)
	assert.Len(t, code, 26, "128 bits")
	assert.Equal(t, sha256.Sum256([]byte(code)), s.code, "the store gets the hash")
	require.NoError(t, preview(h, "x", " "+strings.ToLower(code[:5])+" "+code[5:]+"\n"))
	assert.NotEqual(t, code, invite(t, h))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(preview(h, "x", code)), "replaced")
}

// Without the acknowledgement nothing is looked at, so the refusal is the same
// for a right code and a wrong one, an own portfolio and another's.
func TestHousehold_NoticeComesFirst(t *testing.T) {
	s := &oneHousehold{}
	h := newHandler(s)
	code := invite(t, h)
	for _, c := range []string{code, "wrong"} {
		_, err := h.JoinHousehold(ctxWithUser("x"), connect.NewRequest(&apiv1.JoinHouseholdRequest{Code: c}))
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		assert.Contains(t, err.Error(), adminNotice)
	}
	assert.Zero(t, s.looked)
	_, err := h.SharePortfolio(ctxWithUser("manager"), connect.NewRequest(&apiv1.SharePortfolioRequest{PortfolioId: "any"}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

// A member cannot find out by trying whether a code is good.
func TestHousehold_MemberLearnsNothingOfACode(t *testing.T) {
	s := &oneHousehold{}
	h := newHandler(s)
	code := invite(t, h)
	require.Equal(t, preview(h, "member", code).Error(), preview(h, "member", "wrong").Error())
	assert.Zero(t, s.looked)
}

func TestHousehold_WrongCodesAreLimited(t *testing.T) {
	s := &oneHousehold{}
	h := newHandler(s).WithSwapSearch(false) // a clone counts with the rest
	code := invite(t, h)
	for range 3 * codeAttempts {
		require.NoError(t, preview(h, "x", code), "a right code does not count")
	}
	s.looked = 0

	var wg sync.WaitGroup
	for range 5 * codeAttempts {
		wg.Go(func() { _ = preview(h, "x", "wrong") })
	}
	wg.Wait()
	assert.Equal(t, codeAttempts, s.looked, "attempts at once count too")
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(preview(h, "x", code)), "a right code is refused as a wrong one")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(preview(h, "y", "wrong")), "each user counts alone")

	var l attemptLimit
	now := time.Now()
	for range codeAttempts {
		require.True(t, l.take("x", now))
	}
	require.False(t, l.take("x", now.Add(codeAttemptWindow-time.Second)))
	require.True(t, l.take("y", now.Add(codeAttemptWindow)))
	assert.Len(t, l.users, 1, "what has run out is forgotten")
	require.True(t, l.take("x", now.Add(codeAttemptWindow)))
}

func TestHousehold_OnlyTheManagerManages(t *testing.T) {
	h := newHandler(&oneHousehold{expires: time.Now().Add(time.Hour)})
	calls := map[string]func(context.Context) error{
		"invite": func(ctx context.Context) error {
			_, err := h.CreateHouseholdInvitation(ctx, connect.NewRequest(&apiv1.CreateHouseholdInvitationRequest{}))
			return err
		},
		"withdraw": func(ctx context.Context) error {
			_, err := h.WithdrawHouseholdInvitation(ctx, connect.NewRequest(&apiv1.WithdrawHouseholdInvitationRequest{}))
			return err
		},
		"remove": func(ctx context.Context) error {
			_, err := h.RemoveHouseholdMember(ctx, connect.NewRequest(&apiv1.RemoveHouseholdMemberRequest{UserId: "not even an id"}))
			return err
		},
	}
	for name, call := range calls {
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(call(ctxWithUser("member"))), name)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(call(ctxWithUser("stranger"))), name)
	}
	for user, shown := range map[string]bool{"manager": true, "member": false} {
		resp, err := h.GetHousehold(ctxWithUser(user), connect.NewRequest(&apiv1.GetHouseholdRequest{}))
		require.NoError(t, err)
		assert.Equal(t, shown, resp.Msg.InvitationExpiresAt != nil, user)
	}
}
