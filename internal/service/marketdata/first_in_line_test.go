package marketdata

import (
	"context"
	"errors"
	"testing"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
)

// stubHeld answers which assets are held, or fails.
type stubHeld struct {
	held  map[string]bool
	err   error
	calls int
}

func (s *stubHeld) UnsolicitedAssets(context.Context, []string) (map[string]bool, error) {
	s.calls++
	return s.held, s.err
}

func TestFirstInLine(t *testing.T) {
	due := []*entity.Asset{{ID: "new-1", Symbol: "N1"}, {ID: "new-2", Symbol: "N2"}, {ID: "btc", Symbol: "BTC"}, {ID: "held", Symbol: "H"}}
	for _, tt := range []struct {
		name  string
		src   *stubHeld
		limit int
		want  []string
		reads int
	}{
		// false: held, and not unsolicited.
		{"held, curated, the rest", &stubHeld{held: map[string]bool{"held": false}}, 3, []string{"held", "btc", "new-1"}, 1},
		{"holdings unread: curated, then the deadline", &stubHeld{err: errors.New("portfolio down")}, 3, []string{"btc", "new-1", "new-2"}, 1},
		{"all fit: the order stands and nobody is asked", &stubHeld{}, 4, []string{"new-1", "new-2", "btc", "held"}, 0},
		{"no limit", &stubHeld{}, 0, []string{"new-1", "new-2", "btc", "held"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, a := range newHandler(&mockStore{}).WithHoldingProvenance(tt.src).firstInLine(t.Context(), due, []string{"BTC"}, tt.limit) {
				got = append(got, a.ID)
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.reads, tt.src.calls)
		})
	}
}
