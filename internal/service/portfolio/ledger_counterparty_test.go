package portfolio

import (
	"testing"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
)

// transferCounterparty is what lets an outflow to another account of the owner
// be recognised without asking the chain again: it is the single external
// address on the other side of a one-way transfer, and empty when there is no
// single one.
func TestTransferCounterparty(t *testing.T) {
	own := map[string]bool{"0xhot": true}
	move := func(from, to string) entity.AssetTransfer { return entity.AssetTransfer{From: from, To: to} }

	cases := map[string]struct {
		kind  entity.LedgerEventKind
		moves []entity.AssetTransfer
		want  string
	}{
		"an outflow names the address it left to, lower case": {
			kind:  entity.LedgerKindTransferOut,
			moves: []entity.AssetTransfer{move("0xHOT", "0xOTC")},
			want:  "0xotc",
		},
		"an inflow names the address it came from": {
			kind:  entity.LedgerKindTransferIn,
			moves: []entity.AssetTransfer{move("0xOTC", "0xhot")},
			want:  "0xotc",
		},
		"a trade moves between two sides and has none": {
			kind:  entity.LedgerKindTrade,
			moves: []entity.AssetTransfer{move("0xhot", "0xotc"), move("0xotc", "0xhot")},
			want:  "",
		},
		"two external recipients are ambiguous": {
			kind:  entity.LedgerKindTransferOut,
			moves: []entity.AssetTransfer{move("0xhot", "0xotc"), move("0xhot", "0xother")},
			want:  "",
		},
		"the owner's own address on both sides names none": {
			kind:  entity.LedgerKindTransferOut,
			moves: []entity.AssetTransfer{move("0xhot", "0xhot")},
			want:  "",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, transferCounterparty(tc.moves, own, tc.kind))
		})
	}
}
