package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// fakeExpenses answers the expense RPCs from memory and records the requests.
// Any other call panics on the nil embedded client.
type fakeExpenses struct {
	apiv1connect.PortfolioServiceClient
	outflows   *apiv1.ListUnclassifiedOutflowsResponse
	classified *apiv1.ClassifyOutflowsResponse
	imported   *apiv1.ImportOutflowResponse
	accountErr error

	listReq     *apiv1.ListUnclassifiedOutflowsRequest
	classifyReq *apiv1.ClassifyOutflowsRequest
	importReq   *apiv1.ImportOutflowRequest
	created     *apiv1.CreateExpenseCategoryRequest
}

func (f *fakeExpenses) ListUnclassifiedOutflows(_ context.Context, r *connect.Request[apiv1.ListUnclassifiedOutflowsRequest]) (*connect.Response[apiv1.ListUnclassifiedOutflowsResponse], error) {
	f.listReq = r.Msg
	return connect.NewResponse(f.outflows), nil
}

func (f *fakeExpenses) ListAccounts(_ context.Context, r *connect.Request[apiv1.ListAccountsRequest]) (*connect.Response[apiv1.ListAccountsResponse], error) {
	if f.accountErr != nil {
		return nil, f.accountErr
	}
	// Two pages, so a name on the second one proves the walk.
	if r.Msg.GetPageToken() == "" {
		return connect.NewResponse(&apiv1.ListAccountsResponse{
			Accounts: []*apiv1.Account{{Id: "acc-1", Name: "Wallet A"}}, NextPageToken: "2",
		}), nil
	}
	return connect.NewResponse(&apiv1.ListAccountsResponse{Accounts: []*apiv1.Account{{Id: "acc-2", Name: "Wallet B"}}}), nil
}

func (f *fakeExpenses) ListExpenseCategories(context.Context, *connect.Request[apiv1.ListExpenseCategoriesRequest]) (*connect.Response[apiv1.ListExpenseCategoriesResponse], error) {
	return connect.NewResponse(&apiv1.ListExpenseCategoriesResponse{Categories: testCategories()}), nil
}

func (f *fakeExpenses) CreateExpenseCategory(_ context.Context, r *connect.Request[apiv1.CreateExpenseCategoryRequest]) (*connect.Response[apiv1.CreateExpenseCategoryResponse], error) {
	f.created = r.Msg
	return connect.NewResponse(&apiv1.CreateExpenseCategoryResponse{Category: &apiv1.ExpenseCategory{Id: "new", Name: r.Msg.GetName()}}), nil
}

func (f *fakeExpenses) ClassifyOutflows(_ context.Context, r *connect.Request[apiv1.ClassifyOutflowsRequest]) (*connect.Response[apiv1.ClassifyOutflowsResponse], error) {
	f.classifyReq = r.Msg
	return connect.NewResponse(f.classified), nil
}

func (f *fakeExpenses) ImportOutflow(_ context.Context, r *connect.Request[apiv1.ImportOutflowRequest]) (*connect.Response[apiv1.ImportOutflowResponse], error) {
	f.importReq = r.Msg
	return connect.NewResponse(f.imported), nil
}

type fakeAssets struct {
	apiv1connect.MarketDataServiceClient
	asked   [][]string
	lookups []*apiv1.FindOrCreateAssetRequest
	findErr error
}

func (f *fakeAssets) FindOrCreateAsset(_ context.Context, r *connect.Request[apiv1.FindOrCreateAssetRequest]) (*connect.Response[apiv1.FindOrCreateAssetResponse], error) {
	f.lookups = append(f.lookups, r.Msg)
	if f.findErr != nil {
		return nil, f.findErr
	}
	return connect.NewResponse(&apiv1.FindOrCreateAssetResponse{
		Asset: &apiv1.Asset{Id: "usdt", Symbol: new("USDT"), Name: "Tether"},
	}), nil
}

