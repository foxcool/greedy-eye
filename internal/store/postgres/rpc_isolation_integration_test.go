//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/structpb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/execution"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/automation"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
)

// adminSeesForeignRows is what the admin role opens today: another user's
// portfolios, accounts, holdings and rules, read and written by id or by a
// user_id override. Closing that is this line and the code behind it; the
// attempts marked adminNever stay as they are.
const adminSeesForeignRows = true

// rpcClass says whose data an RPC serves.
type rpcClass int

const (
	// personal: rows of one user. Another user must neither read nor change them.
	personal rpcClass = iota + 1
	// shared: the same answer for every signed-in user, naming nobody's rows.
	shared
	// administrative: refused to anyone without the admin role.
	administrative
)

// adminAccess says what an administrator gets from an attempt on a foreign row.
type adminAccess int

const (
	adminByRule adminAccess = iota // follows adminSeesForeignRows
	adminNever                     // the RPC ignores the role
	adminAlways                    // an operator's number, whatever the rule
)

// attempt is one request about the first user's rows.
type attempt struct {
	name string
	msg  proto.Message
	// want is the refusal the second user gets. Zero: the call is answered and
	// the answer holds nothing of the first user.
	want connect.Code
	// admin is what the role changes.
	admin adminAccess
	// own marks a request about the second user's own row that names a row of
	// the first, so only the second user can make it.
	own bool
	// last marks a request that destroys a row the other attempts need.
	last bool
	// shows recognises the first user's data in an answer that names no id and
	// carries no value of theirs.
	shows func(proto.Message) bool
}

// rpcCase is the class of one RPC and how it is tried.
type rpcCase struct {
	class    rpcClass
	attempts func(w *isolationWorld) []attempt
}

// isolationWorld is an instance with two ordinary users: the first owns
// something of every kind, the second only what it takes to name the first
// user's rows from rows of their own, and none of it is worth anything.
type isolationWorld struct {
	*runwayFixture
	url           string
	second, admin *entity.User
	partner       *entity.User // has view access to a portfolio of the first user

	idle                  *entity.Account // a wallet of the first user waiting for its first sync
	holding               string
	unpricedInMain        string // the one position of main without a price
	sent, came            *entity.LedgerEvent
	category, plan        string
	targets               string // a rule of target shares
	hiding                string // another, a part of which no guest is shown
	rule, execution       string
	theirPortfolio        string // from here on, the second user's
	theirAccount          string
	theirHolding          string
	theirEvent, theirPlan string
	theirRule, theirRun   string
	markers               []string
	secrets               []string // what a guest is never shown
	unpricedCurrency      string
}

// firstOwner prefixes every name the first user gave something.
const firstOwner = "first-owner-"

// ownerOnly marks what a guest is not shown.
const ownerOnly = "owner-only-"

func newIsolationWorld(t *testing.T) *isolationWorld {
	t.Helper()
	w := &isolationWorld{runwayFixture: newRunwayFixture(t)}
	log := slog.New(slog.DiscardHandler)
	users := NewUserStore(testDB.Pool)
	w.second, w.admin, w.partner = createTestUser(t, users), createTestUser(t, users), createTestUser(t, users)

	md := marketdata.NewHandler(w.assets, log).
		WithProviderSource(silentProviders{}).
		WithYields(silentYields{}, w.assets, marketdata.YieldConfig{})
	pf := w.handler.WithPayouts(w.store, false).WithMarketDataClient(md).WithTransferReaderSource(noTransfers{})
	auto := automation.NewHandler(NewAutomationStore(testDB.Pool), log).
		WithPortfolioClient(pf).WithMarketDataClient(md).
		WithEngines(execution.NewEngines(execution.DCA{}))
	an := analytics.NewHandler(pf, log).WithMarketDataClient(md).WithSettingsClient(w.settings).
		WithNews(NewNewsStore(testDB.Pool), nil)

	mux := http.NewServeMux()
	chain := connect.WithInterceptors(
		middleware.ServiceIdentityInterceptor(""), middleware.UserProvisioningInterceptor(users, log),
		middleware.TimestampInterceptor())
	mux.Handle(apiv1connect.NewMarketDataServiceHandler(md, chain))
	mux.Handle(apiv1connect.NewPortfolioServiceHandler(pf, chain))
	mux.Handle(apiv1connect.NewAutomationServiceHandler(auto, chain))
	mux.Handle(apiv1connect.NewAnalyticsServiceHandler(an, chain))
	mux.Handle(apiv1connect.NewSettingsServiceHandler(w.settings, chain))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	w.url = server.URL

	w.seedFirst(t)
	w.seedSecond(t)
	return w
}

