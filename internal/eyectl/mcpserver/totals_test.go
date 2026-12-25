package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"

	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// fakePortfolio answers ListPortfolios, GetPortfolio and ListHoldings from
// memory the way the backend does: a list gives marks and a single read none, and
// in_my_total goes by them. Any other call panics on the nil embedded client.
type fakePortfolio struct {
	apiv1connect.PortfolioServiceClient
	portfolios []*apiv1.Portfolio // those with an owner name are somebody else's
	holdings   []*apiv1.Holding
	lost       []string
	listErr    error
	noMarks    bool // answers as a backend from before the marks does
}

func (f *fakePortfolio) ListPortfolios(_ context.Context, req *connect.Request[apiv1.ListPortfoliosRequest]) (*connect.Response[apiv1.ListPortfoliosResponse], error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := &apiv1.ListPortfoliosResponse{}
	for _, p := range f.portfolios {
		if f.noMarks {
			old := proto.Clone(p).(*apiv1.Portfolio)
			old.Marks, old.OwnerName = nil, ""
			out.Portfolios = append(out.Portfolios, old)
			continue
		}
		if req.Msg.SharedWithMe == (p.OwnerName != "") {
			out.Portfolios = append(out.Portfolios, p)
		}
	}
	if req.Msg.SharedWithMe {
		out.LostFromTotal = f.lost
	}
	return connect.NewResponse(out), nil
}