func (f *fakeAssets) ListAssets(_ context.Context, r *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	f.asked = append(f.asked, r.Msg.GetIds())
	return connect.NewResponse(&apiv1.ListAssetsResponse{Assets: []*apiv1.Asset{{Id: "usdt", Symbol: new("USDT"), Name: "Tether"}}}), nil
}

func testCategories() []*apiv1.ExpenseCategory {
	return []*apiv1.ExpenseCategory{
		{Id: "home", Name: "Housing", System: true},
		{Id: "food", Name: "Food", System: true},
		{Id: "rent", Name: "Rent", ParentId: new("home")},
	}
}

// callExpense runs a tool with mutations on and returns its text and whether it
// is an error.
func callExpense(t *testing.T, pf *fakeExpenses, md *fakeAssets, name string, args map[string]any) (string, bool) {
	t.Helper()
	st, ok := New(config.Config{EnableMutations: true}, &backend.Clients{Portfolio: pf, MarketData: md}).ListTools()[name]
	if !ok {
		t.Fatalf("%s not registered", name)
	}
	res, err := st.Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

func decodeObject(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	return out
}

func testOutflows() *apiv1.ListUnclassifiedOutflowsResponse {
	at := timestamppb.New(time.Date(2026, 11, 3, 8, 0, 0, 0, time.UTC))
	leg := func(chain string) []*apiv1.LedgerLeg {
		return []*apiv1.LedgerLeg{{
			AssetId: "usdt", Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_OUT,
			Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL, Amount: "12500000", Decimals: 6, Chain: chain,
		}}
	}
	return &apiv1.ListUnclassifiedOutflowsResponse{
		Outflows: []*apiv1.Outflow{
			{Counterparty: new("0xshop"), Event: &apiv1.LedgerEvent{
				Id: "e1", AccountId: "acc-2", Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRANSFER_OUT,
				ExecutedAt: at, Source: "sync:alchemy", ExternalRef: new("bsc:0xhash"), Legs: leg("bsc"),
			}},
			{Event: &apiv1.LedgerEvent{
				Id: "e2", AccountId: "gone", Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_WITHDRAWAL,
				ExecutedAt: at, Source: "llm_import", ExternalRef: new("row:7"), Payee: new("Corner Shop"), Legs: leg(""),
			}},
		},
		NextPageToken: "next",
		Warnings:      []string{"1 account of the owner cannot be read"},
	}
}

// TestListOutflows_RowIsRecognisable: a row carries what its owner recognises
// it by, the filters and paging reach the backend, and an incomplete answer
// says so.
func TestListOutflows_RowIsRecognisable(t *testing.T) {
	pf, md := &fakeExpenses{outflows: testOutflows()}, &fakeAssets{}
	text, isErr := callExpense(t, pf, md, "eye_list_unclassified_outflows", map[string]any{
		"account_id": "acc-2", "executed_from": "2026-11-01T00:00:00Z", "executed_to": "2026-12-01T00:00:00Z",
		"page_size": float64(50), "page_token": "tok", "payee": "shop",
	})
	if isErr {
		t.Fatal(text)
	}
	r := pf.listReq
	if r.GetAccountId() != "acc-2" || r.GetPageSize() != 50 || r.GetPageToken() != "tok" || r.GetPayee() != "shop" ||
		r.GetExecutedFrom().AsTime().Month() != time.November || r.GetExecutedTo().AsTime().Month() != time.December {
		t.Errorf("request = %v", r)
	}

	out := decodeObject(t, text)
	rows := out["outflows_human"].([]any)
	first, second := rows[0].(map[string]any), rows[1].(map[string]any)
	for key, want := range map[string]string{
		"event_id": "e1", "executed_at": "2026-11-03T08:00:00Z", "account": "Wallet B",
		"counterparty": "0xshop", "tx_hash": "0xhash", "kind": "transfer_out",
	} {
		if first[key] != want {
			t.Errorf("%s = %v, want %s", key, first[key], want)
		}
	}
	leg := first["legs"].([]any)[0].(map[string]any)
	if leg["asset"] != "USDT (Tether)" || leg["amount"] != "12.5" || leg["chain"] != "bsc" {
		t.Errorf("leg = %v", leg)
	}
	// An export's own id is not a transaction hash, and an unknown account keeps its id.
	if _, ok := second["tx_hash"]; ok || second["external_ref"] != "row:7" || second["payee"] != "Corner Shop" {
		t.Errorf("imported row = %v", second)
	}
	if _, ok := second["account"]; ok || second["account_id"] != "gone" {
		t.Errorf("unknown account = %v", second)
	}
	if len(md.asked) != 1 || len(md.asked[0]) != 1 {
		t.Errorf("each asset must be asked for once, got %v", md.asked)
	}

	if out["next_page_token"] != "next" || !strings.Contains(out["page_note"].(string), "MORE REMAIN") {
		t.Errorf("paging = %v / %v", out["next_page_token"], out["page_note"])
	}
	if !strings.HasPrefix(out["counterparty_note"].(string), "1 outflow(s)") {
		t.Errorf("counterparty_note = %v", out["counterparty_note"])
	}
	if len(out["warnings"].([]any)) != 1 {
		t.Errorf("warnings = %v", out["warnings"])
	}
}

// Names are an enrichment: losing them must not lose the list, and must be said.
func TestListOutflows_SurvivesUnreadableNames(t *testing.T) {
	pf := &fakeExpenses{outflows: testOutflows(), accountErr: errors.New("boom")}
	text, isErr := callExpense(t, pf, &fakeAssets{}, "eye_list_unclassified_outflows", nil)
	if isErr {
		t.Fatal(text)
	}
	out := decodeObject(t, text)
	if len(out["outflows_human"].([]any)) != 2 || !strings.Contains(out["names_note"].(string), "accounts: boom") {
		t.Errorf("out = %v", out)
	}
}

func TestListOutflows_RefusesBadBounds(t *testing.T) {
	for _, field := range []string{"executed_from", "executed_to"} {
		_, err := listOutflowsRequest(callWith(map[string]any{field: "last month"}))
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("a bad %s must be refused naming it, got %v", field, err)
		}
	}
}

