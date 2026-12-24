package mcpserver

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// fakeAccounts records the two portfolio writes that have no dry run on the
// backend.
type fakeAccounts struct {
	apiv1connect.PortfolioServiceClient
	account *apiv1.Account
	created []*apiv1.CreateAccountRequest
	synced  []*apiv1.SyncAccountRequest
}

func (f *fakeAccounts) ListAccounts(context.Context, *connect.Request[apiv1.ListAccountsRequest]) (*connect.Response[apiv1.ListAccountsResponse], error) {
	return connect.NewResponse(&apiv1.ListAccountsResponse{Accounts: []*apiv1.Account{{Id: "acc-1", Name: "Cold BTC"}}}), nil
}

func (f *fakeAccounts) GetAccount(context.Context, *connect.Request[apiv1.GetAccountRequest]) (*connect.Response[apiv1.Account], error) {
	return connect.NewResponse(f.account), nil
}

func (f *fakeAccounts) GetPortfolio(_ context.Context, r *connect.Request[apiv1.GetPortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	if r.Msg.GetId() != "pf-1" {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no such portfolio"))
	}
	return connect.NewResponse(&apiv1.Portfolio{Id: "pf-1", Name: "Main"}), nil
}

func (f *fakeAccounts) ListHoldings(context.Context, *connect.Request[apiv1.ListHoldingsRequest]) (*connect.Response[apiv1.ListHoldingsResponse], error) {
	return connect.NewResponse(&apiv1.ListHoldingsResponse{Holdings: []*apiv1.Holding{{}, {}}}), nil
}

func (f *fakeAccounts) CreateAccount(_ context.Context, r *connect.Request[apiv1.CreateAccountRequest]) (*connect.Response[apiv1.Account], error) {
	f.created = append(f.created, r.Msg)
	return connect.NewResponse(r.Msg.GetAccount()), nil
}

func (f *fakeAccounts) SyncAccount(_ context.Context, r *connect.Request[apiv1.SyncAccountRequest]) (*connect.Response[apiv1.SyncAccountResponse], error) {
	f.synced = append(f.synced, r.Msg)
	return connect.NewResponse(&apiv1.SyncAccountResponse{}), nil
}

type fakeFetch struct {
	fakeAssets
	fetched []*apiv1.FetchExternalPricesRequest
}

func (f *fakeFetch) GetSweepSchedule(context.Context, *connect.Request[apiv1.GetSweepScheduleRequest]) (*connect.Response[apiv1.GetSweepScheduleResponse], error) {
	return connect.NewResponse(&apiv1.GetSweepScheduleResponse{Sources: []*apiv1.SourceSchedule{
		{SourceId: "coingecko", DueNow: 12, NeverAttempted: 3, Deferred: 4},
		{SourceId: "moex", SkipReason: new("plan exhausted")},
	}}), nil
}

func (f *fakeFetch) FetchExternalPrices(_ context.Context, r *connect.Request[apiv1.FetchExternalPricesRequest]) (*connect.Response[apiv1.FetchExternalPricesResponse], error) {
	f.fetched = append(f.fetched, r.Msg)
	return connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil
}

func callWrite(t *testing.T, pf *fakeAccounts, md *fakeFetch, name string, args map[string]any) (string, bool) {
	t.Helper()
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{Portfolio: pf, MarketData: md}).ListTools()
	res, err := tools[name].Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

func walletAccount() *apiv1.Account {
	return &apiv1.Account{Id: "acc-1", Name: "Cold BTC", Type: apiv1.AccountType_ACCOUNT_TYPE_WALLET, Data: map[string]string{"api_key": "••••1234"}}
}

// TestActAtOnceTools_PlanFirst: the three tools whose RPC has no dry run write
// only on an explicit dry_run=false, and then exactly once.
func TestActAtOnceTools_PlanFirst(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"eye_create_manual_account": {"name": "IB broker"},
		"eye_fetch_external_prices": {"source_ids": []any{"moex"}},
		"eye_sync_account":          {"account_id": "acc-1", "backfill_ledger": true},
	} {
		for _, dry := range []any{nil, true, false} {
			pf, md := &fakeAccounts{account: walletAccount()}, &fakeFetch{}
			args["dry_run"] = dry
			text, isErr := callWrite(t, pf, md, name, args)
			if isErr {
				t.Fatalf("%s: %s", name, text)
			}
			want := 0
			if dry == false {
				want = 1
			}
			if got := len(pf.created) + len(pf.synced) + len(md.fetched); got != want {
				t.Errorf("%s with dry_run=%v: %d writes, want %d", name, dry, got, want)
			}
			if planned := strings.Contains(text, planOnly); planned != (want == 0) {
				t.Errorf("%s with dry_run=%v: %s", name, dry, text)
			}
			if want == 1 && name == "eye_sync_account" && !pf.synced[0].GetBackfillLedger() {
				t.Error("backfill_ledger is lost")
			}
		}
	}
}

