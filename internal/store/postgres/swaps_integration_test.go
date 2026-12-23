//go:build integration

package postgres

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
)

// arrive writes an arrival of whole units of USDT on a chain.
func (f *spendingFixture) arrive(t *testing.T, accountID, chain, units string, at time.Time) *entity.LedgerEvent {
	t.Helper()
	e, err := f.store.CreateLedgerEvent(f.ctx, &entity.LedgerEvent{
		AccountID: accountID, Kind: entity.LedgerKindTransferIn, ExecutedAt: at, Counterparty: "0xbridge",
		Source: entity.LedgerSyncSource("alchemy"),
		Legs: []entity.LedgerLeg{{
			AssetID: f.usdt.ID, Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal,
			Amount: decimal.RequireFromString(units).Shift(6), Decimals: 6, Chain: chain,
		}},
	})
	require.NoError(t, err)
	return e
}

func (f *spendingFixture) candidates(t *testing.T, u *entity.User) []*apiv1.SwapCandidate {
	t.Helper()
	resp, err := f.handler.ListSwapCandidates(middleware.ContextWithUser(f.ctx, u), connect.NewRequest(&apiv1.ListSwapCandidatesRequest{
		From: timestamppb.New(f.months[0]), To: timestamppb.New(time.Now()), QuoteAssetId: &f.usd.ID,
	}))
	require.NoError(t, err)
	assert.True(t, resp.Msg.SearchEnabled)
	return resp.Msg.Candidates
}