// TestClassifyOutflows: dry_run is the default and is sent explicitly, short
// kinds are accepted, the category is named, and an item the backend turned
// into a transfer to self is called out.
func TestClassifyOutflows(t *testing.T) {
	const items = `[{"event_id":"e1","kind":"spend","category_id":"rent"},{"event_id":"e2","kind":"one_off","category_id":"food"},{"event_id":"e3","kind":"spend"}]`
	pf := &fakeExpenses{classified: &apiv1.ClassifyOutflowsResponse{
		DryRun: true, Changed: 2, Failed: 1,
		Items: []*apiv1.OutflowClassificationResult{
			{EventId: "e1", Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND, CategoryId: new("rent")},
			{EventId: "e2", Kind: apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER},
			{EventId: "e3", Error: new("a spend needs a category")},
		},
	}}
	text, isErr := callExpense(t, pf, nil, "eye_classify_outflows", map[string]any{"classifications": items})
	if isErr {
		t.Fatal(text)
	}
	if r := pf.classifyReq; r.DryRun == nil || !r.GetDryRun() {
		t.Error("dry_run omitted: want an explicit true")
	}
	if got := pf.classifyReq.GetClassifications()[1].GetKind(); got != apiv1.ExpenseKind_EXPENSE_KIND_ONE_OFF {
		t.Errorf("kind = %v", got)
	}
	out := decodeObject(t, text)
	note := out["classify_note"].(string)
	for _, want := range []string{"PLAN", "Would change: 2; already so: 0; failed: 1", "1 item(s) go to", "e2"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q: %s", want, note)
		}
	}
	human := out["items_human"].([]any)
	if got := human[0].(map[string]any)["category"]; got != "Housing / Rent" {
		t.Errorf("category = %v", got)
	}
	if got := human[2].(map[string]any); got["error"] == nil || got["kind"] != nil {
		t.Errorf("failed item = %v", got)
	}

	callExpense(t, pf, nil, "eye_classify_outflows", map[string]any{"classifications": items, "dry_run": false})
	if pf.classifyReq.GetDryRun() {
		t.Error("explicit dry_run=false must commit")
	}
	if text, isErr := callExpense(t, pf, nil, "eye_classify_outflows",
		map[string]any{"classifications": `[{"event_id":"e1","kind":"gift"}]`}); !isErr || !strings.Contains(text, "own_transfer") {
		t.Errorf("an unknown kind must be refused with the choices, got %s", text)
	}
}

