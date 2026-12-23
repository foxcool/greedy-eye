//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

// movementsReader serves the movements it holds as one complete read to now.
type movementsReader struct{ moves []entity.AssetTransfer }

func (r *movementsReader) ReadTransfers(_ context.Context, _, _ string, from, _ uint64) (entity.TransferBatch, error) {
	return entity.TransferBatch{Next: from + 200, CoveredUntil: time.Now(), Transfers: r.moves}, nil
}

func (r *movementsReader) RereadTransfers(_ context.Context, _, _ string, from, _ uint64, _ map[uint64]time.Time) (entity.TransferBatch, error) {
	batch := entity.TransferBatch{Next: from + 200}
	for _, m := range r.moves {
		if m.Block >= from {
			batch.Transfers = append(batch.Transfers, m)
		}
	}
	return batch, nil
}

func (r *movementsReader) EstimateReread(int, int) entity.ReadCost { return entity.ReadCost{} }

func (r *movementsReader) TransferReaderFor(context.Context, string, string) (entity.TransferReader, string, error) {
	return r, "alchemy", nil
}

// pickyCatalogue is the real catalogue, refusing one symbol while told to.
type pickyCatalogue struct {
	*marketdata.Handler
	refuses string
}

func (c *pickyCatalogue) FindOrCreateAsset(ctx context.Context, req *connect.Request[apiv1.FindOrCreateAssetRequest]) (*connect.Response[apiv1.FindOrCreateAssetResponse], error) {
	if c.refuses != "" && req.Msg.Symbol == c.refuses {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("not an asset"))
	}
	return c.Handler.FindOrCreateAsset(ctx, req)
}

// skipFixture is six covered months of 1000 a month from hot, whose bsc history
// real syncs continue from what the reader holds.
type skipFixture struct {
	*runwayFixture
	reader    *movementsReader
	catalogue *pickyCatalogue
	syncer    *portfolio.Handler
}

func newSkipFixture(t *testing.T) *skipFixture {
	t.Helper()
	f := &skipFixture{runwayFixture: newRunwayFixture(t), reader: &movementsReader{}}
	f.catalogue = &pickyCatalogue{Handler: marketdata.NewHandler(f.assets, slog.New(slog.DiscardHandler))}
	f.syncer = portfolio.NewHandler(f.store, slog.New(slog.DiscardHandler)).WithMarketDataClient(f.catalogue).
		WithWalletSyncer(fixedWalletSyncer{{Symbol: "BNB", Amount: "1", Decimals: 18, Chain: "bsc"}}).
		WithTransferReaderSource(f.reader).
		WithRecordedTransfers(map[string]portfolio.RecordedTransferFunc{"alchemy": func(_ string, raw json.RawMessage) (m entity.AssetTransfer, err error) {
			return m, json.Unmarshal(raw, &m)
		}})
	return f
}

// sync runs a sync of hot in which the reader has these movements.
func (f *skipFixture) sync(t *testing.T, moves ...entity.AssetTransfer) *apiv1.SyncAccountResponse {
	t.Helper()
	f.reader.moves = moves
	resp, err := f.syncer.SyncAccount(f.owner(), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: f.hot.ID}))
	require.NoError(t, err)
	return resp.Msg
}

// rewind puts the cursor back, so the next sync reads the same range again.
func (f *skipFixture) rewind(t *testing.T) { f.read(t, f.hot, "bsc", time.Now()) }

func (f *skipFixture) inMonth4() time.Time { return f.months[4].AddDate(0, 0, 9) }

func tokenMove(tx, id, from, to string, at time.Time) entity.AssetTransfer {
	return entity.AssetTransfer{
		Chain: "bsc", TxHash: tx, ID: id, Block: 100, At: at, From: from, To: to,
		ContractAddress: "0x00000000000000000000000000000000000000aa", Symbol: "SKPTKN", Decimals: new(18), Amount: "5", Raw: []byte(`{"ID":"` + id + `"}`),
	}
}

func unscaledMove(m entity.AssetTransfer) entity.AssetTransfer {
	m.Decimals = nil
	return m
}