func TestPlanManualAccount(t *testing.T) {
	text, _ := callWrite(t, &fakeAccounts{}, &fakeFetch{}, "eye_create_manual_account", map[string]any{"name": "cold btc", "portfolio_id": "pf-1"})
	wantAll(t, text, "already exists (id acc-1)", `"portfolio": "Main"`)
	text, _ = callWrite(t, &fakeAccounts{}, &fakeFetch{}, "eye_create_manual_account", map[string]any{"name": "New"})
	if strings.Contains(text, "already exists") {
		t.Errorf("a free name is called taken: %s", text)
	}
	if text, isErr := callWrite(t, &fakeAccounts{}, &fakeFetch{}, "eye_create_manual_account", map[string]any{"name": "New", "portfolio_id": "x"}); !isErr {
		t.Errorf("a missing portfolio passes the plan: %s", text)
	}
}

func TestPlanPriceFetch(t *testing.T) {
	text, _ := callWrite(t, &fakeAccounts{}, &fakeFetch{}, "eye_fetch_external_prices", nil)
	plan := decodeObject(t, text)
	sources := plan["sources"].([]any)
	if len(sources) != 2 || sources[0].(map[string]any)["due_now"] != float64(12) || sources[1].(map[string]any)["skip_reason"] != "plan exhausted" {
		t.Errorf("sources = %v", sources)
	}
	wantAll(t, plan["cannot_say"].(string), "How many provider requests", "no dry run")

	text, _ = callWrite(t, &fakeAccounts{}, &fakeFetch{}, "eye_fetch_external_prices", map[string]any{
		"source_ids": []any{"coingecko", "nope"}, "asset_ids": []any{"usdt", "gone"},
	})
	plan = decodeObject(t, text)
	sources, assets := plan["sources"].([]any), plan["assets"].([]any)
	if len(sources) != 2 || sources[1].(map[string]any)["error"] == nil {
		t.Errorf("sources = %v", sources)
	}
	// The due count is of the sweep and would mislead about assets asked by name.
	if v, ok := sources[0].(map[string]any)["due_now"]; ok {
		t.Errorf("due_now = %v for named assets", v)
	}
	wantAll(t, plan["requires"].(string), "An administrator", "does not check")
	if assets[0].(map[string]any)["asset"] != "USDT (Tether)" || assets[1].(map[string]any)["error"] == nil {
		t.Errorf("assets = %v", assets)
	}
}

// TestPlanPriceFetch_SpentSourceIsAskedByName: the backend skips a spent source
// in a sweep only, so the plan must not promise a skip for named assets.
func TestPlanPriceFetch_SpentSourceIsAskedByName(t *testing.T) {
	text, _ := callWrite(t, &fakeAccounts{}, &fakeFetch{}, "eye_fetch_external_prices", map[string]any{
		"source_ids": []any{"moex"}, "asset_ids": []any{"usdt"},
	})
	source := decodeObject(t, text)["sources"].([]any)[0].(map[string]any)
	if v, ok := source["skip_reason"]; ok {
		t.Errorf("skip_reason = %v for named assets", v)
	}
	warning, _ := source["warning"].(string)
	wantAll(t, warning, "plan exhausted", "still requested", "spends its quota")
}