// TestCreateExpenseCategory: the RPC has no dry run, so nothing may be created
// before dry_run=false, and the plan shows what the name would join.
func TestCreateExpenseCategory(t *testing.T) {
	pf := &fakeExpenses{}
	text, isErr := callExpense(t, pf, nil, "eye_create_expense_category", map[string]any{"name": " Utilities ", "parent_id": "home"})
	if isErr || pf.created != nil {
		t.Fatalf("a plan must not create: err=%v created=%v %s", isErr, pf.created, text)
	}
	plan := decodeObject(t, text)
	if plan["name"] != "Utilities" || plan["level"] != "subcategory of Housing" || plan["warning"] != nil {
		t.Errorf("plan = %v", plan)
	}
	if got := plan["existing_at_this_level"].([]any); len(got) != 1 || got[0] != "Rent" {
		t.Errorf("siblings = %v", got)
	}

	text, _ = callExpense(t, pf, nil, "eye_create_expense_category", map[string]any{"name": "food"})
	if w, _ := decodeObject(t, text)["warning"].(string); !strings.Contains(w, "already exists") {
		t.Errorf("a matching name must warn, got %q", w)
	}
	for _, args := range []map[string]any{
		{"name": "  "}, {"name": "X", "parent_id": "nope"}, {"name": "X", "parent_id": "rent"},
	} {
		if text, isErr := callExpense(t, pf, nil, "eye_create_expense_category", args); !isErr {
			t.Errorf("%v must be refused, got %s", args, text)
		}
	}

	if text, isErr = callExpense(t, pf, nil, "eye_create_expense_category",
		map[string]any{"name": "Utilities", "parent_id": "home", "dry_run": false}); isErr {
		t.Fatal(text)
	}
	if pf.created.GetName() != "Utilities" || pf.created.GetParentId() != "home" {
		t.Errorf("created = %v", pf.created)
	}
}

