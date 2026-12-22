//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	alchemyadapter "github.com/foxcool/greedy-eye/internal/adapter/alchemy"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/provider"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	storecrypto "github.com/foxcool/greedy-eye/internal/store/crypto"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// transferRow is one movement as the provider reports it, coin on bsc.
func transferRow(tx, id, from, to string) string {
	return fmt.Sprintf(`{"blockNum":"0x7","uniqueId":"%s:%s","hash":"%s","from":"%s","to":"%s","category":"external",`+
		`"rawContract":{"value":"0x1f4"},"metadata":{"blockTimestamp":"2026-01-01T00:00:00Z"}}`, tx, id, tx, from, to)
}

func transfersRaw(rows ...string) string {
	return `{"chain":"bsc","block":7,"transfers":[` + strings.Join(rows, ",") + `]}`
}

// recordedEvent writes an event the way a wallet sync left it before events
// named a counterparty.
func recordedEvent(t *testing.T, s *PortfolioStore, accountID, assetID, ref string, kind entity.LedgerEventKind, raw string, edit ...func(*entity.LedgerEvent)) string {
	t.Helper()
	dir := entity.LedgerOut
	if kind == entity.LedgerKindTransferIn {
		dir = entity.LedgerIn
	}
	e := &entity.LedgerEvent{
		AccountID: accountID, Kind: kind, ExternalRef: ref, Source: entity.LedgerSyncSource(alchemyadapter.ProviderName),
		ExecutedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Raw: json.RawMessage(raw),
		Legs: []entity.LedgerLeg{{AssetID: assetID, Direction: dir, Role: entity.LedgerRolePrincipal,
			Amount: decimal.NewFromInt(500), Decimals: 18, Chain: "bsc"}},
	}
	for _, f := range edit {
		f(e)
	}
	created, err := s.CreateLedgerEvent(t.Context(), e)
	require.NoError(t, err)
	return created.ID
}

func counterparties(t *testing.T) map[string]string {
	t.Helper()
	rows, err := testDB.Pool.Query(t.Context(), "SELECT id::text, COALESCE(counterparty, '<null>') FROM ledger_events")
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, counterparty string
		require.NoError(t, rows.Scan(&id, &counterparty))
		out[id] = counterparty
	}
	require.NoError(t, rows.Err())
	return out
}

// ledgerDump is every ledger row whole, legs included, less the named columns.
func ledgerDump(t *testing.T, without ...string) string {
	t.Helper()
	var dump string
	require.NoError(t, testDB.Pool.QueryRow(t.Context(), `
		SELECT (SELECT jsonb_agg(to_jsonb(e) - $1::text[] ORDER BY e.id) FROM ledger_events e)::text
		    || (SELECT jsonb_agg(to_jsonb(l) ORDER BY l.id) FROM ledger_legs l)::text`, append([]string{}, without...)).Scan(&dump)) // a nil slice is NULL, and so is all it is taken from
	return dump
}

func adminContext(t *testing.T) context.Context {
	t.Helper()
	admin := createTestUser(t, NewUserStore(testDB.Pool))
	admin.Roles = []string{"admin"}
	return middleware.ContextWithUser(t.Context(), admin)
}

func backfillCounterparties(t *testing.T, h *portfolio.Handler, ctx context.Context) *apiv1.BackfillCounterpartiesResponse {
	t.Helper()
	resp, err := h.BackfillCounterparties(ctx, connect.NewRequest(&apiv1.BackfillCounterpartiesRequest{}))
	require.NoError(t, err)
	m := resp.Msg
	assert.Equal(t, m.EventsRead, m.CounterpartiesSet+m.NoSingleCounterparty+m.UnreadableRaw+m.Refused, "every event read is accounted for")
	return m
}

func recordedTransfers() map[string]portfolio.RecordedTransferFunc {
	return provider.New(ratelimit.NewRegistry()).RecordedTransfers()
}