// seedFirst adds to the runway fixture what it lacks.
func (w *isolationWorld) seedFirst(t *testing.T) {
	t.Helper()
	at := w.months[4].AddDate(0, 0, 9)
	w.sent = w.spend(t, w.hot.ID, "0xbridge", "500", at, "", "")
	w.came = w.arrive(t, w.hot.ID, "polygon", "495", at.Add(time.Minute))
	w.idle = w.wallet(t, w.user, "0xidle")
	_, _, err := w.store.RecordSyncMiss(w.ctx, w.cold.ID, time.Now(), time.Hour, time.Hour)
	require.NoError(t, err)
	require.NoError(t, testDB.Pool.QueryRow(w.ctx,
		"SELECT id FROM holdings WHERE account_id = $1 ORDER BY id LIMIT 1", w.hot.ID).Scan(&w.holding))
	require.NoError(t, testDB.Pool.QueryRow(w.ctx,
		"SELECT id FROM holdings WHERE account_id = $1 AND asset_id = $2", w.hot.ID, w.ghost.ID).Scan(&w.unpricedInMain))

	category := &apiv1.CreateExpenseCategoryResponse{}
	w.must(t, w.user, "PortfolioService/CreateExpenseCategory",
		&apiv1.CreateExpenseCategoryRequest{Name: firstOwner + "category"}, category)
	w.category = category.GetCategory().GetId()
	w.plan = w.newPlan(t, w.user, w.usd.ID)
	w.rule, w.execution = w.newRule(t, w.user, w.main.ID)
	w.must(t, w.user, "SettingsService/SetSetting",
		&apiv1.SetSettingRequest{Key: "dashboard.v1", Value: `{"note":"` + firstOwner + `dashboard"}`}, nil)

	targets := &apiv1.Rule{}
	w.must(t, w.user, "AutomationService/CreateRule", &apiv1.CreateRuleRequest{Rule: w.targetShares()}, targets)
	w.targets = targets.GetId()
	// One that names accounts outside the portfolio, in another and in none, in every
	// way a guest is not shown.
	hiding, shares := &apiv1.Rule{}, w.targetShares()
	shares.Configuration, err = structpb.NewStruct(map[string]any{
		"source": w.cold.ID, "accounts": map[string]any{"main": w.manual.ID}, "by": map[string]any{w.cold.ID: 1, w.manual.ID: 2},
		"of": []any{w.cold.ID, w.manual.ID, w.hot.ID}})
	require.NoError(t, err)
	w.must(t, w.user, "AutomationService/CreateRule", &apiv1.CreateRuleRequest{Rule: shares}, hiding)
	w.hiding = hiding.GetId()
	w.must(t, w.user, "PortfolioService/SetBudget",
		&apiv1.SetBudgetRequest{PortfolioId: w.main.ID, MonthlyAmount: "2500", Currency: w.usd.ID}, nil)

	// Somebody has access and a code is open: what a stranger must not learn of.
	w.gives(t, w.partner, apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_VIEW)
	w.must(t, w.user, "PortfolioService/CreatePortfolioInvitation", &apiv1.CreatePortfolioInvitationRequest{
		PortfolioId: w.main.ID, Level: apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_VIEW}, nil)

	// What only the owner may read of the rows a guest does.
	w.spend(t, w.hot.ID, "0xshop", "3", w.months[1], entity.ExpenseSpend, w.category)
	for _, sql := range []string{
		"UPDATE accounts SET description = $1 WHERE user_id = $2",
		"UPDATE rule_executions SET error_message = $1::text, execution_summary = jsonb_build_object('note', $1::text, 'trades', jsonb_build_array(jsonb_build_object('index', 0, 'reason', $1::text, 'tx_hash', $1::text, 'venue_ref', $1::text))) WHERE user_id = $2",
		"UPDATE ledger_events SET external_ref = $1 || id::text, import_id = gen_random_uuid(), payee = $1 || 'payee' WHERE account_id IN (SELECT id FROM accounts WHERE user_id = $2)",
		// A provider of the owner's alone: a guest has synced events of their own.
		"UPDATE ledger_events SET source = 'sync:' || $1 WHERE source LIKE 'sync:%' AND account_id IN (SELECT id FROM accounts WHERE user_id = $2)",
	} {
		_, err = testDB.Pool.Exec(w.ctx, sql, ownerOnly, w.user.ID)
		require.NoError(t, err)
	}
	_, err = testDB.Pool.Exec(w.ctx, "UPDATE holdings SET import_id = gen_random_uuid() WHERE user_id = $1", w.user.ID)
	require.NoError(t, err)
	w.secrets = []string{ownerOnly, "0xhot", "0xcold", "0xidle",
		w.aside.ID, w.cold.ID, w.idle.ID, w.manual.ID, w.plan, w.partner.ID}

	for _, table := range []string{"accounts", "portfolios"} {
		_, err := testDB.Pool.Exec(w.ctx, "UPDATE "+table+" SET name = $1 || name WHERE user_id = $2", firstOwner, w.user.ID)
		require.NoError(t, err)
	}
	// Every id of the first user's, read from the database rather than listed
	// here, so a row the fixture gains is looked for as well.
	rows, err := testDB.Pool.Query(w.ctx, `
		SELECT id::text FROM accounts WHERE user_id = $1
		UNION ALL SELECT id::text FROM portfolios WHERE user_id = $1
		UNION ALL SELECT id::text FROM holdings WHERE user_id = $1
		UNION ALL SELECT id::text FROM rules WHERE user_id = $1
		UNION ALL SELECT id::text FROM rule_executions WHERE user_id = $1
		UNION ALL SELECT id::text FROM planned_expenses WHERE user_id = $1
		UNION ALL SELECT id::text FROM expense_categories WHERE user_id = $1
		UNION ALL SELECT e.id::text FROM ledger_events e JOIN accounts a ON a.id = e.account_id WHERE a.user_id = $1`, w.user.ID)
	require.NoError(t, err)
	defer rows.Close()
	w.markers = []string{w.user.ID, w.partner.ID, firstOwner, "0xhot", "0xcold", "0xidle"}
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		w.markers = append(w.markers, id)
	}
	require.NoError(t, rows.Err())
}

