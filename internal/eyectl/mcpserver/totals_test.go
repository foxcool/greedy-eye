package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"

	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// fakePortfolio answers ListPortfolios, GetPortfolio and ListHoldings from
// memory, filtering holdings the way the backend does: by portfolio, and by
// omit_excluded_from_totals. Any other call panics on the nil embedded client.
type fakePortfolio struct {
	apiv1connect.PortfolioServiceClient
	portfolios []*apiv1.Portfolio
	holdings   []*apiv1.Holding
}

func (f *fakePortfolio) flagged(id string) bool {
	for _, p := range f.portfolios {
		if p.GetId() == id {
			return p.GetExcludedFromTotals()
		}
	}
	return false
}

func (f *fakePortfolio) ListPortfolios(context.Context, *connect.Request[apiv1.ListPortfoliosRequest]) (*connect.Response[apiv1.ListPortfoliosResponse], error) {
	return connect.NewResponse(&apiv1.ListPortfoliosResponse{Portfolios: f.portfolios}), nil
}

func (f *fakePortfolio) GetPortfolio(_ context.Context, req *connect.Request[apiv1.GetPortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	for _, p := range f.portfolios {
		if p.GetId() == req.Msg.GetId() {
			return connect.NewResponse(p), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, nil)
}

func (f *fakePortfolio) ListHoldings(_ context.Context, req *connect.Request[apiv1.ListHoldingsRequest]) (*connect.Response[apiv1.ListHoldingsResponse], error) {
	var out []*apiv1.Holding
	for _, h := range f.holdings {
		if req.Msg.PortfolioId != nil && h.GetPortfolioId() != req.Msg.GetPortfolioId() {
			continue
		}
		if req.Msg.GetOmitExcludedFromTotals() && f.flagged(h.GetPortfolioId()) {
			continue
		}
		out = append(out, h)
	}
	return connect.NewResponse(&apiv1.ListHoldingsResponse{Holdings: out}), nil
}

// One real portfolio with two holdings, one paper portfolio with one.
func newTotalsFake() *fakePortfolio {
	pid := func(s string) *string { return &s }
	return &fakePortfolio{
		portfolios: []*apiv1.Portfolio{
			{Id: "p-real", Name: "Main"},
			{Id: "p-paper", Name: "Paper model", ExcludedFromTotals: true},
		},
		holdings: []*apiv1.Holding{
			{Id: "h1", PortfolioId: pid("p-real"), Amount: "1"},
			{Id: "h2", PortfolioId: pid("p-real"), Amount: "2"},
			{Id: "h3", PortfolioId: pid("p-paper"), Amount: "1000"},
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

// An unscoped listing crosses portfolios, so paper money must not be in it, and
// the shorter list must say what it left out and why.
func TestListHoldings_UnscopedLeavesOutFlaggedPortfolios(t *testing.T) {
	out := callTool(t, newTotalsFake(), "eye_list_holdings", map[string]any{})

	if ids := holdingIDs(out); strings.Join(ids, ",") != "h1,h2" {
		t.Errorf("an unscoped listing must leave out the flagged portfolio's holding, got %v", ids)
	}
	note, _ := out["holdings_note"].(string)
	for _, want := range []string{"1 holding(s)", "excluded_from_totals", `"Paper model" (p-paper): 1`} {
		if !strings.Contains(note, want) {
			t.Errorf("holdings_note must contain %q, got %q", want, note)
		}
	}
}

// Asked for by its own id, a flagged portfolio is listed in full, with no note.
func TestListHoldings_ScopedToFlaggedPortfolioListsItInFull(t *testing.T) {
	out := callTool(t, newTotalsFake(), "eye_list_holdings", map[string]any{"portfolio_id": "p-paper"})

	if ids := holdingIDs(out); strings.Join(ids, ",") != "h3" {
		t.Errorf("a flagged portfolio asked for by id must be listed in full, got %v", ids)
	}
	if note, ok := out["holdings_note"]; ok {
		t.Errorf("a scoped listing leaves nothing out, but says: %v", note)
	}
}

// No flagged portfolio, nothing left out: no note to report.
func TestListHoldings_UnscopedWithoutFlaggedPortfolioHasNoNote(t *testing.T) {
	f := newTotalsFake()
	f.portfolios[1].ExcludedFromTotals = false

	out := callTool(t, f, "eye_list_holdings", map[string]any{})
	if ids := holdingIDs(out); len(ids) != 3 {
		t.Errorf("nothing is flagged, all three holdings must be listed, got %v", ids)
	}
	if note, ok := out["holdings_note"]; ok {
		t.Errorf("nothing was left out, but the listing says: %v", note)
	}
}

// The flag shows on portfolio reads, in words as well as as a field.
func TestPortfolioReadsShowExcludedFromTotals(t *testing.T) {
	f := newTotalsFake()

	list := callTool(t, f, "eye_list_portfolios", map[string]any{})
	note, _ := list["totals_note"].(string)
	if !strings.Contains(note, `"Paper model" (p-paper)`) || strings.Contains(note, "Main") {
		t.Errorf("totals_note must name the flagged portfolio and only it, got %q", note)
	}

	paper := callTool(t, f, "eye_get_portfolio", map[string]any{"id": "p-paper"})
	if paper["excluded_from_totals"] != true {
		t.Errorf("excluded_from_totals must be in the output, got %v", paper["excluded_from_totals"])
	}
	if note, _ := paper["totals_note"].(string); !strings.Contains(note, "excluded_from_totals") {
		t.Errorf("a flagged portfolio must say so in totals_note, got %q", note)
	}

	unflagged := callTool(t, f, "eye_get_portfolio", map[string]any{"id": "p-real"})
	if note, ok := unflagged["totals_note"]; ok {
		t.Errorf("an unflagged portfolio has no totals_note, got %v", note)
	}
}