// TestGetBurn_SkippedOutflowIsRemembered: an outflow no leg was written for is
// on the burn, and through it on the runway, after a sync with nothing to report;
// reading it again counts it once, and recording it clears it.
func TestGetBurn_SkippedOutflowIsRemembered(t *testing.T) {
	for name, tc := range map[string]struct {
		refuses string
		skipped func(entity.AssetTransfer) entity.AssetTransfer
	}{
		"the scale is unknown":  {skipped: unscaledMove},
		"the catalogue refuses": {refuses: "SKPTKN", skipped: func(m entity.AssetTransfer) entity.AssetTransfer { return m }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSkipFixture(t)
			sent := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4())
			f.catalogue.refuses = tc.refuses
			require.Len(t, f.sync(t, tc.skipped(sent)).LedgerErrors, 1)

			require.Empty(t, f.sync(t).LedgerErrors)
			cursors, err := f.store.ListLedgerCursors(f.ctx, f.hot.ID)
			require.NoError(t, err)
			require.Empty(t, cursors[0].LastError, "the cursor has forgotten it")

			visible := func(got *apiv1.GetBurnResponse) {
				t.Helper()
				assert.Equal(t, int32(1), got.SkippedMovements)
				assert.Zero(t, got.UndatedSkippedMovements)
				for i, m := range got.Months {
					want := int32(0)
					if i == 4 {
						want = 1
					}
					assert.Equal(t, want, m.SkippedMovements, "month %d", i)
				}
				require.Len(t, got.Warnings, 1)
				assert.Contains(t, got.Warnings[0], "1 outgoing movement(s) could not be recorded")
				assert.Contains(t, got.Warnings[0], f.months[4].Format("2006-01")+": 1")
				assert.Equal(t, int32(6), got.CoveredMonths)
				assert.Equal(t, "100000", got.GetMonthlyValue(), "a known burn stays known")
			}
			visible(f.burn(t, f.user, nil))
			visible(f.runway(t, f.user, nil).Burn)
			report := f.report(t, f.user, f.months[4], f.months[5], nil)
			assert.Equal(t, int32(1), report.SkippedMovements)
			assert.Zero(t, report.UndatedSkippedMovements)
			require.Len(t, report.Warnings, 1)
			assert.Contains(t, report.Warnings[0], "("+f.months[4].Format("2006-01")+": 1)")
			assert.Equal(t, "100000", report.Value, "what is counted stays as it was")
			other := f.report(t, f.user, f.months[0], f.months[4], nil)
			assert.Zero(t, other.SkippedMovements, "another period lacks nothing")
			assert.Empty(t, other.Warnings)

			f.rewind(t)
			again := f.sync(t, tc.skipped(sent)).LedgerErrors
			require.Len(t, again, 1)
			require.Contains(t, again[0], "1 movement(s) not recorded")
			visible(f.burn(t, f.user, nil))

			f.rewind(t)
			f.catalogue.refuses = ""
			require.Equal(t, int32(1), f.sync(t, sent).LedgerEventsCreated)
			got := f.burn(t, f.user, nil)
			assert.Zero(t, got.SkippedMovements)
			assert.Zero(t, got.Months[4].SkippedMovements)
			assert.Empty(t, got.Warnings)
		})
	}
}

// TestGetBurn_SkippedThatIsNoSpendingOfThisBurn: what could not have been a
// spend this burn counts raises nothing.
func TestGetBurn_SkippedThatIsNoSpendingOfThisBurn(t *testing.T) {
	quiet := func(t *testing.T, got *apiv1.GetBurnResponse) {
		t.Helper()
		assert.Zero(t, got.SkippedMovements)
		assert.Empty(t, got.Warnings)
	}

	t.Run("received spam", func(t *testing.T) {
		f := newSkipFixture(t)
		require.Len(t, f.sync(t, unscaledMove(tokenMove("0x01", "a", "0xspammer", "0xhot", f.inMonth4()))).LedgerErrors, 1)
		assert.Zero(t, f.countRows(t, "ledger_skipped_outflows"))
		quiet(t, f.burn(t, f.user, nil))
	})
	t.Run("sent to another wallet of the owner", func(t *testing.T) {
		f := newSkipFixture(t)
		f.sync(t, unscaledMove(tokenMove("0x01", "a", "0xhot", "0xcold", f.inMonth4())))
		require.Equal(t, 1, f.countRows(t, "ledger_skipped_outflows"), "whose wallet it is may change")
		quiet(t, f.burn(t, f.user, nil))
	})
	t.Run("outside the six months", func(t *testing.T) {
		f := newSkipFixture(t)
		f.sync(t, unscaledMove(tokenMove("0x01", "a", "0xhot", "0xshop", f.months[0].Add(-time.Second))),
			unscaledMove(tokenMove("0x02", "a", "0xhot", "0xshop", f.months[5].AddDate(0, 1, 0))))
		require.Equal(t, 2, f.countRows(t, "ledger_skipped_outflows"))
		quiet(t, f.burn(t, f.user, nil))
	})
	t.Run("another user", func(t *testing.T) {
		f := newSkipFixture(t)
		f.sync(t, unscaledMove(tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4())))
		quiet(t, f.burn(t, f.otherUser(t), boolp(true)))
	})
	t.Run("a portfolio excluded from totals, unless asked for", func(t *testing.T) {
		f := newSkipFixture(t)
		require.NoError(t, f.store.SaveSkippedOutflows(f.ctx, f.cold.ID, entity.LedgerSyncSource("alchemy"), "bsc:0x01",
			[]entity.SkippedOutflow{{MovementID: "a", Chain: "bsc", ExecutedAt: f.inMonth4(), Counterparty: "0xshop"}}))
		quiet(t, f.burn(t, f.user, nil))
		assert.Equal(t, int32(1), f.burn(t, f.user, boolp(true)).SkippedMovements)
	})
}

