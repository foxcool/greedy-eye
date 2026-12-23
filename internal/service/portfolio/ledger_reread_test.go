package portfolio

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// fakeRereader is a fakeReader that keeps the block times it was handed.
type fakeRereader struct {
	fakeReader
	mined map[uint64]time.Time
}

func (r *fakeRereader) RereadTransfers(ctx context.Context, address, chain string, from, confirmations uint64, mined map[uint64]time.Time) (entity.TransferBatch, error) {
	r.mined = mined
	return r.ReadTransfers(ctx, address, chain, from, confirmations)
}

func (r *fakeRereader) EstimateReread(sent, received int) entity.ReadCost {
	return entity.ReadCost{Requests: int64(sent), Units: int64(received)}
}

const rereadAccount = "019cf264-a506-78f8-9a9e-b658966d5201"

// rereadStore holds a wallet of walletA and walletB whose eth history was read
// up to block 500, with one event of block 10 that has seen movement "a".
func rereadStore() *ledgerStore {
	s := newLedgerStore()
	s.cursors["eth"] = &entity.LedgerCursor{AccountID: rereadAccount, Chain: "eth", Source: "sync:alchemy", NextBlock: 500, Addresses: []string{walletA, walletB}}
	s.events["sync:alchemy|eth:0x01"] = &entity.LedgerEvent{ID: "e1", Source: "sync:alchemy", ExternalRef: "eth:0x01",
		ExecutedAt: time.Unix(1000, 0), Legs: []entity.LedgerLeg{coinLeg(entity.LedgerOut)}, Raw: rawOf(rereadMove("0x01", "a", 10, walletA, stranger))}
	return s
}

// coinLeg is the leg of a rereadMove.
func coinLeg(dir entity.LedgerDirection) entity.LedgerLeg {
	return entity.LedgerLeg{AssetID: "asset-ETH", Direction: dir, Amount: decimal.NewFromInt(5), Decimals: 18}
}

func rereadMove(tx, id string, block uint64, from, to string) entity.AssetTransfer {
	m := move(tx, id, block, from, to, "", "ETH", "5")
	m.Raw, _ = json.Marshal(map[string]any{"ID": id, "Block": block, "From": from, "To": to})
	return m
}

func rawOf(moves ...entity.AssetTransfer) json.RawMessage {
	raw := transferRaw{Chain: "eth"}
	for _, m := range moves {
		raw.Transfers = append(raw.Transfers, m.Raw)
	}
	out, _ := json.Marshal(raw)
	return out
}

func rereadHandler(s Store, r entity.TransferReader) *Handler {
	return ledgerHandler(s, r).WithRecordedTransfers(map[string]RecordedTransferFunc{
		"alchemy": func(_ string, raw json.RawMessage) (t entity.AssetTransfer, err error) {
			err = json.Unmarshal(raw, &t)
			return t, err
		},
	})
}

func rereadWallet() *entity.Account {
	a := walletAccount(walletA + "," + walletB)
	a.ID, a.UserID = rereadAccount, testUserID
	return a
}