// TestImportOutflow: dry_run is the default, the plan repeats the row in names
// the user can confirm, and a missing txid is warned about.
func TestImportOutflow(t *testing.T) {
	args := map[string]any{
		"account_id": "acc-1", "asset_id": "usdt", "amount": "500", "executed_at": "2026-11-03T08:00:00Z",
		"category_id": "rent", "decimals": float64(0),
	}
	pf := &fakeExpenses{imported: &apiv1.ImportOutflowResponse{
		DryRun: true, Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND, CategoryId: new("rent"),
	}}
	text, isErr := callExpense(t, pf, &fakeAssets{}, "eye_import_outflow", args)
	if isErr {
		t.Fatal(text)
	}
	r := pf.importReq
	if r.DryRun == nil || !r.GetDryRun() {
		t.Error("dry_run omitted: want an explicit true")
	}
	if r.Decimals == nil || r.GetDecimals() != 0 {
		t.Errorf("decimals=0 is a real scale and must be sent, got %v", r.Decimals)
	}
	out := decodeObject(t, text)
	requested := out["requested"].(map[string]any)
	if requested["account"] != "Wallet A" || requested["asset"] != "USDT (Tether)" || requested["amount"] != "500" {
		t.Errorf("requested = %v", requested)
	}
	if out["category"] != "Housing / Rent" {
		t.Errorf("category = %v", out["category"])
	}
	if note := out["outflow_note"].(string); !strings.Contains(note, "PLAN") || !strings.Contains(note, "no txid") {
		t.Errorf("note = %s", note)
	}

	delete(args, "decimals")
	args["dry_run"] = false
	callExpense(t, pf, &fakeAssets{}, "eye_import_outflow", args)
	if pf.importReq.GetDryRun() || pf.importReq.Decimals != nil {
		t.Errorf("commit request = %v, want dry_run=false and no decimals", pf.importReq)
	}

	for _, bad := range []map[string]any{
		{"decimals": float64(-1)}, {"executed_at": "yesterday"}, {"amount": nil}, {"account_id": nil},
	} {
		broken := map[string]any{}
		for k, v := range args {
			broken[k] = v
		}
		for k, v := range bad {
			broken[k] = v
		}
		if _, err := importOutflowRequest(callWith(broken)); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}

func TestImportOutflowNote(t *testing.T) {
	in := &apiv1.ImportOutflowRequest{Txid: new("t")}
	skipped := importOutflowNote(in, &apiv1.ImportOutflowResponse{Skipped: true})
	if !strings.Contains(skipped, "Nothing is written") {
		t.Errorf("skipped = %s", skipped)
	}
	own := importOutflowNote(in, &apiv1.ImportOutflowResponse{Kind: apiv1.ExpenseKind_EXPENSE_KIND_OWN_TRANSFER})
	if !strings.Contains(own, "Recorded as own_transfer") || !strings.Contains(own, "not spending") {
		t.Errorf("own = %s", own)
	}
}

// TestExpenseDescriptionsWarn: the warnings that keep a client from inventing
// spending live in the descriptions; losing one silently would be a regression.
func TestExpenseDescriptionsWarn(t *testing.T) {
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{}).ListTools()
	for name, wants := range map[string][]string{
		"eye_list_unclassified_outflows": {"COUNT TOWARDS BURN", "Deposits to an exchange", "BackfillCounterparties", "NEVER guess"},
		"eye_classify_outflows":          {"NEVER guess", "own_transfer"},
		"eye_import_outflow":             {"NEVER guess", "WITHOUT one every commit"},
		"eye_list_ledger":                {"expense_kind", "category_id", "counterparty"},
	} {
		for _, want := range wants {
			if !strings.Contains(tools[name].Tool.Description, want) {
				t.Errorf("%s must say %q", name, want)
			}
		}
	}
	amount := tools["eye_import_outflow"].Tool.InputSchema.Properties["amount"].(map[string]any)["description"].(string)
	if !strings.Contains(amount, amountFormat) {
		t.Errorf("amount must state the format, got %s", amount)
	}
}

// TestImportOutflow_NamesTheAssetOfASymbol: a ticker is shown as the asset it
// resolved to, the lookup never creates one, and losing it keeps the plan.
func TestImportOutflow_NamesTheAssetOfASymbol(t *testing.T) {
	args := map[string]any{
		"account_id": "acc-1", "symbol": "usdt", "amount": "5", "executed_at": "2026-11-03T08:00:00Z",
		"category_id": "rent", "dry_run": false,
	}
	imported := &apiv1.ImportOutflowResponse{Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND}
	md := &fakeAssets{}
	text, isErr := callExpense(t, &fakeExpenses{imported: imported}, md, "eye_import_outflow", args)
	if isErr {
		t.Fatal(text)
	}
	if got := decodeObject(t, text)["requested"].(map[string]any)["asset"]; got != "USDT (Tether, id usdt)" {
		t.Errorf("asset = %v", got)
	}
	if len(md.lookups) != 1 || !md.lookups[0].GetDryRun() || md.lookups[0].GetSymbol() != "usdt" {
		t.Errorf("lookups = %v, want one dry run", md.lookups)
	}

	text, isErr = callExpense(t, &fakeExpenses{imported: imported}, &fakeAssets{findErr: errors.New("boom")}, "eye_import_outflow", args)
	if isErr {
		t.Fatal(text)
	}
	out := decodeObject(t, text)
	if out["requested"].(map[string]any)["asset"] != "usdt" || !strings.Contains(out["names_note"].(string), "assets: boom") {
		t.Errorf("out = %v", out)
	}
}