func (f *fakePortfolio) GetPortfolio(_ context.Context, req *connect.Request[apiv1.GetPortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	for _, p := range f.portfolios {
		if p.GetId() == req.Msg.GetId() {
			one := proto.Clone(p).(*apiv1.Portfolio)
			one.Marks = nil
			return connect.NewResponse(one), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, nil)
}

func (f *fakePortfolio) ListHoldings(_ context.Context, req *connect.Request[apiv1.ListHoldingsRequest]) (*connect.Response[apiv1.ListHoldingsResponse], error) {
	counted := map[string]bool{}
	for _, p := range f.portfolios {
		counted[p.Id] = p.Marks.GetInTotal()
	}
	var out []*apiv1.Holding
	for _, h := range f.holdings {
		if req.Msg.AccountId != nil && h.AccountId != req.Msg.GetAccountId() || req.Msg.AssetId != nil && h.AssetId != req.Msg.GetAssetId() {
			continue
		}
		if req.Msg.PortfolioId != nil && h.GetPortfolioId() != req.Msg.GetPortfolioId() || req.Msg.InMyTotal && !f.noMarks && !counted[h.GetPortfolioId()] {
			continue
		}
		out = append(out, h)
	}
	return connect.NewResponse(&apiv1.ListHoldingsResponse{Holdings: out}), nil
}

// The marks go against the flag: a flagged portfolio counts, and one that is not
// flagged does not. A portfolio of somebody else counts in the runway alone.
func newTotalsFake() *fakePortfolio {
	in := func(id string) *string { return &id }
	return &fakePortfolio{
		portfolios: []*apiv1.Portfolio{
			{Id: "p-main", Name: "Main", Marks: &apiv1.PortfolioMarks{InTotal: true, InRunway: true}},
			{Id: "p-flag", Name: "Flagged", ExcludedFromTotals: true, Marks: &apiv1.PortfolioMarks{InTotal: true, InRunway: true}},
			{Id: "p-off", Name: "Paper model", Marks: &apiv1.PortfolioMarks{}},
			{Id: "p-hers", Name: "Hers", OwnerName: "Olga", Marks: &apiv1.PortfolioMarks{InRunway: true}},
		},
		holdings: []*apiv1.Holding{
			{Id: "h1", PortfolioId: in("p-main"), Amount: "1"},
			{Id: "h2", PortfolioId: in("p-flag"), Amount: "2"},
			{Id: "h3", PortfolioId: in("p-off"), Amount: "1000", AccountId: "a-off", AssetId: "eth"},
			{Id: "h4", PortfolioId: in("p-hers"), Amount: "3", AccountId: "a-hers", AssetId: "eth"},
			{Id: "h5", PortfolioId: in("p-hers"), Amount: "4", AccountId: "a-hers", AssetId: "btc"},
		},
	}
}

func callTool(t *testing.T, f *fakePortfolio, name string, args map[string]any) map[string]any {
	t.Helper()
	st, ok := New(config.Config{}, &backend.Clients{Portfolio: f}).ListTools()[name]
	if !ok {
		t.Fatalf("%s not registered", name)
	}
	res, err := st.Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("%s returned an error: %s", name, text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s: %v in %s", name, err, text)
	}
	return out
}

func holdingIDs(out map[string]any) []string {
	var ids []string
	rows, _ := out["holdings"].([]any)
	for _, r := range rows {
		ids = append(ids, r.(map[string]any)["id"].(string))
	}
	return ids
}

// An unscoped listing is what the user counts in their total, by their marks and
// not by the flag, and it says what it left out and where.
func TestListHoldings_UnscopedIsTheTotal(t *testing.T) {
	f := newTotalsFake()
	f.lost = []string{"p-gone"}
	out := callTool(t, f, "eye_list_holdings", map[string]any{})
	if ids := holdingIDs(out); strings.Join(ids, ",") != "h1,h2" {
		t.Errorf("want the holdings of the portfolios in the total, got %v", ids)
	}
	note, _ := out["holdings_note"].(string)
	wantAll(t, note, "3 holding(s)", `"Paper model" (p-off): 1`, `"Hers" (p-hers) of Olga: 2`, "1 portfolio(s) the user counted in their total are no longer open")
	for _, wrong := range []string{"Flagged", "Main", "excluded_from_totals"} {
		if strings.Contains(note, wrong) {
			t.Errorf("holdings_note must not speak of %q: %s", wrong, note)
		}
	}
}

// What is left out is counted within the filter, and a portfolio with nothing in it
// is not named.
func TestListHoldings_LeftOutWithinTheFilter(t *testing.T) {
	for name, tc := range map[string]struct {
		args        map[string]any
		wants       []string
		notMentions string
	}{
		"by account": {map[string]any{"account_id": "a-hers"}, []string{"2 holding(s)", `"Hers" (p-hers) of Olga: 2`}, "Paper model"},
		"by asset":   {map[string]any{"asset_id": "eth"}, []string{"2 holding(s)", `"Paper model" (p-off): 1`, `of Olga: 1`}, ": 0"},
	} {
		note, _ := callTool(t, newTotalsFake(), "eye_list_holdings", tc.args)["holdings_note"].(string)
		wantAll(t, note, tc.wants...)
		if strings.Contains(note, tc.notMentions) {
			t.Errorf("%s: holdings_note must not have %q: %s", name, tc.notMentions, note)
		}
	}
	if note, ok := callTool(t, newTotalsFake(), "eye_list_holdings", map[string]any{"asset_id": "doge"})["holdings_note"]; ok {
		t.Errorf("nothing matches, so nothing is left out: %v", note)
	}
}

// A holding of somebody else's portfolio stands beside the user's own and names no
// owner, so the note does.
func TestListHoldings_SaysWhoseTheyAre(t *testing.T) {
	f := newTotalsFake()
	f.portfolios[3].Marks.InTotal = true
	out := callTool(t, f, "eye_list_holdings", map[string]any{})
	if ids := holdingIDs(out); strings.Join(ids, ",") != "h1,h2,h4,h5" {
		t.Errorf("a counted portfolio of somebody else is in the total, got %v", ids)
	}
	note := out["holdings_note"].(string)
	wantAll(t, note, `belong to other people, who opened them to the user; say whose they are: "Hers" (p-hers) of Olga.`, `Per portfolio: "Paper model" (p-off): 1.`)
	if strings.Contains(note, "Main") || strings.Contains(note, "Flagged") {
		t.Errorf("one's own is nobody else's: %s", note)
	}
}

// A backend from before the marks ignores in_my_total and shared_with_me, so it
// lists everything, and the note must not claim that something was left out.
func TestListHoldings_BackendWithoutMarks(t *testing.T) {
	f := newTotalsFake()
	f.noMarks = true
	out := callTool(t, f, "eye_list_holdings", map[string]any{})
	if ids := holdingIDs(out); len(ids) != 5 {
		t.Errorf("such a backend lists everything, got %v", ids)
	}
	note := out["holdings_note"].(string)
	wantAll(t, note, "keeps no marks", "NOTHING is left out", "Do not add it up")
	if strings.Contains(note, "holding(s) matching") || strings.Contains(note, "belong to other people") {
		t.Errorf("nothing else is known: %s", note)
	}
}

// Asked for by its own id, a portfolio is listed in full, with no note.
func TestListHoldings_ScopedListsInFull(t *testing.T) {
	out := callTool(t, newTotalsFake(), "eye_list_holdings", map[string]any{"portfolio_id": "p-off"})
	if ids := holdingIDs(out); strings.Join(ids, ",") != "h3" {
		t.Errorf("want the whole portfolio, got %v", ids)
	}
	if note, ok := out["holdings_note"]; ok {
		t.Errorf("a scoped listing leaves nothing out, but says: %v", note)
	}
}

func TestListHoldings_NothingLeftOutHasNoNote(t *testing.T) {
	f := newTotalsFake()
	f.portfolios = f.portfolios[:2]
	out := callTool(t, f, "eye_list_holdings", map[string]any{})
	if note, ok := out["holdings_note"]; ok {
		t.Errorf("nothing was left out, but the listing says: %v", note)
	}
	f.listErr = connect.NewError(connect.CodeUnavailable, nil)
	out = callTool(t, f, "eye_list_holdings", map[string]any{})
	wantAll(t, out["holdings_note"].(string), "are left out of this listing; could not count them")
}

// Where a portfolio counts is told in words, for a list and for one read alone,
// which has no marks of its own.
func TestPortfolioReadsSayWhereTheyCount(t *testing.T) {
	f := newTotalsFake()
	list := callTool(t, f, "eye_list_portfolios", map[string]any{})
	note, _ := list["totals_note"].(string)
	wantAll(t, note, `"Paper model" (p-off): in neither the total nor the runway`)
	if strings.Contains(note, "Main") || strings.Contains(note, "Flagged") {
		t.Errorf("totals_note must name only what does not count everywhere: %s", note)
	}
	for id, want := range map[string]string{
		"p-off": "in neither the total nor the runway", "p-hers": `"Hers" (p-hers) of Olga: in the runway, not in the total`, "p-flag": "", "p-main": "",
	} {
		note, _ := callTool(t, f, "eye_get_portfolio", map[string]any{"id": id})["totals_note"].(string)
		if want == "" && note != "" || !strings.Contains(note, want) {
			t.Errorf("%s: totals_note = %q, want %q", id, note, want)
		}
	}
	f.portfolios[0].Marks.InRunway = false
	note, _ = callTool(t, f, "eye_get_portfolio", map[string]any{"id": "p-main"})["totals_note"].(string)
	wantAll(t, note, "in the total, not in the runway")
	if note := marksNote(&apiv1.Portfolio{Id: "p-other", ExcludedFromTotals: true}); note != "" {
		t.Errorf("another user's portfolio comes without marks, and nothing is known of it: %s", note)
	}
}
