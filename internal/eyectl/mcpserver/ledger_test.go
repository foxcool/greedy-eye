package mcpserver

import (
	"strings"
	"testing"
	"time"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// TestListLedgerRequest: account_id is required, the filters and paging pass
// through, and a bad bound is refused naming its field instead of dropped.
func TestListLedgerRequest(t *testing.T) {
	if _, err := listLedgerRequest(callWith(map[string]any{})); err == nil {
		t.Error("a call without account_id must be refused")
	}
	if _, err := listLedgerRequest(callWith(map[string]any{"account_id": "a", "executed_to": "2026-12-01"})); err == nil ||
		!strings.Contains(err.Error(), "executed_to") {
		t.Errorf("a date without time must be refused naming executed_to, got %v", err)
	}
	if _, err := listLedgerRequest(callWith(map[string]any{"account_id": "a", "executed_from": "yesterday"})); err == nil ||
		!strings.Contains(err.Error(), "executed_from") {
		t.Errorf("a bad executed_from must be refused naming it, got %v", err)
	}

	in, err := listLedgerRequest(callWith(map[string]any{
		"account_id": "a", "asset_id": "btc", "executed_from": "2026-11-01T00:00:00Z",
		"page_size": float64(50), "page_token": "t", "payee": "shop",
	}))
	if err != nil {
		t.Fatalf("listLedgerRequest: %v", err)
	}
	if in.GetAccountId() != "a" || in.GetAssetId() != "btc" || in.GetPageSize() != 50 || in.GetPageToken() != "t" || in.GetPayee() != "shop" {
		t.Errorf("request = %v", in)
	}
	if !in.GetExecutedFrom().AsTime().Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("executed_from = %v", in.GetExecutedFrom())
	}
	if in.ExecutedTo != nil {
		t.Errorf("an omitted executed_to must stay unset, got %v", in.ExecutedTo)
	}
}

// TestLedgerExtras_LegsInAssetUnits: the raw scaled leg amount is repeated in
// asset units, the answer says which is which, and a page with a token says
// more remain.
func TestLedgerExtras_LegsInAssetUnits(t *testing.T) {
	resp := &apiv1.ListLedgerResponse{
		Events: []*apiv1.LedgerEvent{{
			Id: "e1", Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRADE, Payee: new("Corner Shop"),
			ExecutedAt: timestamppb.New(time.Date(2026, 11, 3, 8, 0, 0, 0, time.UTC)),
			Legs: []*apiv1.LedgerLeg{
				{AssetId: "btc", Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN,
					Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL, Amount: "10000000", Decimals: 8},
				{AssetId: "usdt", Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_OUT,
					Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_FEE, Amount: "6000000", Decimals: 6, Chain: "tron"},
			},
		}},
		NextPageToken: "next",
	}
	extras := ledgerExtras(resp)
	ev := extras["events_human"].([]map[string]any)[0]
	if ev["id"] != "e1" || ev["kind"] != "trade" || ev["executed_at"] != "2026-11-03T08:00:00Z" || ev["payee"] != "Corner Shop" {
		t.Errorf("event = %v", ev)
	}
	legs := ev["legs"].([]map[string]any)
	if legs[0]["amount"] != "0.1" || legs[0]["direction"] != "in" || legs[0]["role"] != "principal" {
		t.Errorf("leg 0 = %v", legs[0])
	}
	if legs[1]["amount"] != "6" || legs[1]["chain"] != "tron" {
		t.Errorf("leg 1 = %v", legs[1])
	}
	if _, ok := legs[0]["chain"]; ok {
		t.Errorf("a leg with no chain must not carry one, got %v", legs[0])
	}
	if note := extras["amount_note"].(string); !strings.Contains(note, "raw integer scaled by") {
		t.Errorf("amount note = %s", note)
	}
	if note := extras["page_note"].(string); !strings.Contains(note, "MORE REMAIN") || !strings.Contains(note, `"next"`) {
		t.Errorf("page note = %s", note)
	}
	if note := ledgerPageNote(0, ""); !strings.Contains(note, "last page") {
		t.Errorf("last page note = %s", note)
	}
}

// TestLedgerExtras_SubSecondExecutedAt: a sub-second executed_at survives in
// events_human, so two events matched against an export do not appear to share
// a time.
func TestLedgerExtras_SubSecondExecutedAt(t *testing.T) {
	resp := &apiv1.ListLedgerResponse{
		Events: []*apiv1.LedgerEvent{{
			Id: "e1", Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT,
			ExecutedAt: timestamppb.New(time.Date(2026, 1, 2, 8, 0, 0, 123000000, time.UTC)),
		}},
	}
	extras := ledgerExtras(resp)
	ev := extras["events_human"].([]map[string]any)[0]
	if ev["executed_at"] != "2026-01-02T08:00:00.123Z" {
		t.Errorf("executed_at = %v, want 2026-01-02T08:00:00.123Z", ev["executed_at"])
	}
}

// TestListLedgerIsReadOnly: the ledger is readable without mutations and,
// being a read, takes no dry_run.
func TestListLedgerIsReadOnly(t *testing.T) {
	off := New(config.Config{}, &backend.Clients{}).ListTools()
	st, ok := off["eye_list_ledger"]
	if !ok {
		t.Fatal("eye_list_ledger missing with mutations off")
	}
	if a := st.Tool.Annotations; a.ReadOnlyHint == nil || !*a.ReadOnlyHint {
		t.Error("eye_list_ledger must be read-only")
	}
	props := st.Tool.InputSchema.Properties
	for _, p := range []string{"account_id", "asset_id", "executed_from", "executed_to", "page_size", "page_token"} {
		if _, ok := props[p]; !ok {
			t.Errorf("eye_list_ledger has no %s", p)
		}
	}
	if _, ok := props["dry_run"]; ok {
		t.Error("eye_list_ledger is a read and must not take dry_run")
	}
}