// seedSecond gives the second user one row of each kind that can point at
// another, in amounts that are zero or have no price: a value in an answer to
// them is somebody else's.
func (w *isolationWorld) seedSecond(t *testing.T) {
	t.Helper()
	portfolio := &apiv1.Portfolio{}
	w.must(t, w.second, "PortfolioService/CreatePortfolio",
		&apiv1.CreatePortfolioRequest{Portfolio: &apiv1.Portfolio{Name: "second"}}, portfolio)
	w.theirPortfolio = portfolio.GetId()
	account := &apiv1.Account{}
	w.must(t, w.second, "PortfolioService/CreateAccount", &apiv1.CreateAccountRequest{
		Account: &apiv1.Account{Name: "second", Type: apiv1.AccountType_ACCOUNT_TYPE_MANUAL}}, account)
	w.theirAccount = account.GetId()
	holding := &apiv1.Holding{}
	w.must(t, w.second, "PortfolioService/CreateHolding", &apiv1.CreateHoldingRequest{
		Holding: &apiv1.Holding{AccountId: w.theirAccount, AssetId: w.usdt.ID, Amount: "0"}}, holding)
	w.theirHolding = holding.GetId()

	event, err := w.store.CreateLedgerEvent(w.ctx, &entity.LedgerEvent{
		AccountID: w.theirAccount, Kind: entity.LedgerKindTransferOut, ExecutedAt: w.months[4],
		Source: entity.LedgerSyncSource("test"), Counterparty: "0xelsewhere",
		Legs: []entity.LedgerLeg{{
			AssetID: w.ghost.ID, Direction: entity.LedgerOut, Role: entity.LedgerRolePrincipal, Amount: decimal.NewFromInt(1),
		}},
	})
	require.NoError(t, err)
	w.theirEvent = event.ID
	unpriced, err := w.assets.CreateAsset(w.ctx, &entity.Asset{Symbol: "SPDXXX", Name: "No rate", Type: entity.AssetTypeForex})
	require.NoError(t, err)
	w.unpricedCurrency = unpriced.ID
	w.theirPlan = w.newPlan(t, w.second, unpriced.ID)
	w.theirRule, w.theirRun = w.newRule(t, w.second, w.theirPortfolio)
}

func (w *isolationWorld) wallet(t *testing.T, u *entity.User, address string) *entity.Account {
	t.Helper()
	a, err := w.store.CreateAccount(w.ctx, &entity.Account{
		UserID: u.ID, Name: "wallet", Type: entity.AccountTypeWallet,
		Data: map[string]string{"address": address, "chain": "bsc"},
	})
	require.NoError(t, err)
	return a
}

func (w *isolationWorld) newPlan(t *testing.T, u *entity.User, currency string) string {
	t.Helper()
	plan := &apiv1.PlannedExpense{}
	w.must(t, u, "PortfolioService/CreatePlannedExpense", &apiv1.CreatePlannedExpenseRequest{
		Date: time.Now().UTC().AddDate(0, 1, 0).Format(time.DateOnly), Amount: "70",
		CurrencyAssetId: currency, CategoryId: w.food,
	}, plan)
	return plan.GetId()
}

// newRule records a rule no engine runs, and a waiting run of it.
func (w *isolationWorld) newRule(t *testing.T, u *entity.User, portfolioID string) (rule, run string) {
	t.Helper()
	r, e := &apiv1.Rule{}, &apiv1.RuleExecution{}
	w.must(t, u, "AutomationService/CreateRule", &apiv1.CreateRuleRequest{Rule: w.plainRule(portfolioID)}, r)
	w.must(t, u, "AutomationService/CreateRuleExecution", &apiv1.CreateRuleExecutionRequest{
		RuleExecution: &apiv1.RuleExecution{RuleId: r.GetId(), PortfolioId: &portfolioID, Status: apiv1.ExecutionStatus_EXECUTION_STATUS_PENDING},
	}, e)
	return r.GetId(), e.GetId()
}

