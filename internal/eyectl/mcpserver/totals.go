package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
)

// Which portfolios count is each person's to say, by two marks: in their total and in
// their runway. The backend gives the marks with ListPortfolios and with nothing
// else, and applies them itself. A tool here that leaves something out by them says
// in words what: a silently shorter list reads as the whole set. Asked for by
// portfolio_id, a portfolio is listed in full.

// countPageSize is the page size used when walking a set only to count it.
const countPageSize = 500

// markedPortfolios returns the caller's own portfolios and those opened to them,
// with their marks, and the ids they marked for the total that are open no more.
func markedPortfolios(ctx context.Context, pf apiv1connect.PortfolioServiceClient) (all []*apiv1.Portfolio, lost []string, err error) {
	for _, shared := range []bool{false, true} {
		token := ""
		for {
			resp, err := pf.ListPortfolios(ctx, connect.NewRequest(&apiv1.ListPortfoliosRequest{
				PageSize:     optInt32(countPageSize),
				PageToken:    optString(token),
				SharedWithMe: shared,
			}))
			if err != nil {
				return nil, nil, err
			}
			all = append(all, resp.Msg.GetPortfolios()...)
			if shared {
				lost = resp.Msg.GetLostFromTotal() // the same on every page
			}
			next := resp.Msg.GetNextPageToken()
			if next == "" || next == token {
				break
			}
			token = next
		}
	}
	return all, lost, nil
}

// countHoldings walks every page of a holdings listing and returns its size.
func countHoldings(ctx context.Context, pf apiv1connect.PortfolioServiceClient, in *apiv1.ListHoldingsRequest) (int, error) {
	n := 0
	token := ""
	for {
		page := &apiv1.ListHoldingsRequest{
			PortfolioId: in.PortfolioId,
			AccountId:   in.AccountId,
			AssetId:     in.AssetId,
			PageSize:    optInt32(countPageSize),
			PageToken:   optString(token),
		}
		resp, err := pf.ListHoldings(ctx, connect.NewRequest(page))
		if err != nil {
			return 0, err
		}
		n += len(resp.Msg.GetHoldings())
		next := resp.Msg.GetNextPageToken()
		if next == "" || next == token {
			return n, nil
		}
		token = next
	}
}

// omittedHoldingsNote says how many holdings an unscoped listing (in, sent with
// in_my_total) left out, and in which portfolios they sit. The count covers the
// whole filtered set, not one page. It also says which portfolios in the listing are
// somebody else's: a holding names its portfolio and not the owner. Empty when there
// is nothing of either to say.
func omittedHoldingsNote(ctx context.Context, pf apiv1connect.PortfolioServiceClient, in *apiv1.ListHoldingsRequest) string {
	const left = "Holdings of portfolios the user does not count in their total are left out of this listing"
	portfolios, lost, err := markedPortfolios(ctx, pf)
	if err != nil {
		return fmt.Sprintf("%s; could not count them: %v", left, err)
	}
	total := 0
	var parts, others []string
	for _, p := range portfolios {
		if p.Marks == nil { // a backend from before the marks, which ignores in_my_total
			return "This backend keeps no marks, so NOTHING is left out of this listing: portfolios that are excluded_from_totals " +
				"(paper or model money) are in it. Do not add it up as what the user has."
		}
		if p.GetMarks().GetInTotal() {
			if p.GetOwnerName() != "" {
				others = append(others, portfolioLabel(p))
			}
			continue
		}
		n, err := countHoldings(ctx, pf, &apiv1.ListHoldingsRequest{PortfolioId: optString(p.GetId()), AccountId: in.AccountId, AssetId: in.AssetId})
		if err != nil {
			return fmt.Sprintf("%s; could not count those of %s: %v", left, portfolioLabel(p), err)
		}
		if n == 0 {
			continue // nothing there matches the filter, so nothing is left out
		}
		total += n
		parts = append(parts, fmt.Sprintf("%s: %d", portfolioLabel(p), n))
	}
	var notes []string
	if len(others) > 0 {
		notes = append(notes, "Holdings of these portfolios belong to other people, who opened them to the user; say whose they are: "+strings.Join(others, "; ")+".")
	}
	if len(parts) > 0 {
		notes = append(notes, fmt.Sprintf("%d holding(s) matching this filter are left out of this listing (all pages, not just this one): "+
			"they sit in portfolios the user does not count in their total. Pass portfolio_id to list one of them in full. Per portfolio: %s.",
			total, strings.Join(parts, "; ")))
	}
	if len(lost) > 0 {
		notes = append(notes, fmt.Sprintf("%d portfolio(s) the user counted in their total are no longer open to them, so nothing of theirs is here.", len(lost)))
	}
	return strings.Join(notes, " ")
}

// marksNote says where the portfolios in ps count that do not count everywhere.
// Empty when all do, or when they came without marks, as another user's do.
func marksNote(ps ...*apiv1.Portfolio) string {
	var parts []string
	for _, p := range ps {
		where := ""
		switch m := p.GetMarks(); {
		case m == nil || m.GetInTotal() && m.GetInRunway():
			continue
		case m.GetInTotal():
			where = "in the total, not in the runway"
		case m.GetInRunway():
			where = "in the runway, not in the total"
		default:
			where = "in neither the total nor the runway"
		}
		parts = append(parts, portfolioLabel(p)+": "+where)
	}
	if len(parts) == 0 {
		return ""
	}
	return "Not counted everywhere, by the user's own marks: " + strings.Join(parts, "; ") + ". The total is what an eye_list_holdings " +
		"without portfolio_id lists; the runway is what spending, burn and runway are read over."
}

// marksNoteOf is marksNote for one portfolio by its id: read alone it has no marks.
func marksNoteOf(ctx context.Context, pf apiv1connect.PortfolioServiceClient, id string) string {
	portfolios, _, err := markedPortfolios(ctx, pf)
	if err != nil {
		return fmt.Sprintf("Where this portfolio counts could not be read: %v", err)
	}
	for _, p := range portfolios {
		if p.GetId() == id {
			return marksNote(p)
		}
	}
	return ""
}

func portfolioLabel(p *apiv1.Portfolio) string {
	label := fmt.Sprintf("%q (%s)", p.GetName(), p.GetId())
	if owner := p.GetOwnerName(); owner != "" {
		label += " of " + owner
	}
	return label
}
