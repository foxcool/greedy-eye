package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
)

// A portfolio its owner flagged excluded_from_totals (a paper or model
// portfolio) is not money the owner has. The backend keeps it out of a
// cross-portfolio holdings read only when the caller sets
// ListHoldingsRequest.omit_excluded_from_totals, so every tool here that reads
// holdings across portfolios sets it, and says in words what it left out: a
// silently shorter list reads as the whole set. Asked for by portfolio_id, a
// flagged portfolio is listed in full.

// countPageSize is the page size used when walking a set only to count it.
const countPageSize = 500

// flaggedPortfolios returns the caller's portfolios that are excluded_from_totals.
func flaggedPortfolios(ctx context.Context, pf apiv1connect.PortfolioServiceClient) ([]*apiv1.Portfolio, error) {
	var flagged []*apiv1.Portfolio
	token := ""
	for {
		resp, err := pf.ListPortfolios(ctx, connect.NewRequest(&apiv1.ListPortfoliosRequest{
			PageSize:  optInt32(countPageSize),
			PageToken: optString(token),
		}))
		if err != nil {
			return nil, err
		}
		for _, p := range resp.Msg.GetPortfolios() {
			if p.GetExcludedFromTotals() {
				flagged = append(flagged, p)
			}
		}
		next := resp.Msg.GetNextPageToken()
		if next == "" || next == token {
			return flagged, nil
		}
		token = next
	}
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
// omit_excluded_from_totals) left out, and which flagged portfolios they sit
// in. The count covers the whole filtered set, not one page. Empty when the
// caller has no flagged portfolio.
func omittedHoldingsNote(ctx context.Context, pf apiv1connect.PortfolioServiceClient, in *apiv1.ListHoldingsRequest) string {
	const why = "they sit in portfolios flagged excluded_from_totals (paper or model money, kept out of " +
		"every cross-portfolio total). Pass portfolio_id to list one of them in full."

	flagged, err := flaggedPortfolios(ctx, pf)
	if err != nil {
		return fmt.Sprintf("Holdings of portfolios flagged excluded_from_totals are left out of this "+
			"listing; could not count them: %v", err)
	}
	if len(flagged) == 0 {
		return ""
	}

	total := 0
	parts := make([]string, 0, len(flagged))
	for _, p := range flagged {
		scoped := &apiv1.ListHoldingsRequest{
			PortfolioId: optString(p.GetId()),
			AccountId:   in.AccountId,
			AssetId:     in.AssetId,
		}
		n, err := countHoldings(ctx, pf, scoped)
		if err != nil {
			return fmt.Sprintf("Holdings of portfolios flagged excluded_from_totals are left out of this "+
				"listing; could not count those of %q (%s): %v", p.GetName(), p.GetId(), err)
		}
		total += n
		parts = append(parts, fmt.Sprintf("%q (%s): %d", p.GetName(), p.GetId(), n))
	}
	return fmt.Sprintf("%d holding(s) matching this filter are left out of this listing (all pages, not just "+
		"this one): %s. Per portfolio: %s.", total, why, strings.Join(parts, "; "))
}

// flaggedPortfoliosNote names the portfolios in ps that are excluded_from_totals.
// Empty when none is.
func flaggedPortfoliosNote(ps ...*apiv1.Portfolio) string {
	var names []string
	for _, p := range ps {
		if p.GetExcludedFromTotals() {
			names = append(names, fmt.Sprintf("%q (%s)", p.GetName(), p.GetId()))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "Flagged excluded_from_totals — a paper or model portfolio, not money the owner has: " +
		strings.Join(names, ", ") + ". It is kept out of every total that crosses portfolios " +
		"(an eye_list_holdings without portfolio_id) and is listed in full only " +
		"when asked for by its own id."
}
