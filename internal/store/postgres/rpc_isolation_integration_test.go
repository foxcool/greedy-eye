//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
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
	partner       *entity.User // shares a household with the first user

	idle                  *entity.Account // a wallet of the first user waiting for its first sync
	holding               string
	sent, came            *entity.LedgerEvent
	category, plan        string
	rule, execution       string
	theirPortfolio        string // from here on, the second user's
	theirAccount          string
	theirHolding          string
	theirEvent, theirPlan string
	theirRule, theirRun   string
	markers               []string
	unpricedCurrency      string
}

// firstOwner prefixes every name the first user gave something.
const firstOwner = "first-owner-"

func newIsolationWorld(t *testing.T) *isolationWorld {
	t.Helper()
	w := &isolationWorld{runwayFixture: newRunwayFixture(t)}
	log := slog.New(slog.DiscardHandler)
	users := NewUserStore(testDB.Pool)
	w.second, w.admin, w.partner = createTestUser(t, users), createTestUser(t, users), createTestUser(t, users)

	md := marketdata.NewHandler(w.assets, log).
		WithProviderSource(silentProviders{}).
		WithYields(silentYields{}, w.assets, marketdata.YieldConfig{})
	pf := w.handler.WithMarketDataClient(md).WithTransferReaderSource(noTransfers{})
	auto := automation.NewHandler(NewAutomationStore(testDB.Pool), log).
		WithPortfolioClient(pf).WithMarketDataClient(md).
		WithEngines(execution.NewEngines(execution.DCA{}))
	an := analytics.NewHandler(pf, log).WithMarketDataClient(md).WithSettingsClient(w.settings).
		WithNews(NewNewsStore(testDB.Pool), nil)

	mux := http.NewServeMux()
	chain := connect.WithInterceptors(
		middleware.ServiceIdentityInterceptor(""), middleware.UserProvisioningInterceptor(users, log))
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

	category := &apiv1.CreateExpenseCategoryResponse{}
	w.must(t, w.user, "PortfolioService/CreateExpenseCategory",
		&apiv1.CreateExpenseCategoryRequest{Name: firstOwner + "category"}, category)
	w.category = category.GetCategory().GetId()
	w.plan = w.newPlan(t, w.user, w.usd.ID)
	w.rule, w.execution = w.newRule(t, w.user, w.main.ID)
	w.must(t, w.user, "SettingsService/SetSetting",
		&apiv1.SetSettingRequest{Key: "dashboard.v1", Value: `{"note":"` + firstOwner + `dashboard"}`}, nil)

	// A household with a shared portfolio and an open invitation: what a stranger
	// must not learn of, and what must open nothing to a member yet.
	w.must(t, w.user, "PortfolioService/CreateHousehold", &apiv1.CreateHouseholdRequest{}, nil)
	w.joins(t, w.partner)
	w.must(t, w.user, "PortfolioService/SharePortfolio",
		&apiv1.SharePortfolioRequest{PortfolioId: w.main.ID, AdminAccessAcknowledged: true}, nil)
	w.must(t, w.user, "PortfolioService/CreateHouseholdInvitation", &apiv1.CreateHouseholdInvitationRequest{}, nil)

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

// joins takes a user into the first user's household.
func (w *isolationWorld) joins(t *testing.T, u *entity.User) {
	t.Helper()
	invitation := &apiv1.HouseholdInvitation{}
	w.must(t, w.user, "PortfolioService/CreateHouseholdInvitation", &apiv1.CreateHouseholdInvitationRequest{}, invitation)
	w.must(t, u, "PortfolioService/JoinHousehold",
		&apiv1.JoinHouseholdRequest{Code: invitation.GetCode(), AdminAccessAcknowledged: true}, nil)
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
	typ, err := protoregistry.GlobalTypes.FindMessageByName(m.Output().FullName())
	require.NoError(t, err)
	resp := typ.New().Interface()
	require.NoError(t, protojson.Unmarshal(body, resp))
	out = append(out, values(resp.ProtoReflect())...)
	if a.shows != nil && a.shows(resp) {
		out = append(out, "what the attempt looks for")
	}
	return out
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
		// Of the last ones, those on the second user's own rows go after: what
		// they leave behind must not be there for the others.
		if a.last && a.own != b.own {
			if b.own {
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
// A new RPC fails it until rpcCases gives it a class, and a new id in a
// personal request until an attempt puts the first user's id there.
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

	// A member of the first user's household, one of whose portfolios is shared,
	// is still a stranger to every row: the mark opens no read yet.
	t.Run("member of the household", func(t *testing.T) {
		w := newIsolationWorld(t)
		w.joins(t, w.second)
		before := w.rowsOfFirst(t)
		for _, a := range w.ordered(personal) {
			if strings.Contains(a.rpc, "Household") {
				continue // what a member may do there is TestHouseholdRPCs'
			}
			code, body := w.call(t, w.second, a.rpc, a.msg)
			assert.Equal(t, a.want, code, "%s: %s", a, body)
			assert.Empty(t, w.foreign(t, a.msg, body), "%s gives away the first user's rows", a)
			if code == 0 {
				assert.Empty(t, w.shown(t, methods[a.rpc], a.attempt, body), "%s answers with the first user's data", a)
			}
		}
		assert.Equal(t, before, w.rowsOfFirst(t), "a member changed the first user's rows")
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

// TestRPCIsolation_EveryIDIsTried: an id a personal request can carry is an id
// somebody can put another user's into, so each needs an attempt that does.
func TestRPCIsolation_EveryIDIsTried(t *testing.T) {
	w := newIsolationWorld(t)
	for rpc, m := range everyRPC() {
		if rpcCases[rpc].class != personal {
			continue
		}
		tried := map[string]bool{}
		for _, a := range rpcCases[rpc].attempts(w) {
			body, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(a.msg)
			require.NoError(t, err)
			var doc any
			require.NoError(t, json.Unmarshal(body, &doc))
			w.foreignFields("", doc, tried)
		}
		for _, field := range idFields("", m.Input(), nil) {
			assert.True(t, tried[field], "%s: no attempt puts the first user's id into %s", rpc, field)
		}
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

// notPersonalIDs end the names of fields that hold no user's row: the shared
// catalogue, and labels the caller makes up that nothing is looked up by.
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
		case name != "id" && !strings.HasSuffix(name, "_id") && !strings.HasSuffix(name, "_ids"):
		case slices.ContainsFunc(notPersonalIDs, func(s string) bool { return strings.HasSuffix(name, s) }):
		default:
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

func (silentYields) YieldPools(context.Context) ([]entity.YieldPool, error)          { return nil, nil }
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