func (f *spendingFixture) confirm(u *entity.User, outflow, arrival string, dryRun *bool) (*apiv1.ConfirmSwapResponse, error) {
	resp, err := f.handler.ConfirmSwap(middleware.ContextWithUser(f.ctx, u), connect.NewRequest(&apiv1.ConfirmSwapRequest{
		OutflowEventId: outflow, ArrivalEventId: arrival, DryRun: dryRun, QuoteAssetId: &f.usd.ID,
	}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func (f *spendingFixture) classify(t *testing.T, eventID string, kind apiv1.ExpenseKind, categoryID *string) {
	t.Helper()
	resp, err := f.handler.ClassifyOutflows(f.owner(), connect.NewRequest(&apiv1.ClassifyOutflowsRequest{
		DryRun: new(false), Classifications: []*apiv1.OutflowClassification{{EventId: eventID, Kind: kind, CategoryId: categoryID}},
	}))
	require.NoError(t, err)
	require.Zero(t, resp.Msg.Failed, "%v", resp.Msg.Items)
}

func (f *spendingFixture) event(t *testing.T, id string) *entity.LedgerEvent {
	t.Helper()
	events, _, err := f.store.ListLedgerEvents(f.ctx, portfolio.ListLedgerOpts{IDs: []string{id}})
	require.NoError(t, err)
	require.Len(t, events, 1)
	return events[0]
}

// swapFixture is six months of 1000 of spending and, in the fifth, an
// unclassified 500 that came back on another chain as 495.
func swapFixture(t *testing.T) (f *spendingFixture, sent, came *entity.LedgerEvent) {
	t.Helper()
	f = newSpendingFixture(t)
	f.history(t)
	at := f.months[4].AddDate(0, 0, 9)
	sent = f.spend(t, f.hot.ID, "0xbridge", "500", at, "", "")
	came = f.arrive(t, f.hot.ID, "polygon", "495", at.Add(time.Minute))
	return f, sent, came
}

// TestPossibleSwaps_ChangeNoSum: with the search on, off, and with nothing to
// find, every figure of the report and the burn is the same but the ones that
// name the possible swaps.
func TestPossibleSwaps_ChangeNoSum(t *testing.T) {
	f, _, came := swapFixture(t)
	// read is both answers, and both without what names the possible swaps.
	read := func() (*apiv1.GetSpendingReportResponse, *apiv1.GetBurnResponse, *apiv1.GetSpendingReportResponse, *apiv1.GetBurnResponse) {
		report, burn := f.report(t, f.user, f.months[0], f.months[5].AddDate(0, 1, 0), nil), f.burn(t, f.user, nil)
		r, b := proto.CloneOf(report), proto.CloneOf(burn)
		r.PossibleSwaps, b.PossibleSwaps, b.ObservedPossibleSwapValue = nil, nil, nil
		for _, m := range b.Months {
			m.PossibleSwaps = nil
		}
		return r, b, report, burn
	}
	onReport, onBurn, report, burn := read()
	assert.Equal(t, "650000", report.Value, "the possible swap is in the sum")
	assert.Equal(t, int32(1), report.PossibleSwaps.GetEvents())
	assert.Equal(t, "50000", report.PossibleSwaps.GetValue())
	assert.Equal(t, "108333", burn.GetMonthlyValue())
	assert.Equal(t, "50000", burn.PossibleSwaps.GetValue())
	assert.Equal(t, "50000", burn.Months[4].PossibleSwaps.GetValue())
	assert.Equal(t, "0", burn.Months[3].PossibleSwaps.GetValue())
	assert.Equal(t, "8333", burn.GetObservedPossibleSwapValue())

	on := f.handler
	f.handler = on.WithSwapSearch(false)
	offReport, offBurn, report, burn := read()
	assert.True(t, proto.Equal(onReport, offReport))
	assert.True(t, proto.Equal(onBurn, offBurn))
	assert.Nil(t, report.PossibleSwaps)
	assert.Nil(t, burn.PossibleSwaps)
	assert.Nil(t, burn.ObservedPossibleSwapValue)
	assert.Nil(t, burn.Months[4].PossibleSwaps)
	list, err := f.handler.ListSwapCandidates(f.owner(), connect.NewRequest(&apiv1.ListSwapCandidatesRequest{
		From: timestamppb.New(f.months[0]), To: timestamppb.New(time.Now()), QuoteAssetId: &f.usd.ID}))
	require.NoError(t, err)
	assert.False(t, list.Msg.SearchEnabled)
	assert.Empty(t, list.Msg.Candidates)

	f.handler = on
	_, err = testDB.Pool.Exec(f.ctx, "DELETE FROM ledger_events WHERE id = $1", came.ID)
	require.NoError(t, err)
	noneReport, noneBurn, report, _ := read()
	assert.True(t, proto.Equal(onReport, noneReport))
	assert.True(t, proto.Equal(onBurn, noneBurn))
	assert.Zero(t, report.PossibleSwaps.GetEvents())
}

// TestConfirmSwap: a plan writes nothing; the commit takes the outflow out of
// the burn and off the list, and holds the arrival for it.
func TestConfirmSwap(t *testing.T) {
	f, sent, came := swapFixture(t)
	listed := f.candidates(t, f.user)
	require.Len(t, listed, 1)
	assert.Equal(t, sent.ID, listed[0].Outflow.EventId)
	assert.Equal(t, "hot", listed[0].Outflow.AccountName)
	require.Len(t, listed[0].Arrivals, 1)
	assert.Equal(t, came.ID, listed[0].Arrivals[0].Arrival.EventId)
	assert.Equal(t, "polygon", listed[0].Arrivals[0].Arrival.Chain)
	assert.Equal(t, "500", listed[0].Arrivals[0].GetLossValue())
	assert.Equal(t, int64(60), listed[0].Arrivals[0].SecondsAfter)
	assert.True(t, listed[0].Arrivals[0].Suggested)

	plan, err := f.confirm(f.user, sent.ID, came.ID, nil)
	require.NoError(t, err)
	assert.True(t, plan.DryRun)
	assert.Equal(t, came.ID, plan.Swap.Arrivals[0].Arrival.EventId)
	assert.Empty(t, f.event(t, sent.ID).ExpenseKind)

	_, err = f.confirm(f.user, sent.ID, came.ID, new(false))
	require.NoError(t, err)
	got := f.event(t, sent.ID)
	assert.Equal(t, entity.ExpenseOwnTransfer, got.ExpenseKind)
	assert.Equal(t, came.ID, got.ArrivalEventID)
	assert.Empty(t, f.candidates(t, f.user))
	burn := f.burn(t, f.user, nil)
	assert.Equal(t, "100000", burn.GetMonthlyValue())
	assert.Zero(t, burn.PossibleSwaps.GetEvents())

	again, err := f.confirm(f.user, sent.ID, came.ID, new(false))
	require.NoError(t, err)
	assert.True(t, again.Unchanged)
}

// TestConfirmSwap_OneArrivalForOneOutflow: refused by the rule, and by the
// database when two confirmations race past it. Any other classification of the
// first outflow frees the arrival.
func TestConfirmSwap_OneArrivalForOneOutflow(t *testing.T) {
	f, first, came := swapFixture(t)
	second := f.spend(t, f.cold.ID, "0xbridge", "498", first.ExecutedAt.Add(time.Second), "", "")
	_, err := f.confirm(f.user, first.ID, came.ID, new(false))
	require.NoError(t, err)

	for _, dryRun := range []bool{true, false} {
		_, err = f.confirm(f.user, second.ID, came.ID, &dryRun)
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "dry_run %v", dryRun)
	}
	_, err = f.store.ConfirmLedgerArrival(f.ctx, second.ID, came.ID)
	require.ErrorIs(t, err, store.ErrAlreadyExists)
	assert.Empty(t, f.event(t, second.ID).ExpenseKind)

	f.classify(t, first.ID, apiv1.ExpenseKind_EXPENSE_KIND_SPEND, &f.food)
	freed := f.event(t, first.ID)
	assert.Empty(t, freed.ArrivalEventID)
	assert.Zero(t, freed.ArrivalConfirmedAt)
	_, err = f.confirm(f.user, first.ID, came.ID, new(false))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "spending is not turned into a transfer in passing")
	_, err = f.confirm(f.user, second.ID, came.ID, new(false))
	require.NoError(t, err)
	assert.Equal(t, came.ID, f.event(t, second.ID).ArrivalEventID)
}

// TestConfirmSwap_OneOwner: neither side may be somebody else's, whoever asks.
func TestConfirmSwap_OneOwner(t *testing.T) {
	f, sent, _ := swapFixture(t)
	other := f.otherUser(t)
	theirs, err := f.store.CreateAccount(f.ctx, &entity.Account{UserID: other.ID, Name: "theirs", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	foreign := f.arrive(t, theirs.ID, "polygon", "499", sent.ExecutedAt.Add(time.Second))

	require.Len(t, f.candidates(t, f.user)[0].Arrivals, 1, "the foreign arrival is not offered")
	assert.Empty(t, f.candidates(t, other))
	for _, u := range []*entity.User{f.user, other} {
		_, err = f.confirm(u, sent.ID, foreign.ID, new(false))
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	}
	changed, err := f.store.ConfirmLedgerArrival(f.ctx, sent.ID, foreign.ID)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Empty(t, f.event(t, sent.ID).ExpenseKind)
}

// TestConfirmSwap_ArrivalDeleted: the outflow stays an own transfer and is
// listed for attention. One marked by hand never had an arrival and is not.
func TestConfirmSwap_ArrivalDeleted(t *testing.T) {
	f, sent, came := swapFixture(t)
	byHand := f.spend(t, f.hot.ID, "0xbridge", "300", sent.ExecutedAt.Add(24*time.Hour), entity.ExpenseOwnTransfer, "")
	f.arrive(t, f.hot.ID, "polygon", "299", byHand.ExecutedAt.Add(time.Minute))
	_, err := f.confirm(f.user, sent.ID, came.ID, new(false))
	require.NoError(t, err)
	require.Empty(t, f.candidates(t, f.user))

	_, err = testDB.Pool.Exec(f.ctx, "DELETE FROM ledger_events WHERE id = $1", came.ID)
	require.NoError(t, err)
	got := f.event(t, sent.ID)
	assert.Equal(t, entity.ExpenseOwnTransfer, got.ExpenseKind)
	assert.Empty(t, got.ArrivalEventID)
	listed := f.candidates(t, f.user)
	require.Len(t, listed, 1)
	assert.Equal(t, sent.ID, listed[0].Outflow.EventId)
	assert.True(t, listed[0].ArrivalLost)
	burn := f.burn(t, f.user, nil)
	assert.Equal(t, "100000", burn.GetMonthlyValue(), "still not spending")
	assert.Zero(t, burn.PossibleSwaps.GetEvents())

	f.classify(t, sent.ID, apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER, nil)
	assert.Empty(t, f.candidates(t, f.user), "the owner said it needs no arrival")
	got = f.event(t, sent.ID)
	assert.Equal(t, entity.ExpenseOwnTransfer, got.ExpenseKind)
	assert.Zero(t, got.ArrivalConfirmedAt)
	assert.Equal(t, "100000", f.burn(t, f.user, nil).GetMonthlyValue())
}

// TestClassifyOutflows_OwnTransferAgainKeepsTheArrival: only a lost arrival is
// given up by repeating the classification.
func TestClassifyOutflows_OwnTransferAgainKeepsTheArrival(t *testing.T) {
	f, sent, came := swapFixture(t)
	_, err := f.confirm(f.user, sent.ID, came.ID, new(false))
	require.NoError(t, err)
	before := f.event(t, sent.ID)
	f.classify(t, sent.ID, apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER, nil)
	assert.Equal(t, before, f.event(t, sent.ID))
}

// brokenAsset is the real catalogue, failing on one asset.
type brokenAsset struct {
	*marketdata.Handler
	id     string
	onFail func()
}

func (c *brokenAsset) GetAsset(ctx context.Context, req *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	if req.Msg.Id == c.id {
		c.onFail()
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("catalogue down"))
	}
	return c.Handler.GetAsset(ctx, req)
}

// TestPossibleSwaps_FailedSearchLeavesTheSums: what only the search reads
// fails. The report, the burn and the runway answer as without the search and
// say that it failed; a caller who is gone still gets an error.
func TestPossibleSwaps_FailedSearchLeavesTheSums(t *testing.T) {
	f, _, came := swapFixture(t)
	other := createTestAsset(t, f.assets, "Swap proceeds")
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE ledger_legs SET asset_id = $1 WHERE event_id = $2", other.ID, came.ID)
	require.NoError(t, err)
	log := slog.New(slog.DiscardHandler)
	catalogue := &brokenAsset{Handler: marketdata.NewHandler(f.assets, log), id: other.ID, onFail: func() {}}
	broken := f.handler.WithMarketDataClient(catalogue)
	to := f.months[5].AddDate(0, 1, 0)

	f.handler = broken.WithSwapSearch(false)
	report, burn := f.report(t, f.user, f.months[0], to, nil), f.burn(t, f.user, nil)
	f.handler = broken
	gotReport, gotBurn := f.report(t, f.user, f.months[0], to, nil), f.burn(t, f.user, nil)
	runway, err := analytics.NewHandler(broken, log).WithMarketDataClient(catalogue).WithSettingsClient(f.settings).
		GetRunway(f.owner(), connect.NewRequest(&apiv1.GetRunwayRequest{QuoteAssetId: &f.usd.ID}))
	require.NoError(t, err)
	for _, warnings := range [][]string{gotReport.Warnings, gotBurn.Warnings, runway.Msg.Burn.Warnings} {
		require.NotEmpty(t, warnings)
		assert.Contains(t, strings.Join(warnings, "\n"), "search for swaps across chains failed")
	}
	assert.Equal(t, burn.GetMonthlyValue(), runway.Msg.Burn.GetMonthlyValue())
	gotReport.Warnings, gotBurn.Warnings = report.Warnings, burn.Warnings
	assert.True(t, proto.Equal(report, gotReport), "possible_swaps is absent, not zero")
	assert.True(t, proto.Equal(burn, gotBurn))

	ctx, cancel := context.WithCancel(f.owner())
	defer cancel()
	catalogue.onFail = cancel
	_, err = broken.GetBurn(ctx, connect.NewRequest(&apiv1.GetBurnRequest{QuoteAssetId: &f.usd.ID}))
	require.Error(t, err)
	assert.ErrorContains(t, err, "catalogue down", "the search's own error, not a warning")
}

// TestConfirmSwap_SurvivesReading: neither a sync over the same range nor a
// reread by hand touches the confirmation.
func TestConfirmSwap_SurvivesReading(t *testing.T) {
	f := newSkipFixture(t)
	out, in := tokenMove("0x01", "a", "0xhot", "0xbridge", f.inMonth4()), tokenMove("0x02", "b", "0xbridge", "0xhot", f.inMonth4())
	require.Equal(t, int32(2), f.sync(t, out, in).LedgerEventsCreated)
	ids := map[string]string{}
	rows, err := testDB.Pool.Query(f.ctx, "SELECT external_ref, id::text FROM ledger_events WHERE external_ref LIKE 'bsc:0x0%'")
	require.NoError(t, err)
	for rows.Next() {
		var ref, id string
		require.NoError(t, rows.Scan(&ref, &id))
		ids[ref] = id
	}
	require.NoError(t, rows.Err())
	changed, err := f.store.ConfirmLedgerArrival(f.ctx, ids["bsc:0x01"], ids["bsc:0x02"])
	require.NoError(t, err)
	require.True(t, changed)
	before := f.event(t, ids["bsc:0x01"])

	f.rewind(t)
	f.sync(t, out, in)
	assert.True(t, f.reread(t, false, out, in).Complete)
	after := f.event(t, ids["bsc:0x01"])
	assert.Equal(t, ids["bsc:0x02"], after.ArrivalEventID)
	assert.Equal(t, before, after)
}

// TestPossibleSwaps_EventWithoutALeg: a coin was sent for a token the catalogue
// refused, so the event looks like the sending half of a swap. Alone it is not
// offered; beside an unrelated arrival it is only a question, and in the sums.
func TestPossibleSwaps_EventWithoutALeg(t *testing.T) {
	f := newSkipFixture(t)
	coin := tokenMove("0x01", "a", "0xhot", "0xshop", f.inMonth4())
	coin.ContractAddress, coin.Symbol = "", "BNB"
	f.catalogue.refuses = "SKPTKN"
	require.Equal(t, int32(1), f.sync(t, coin, tokenMove("0x01", "b", "0xshop", "0xhot", f.inMonth4())).LedgerEventsCreated)
	assert.Empty(t, f.candidates(t, f.user))
	before := f.burn(t, f.user, nil)

	f.arrive(t, f.hot.ID, "polygon", "7", f.inMonth4().Add(time.Minute))
	listed := f.candidates(t, f.user)
	require.Len(t, listed, 1)
	assert.Empty(t, f.event(t, listed[0].Outflow.EventId).ExpenseKind, "nothing is decided for the owner")
	after := f.burn(t, f.user, nil)
	assert.Equal(t, before.GetMonthlyValue(), after.GetMonthlyValue())
	assert.Equal(t, before.Months[4].Value, after.Months[4].Value)
	assert.Equal(t, int32(1), after.PossibleSwaps.GetEvents())
}