// TestPlanSync_NamesEverySpend: a sync does more than read balances, and the
// user agrees to the plan, so the plan names all of it.
func TestPlanSync_NamesEverySpend(t *testing.T) {
	for kind, history := range map[apiv1.AccountType]string{
		apiv1.AccountType_ACCOUNT_TYPE_WALLET:   "If the wallet's transfer history was ever asked for, the sync goes on reading it",
		apiv1.AccountType_ACCOUNT_TYPE_BROKER:   "income history is read on into the ledger",
		apiv1.AccountType_ACCOUNT_TYPE_EXCHANGE: "",
	} {
		account := walletAccount()
		account.Type = kind
		text, _ := callWrite(t, &fakeAccounts{account: account}, &fakeFetch{}, "eye_sync_account", map[string]any{"account_id": "acc-1"})
		effect := decodeObject(t, text)["effect"].(string)
		wantAll(t, effect, "prices of the assets it found are requested", "quota of those sources", history)
		if history == "" && strings.Contains(effect, "history") {
			t.Errorf("an exchange account has no history to read: %s", effect)
		}
	}
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{}).ListTools()
	wantAll(t, tools["eye_sync_account"].Tool.Description, "requests the prices of the assets it found", "plain sync of such a wallet spends that quota too")
	wantAll(t, tools["eye_fetch_external_prices"].Tool.Description, "Only an administrator", "asked for by name")
}

func TestPlanSync(t *testing.T) {
	text, _ := callWrite(t, &fakeAccounts{account: walletAccount()}, &fakeFetch{}, "eye_sync_account", map[string]any{"account_id": "acc-1", "backfill_ledger": true})
	plan := decodeObject(t, text)
	if plan["account"] != "Cold BTC" || plan["type"] != "wallet" || plan["holdings_now"] != float64(2) {
		t.Errorf("plan = %v", plan)
	}
	wantAll(t, plan["cannot_say"].(string), "Which holdings would change", "no dry run")
	wantAll(t, plan["effect"].(string), "far more quota")
	if strings.Contains(text, "1234") {
		t.Errorf("the plan prints credentials: %s", text)
	}
	broker := walletAccount()
	broker.Type = apiv1.AccountType_ACCOUNT_TYPE_BROKER
	text, _ = callWrite(t, &fakeAccounts{account: broker}, &fakeFetch{}, "eye_sync_account", map[string]any{"account_id": "acc-1"})
	wantAll(t, text, "missing local accounts are created")

	// A plan must not promise what the sync would refuse.
	for want, change := range map[string]func(*apiv1.Account){
		"cannot be synced":       func(a *apiv1.Account) { a.Type = apiv1.AccountType_ACCOUNT_TYPE_MANUAL },
		"disabled by its owner":  func(a *apiv1.Account) { a.Disabled = true },
		"is an exchange account": func(a *apiv1.Account) { a.Type = apiv1.AccountType_ACCOUNT_TYPE_EXCHANGE },
	} {
		account := walletAccount()
		change(account)
		if text, isErr := callWrite(t, &fakeAccounts{account: account}, &fakeFetch{}, "eye_sync_account",
			map[string]any{"account_id": "acc-1", "backfill_ledger": true}); !isErr || !strings.Contains(text, want) {
			t.Errorf("%s, want an error with %q", text, want)
		}
	}
}

// TestDescriptionsNameTheGapInThePlan: a plan that cannot foretell the write
// says so before the call.
func TestDescriptionsNameTheGapInThePlan(t *testing.T) {
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{}).ListTools()
	for _, name := range []string{"eye_fetch_external_prices", "eye_sync_account"} {
		wantAll(t, tools[name].Tool.Description, "CANNOT say", "backend has no", "dry_run defaults to true")
	}
}

// TestSyncPlan_BackfillReadsNoChainAgain: the plan must not promise a second
// reading of a history the ledger already has.
func TestSyncPlan_BackfillReadsNoChainAgain(t *testing.T) {
	text, isErr := callWrite(t, &fakeAccounts{account: walletAccount()}, &fakeFetch{}, "eye_sync_account",
		map[string]any{"account_id": "acc-1", "backfill_ledger": true})
	if isErr || !strings.Contains(text, "is not read again") {
		t.Errorf("plan = %s", text)
	}
}
