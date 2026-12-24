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

// oneCode is a store with one open code. A method a test does not expect is a
// nil call.
type oneCode struct {
	Store
	mu      sync.Mutex
	code    [sha256.Size]byte
	expires time.Time
	looked  int
}

func (s *oneCode) InviteToPortfolio(_ context.Context, _, _ string, _ entity.AccessLevel, hash [sha256.Size]byte, expiresAt time.Time) error {
	s.code, s.expires = hash, expiresAt
	return nil
}

func (s *oneCode) InvitedPortfolio(_ context.Context, hash [sha256.Size]byte, _ time.Time) (*entity.PortfolioInvitation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.looked++
	if hash != s.code {
		return nil, store.ErrNotFound
	}
	return &entity.PortfolioInvitation{PortfolioName: "p", OwnerName: "anna@example.com", Level: entity.AccessView, ExpiresAt: s.expires}, nil
}

func invite(t *testing.T, h *Handler) string {
	t.Helper()
	resp, err := h.CreatePortfolioInvitation(ctxWithUser("owner"), connect.NewRequest(&apiv1.CreatePortfolioInvitationRequest{
		PortfolioId: "p", Level: apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_VIEW}))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(48*time.Hour), resp.Msg.ExpiresAt.AsTime(), time.Minute)
	return resp.Msg.Code
}

func preview(h *Handler, user, code string) (*apiv1.PortfolioInvitationPreview, error) {
	resp, err := h.PreviewPortfolioInvitation(ctxWithUser(user), connect.NewRequest(&apiv1.PreviewPortfolioInvitationRequest{Code: code}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func TestInvitation_Code(t *testing.T) {
	s := &oneCode{}
	h := newHandler(s)
	code := invite(t, h)
	assert.Len(t, code, 26, "128 bits")
	assert.Equal(t, sha256.Sum256([]byte(code)), s.code, "the store gets the hash")
	seen, err := preview(h, "x", " "+strings.ToLower(code[:5])+" "+code[5:]+"\n")
	require.NoError(t, err)
	assert.Equal(t, "a…@example.com", seen.OwnerName, "a code does not give an address away")
	assert.Equal(t, adminNotice, seen.AdminNotice)
	assert.NotEqual(t, code, invite(t, h))
	_, err = preview(h, "x", code)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "replaced")

	_, err = h.CreatePortfolioInvitation(ctxWithUser("owner"), connect.NewRequest(&apiv1.CreatePortfolioInvitationRequest{PortfolioId: "p"}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a level is asked for, not guessed")
}

func TestWithoutAddress(t *testing.T) {
	for name, want := range map[string]string{"Anna": "Anna", "": "", "@home": "@home", "ю@example.com": "ю…@example.com", "юля@example.com": "ю…@example.com"} {
		assert.Equal(t, want, withoutAddress(name))
	}
}

// Without the acknowledgement no code is looked at, so the refusal is the same
// for a right one and a wrong one.
func TestInvitation_NoticeComesFirst(t *testing.T) {
	s := &oneCode{}
	h := newHandler(s)
	for _, c := range []string{invite(t, h), "wrong"} {
		_, err := h.AcceptPortfolioInvitation(ctxWithUser("x"), connect.NewRequest(&apiv1.AcceptPortfolioInvitationRequest{Code: c}))
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		assert.Contains(t, err.Error(), adminNotice)
	}
	assert.Zero(t, s.looked)
}

func TestInvitation_WrongCodesAreLimited(t *testing.T) {
	s := &oneCode{}
	h := newHandler(s).WithSwapSearch(false) // a clone counts with the rest
	code := invite(t, h)
	for range 3 * codeAttempts {
		_, err := preview(h, "x", code)
		require.NoError(t, err, "a right code does not count")
	}
	s.looked = 0

	var wg sync.WaitGroup
	for range 5 * codeAttempts {
		wg.Go(func() { _, _ = preview(h, "x", "wrong") })
	}
	wg.Wait()
	assert.Equal(t, codeAttempts, s.looked, "attempts at once count too")
	_, err := preview(h, "x", code)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), "a right code is refused as a wrong one")
	_, err = preview(h, "y", "wrong")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "each user counts alone")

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

func TestNameForGuest(t *testing.T) {
	for name, want := range map[string]string{
		"T · Main (2000000001)": "T · Main", "2000000001": "account", "Main 0xABC": "Main", "Main (old)": "Main (old)",
	} {
		a := &entity.Account{Name: name, Data: map[string]string{entity.BrokerAccountDataKey: " 2000000001 ", "address": "0xabc"}}
		assert.Equal(t, want, nameForGuest(a))
	}
}
