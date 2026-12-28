package marketdata

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memoryPayouts struct {
	due      []entity.PaperRef
	before   time.Time // papers read earlier than this were asked for
	saved    []string
	problems map[string]entity.PayoutProblem
}

func (m *memoryPayouts) PapersDueForPayouts(_ context.Context, _ string, before time.Time, _ []string) ([]entity.PaperRef, error) {
	m.before = before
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
	// from and to are the days last asked for.
	from, to time.Time
}

func (k *payoutKey) Payouts(_ context.Context, paper entity.PaperRef, from, to time.Time) ([]entity.Payout, error) {
	k.asked = append(k.asked, paper.Ref)
	k.from, k.to = from, to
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
	noAccount := func(refs ...string) map[string]entity.PayoutProblem {
		out := map[string]entity.PayoutProblem{}
		for _, ref := range refs {
			out[ref] = entity.PayoutNoAccount
		}
		return out
	}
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
			[]*payoutKey{{all: refused}, {all: refused}}, nil, noAccount(papers...), []int{1, 1}, "rejected",
		},
		"the last key refused on the way": {
			[]*payoutKey{{fails: map[string]error{"c": refused}}}, []string{"a", "b"}, noAccount("c", "d", "e"), []int{3}, "rejected",
		},
		"no account": {nil, nil, noAccount(papers...), nil, "no usable account"},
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

// The job runs every six hours: 20 hours make a paper due once a day. 90 days back
// find a dividend that is past its record date and not paid yet.
func TestReadPayouts_Periods(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, key := &memoryPayouts{due: []entity.PaperRef{{Ref: "a"}}}, &payoutKey{}
		_, err := NewHandler(nil, slog.New(slog.DiscardHandler)).WithProviderSource(payoutKeys{key}).WithPayouts(store).ReadPayouts(t.Context())
		require.NoError(t, err)
		now := time.Now()
		assert.Equal(t, 20*time.Hour, now.Sub(store.before))
		assert.Equal(t, 90*24*time.Hour, now.Sub(key.from))
		assert.GreaterOrEqual(t, key.to.Sub(now), 365*24*time.Hour, "a reader may ask for a year ahead")
	})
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