// TestGetBurn_SkippedWithoutADate: it could be in any month, so it is counted
// apart and in none.
func TestGetBurn_SkippedWithoutADate(t *testing.T) {
	f := newSkipFixture(t)
	f.sync(t, tokenMove("0x01", "a", "0xhot", "0xshop", time.Time{}))
	got := f.burn(t, f.user, nil)
	assert.Equal(t, int32(1), got.SkippedMovements)
	assert.Equal(t, int32(1), got.UndatedSkippedMovements)
	for _, m := range got.Months {
		assert.Zero(t, m.SkippedMovements)
	}
	require.Len(t, got.Warnings, 1)
	assert.Contains(t, got.Warnings[0], "date unknown: 1")

	report := f.report(t, f.user, f.months[0], f.months[1], nil)
	assert.Equal(t, int32(1), report.SkippedMovements, "it may be of any period")
	assert.Equal(t, int32(1), report.UndatedSkippedMovements)
}

// TestSkippedOutflow_SaysWhatTheEventLacks: beside a recorded event the mark
// follows the event's legs, not what the catalogue says at a later read.
func TestSkippedOutflow_SaysWhatTheEventLacks(t *testing.T) {
	t.Run("a leg the event lacks stays missing once the token is accepted", func(t *testing.T) {
		f := newSkipFixture(t)
		coin := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4())
		coin.ContractAddress, coin.Symbol = "", "BNB"
		sent := tokenMove("0x01", "b", "0xhot", "0xshop", f.inMonth4())
		require.Equal(t, int32(1), f.sync(t, coin, unscaledMove(sent)).LedgerEventsCreated)
		require.Equal(t, int32(1), f.burn(t, f.user, nil).SkippedMovements)

		f.rewind(t)
		require.Zero(t, f.sync(t, coin, sent).LedgerEventsCreated)
		assert.Equal(t, int32(1), f.burn(t, f.user, nil).SkippedMovements, "the event was not rewritten")
	})
	t.Run("a leg the event has is not missing once the token is refused", func(t *testing.T) {
		f := newSkipFixture(t)
		sent := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4())
		require.Equal(t, int32(1), f.sync(t, sent).LedgerEventsCreated)

		f.rewind(t)
		f.catalogue.refuses = "SKPTKN"
		require.Len(t, f.sync(t, sent).LedgerErrors, 1)
		assert.Zero(t, f.burn(t, f.user, nil).SkippedMovements)
	})
}

// setAddresses changes which addresses hot consists of.
func (f *skipFixture) setAddresses(t *testing.T, addresses string) {
	t.Helper()
	a, err := f.store.GetAccount(f.ctx, f.hot.ID)
	require.NoError(t, err)
	a.Data["addresses"] = addresses
	_, err = f.store.UpdateAccount(f.ctx, a, []string{"data"})
	require.NoError(t, err)
}