// gives lets a user into the first user's portfolio main.
func (w *isolationWorld) gives(t *testing.T, u *entity.User, level apiv1.PortfolioAccessLevel) {
	t.Helper()
	invitation := &apiv1.PortfolioInvitation{}
	w.must(t, w.user, "PortfolioService/CreatePortfolioInvitation", &apiv1.CreatePortfolioInvitationRequest{PortfolioId: w.main.ID, Level: level}, invitation)
	w.must(t, u, "PortfolioService/AcceptPortfolioInvitation",
		&apiv1.AcceptPortfolioInvitationRequest{Code: invitation.GetCode(), AdminAccessAcknowledged: true}, nil)
}

// targetShares is a rule of target shares of main, the one type a guest may
// touch.
func (w *isolationWorld) targetShares() *apiv1.Rule {
	r := w.plainRule(w.main.ID)
	r.RuleType = "target_allocation"
	return r
}

func (w *isolationWorld) plainRule(portfolioID string) *apiv1.Rule {
	return &apiv1.Rule{
		Name: "rule", RuleType: "no-engine", PortfolioId: portfolioID,
		Status: apiv1.RuleStatus_RULE_STATUS_ACTIVE, Configuration: &structpb.Struct{},
	}
}

// call sends one request over HTTP as the edge would, with the caller in the
// identity headers; a nil user is a request that reached no sign-in.
func (w *isolationWorld) call(t *testing.T, u *entity.User, rpc string, req proto.Message) (code connect.Code, body []byte) {
	t.Helper()
	payload, err := protojson.Marshal(req)
	require.NoError(t, err)
	r, err := http.NewRequestWithContext(w.ctx, http.MethodPost, w.url+"/eye.v1."+rpc, bytes.NewReader(payload))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	if u != nil {
		r.Header.Set(middleware.HeaderUserID, u.ID)
		r.Header.Set(middleware.HeaderUserEmail, u.Email)
		if u.ID == w.admin.ID {
			r.Header.Set(middleware.HeaderUserRoles, "admin")
		}
	}
	resp, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	if resp.StatusCode == http.StatusOK {
		return 0, body
	}
	var refusal struct {
		Code connect.Code `json:"code"`
	}
	require.NoError(t, json.Unmarshal(body, &refusal), "%s: HTTP %d %s", rpc, resp.StatusCode, body)
	assert.NotContains(t, string(body), "SQLSTATE", "%s answers in the words of the database", rpc)
	return refusal.Code, body
}

// must is a call the fixture needs to succeed.
func (w *isolationWorld) must(t *testing.T, u *entity.User, rpc string, req, resp proto.Message) {
	t.Helper()
	code, body := w.call(t, u, rpc, req)
	require.Zero(t, code, "%s: %s", rpc, body)
	if resp != nil {
		require.NoError(t, protojson.Unmarshal(body, resp))
	}
}

// foreign lists what a body gives away of the first user: their ids, names and
// addresses, but for those the request itself named.
func (w *isolationWorld) foreign(t *testing.T, req proto.Message, body []byte) []string {
	t.Helper()
	asked, err := protojson.Marshal(req)
	require.NoError(t, err)
	var out []string
	for _, m := range w.markers {
		if bytes.Contains(body, []byte(m)) && !bytes.Contains(asked, []byte(m)) {
			out = append(out, m)
		}
	}
	return out
}

// shown is what an answer holds of the first user, sums of money included.
func (w *isolationWorld) shown(t *testing.T, m protoreflect.MethodDescriptor, a attempt, body []byte) []string {
	t.Helper()
	out := w.foreign(t, a.msg, body)
	resp := answer(t, m, body)
	out = append(out, values(resp.ProtoReflect())...)
	if a.shows != nil && a.shows(resp) {
		out = append(out, "what the attempt looks for")
	}
	return out
}

// answer decodes the body of an answered call.
func answer(t *testing.T, m protoreflect.MethodDescriptor, body []byte) proto.Message {
	t.Helper()
	typ, err := protoregistry.GlobalTypes.FindMessageByName(m.Output().FullName())
	require.NoError(t, err)
	resp := typ.New().Interface()
	require.NoError(t, protojson.Unmarshal(body, resp))
	return resp
}

// shownToGuest checks every field of an answer to a guest, at any depth,
// against guestFields, set or not.
func shownToGuest(t *testing.T, call string, m protoreflect.Message) {
	t.Helper()
	d := m.Descriptor()
	if d.ParentFile().Package() != apiv1.File_v1_portfolio_proto.Package() {
		return
	}
	policy := guestFields[string(d.Name())]
	shown, hidden := strings.Fields(policy.shown), strings.Fields(policy.hidden)
	for i := range d.Fields().Len() {
		f := d.Fields().Get(i)
		name := string(f.Name())
		if slices.Contains(hidden, name) {
			assert.False(t, m.Has(f), "%s shows a guest %s.%s", call, d.Name(), name)
			continue
		}
		assert.Contains(t, shown, name, "%s: say in guestFields whether a guest sees %s.%s", call, d.Name(), name)
		switch {
		case f.Message() == nil || f.IsMap() || !m.Has(f):
		case f.IsList():
			for j := range m.Get(f).List().Len() {
				shownToGuest(t, call, m.Get(f).List().Get(j).Message())
			}
		default:
			shownToGuest(t, call, m.Get(f).Message())
		}
	}
}