// Events recorded before counterparties existed are given one by the sync's
// own rule, an own transfer leaves the unclassified list, nothing else on any
// row changes, and a second run writes nothing.
func TestBackfillCounterparties_PreExistingEvents(t *testing.T) {
	f := newExpenseFixture(t)
	h := f.handler.WithRecordedTransfers(recordedTransfers())
	admin := adminContext(t)
	out, in := entity.LedgerKindTransferOut, entity.LedgerKindTransferIn
	add := func(ref string, kind entity.LedgerEventKind, raw string, edit ...func(*entity.LedgerEvent)) string {
		return recordedEvent(t, f.store, f.hot.ID, f.usdt.ID, ref, kind, raw, edit...)
	}

	own := add("own", out, transfersRaw(transferRow("0x01", "a", "0xHOT", "0xCOLD")))
	outside := add("outside", out, transfersRaw(transferRow("0x02", "a", "0xhot", "0xOTC")))
	inflow := add("inflow", in, transfersRaw(transferRow("0x03", "a", "0xPayer", "0xhot")))
	sameTwice := add("same twice", out, transfersRaw(transferRow("0x04", "a", "0xhot", "0xotc"), transferRow("0x04", "b", "0xhot", "0xOTC")))
	several := add("several", out, transfersRaw(transferRow("0x05", "a", "0xhot", "0xotc"), transferRow("0x05", "b", "0xhot", "0xcold")))
	noRaw := add("no raw", out, `{}`)
	wrongShape := add("wrong shape", out, `{"chain":"bsc","transfers":"0xotc"}`)
	// The readable half names one address; the other half could name another.
	halfRaw := add("half raw", out, transfersRaw(transferRow("0x06", "a", "0xhot", "0xotc"), `{"to":"0xcold"}`))
	kept := add("already named", out, transfersRaw(transferRow("0x07", "a", "0xhot", "0xotc")),
		func(e *entity.LedgerEvent) { e.Counterparty = "0xkept" })
	classified := add("classified", out, transfersRaw(transferRow("0x08", "a", "0xhot", "0xcold")),
		func(e *entity.LedgerEvent) { e.ExpenseKind, e.CategoryID = entity.ExpenseSpend, f.food })
	trade := add("trade", entity.LedgerKindTrade, transfersRaw(transferRow("0x09", "a", "0xhot", "0xotc")))
	imported := add("imported", out, transfersRaw(transferRow("0x0a", "a", "0xhot", "0xotc")),
		func(e *entity.LedgerEvent) { e.Source = string(entity.SourceManual) })

	listed := func() []string {
		var ids []string
		for _, o := range f.unclassified(t, f.hot.ID, 100) {
			ids = append(ids, o.Event.Id)
		}
		return ids
	}
	require.Contains(t, listed(), own, "without a counterparty an own transfer looks like spending")

	_, err := h.BackfillCounterparties(f.owner(), connect.NewRequest(&apiv1.BackfillCounterpartiesRequest{}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "the owner is not an admin")

	before := ledgerDump(t, "counterparty", "updated_at")
	first := backfillCounterparties(t, h, admin)
	assert.Equal(t, map[string]string{
		own: "0xcold", outside: "0xotc", inflow: "0xpayer", sameTwice: "0xotc", classified: "0xcold",
		several: "<null>", noRaw: "<null>", wrongShape: "<null>", halfRaw: "<null>",
		kept: "0xkept", trade: "<null>", imported: "<null>",
	}, counterparties(t))
	assert.Equal(t, int32(9), first.EventsRead)
	assert.Equal(t, int32(5), first.CounterpartiesSet)
	assert.Equal(t, int32(1), first.NoSingleCounterparty)
	assert.Equal(t, int32(3), first.UnreadableRaw)
	assert.Zero(t, first.Refused)
	assert.Empty(t, first.UnreadableAccountIds)
	assert.Equal(t, before, ledgerDump(t, "counterparty", "updated_at"), "amounts, legs, kinds and classifications stay")

	after := listed()
	assert.NotContains(t, after, own, "the own transfer is no longer offered as spending")
	assert.Contains(t, after, outside)

	// The write itself refuses too: a sync may name one between read and write.
	set, err := f.store.SetLedgerEventCounterparty(t.Context(), kept, "0xother")
	require.NoError(t, err)
	assert.False(t, set)

	whole := ledgerDump(t)
	assert.Contains(t, whole, "0xkept")
	second := backfillCounterparties(t, h, admin)
	assert.Zero(t, second.CounterpartiesSet, "a second run sets nothing")
	assert.Equal(t, whole, ledgerDump(t), "and touches no row, updated_at included")
}

// An owner with an account this instance cannot read gets nothing written,
// whichever of their accounts the event is on; another owner is not held up;
// and once the account reads again the same call finishes the work.
func TestBackfillCounterparties_UnknownOwnAddressesRefused(t *testing.T) {
	pool := getTestPool(t)
	admin := adminContext(t)
	asset := createTestAsset(t, NewMarketDataStore(pool), "Backfill Coin")
	here := NewPortfolioStore(pool, WithEncryptor(testEncryptor(t, 7)))
	elsewhere := NewPortfolioStore(pool, WithEncryptor(testEncryptor(t, 9)))
	wallet := func(s *PortfolioStore, u *entity.User, name string, data map[string]string) *entity.Account {
		a, err := s.CreateAccount(t.Context(), &entity.Account{UserID: u.ID, Name: name, Type: entity.AccountTypeWallet, Data: data})
		require.NoError(t, err)
		return a
	}
	handler := func(s *PortfolioStore) *portfolio.Handler {
		return portfolio.NewHandler(s, slog.New(slog.DiscardHandler)).WithRecordedTransfers(recordedTransfers())
	}

	owner, neighbour := createTestUser(t, NewUserStore(pool)), createTestUser(t, NewUserStore(pool))
	// A secret beside the address, so that the row is sealed.
	hot := wallet(here, owner, "hot", map[string]string{"address": "0xhot", "api_key": "k"})
	lost := wallet(elsewhere, owner, "lost", map[string]string{"address": "0xlost", "api_key": "k"})
	next := wallet(here, neighbour, "neighbour", map[string]string{"address": "0xnext", "api_key": "k"})
	blank := wallet(here, neighbour, "no address", map[string]string{"api_key": "k"})

	event := func(a *entity.Account, from, to string) string {
		return recordedEvent(t, here, a.ID, asset.ID, from+to, entity.LedgerKindTransferOut, transfersRaw(transferRow("0x01", "a", from, to)))
	}
	onHot, onLost := event(hot, "0xhot", "0xotc"), event(lost, "0xlost", "0xotc")
	onNext, onBlank := event(next, "0xnext", "0xotc"), event(blank, "0xblank", "0xotc")

	got := backfillCounterparties(t, handler(here), admin)
	assert.Equal(t, map[string]string{onHot: "<null>", onLost: "<null>", onNext: "0xotc", onBlank: "<null>"}, counterparties(t))
	assert.Equal(t, int32(3), got.Refused)
	assert.Equal(t, []string{lost.ID}, got.UnreadableAccountIds, "named once, and only the one to repair")

	both, err := storecrypto.NewEncryptor([]byte(strings.Repeat("\x07", 32)), []byte(strings.Repeat("\x09", 32)))
	require.NoError(t, err)
	got = backfillCounterparties(t, handler(NewPortfolioStore(pool, WithEncryptor(both))), admin)
	assert.Equal(t, map[string]string{onHot: "0xotc", onLost: "0xotc", onNext: "0xotc", onBlank: "<null>"}, counterparties(t))
	assert.Equal(t, int32(1), got.Refused, "the account with no address stays")
	assert.Empty(t, got.UnreadableAccountIds)
}

type fixedWalletSyncer []entity.WalletBalance

func (s fixedWalletSyncer) SyncWallet(context.Context, string, []string) ([]entity.WalletBalance, error) {
	return s, nil
}

// recordedReader serves provider rows as one complete read of the chain.
type recordedReader []string

func (r recordedReader) ReadTransfers(_ context.Context, _, chain string, _, _ uint64) (entity.TransferBatch, error) {
	batch := entity.TransferBatch{Next: 100}
	for _, row := range r {
		t, err := alchemyadapter.RecordedTransfer(chain, json.RawMessage(row))
		if err != nil {
			return batch, err
		}
		t.Raw = json.RawMessage(row)
		batch.Transfers = append(batch.Transfers, t)
	}
	return batch, nil
}

func (r recordedReader) TransferReaderFor(context.Context, string, string) (entity.TransferReader, string, error) {
	return r, alchemyadapter.ProviderName, nil
}

// The backfill agrees with the sync: wiping what a real sync wrote and filling
// it again gives the same counterparty on every event.
func TestBackfillCounterparties_AgreesWithSync(t *testing.T) {
	f := newExpenseFixture(t)
	_, err := f.store.UpdateAccount(t.Context(), &entity.Account{ID: f.hot.ID,
		Data: map[string]string{"addresses": "0xHot,0xHot2", "chain": "bsc"}}, []string{"data"})
	require.NoError(t, err)
	h := f.handler.WithRecordedTransfers(recordedTransfers()).
		WithWalletSyncer(fixedWalletSyncer{{Symbol: "BNB", Amount: "1", Decimals: 18, Chain: "bsc"}}).
		WithTransferReaderSource(recordedReader{
			transferRow("0x01", "a", "0xhot", "0xcold"),
			transferRow("0x02", "a", "0xhot2", "0xOTC"),
			transferRow("0x03", "a", "0xpayer", "0xhot2"),
			transferRow("0x04", "a", "0xhot", "0xotc"), transferRow("0x04", "b", "0xhot", "0xcold"),
			transferRow("0x05", "a", "0xhot", "0xhot2"),
			transferRow("0x06", "a", "0xhot", "0xotc"), transferRow("0x06", "b", "0xotc", "0xhot"),
			// A zero amount gets no leg, but its addresses still count.
			transferRow("0x07", "a", "0xhot", "0xotc"),
			strings.Replace(transferRow("0x07", "b", "0xhot", "0xdust"), "0x1f4", "0x0", 1),
		})

	synced, err := h.SyncAccount(f.owner(), connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: f.hot.ID, BackfillLedger: true}))
	require.NoError(t, err)
	require.Equal(t, int32(7), synced.Msg.LedgerEventsCreated, "%v", synced.Msg.LedgerErrors)

	want := counterparties(t)
	named := 0
	for _, c := range want {
		if c != "<null>" {
			named++
		}
	}
	require.Equal(t, 3, named, "%v", want)

	_, err = testDB.Pool.Exec(t.Context(), "UPDATE ledger_events SET counterparty = NULL")
	require.NoError(t, err)
	backfillCounterparties(t, h, adminContext(t))
	assert.Equal(t, want, counterparties(t))
}