// TestGetBurn_OutflowOfAnAddressAddedLater: a transaction recorded before the
// address was the account's lacks what that address sent in it, and says so on
// the burn and the report for good. One recorded while it was the account's
// lacks nothing when the address leaves and comes back.
func TestGetBurn_OutflowOfAnAddressAddedLater(t *testing.T) {
	counted := func(t *testing.T, f *skipFixture, want int32) {
		t.Helper()
		burn, report := f.burn(t, f.user, nil), f.report(t, f.user, f.months[0], f.months[5].AddDate(0, 1, 0), nil)
		assert.Equal(t, want, burn.SkippedMovements)
		assert.Equal(t, want, burn.Months[4].SkippedMovements)
		assert.Equal(t, want, report.SkippedMovements)
	}
	t.Run("added later", func(t *testing.T) {
		f := newSkipFixture(t)
		sent, late := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4()), tokenMove("0x01", "b", "0xlate", "0xshop", f.inMonth4())
		require.Equal(t, int32(1), f.sync(t, sent).LedgerEventsCreated)
		counted(t, f, 0)

		f.setAddresses(t, "0xhot,0xlate")
		require.Zero(t, f.sync(t, sent, late).LedgerEventsCreated)
		counted(t, f, 1)
		require.Empty(t, f.sync(t).LedgerErrors)
		counted(t, f, 1)
	})
	t.Run("added later, when nothing of the transaction can be recorded any more", func(t *testing.T) {
		f := newSkipFixture(t)
		sent, late := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4()), tokenMove("0x01", "b", "0xlate", "0xshop", f.inMonth4())
		require.Equal(t, int32(1), f.sync(t, sent).LedgerEventsCreated)
		f.setAddresses(t, "0xhot,0xlate")
		f.sync(t, unscaledMove(sent), unscaledMove(late))
		counted(t, f, 1)
	})
	t.Run("removed and added again", func(t *testing.T) {
		f := newSkipFixture(t)
		sent, late := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4()), tokenMove("0x01", "b", "0xlate", "0xshop", f.inMonth4())
		f.setAddresses(t, "0xhot,0xlate")
		require.Equal(t, int32(1), f.sync(t, sent, late).LedgerEventsCreated)
		f.setAddresses(t, "0xhot")
		f.sync(t)
		f.setAddresses(t, "0xhot,0xlate")
		require.Len(t, f.sync(t, sent, late).LedgerErrors, 1, "the chain was read again for the address")
		counted(t, f, 0)
	})
}

// reread reads hot's bsc history again in which the reader has these movements.
func (f *skipFixture) reread(t *testing.T, dryRun bool, moves ...entity.AssetTransfer) *apiv1.RereadWalletHistoryResponse {
	t.Helper()
	f.reader.moves = moves
	resp, err := f.syncer.RereadWalletHistory(f.owner(), connect.NewRequest(&apiv1.RereadWalletHistoryRequest{
		AccountId: f.hot.ID, Chain: "bsc", DryRun: &dryRun,
	}))
	require.NoError(t, err)
	return resp.Msg
}

// TestRereadWalletHistory_AddsOnlyWhatIsMissing: an outflow in a token the
// catalogue accepted since is recorded and no longer counted as missing. What
// was there stays row for row: the owner's classification, a record of another
// source, the cursor. A plan writes nothing and a repeat adds nothing.
func TestRereadWalletHistory_AddsOnlyWhatIsMissing(t *testing.T) {
	f := newSkipFixture(t)
	old := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4())
	old.ContractAddress, old.Symbol = "", "BNB"
	refused := tokenMove("0x02", "b", "0xhot", "0xshop", f.inMonth4())
	f.catalogue.refuses = "SKPTKN"
	require.Equal(t, int32(1), f.sync(t, old, refused).LedgerEventsCreated)
	_, err := testDB.Pool.Exec(f.ctx, `UPDATE ledger_events SET expense_kind = 'own_transfer' WHERE external_ref = 'bsc:0x01'`)
	require.NoError(t, err)
	_, err = f.store.CreateLedgerEvent(f.ctx, &entity.LedgerEvent{
		AccountID: f.hot.ID, Kind: entity.LedgerKindTransferOut, ExecutedAt: f.inMonth4(), ExternalRef: "bsc:0x01", Source: string(entity.SourceManual),
		Legs: []entity.LedgerLeg{{AssetID: f.usdt.ID, Direction: entity.LedgerOut, Role: entity.LedgerRolePrincipal, Amount: decimal.NewFromInt(1), Decimals: 6}},
	})
	require.NoError(t, err)
	snapshot := func() string {
		var out string
		require.NoError(t, testDB.Pool.QueryRow(f.ctx, `
			SELECT (SELECT jsonb_agg(to_jsonb(e) ORDER BY e.id) FROM ledger_events e WHERE e.external_ref IS DISTINCT FROM 'bsc:0x02')::text
			    || (SELECT jsonb_agg(to_jsonb(l) ORDER BY l.id) FROM ledger_legs l JOIN ledger_events e ON e.id = l.event_id WHERE e.external_ref IS DISTINCT FROM 'bsc:0x02')::text
			    || (SELECT jsonb_agg(to_jsonb(c) ORDER BY c.account_id, c.chain) FROM ledger_cursors c)::text`).Scan(&out))
		return out
	}
	before, events := snapshot(), f.countRows(t, "ledger_events")
	f.catalogue.refuses = ""

	plan := f.reread(t, true, old, refused)
	assert.Equal(t, int32(1), plan.EventsRecorded)
	assert.Equal(t, events, f.countRows(t, "ledger_events"))
	assert.Equal(t, int32(1), f.burn(t, f.user, nil).SkippedMovements)

	got := f.reread(t, false, old, refused)
	assert.Empty(t, got.Errors)
	assert.True(t, got.Complete)
	assert.Equal(t, int32(1), got.EventsCreated)
	assert.Zero(t, f.burn(t, f.user, nil).SkippedMovements, "it is recorded now")
	assert.Equal(t, events+1, f.countRows(t, "ledger_events"))
	assert.Equal(t, before, snapshot())

	again := f.reread(t, false, old, refused)
	assert.Zero(t, again.EventsCreated)
	assert.Zero(t, again.EventsIncomplete)
	assert.Equal(t, events+1, f.countRows(t, "ledger_events"))
	assert.Equal(t, before, snapshot())
}