// values lists the non-zero money fields of a message, at any depth.
func values(m protoreflect.Message) []string {
	var out []string
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case f.IsMap():
		case f.IsList() && f.Message() != nil:
			for i := range v.List().Len() {
				out = append(out, values(v.List().Get(i).Message())...)
			}
		case f.Message() != nil:
			out = append(out, values(v.Message())...)
		case f.Kind() == protoreflect.StringKind && !f.IsList() && strings.Contains(string(f.Name()), "value"):
			if d, err := decimal.NewFromString(v.String()); err == nil && !d.IsZero() {
				out = append(out, string(f.Name())+"="+v.String())
			}
		}
		return true
	})
	return out
}

// rowsOfFirst is every row, in every table, that names something of the first
// user: a row of theirs changed, or one of somebody else's pointing at them.
func (w *isolationWorld) rowsOfFirst(t *testing.T) []string {
	t.Helper()
	patterns := make([]string, len(w.markers))
	for i, m := range w.markers {
		patterns[i] = "%" + m + "%"
	}
	tables, err := testDB.Pool.Query(w.ctx, "SELECT tablename::text FROM pg_tables WHERE schemaname = 'public' ORDER BY 1")
	require.NoError(t, err)
	var names []string
	for tables.Next() {
		var n string
		require.NoError(t, tables.Scan(&n))
		names = append(names, n)
	}
	require.NoError(t, tables.Err())
	var out []string
	for _, n := range names {
		rows, err := testDB.Pool.Query(w.ctx, "SELECT r::text FROM "+n+" r WHERE r::text LIKE ANY($1) ORDER BY 1", patterns)
		require.NoError(t, err)
		for rows.Next() {
			var row string
			require.NoError(t, rows.Scan(&row))
			out = append(out, n+" "+row)
		}
		require.NoError(t, rows.Err())
	}
	return out
}

// everyRPC reads the RPC list from the proto descriptors of package eye.v1.
func everyRPC() map[string]protoreflect.MethodDescriptor {
	out := map[string]protoreflect.MethodDescriptor{}
	protoregistry.GlobalFiles.RangeFilesByPackage(apiv1.File_v1_portfolio_proto.Package(), func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			s := fd.Services().Get(i)
			for j := range s.Methods().Len() {
				m := s.Methods().Get(j)
				out[string(s.Name())+"/"+string(m.Name())] = m
			}
		}
		return true
	})
	return out
}

// ordered is every attempt of a class with its RPC, the destructive ones last.
func (w *isolationWorld) ordered(class rpcClass) []namedAttempt {
	var out []namedAttempt
	for rpc, c := range rpcCases {
		if c.class != class || c.attempts == nil {
			continue
		}
		for _, a := range c.attempts(w) {
			out = append(out, namedAttempt{rpc: rpc, attempt: a})
		}
	}
	slices.SortFunc(out, func(a, b namedAttempt) int {
		if a.last != b.last {
			if b.last {
				return -1
			}
			return 1
		}
		return strings.Compare(a.String(), b.String())
	})
	return out
}

type namedAttempt struct {
	rpc string
	attempt
}

func (a namedAttempt) String() string { return strings.TrimSpace(a.rpc + " " + a.name) }