func callReread(h *Handler, req *apiv1.RereadWalletHistoryRequest) (*apiv1.RereadWalletHistoryResponse, error) {
	resp, err := h.RereadWalletHistory(ctxWithUser(testUserID), connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// TestRereadWalletHistory_PlanAsksAndWritesNothing: leaving dry_run out is a
// plan, which runs while a sync holds the account.
func TestRereadWalletHistory_PlanAsksAndWritesNothing(t *testing.T) {
	s := rereadStore()
	s.On("GetAccount", mock.Anything, rereadAccount).Return(rereadWallet(), nil)
	s.events["sync:alchemy|eth:0x02"] = &entity.LedgerEvent{ID: "e2", Source: "sync:alchemy", ExternalRef: "eth:0x02",
		Raw: rawOf(rereadMove("0x02", "b", 20, stranger, walletB), rereadMove("0x02", "c", 20, stranger, walletA))}
	s.events["sync:alchemy|bsc:0x03"] = &entity.LedgerEvent{ID: "e3", Source: "sync:alchemy", ExternalRef: "bsc:0x03",
		Raw: rawOf(rereadMove("0x03", "d", 20, walletA, stranger))}
	r := &fakeRereader{fakeReader: fakeReader{read: func(string, uint64) (entity.TransferBatch, error) {
		t.Fatal("a plan must not ask the provider")
		return entity.TransferBatch{}, nil
	}}}

	_, err := s.ClaimAccountSync(context.Background(), rereadAccount, syncTimeout)
	require.NoError(t, err)
	got, err := callReread(rereadHandler(s, r), &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth"})
	require.NoError(t, err)
	assert.True(t, got.DryRun)
	assert.Equal(t, "alchemy", got.Provider)
	assert.Equal(t, uint64(500), got.ToBlock)
	assert.Equal(t, int32(2), got.EventsRecorded, "another chain's event is not counted")
	assert.Equal(t, int64(1), got.Estimate.Requests, "movements sent, over both addresses")
	assert.Equal(t, int64(2), got.Estimate.CostUnits, "movements received, over both addresses")
	assert.False(t, got.Complete)
	rest, err := callReread(rereadHandler(s, r), &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth", FromBlock: 11})
	require.NoError(t, err)
	assert.Equal(t, int32(1), rest.EventsRecorded, "the event of block 10 is behind the start")
	assert.Zero(t, rest.Estimate.Requests)
	assert.Len(t, s.events, 3)
	assert.Empty(t, s.skipped)
}

// TestRereadWalletHistory_ReadsUpToTheCursorAndLeavesIt: the read goes on in
// passes to where the syncs stand and no further, hands over the times it knows,
// and does not move the cursor.
func TestRereadWalletHistory_ReadsUpToTheCursorAndLeavesIt(t *testing.T) {
	s := rereadStore()
	s.On("GetAccount", mock.Anything, rereadAccount).Return(rereadWallet(), nil)
	before := *s.cursors["eth"]
	all := []entity.AssetTransfer{
		rereadMove("0x01", "a", 10, walletA, stranger), rereadMove("0x01", "b", 10, walletB, stranger),
		rereadMove("0x02", "c", 300, walletA, stranger), rereadMove("0x03", "d", 600, walletA, stranger),
	}
	r := &fakeRereader{fakeReader: fakeReader{read: func(_ string, from uint64) (entity.TransferBatch, error) {
		batch := entity.TransferBatch{Next: from + 260}
		for _, m := range all {
			if m.Block >= from && m.Block < batch.Next {
				batch.Transfers = append(batch.Transfers, m)
			}
		}
		return batch, nil
	}}}
	h := rereadHandler(s, r)
	req := &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth", DryRun: new(false)}

	got, err := callReread(h, req)
	require.NoError(t, err)
	assert.True(t, got.Complete)
	assert.Equal(t, uint64(500), got.NextBlock)
	assert.Equal(t, int32(1), got.EventsCreated, "0x02; 0x03 is past the cursor and the next sync's")
	assert.Equal(t, int32(1), got.EventsIncomplete)
	assert.Equal(t, []uint64{0, 0, 260, 260}, r.froms)
	assert.Equal(t, time.Unix(1000, 0), r.mined[10])
	require.Len(t, s.skipped["sync:alchemy|eth:0x01"], 1)
	assert.Equal(t, "b", s.skipped["sync:alchemy|eth:0x01"][0].MovementID)
	assert.Equal(t, before, *s.cursors["eth"])

	again, err := callReread(h, req)
	require.NoError(t, err)
	assert.Zero(t, again.EventsCreated)
	assert.Len(t, s.events, 2)
}

// TestRereadWalletHistory_CutShortSaysWhereToGoOn: what was read before a
// failure stays, and the read continues from next_block.
func TestRereadWalletHistory_CutShortSaysWhereToGoOn(t *testing.T) {
	s := rereadStore()
	s.On("GetAccount", mock.Anything, rereadAccount).Return(rereadWallet(), nil)
	down := true
	r := &fakeRereader{fakeReader: fakeReader{read: func(_ string, from uint64) (entity.TransferBatch, error) {
		if from > 0 {
			if down {
				return entity.TransferBatch{}, errors.New("quota exhausted")
			}
			return entity.TransferBatch{Next: 900}, nil
		}
		return entity.TransferBatch{Next: 200, Transfers: []entity.AssetTransfer{rereadMove("0x02", "c", 100, walletA, stranger)}}, nil
	}}}
	h := rereadHandler(s, r)
	req := &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth", DryRun: new(false)}

	got, err := callReread(h, req)
	require.NoError(t, err)
	assert.False(t, got.Complete)
	assert.Equal(t, uint64(200), got.NextBlock)
	assert.Equal(t, int32(1), got.EventsCreated)
	require.Len(t, got.Errors, 1)
	assert.Contains(t, got.Errors[0], "quota exhausted")

	down = false
	req.FromBlock = got.NextBlock
	got, err = callReread(h, req)
	require.NoError(t, err)
	assert.True(t, got.Complete)
	assert.Empty(t, got.Errors)
}

// TestRereadWalletHistory_SourceBehindDoesNotLoop: a source that confirms
// nothing ends the read as an error, not as a history without movements.
func TestRereadWalletHistory_SourceBehindDoesNotLoop(t *testing.T) {
	s := rereadStore()
	s.On("GetAccount", mock.Anything, rereadAccount).Return(rereadWallet(), nil)
	r := &fakeRereader{fakeReader: fakeReader{read: func(_ string, from uint64) (entity.TransferBatch, error) {
		return entity.TransferBatch{Next: from}, nil
	}}}
	got, err := callReread(rereadHandler(s, r), &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth", DryRun: new(false)})
	require.NoError(t, err)
	assert.False(t, got.Complete)
	require.Len(t, got.Errors, 1)
	assert.Contains(t, got.Errors[0], "not reconciled")
}

// TestRereadWalletHistory_ComparesLegs: what a recorded event keeps in raw does
// not mean it has a leg. raw here always has every movement.
func TestRereadWalletHistory_ComparesLegs(t *testing.T) {
	token := func(id, from, to string) entity.AssetTransfer {
		m := move("0x01", id, 10, from, to, "0xtoken", "TKN", "7")
		m.Raw, _ = json.Marshal(m)
		return m
	}
	coin := rereadMove("0x01", "a", 10, walletA, stranger)
	leg := func(asset string, dir entity.LedgerDirection, amount int64, decimals uint32) entity.LedgerLeg {
		return entity.LedgerLeg{AssetID: asset, Direction: dir, Amount: decimal.NewFromInt(amount), Decimals: decimals}
	}
	coinOut, tokenOut := coinLeg(entity.LedgerOut), leg("asset-TKN", entity.LedgerOut, 7, 18)
	unscaled := token("b", walletA, stranger)
	unscaled.Decimals = nil

	for name, tc := range map[string]struct {
		moves      []entity.AssetTransfer
		legs       []entity.LedgerLeg
		refuses    bool // the catalogue, everything
		incomplete int32
		skipped    int32
		marked     []string
	}{
		"whole":                           {moves: []entity.AssetTransfer{coin, token("b", walletA, stranger)}, legs: []entity.LedgerLeg{coinOut, tokenOut}},
		"proceeds refused then":           {moves: []entity.AssetTransfer{coin, token("b", stranger, walletA)}, legs: []entity.LedgerLeg{coinOut}, incomplete: 1},
		"sent with the coin, refused":     {moves: []entity.AssetTransfer{coin, token("b", walletA, stranger)}, legs: []entity.LedgerLeg{coinOut}, incomplete: 1, marked: []string{"b"}},
		"the same twice, one leg":         {moves: []entity.AssetTransfer{token("a", walletA, stranger), token("b", walletA, stranger)}, legs: []entity.LedgerLeg{tokenOut}, incomplete: 1, marked: []string{"b"}},
		"between the account's addresses": {moves: []entity.AssetTransfer{token("a", walletA, walletB)}, legs: []entity.LedgerLeg{tokenOut}, incomplete: 1},
		"under another asset by now":      {moves: []entity.AssetTransfer{token("a", walletA, stranger)}, legs: []entity.LedgerLeg{leg("merged", entity.LedgerOut, 7, 18)}},
		"another amount":                  {moves: []entity.AssetTransfer{token("a", walletA, stranger)}, legs: []entity.LedgerLeg{leg("asset-TKN", entity.LedgerOut, 8, 18)}, incomplete: 1, marked: []string{"a"}},
		"the leg goes the other way":      {moves: []entity.AssetTransfer{token("a", stranger, walletA)}, legs: []entity.LedgerLeg{tokenOut}, incomplete: 1},
		"refused now, sent":               {moves: []entity.AssetTransfer{token("a", walletA, stranger)}, legs: []entity.LedgerLeg{tokenOut}, refuses: true},
		"refused now, received":           {moves: []entity.AssetTransfer{token("a", stranger, walletA)}, legs: []entity.LedgerLeg{leg("asset-TKN", entity.LedgerIn, 7, 18)}, refuses: true},
		"refused then and now":            {moves: []entity.AssetTransfer{coin, token("b", walletA, stranger)}, legs: []entity.LedgerLeg{leg("asset-ETH", entity.LedgerOut, 5, 18)}, refuses: true, incomplete: 1, skipped: 1, marked: []string{"b"}},
		"scale unknown now":               {moves: []entity.AssetTransfer{unscaled}, legs: []entity.LedgerLeg{tokenOut}},
	} {
		t.Run(name, func(t *testing.T) {
			s := rereadStore()
			e := s.events["sync:alchemy|eth:0x01"]
			e.Legs, e.Raw = tc.legs, rawOf(tc.moves...)
			s.On("GetAccount", mock.Anything, rereadAccount).Return(rereadWallet(), nil)
			r := &fakeRereader{fakeReader: fakeReader{read: func(string, uint64) (entity.TransferBatch, error) {
				return entity.TransferBatch{Next: 900, Transfers: tc.moves}, nil
			}}}
			h := rereadHandler(s, r)
			if tc.refuses {
				h = h.WithMarketDataClient(&refusingMD{})
			}
			got, err := callReread(h, &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth", DryRun: new(false)})
			require.NoError(t, err)
			assert.True(t, got.Complete)
			assert.Equal(t, tc.incomplete, got.EventsIncomplete)
			assert.Equal(t, tc.skipped, got.MovementsSkipped)
			assert.Equal(t, tc.incomplete+tc.skipped > 0, len(got.Errors) > 0, "named: %v", got.Errors)
			var marked []string
			for _, o := range s.skipped["sync:alchemy|eth:0x01"] {
				marked = append(marked, o.MovementID)
			}
			assert.Equal(t, tc.marked, marked)
		})
	}
}

// TestRereadWalletHistory_RefusedAndNotRecordedIsSkipped: a token received that
// the catalogue refuses is counted when the ledger has nothing of it.
func TestRereadWalletHistory_RefusedAndNotRecordedIsSkipped(t *testing.T) {
	s := rereadStore()
	s.On("GetAccount", mock.Anything, rereadAccount).Return(rereadWallet(), nil)
	r := &fakeRereader{fakeReader: fakeReader{read: func(string, uint64) (entity.TransferBatch, error) {
		return entity.TransferBatch{Next: 900, Transfers: []entity.AssetTransfer{rereadMove("0x09", "z", 10, stranger, walletA)}}, nil
	}}}
	h := rereadHandler(s, r).WithMarketDataClient(&refusingMD{})
	got, err := callReread(h, &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth", DryRun: new(false)})
	require.NoError(t, err)
	assert.True(t, got.Complete)
	assert.Equal(t, int32(1), got.MovementsSkipped)
	assert.Zero(t, got.EventsIncomplete)
}

// TestRereadWalletHistory_WaitsForARunningSync: the two would write one ledger.
func TestRereadWalletHistory_WaitsForARunningSync(t *testing.T) {
	s := rereadStore()
	s.On("GetAccount", mock.Anything, rereadAccount).Return(rereadWallet(), nil)
	_, err := s.ClaimAccountSync(context.Background(), rereadAccount, syncTimeout)
	require.NoError(t, err)
	_, err = callReread(rereadHandler(s, &fakeRereader{}), &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth", DryRun: new(false)})
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(err))
}

func TestRereadWalletHistory_Refusals(t *testing.T) {
	disabledAt := time.Now()
	for name, tc := range map[string]struct {
		account func(*entity.Account)
		store   func(*ledgerStore)
		handler func(*Handler) *Handler
		req     *apiv1.RereadWalletHistoryRequest
		want    connect.Code
	}{
		"no chain named":          {req: &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount}, want: connect.CodeInvalidArgument},
		"not a wallet":            {account: func(a *entity.Account) { a.Type = entity.AccountTypeExchange }, want: connect.CodeInvalidArgument},
		"another owner":           {account: func(a *entity.Account) { a.UserID = "someone-else" }, want: connect.CodeNotFound},
		"disabled":                {account: func(a *entity.Account) { a.DisabledAt = &disabledAt }, want: connect.CodeFailedPrecondition},
		"no address":              {account: func(a *entity.Account) { a.Data = nil }, want: connect.CodeFailedPrecondition},
		"never read":              {store: func(s *ledgerStore) { delete(s.cursors, "eth") }, want: connect.CodeFailedPrecondition},
		"opened, not read yet":    {store: func(s *ledgerStore) { s.cursors["eth"].NextBlock = 0 }, want: connect.CodeFailedPrecondition},
		"read from elsewhere":     {store: func(s *ledgerStore) { s.cursors["eth"].Source = "sync:moralis" }, want: connect.CodeFailedPrecondition},
		"start past the history":  {req: &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth", FromBlock: 500}, want: connect.CodeInvalidArgument},
		"events cannot be read":   {handler: func(h *Handler) *Handler { return h.WithRecordedTransfers(nil) }, want: connect.CodeFailedPrecondition},
		"no transfer history set": {handler: func(h *Handler) *Handler { return h.WithTransferReaderSource(nil) }, want: connect.CodeUnimplemented},
	} {
		t.Run(name, func(t *testing.T) {
			s, account := rereadStore(), rereadWallet()
			if tc.account != nil {
				tc.account(account)
			}
			if tc.store != nil {
				tc.store(s)
			}
			s.On("GetAccount", mock.Anything, rereadAccount).Return(account, nil)
			h := rereadHandler(s, &fakeRereader{})
			if tc.handler != nil {
				h = tc.handler(h)
			}
			if tc.req == nil {
				tc.req = &apiv1.RereadWalletHistoryRequest{AccountId: rereadAccount, Chain: "eth"}
			}
			_, err := callReread(h, tc.req)
			require.Error(t, err)
			assert.Equal(t, tc.want, connect.CodeOf(err), err)
		})
	}
}