// TestRereadWalletHistory_AddressAddedBeforeOutflowsWereMarked: the cursor
// speaks for the address already, so no sync reads the chain again for it.
func TestRereadWalletHistory_AddressAddedBeforeOutflowsWereMarked(t *testing.T) {
	f := newSkipFixture(t)
	sent, late := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4()), tokenMove("0x01", "b", "0xlate", "0xshop", f.inMonth4())
	require.Equal(t, int32(1), f.sync(t, sent).LedgerEventsCreated)
	f.setAddresses(t, "0xhot,0xlate")
	_, err := testDB.Pool.Exec(f.ctx, `UPDATE ledger_cursors SET addresses = '0xhot,0xlate' WHERE account_id = $1`, f.hot.ID)
	require.NoError(t, err)
	require.Empty(t, f.sync(t).LedgerErrors)
	require.Zero(t, f.burn(t, f.user, nil).SkippedMovements)

	for range 2 {
		got := f.reread(t, false, sent, late)
		assert.Equal(t, int32(1), got.EventsIncomplete)
		assert.Equal(t, int32(1), f.burn(t, f.user, nil).SkippedMovements, "counted once however often it is read")
	}
}

// TestRereadWalletHistory_NamesAnEventWithoutALeg: a coin was sent and a token
// moved in the same transaction while the catalogue refused it. The event is not
// whole, whichever way the token went, and an outflow is on the burn.
func TestRereadWalletHistory_NamesAnEventWithoutALeg(t *testing.T) {
	for name, tc := range map[string]struct {
		from, to string
		burn     int32
	}{
		"the token came":     {from: "0xshop", to: "0xhot"},
		"the token was sent": {from: "0xhot", to: "0xshop", burn: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSkipFixture(t)
			coin := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4())
			coin.ContractAddress, coin.Symbol, coin.Amount = "", "BNB", "3"
			token := tokenMove("0x01", "b", tc.from, tc.to, f.inMonth4())
			f.catalogue.refuses = "SKPTKN"
			require.Equal(t, int32(1), f.sync(t, coin, token).LedgerEventsCreated)
			_, err := testDB.Pool.Exec(f.ctx, "DELETE FROM ledger_skipped_outflows") // as before skips were kept
			require.NoError(t, err)
			f.catalogue.refuses = ""

			got := f.reread(t, false, coin, token)
			assert.True(t, got.Complete)
			assert.Zero(t, got.EventsCreated)
			assert.Zero(t, got.MovementsSkipped)
			assert.Equal(t, int32(1), got.EventsIncomplete)
			require.Len(t, got.Errors, 1)
			assert.Contains(t, got.Errors[0], "0x01 b")
			assert.Equal(t, tc.burn, f.burn(t, f.user, nil).SkippedMovements)
		})
	}
}