// TestRPCIsolation calls every RPC as a second ordinary user of the instance.
//
// A new RPC fails it until rpcCases gives it a class; what a new id in a request
// needs is in TestRPCIsolation_EveryIDIsTried.
func TestRPCIsolation(t *testing.T) {
	methods := everyRPC()

	t.Run("every RPC has a class", func(t *testing.T) {
		for rpc := range methods {
			assert.Contains(t, rpcCases, rpc, "say in rpcCases whose data the RPC serves")
		}
		for rpc, c := range rpcCases {
			assert.Contains(t, methods, rpc, "the proto has no such RPC")
			if c.class != administrative {
				assert.NotNil(t, c.attempts, "%s is never called", rpc)
			}
		}
	})
	if t.Failed() {
		return
	}

	t.Run("nobody signed in", func(t *testing.T) {
		w := newIsolationWorld(t)
		for rpc := range methods {
			code, body := w.call(t, nil, rpc, &apiv1.GetPortfolioRequest{})
			assert.Equal(t, connect.CodeUnauthenticated, code, "%s: %s", rpc, body)
		}
	})

	t.Run("second user", func(t *testing.T) {
		w := newIsolationWorld(t)
		before := w.rowsOfFirst(t)
		require.NotEmpty(t, before)
		for _, a := range slices.Concat(w.ordered(personal), w.ordered(shared)) {
			code, body := w.call(t, w.second, a.rpc, a.msg)
			assert.Equal(t, a.want, code, "%s: %s", a, body)
			assert.Empty(t, w.foreign(t, a.msg, body), "%s gives away the first user's rows", a)
			if code == 0 {
				assert.Empty(t, w.shown(t, methods[a.rpc], a.attempt, body), "%s answers with the first user's data", a)
			}
		}
		for rpc, c := range rpcCases {
			if c.class == administrative {
				code, body := w.call(t, w.second, rpc, &apiv1.GetLiquidityRequest{})
				assert.Equal(t, connect.CodePermissionDenied, code, "%s: %s", rpc, body)
			}
		}
		assert.Equal(t, before, w.rowsOfFirst(t), "the second user changed the first user's rows")
	})

	// Somebody the first user gave access to one portfolio does with it what
	// guestRights says, and is a stranger to everything else.
	for level, name := range map[apiv1.PortfolioAccessLevel]string{
		apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_VIEW: "viewer",
		apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT: "editor",
	} {
		t.Run(name, func(t *testing.T) {
			w := newIsolationWorld(t)
			w.gives(t, w.second, level)
			editor := level == apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT
			before := w.rowsOfFirst(t)
			var tried []string
			for _, a := range w.ordered(personal) {
				if a.rpc == "PortfolioService/GiveUpPortfolioAccess" {
					continue // theirs to do, and the end of everything here
				}
				right, given := guestRights[a.String()]
				if given {
					tried = append(tried, a.String())
				}
				code, body := w.call(t, w.second, a.rpc, a.msg)
				for _, secret := range w.secrets {
					if !strings.Contains(protojson.Format(a.msg), secret) {
						assert.NotContains(t, string(body), secret, "%s", a)
					}
				}
				if given && (editor || !right.edits) {
					require.Zero(t, code, "%s: %s", a, body)
					assert.NotEmpty(t, w.shown(t, methods[a.rpc], a.attempt, body), "%s shows nothing", a)
					shownToGuest(t, a.String(), answer(t, methods[a.rpc], body).ProtoReflect())
					continue
				}
				want := a.want
				if given {
					want = right.viewer
				}
				assert.Equal(t, want, code, "%s: %s", a, body)
				assert.Empty(t, w.foreign(t, a.msg, body), "%s gives away the first user's rows", a)
				if code == 0 {
					assert.Empty(t, w.shown(t, methods[a.rpc], a.attempt, body), "%s answers with the first user's data", a)
				}
			}
			assert.ElementsMatch(t, slices.Collect(maps.Keys(guestRights)), tried, "a right of guestRights was not tried")
			after := w.rowsOfFirst(t)
			if editor {
				// What an editor changes: rules of target shares, the budget and the
				// one event they classify.
				theirs := func(row string) bool {
					return strings.HasPrefix(row, "rules ") && strings.Contains(row, "target_allocation") ||
						strings.HasPrefix(row, "portfolios ") && strings.Contains(row, w.main.ID) ||
						strings.HasPrefix(row, "ledger_events ") && strings.Contains(row, w.sent.ID)
				}
				before, after = slices.DeleteFunc(before, theirs), slices.DeleteFunc(after, theirs)
			}
			assert.Equal(t, before, after, "a guest changed the first user's rows")
		})
	}

	// A person's own figures take in a portfolio of somebody else while it is open
	// to them and they count it there, and nothing else of its owner's ever.
	t.Run("a guest who counts it", func(t *testing.T) {
		w := newIsolationWorld(t)
		const rpc = "PortfolioService/ListUnpricedHoldings"
		check := func(name string, inTotal, inRunway bool) {
			t.Helper()
			for runway, counted := range map[bool]bool{false: inTotal, true: inRunway} {
				req := &apiv1.ListUnpricedHoldingsRequest{InMyRunway: runway, QuoteAssetId: &w.usd.ID}
				code, body := w.call(t, w.second, rpc, req)
				require.Zero(t, code, "%s: %s", name, body)
				var want []string
				if counted {
					want = []string{w.main.ID, w.unpricedInMain}
				}
				assert.Equal(t, want, w.foreign(t, req, body), "%s, runway %v", name, runway)
			}
		}
		mark := func(portfolioID string, inTotal, inRunway bool) connect.Code {
			t.Helper()
			code, _ := w.call(t, w.second, "PortfolioService/SetPortfolioMarks",
				&apiv1.SetPortfolioMarksRequest{PortfolioId: portfolioID, InTotal: &inTotal, InRunway: &inRunway})
			return code
		}
		assert.Equal(t, connect.CodeNotFound, mark(w.main.ID, true, true))
		check("closed", false, false)
		w.gives(t, w.second, apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_VIEW)
		check("open and not counted", false, false)
		require.Zero(t, mark(w.main.ID, true, false))
		check("counted in the total", true, false)
		require.Zero(t, mark(w.main.ID, false, true))
		check("counted in the runway", false, true)
		require.Zero(t, mark(w.main.ID, true, true))
		assert.Equal(t, connect.CodeNotFound, mark(w.aside.ID, true, true))
		check("another of the same owner", true, true)
		w.must(t, w.user, "PortfolioService/RevokePortfolioAccess", &apiv1.RevokePortfolioAccessRequest{PortfolioId: w.main.ID, UserId: w.second.ID}, nil)
		check("withdrawn", false, false)
	})

	// An editor who saves back a rule they were shown a part of would cut the rest
	// out of the owner's.
	t.Run("an editor saves what they are shown", func(t *testing.T) {
		w := newIsolationWorld(t)
		w.gives(t, w.second, apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT)
		const get, update = "AutomationService/GetRule", "AutomationService/UpdateRule"
		read := func(u *entity.User, id string) *apiv1.Rule {
			t.Helper()
			r := &apiv1.Rule{}
			w.must(t, u, get, &apiv1.GetRuleRequest{Id: id}, r)
			return r
		}
		before, shown := read(w.user, w.hiding), read(w.second, w.hiding)
		assert.Equal(t, map[string]any{"by": map[string]any{}, "accounts": map[string]any{}, "of": []any{w.hot.ID}}, shown.Configuration.AsMap())

		shown.Name = "saved"
		for _, fields := range [][]string{{"configuration"}, {"name", "configuration"}} {
			code, body := w.call(t, w.second, update, &apiv1.UpdateRuleRequest{Rule: shown, UpdateMask: mask(fields...)})
			assert.Equal(t, connect.CodePermissionDenied, code, "%s", body)
			assert.Contains(t, string(body), "you are not shown")
			for _, secret := range w.secrets {
				assert.NotContains(t, string(body), secret)
			}
		}
		requireEqual(t, before, read(w.user, w.hiding), "nothing is changed")

		w.must(t, w.second, update, &apiv1.UpdateRuleRequest{Rule: shown, UpdateMask: mask("name")}, nil)
		after := read(w.user, w.hiding)
		assert.Equal(t, "saved", after.Name)
		requireEqual(t, before.Configuration, after.Configuration, "the name alone")

		whole := read(w.second, w.targets)
		w.must(t, w.second, update, &apiv1.UpdateRuleRequest{Rule: whole, UpdateMask: mask("configuration")}, nil)
		w.must(t, w.user, update, &apiv1.UpdateRuleRequest{Rule: before, UpdateMask: mask("configuration")}, nil)

		// The owner names an account outside while the editor saves: the editor's
		// check saw nothing hidden, and their write waits for the owner's.
		tx, err := testDB.Pool.Begin(w.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(w.ctx) }()
		_, err = tx.Exec(w.ctx, "UPDATE rules SET configuration = jsonb_build_object('source', $2::text) WHERE id = $1", w.targets, w.cold.ID)
		require.NoError(t, err)
		var code connect.Code
		var body []byte
		done := make(chan struct{})
		go func() {
			defer close(done)
			code, body = w.call(t, w.second, update, &apiv1.UpdateRuleRequest{Rule: whole, UpdateMask: mask("configuration")})
		}()
		waitOnLockOrDone(t, done)
		requireStillRunning(t, done, "the editor's write has to wait for the owner's")
		require.NoError(t, tx.Commit(w.ctx))
		<-done
		assert.Equal(t, connect.CodeAborted, code, "%s", body)
		assert.Contains(t, string(body), "read it again")
		assert.NotContains(t, string(body), w.cold.ID)
		assert.Equal(t, map[string]any{"source": w.cold.ID}, read(w.user, w.targets).Configuration.AsMap(), "what the owner wrote")
	})

	// The same requests from the owner get through: a refusal above is about who
	// asks, not about a request nobody could make.
	t.Run("owner", func(t *testing.T) {
		w := newIsolationWorld(t)
		for _, a := range w.ordered(personal) {
			if !a.own {
				assert.True(t, w.opens(t, methods, w.user, a), "%s: the owner is refused or shown nothing", a)
			}
		}
	})

	t.Run("administrator", func(t *testing.T) {
		w := newIsolationWorld(t)
		for _, a := range w.ordered(personal) {
			if a.own {
				continue
			}
			want := a.admin == adminAlways || a.admin == adminByRule && adminSeesForeignRows
			assert.Equal(t, want, w.opens(t, methods, w.admin, a), "%s: whether the role opens another user's row", a)
		}
		for rpc, c := range rpcCases {
			if c.class == administrative {
				code, body := w.call(t, w.admin, rpc, &apiv1.GetLiquidityRequest{})
				assert.NotEqual(t, connect.CodePermissionDenied, code, "%s: %s", rpc, body)
			}
		}
	})
}

