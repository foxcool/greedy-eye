package marketdata

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memoryPayouts struct {
	due      []entity.PaperRef
	saved    []string
	problems map[string]entity.PayoutProblem
}

func (m *memoryPayouts) PapersDueForPayouts(context.Context, string, time.Time, []string) ([]entity.PaperRef, error) {
	return m.due, nil
}

func (m *memoryPayouts) SavePayouts(_ context.Context, _, ref string, _ time.Time, _ []entity.Payout) error {
	m.saved = append(m.saved, ref)
	return nil
}

func (m *memoryPayouts) PayoutsFailed(_ context.Context, _ string, refs []string, _ time.Time, problem entity.PayoutProblem) error {
	for _, ref := range refs {
		m.problems[ref] = problem
	}
	return nil
}

// payoutKey is a provider that answers with the errors given, by ref.
type payoutKey struct {
	PriceProvider
	fails map[string]error
	all   error
	asked []string
}

func (k *payoutKey) Payouts(_ context.Context, paper entity.PaperRef, from, to time.Time) ([]entity.Payout, error) {
	k.asked = append(k.asked, paper.Ref)
	if k.all != nil {
		return nil, k.all
	}
	return nil, k.fails[paper.Ref]
}

type payoutKeys []PriceProvider

func (k payoutKeys) PriceProvidersFor(_ context.Context, userID string) (map[string][]PriceProvider, error) {
	if userID != "" {
		return nil, errors.New("the job has no user")
	}
	return map[string][]PriceProvider{entity.PayoutSource: k}, nil
}

func TestReadPayouts(t *testing.T) {
	down := errors.New("504")
	refused := spend.ErrCredentialRejected
	papers := []string{"a", "b", "c", "d", "e"}
	for name, tc := range map[string]struct {
		keys     []*payoutKey
		saved    []string
		problems map[string]entity.PayoutProblem
		asked    []int
		wantErr  string
	}{
		"all read": {[]*payoutKey{{}}, papers, map[string]entity.PayoutProblem{}, []int{5}, ""},
		"one fails, the rest are read": {
			[]*payoutKey{{fails: map[string]error{"b": down}}}, []string{"a", "c", "d", "e"},
			map[string]entity.PayoutProblem{"b": entity.PayoutUnreadable}, []int{5}, "504",
		},
		"an unknown paper is no failure": {
			[]*payoutKey{{fails: map[string]error{"a": entity.ErrUnknownPaper, "b": entity.ErrUnknownPaper, "c": entity.ErrUnknownPaper}}}, []string{"d", "e"},
			map[string]entity.PayoutProblem{"a": entity.PayoutUnknownPaper, "b": entity.PayoutUnknownPaper, "c": entity.PayoutUnknownPaper}, []int{5}, "",
		},
		"a source that is down is left alone": {
			[]*payoutKey{{all: down}}, nil,
			map[string]entity.PayoutProblem{"a": entity.PayoutUnreadable, "b": entity.PayoutUnreadable, "c": entity.PayoutUnreadable}, []int{3}, "504",
		},
		"a refused key gives way to the next for good": {[]*payoutKey{{all: refused}, {}}, papers, map[string]entity.PayoutProblem{}, []int{1, 5}, ""},
		"every key refused": {
			[]*payoutKey{{all: refused}, {all: refused}}, nil, map[string]entity.PayoutProblem{"a": entity.PayoutUnreadable}, []int{1, 1}, "rejected",
		},
		"no account": {
			nil, nil, map[string]entity.PayoutProblem{"a": entity.PayoutNoAccount, "b": entity.PayoutNoAccount, "c": entity.PayoutNoAccount,
				"d": entity.PayoutNoAccount, "e": entity.PayoutNoAccount}, nil, "no usable account",
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &memoryPayouts{problems: map[string]entity.PayoutProblem{}}
			for _, ref := range papers {
				store.due = append(store.due, entity.PaperRef{Ref: ref})
			}
			var keys payoutKeys
			for _, k := range tc.keys {
				keys = append(keys, k)
			}
			report, err := NewHandler(nil, slog.New(slog.DiscardHandler)).WithProviderSource(keys).WithPayouts(store).ReadPayouts(t.Context())
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.saved, store.saved)
			assert.Equal(t, len(tc.saved), report.Read)
			assert.Equal(t, tc.problems, store.problems)
			for i, k := range tc.keys {
				assert.Len(t, k.asked, tc.asked[i])
			}
		})
	}
}

// A shutdown says nothing about the paper being read.
func TestReadPayouts_Stopped(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	store := &memoryPayouts{due: []entity.PaperRef{{Ref: "a"}}, problems: map[string]entity.PayoutProblem{}}
	_, err := NewHandler(nil, slog.New(slog.DiscardHandler)).WithProviderSource(payoutKeys{&payoutKey{all: context.Canceled}}).WithPayouts(store).ReadPayouts(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, store.problems)
}