// opens reports whether an attempt gets past the owner check: not the refusal a
// stranger gets, or an answer with the first user's data in it.
func (w *isolationWorld) opens(t *testing.T, methods map[string]protoreflect.MethodDescriptor, u *entity.User, a namedAttempt) bool {
	t.Helper()
	code, body := w.call(t, u, a.rpc, a.msg)
	if a.want != 0 {
		return code != a.want
	}
	if code != 0 {
		return false
	}
	return len(w.shown(t, methods[a.rpc], a.attempt, body)) > 0
}

// TestRPCIsolation_EveryIDIsTried: an id a request can carry is an id somebody
// can put another user's into, so each needs an attempt that does. The class
// shared is a claim that no id names a user's row, so there each exception is
// spelled out in commonIDs.
func TestRPCIsolation_EveryIDIsTried(t *testing.T) {
	w := newIsolationWorld(t)
	methods := everyRPC()
	for rpc, m := range methods {
		c := rpcCases[rpc]
		if c.class != personal && c.class != shared {
			continue
		}
		tried := map[string]bool{}
		for _, a := range c.attempts(w) {
			body, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(a.msg)
			require.NoError(t, err)
			var doc any
			require.NoError(t, json.Unmarshal(body, &doc))
			w.foreignFields("", doc, tried)
		}
		for _, field := range idFields("", m.Input(), nil) {
			if c.class == personal {
				if !slices.ContainsFunc(notPersonalIDs, func(s string) bool { return strings.HasSuffix(field, s) }) {
					assert.True(t, tried[field], "%s: no attempt puts the first user's id into %s: add one to rpcCases", rpc, field)
				}
				continue
			}
			assert.True(t, tried[field] || slices.Contains(commonIDs[rpc], field),
				"%s: no attempt puts the first user's id into %s: add one to rpcCases, or, if it never names a user's row, list the field in commonIDs and say why", rpc, field)
		}
	}
	for rpc, fields := range commonIDs {
		if !assert.Equal(t, shared, rpcCases[rpc].class, "%s: commonIDs is for shared RPCs only", rpc) {
			continue
		}
		assert.Subset(t, idFields("", methods[rpc].Input(), nil), fields, "%s: commonIDs lists a field that is no id of the request", rpc)
	}
}

// foreignFields records the paths of a request that hold an id of the first user.
func (w *isolationWorld) foreignFields(path string, v any, out map[string]bool) {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			w.foreignFields(path+"."+k, x, out)
		}
	case []any:
		for _, x := range v {
			w.foreignFields(path, x, out)
		}
	case string:
		if slices.Contains(w.markers, v) {
			out[path] = true
		}
	}
}

// notPersonalIDs end the names of fields of personal requests that hold no
// user's row: the shared catalogue, and labels the caller makes up that nothing
// is looked up by.
var notPersonalIDs = []string{"asset_id", "import_id", "created_transaction_ids", "affected_holding_ids"}

// idFields lists the paths of the id fields of a request message.
func idFields(path string, d protoreflect.MessageDescriptor, above []protoreflect.FullName) []string {
	if d.ParentFile().Package() != apiv1.File_v1_portfolio_proto.Package() || slices.Contains(above, d.FullName()) {
		return nil
	}
	above = append(slices.Clone(above), d.FullName())
	var out []string
	for i := range d.Fields().Len() {
		f := d.Fields().Get(i)
		name := string(f.Name())
		switch {
		case f.Message() != nil:
			out = append(out, idFields(path+"."+name, f.Message(), above)...)
		case name == "id" || name == "ids" || strings.HasSuffix(name, "_id") || strings.HasSuffix(name, "_ids"):
			out = append(out, path+"."+name)
		}
	}
	return out
}

// silentProviders is one price source with nothing to say.
type silentProviders struct{}

func (silentProviders) PriceProvidersFor(context.Context, string) (map[string][]marketdata.PriceProvider, error) {
	return map[string][]marketdata.PriceProvider{"silent": {silentProvider{}}}, nil
}

type silentProvider struct{}

func (silentProvider) FetchPrices(context.Context, []*entity.Asset) ([]entity.StoredPrice, error) {
	return nil, nil
}
func (silentProvider) BaseAssetSymbol() string         { return "SPDUSD" }
func (silentProvider) BaseAssetType() entity.AssetType { return entity.AssetTypeForex }
func (silentProvider) Binding() entity.PriceBinding {
	return entity.PriceBinding{Markets: []string{entity.MarketCrypto}}
}

type silentYields struct{}

func (silentYields) CoinRef(string) (entity.AssetRef, bool) { return entity.AssetRef{}, false }

func (silentYields) YieldPools(context.Context) (entity.YieldAnswer, error) {
	return entity.YieldAnswer{}, nil
}
func (silentYields) Loans(context.Context) (map[string]entity.PoolLoans, error)      { return nil, nil }
func (silentYields) RateHistory(context.Context, string) ([]entity.DailyRate, error) { return nil, nil }
func (silentYields) CoinPrices(context.Context, []string) (map[string]decimal.Decimal, error) {
	return nil, nil
}

// noTransfers is a transfer source with no reader for any chain.
type noTransfers struct{}

func (noTransfers) TransferReaderFor(context.Context, string, string) (entity.TransferReader, string, error) {
	return nil, "", nil
}
