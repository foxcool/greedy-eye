package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// registerBudgetTool wires the read-only budget tool. The budget is on the
// portfolio and what was spent of it in the spending report; the tool sets one
// against the other.
func registerBudgetTool(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_get_budget",
			readOnlyTool(),
			mcp.WithDescription("Say how the monthly budget of ONE portfolio stands in a month: the plan, what was spent of "+
				"it and what is left (negative when overspent). A budget is a guide the owner or an editor set; it stops "+
				"nothing. The figures are in the budget's own currency and the same for everybody who sees the portfolio. "+
				"Unclassified outflows count as spent; `unclassified_value_human` says how much that is. One-off spends "+
				"are shown apart and use up nothing. "+
				"NEVER quote what is left alone: report `budget_note`, which has what may be missing or be no spending. "+
				"A past month is set against the budget of today: earlier budgets are not kept. "+
				"`has_budget` false means that none is set: that is not a budget of zero. "+crossChainSwapWarning+" Read-only."),
			mcp.WithString("portfolio_id", mcp.Required(), mcp.Description("Portfolio UUID, from eye_list_portfolios.")),
			mcp.WithString("month", mcp.Required(), mcp.Description("Calendar month, UTC: YYYY-MM. The current one unless the user asks for another.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id, err := req.RequireString("portfolio_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			text, err := req.RequireString("month")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			month, err := time.Parse("2006-01", text)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("month %q is not YYYY-MM", text)), nil
			}
			out, err := budgetOf(ctx, c, id, month)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultJSON(out)
		},
	)
}

func budgetOf(ctx context.Context, c *backend.Clients, portfolioID string, month time.Time) (map[string]any, error) {
	resp, err := c.Portfolio.GetPortfolio(ctx, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: portfolioID}))
	if err != nil {
		return nil, err
	}
	p := resp.Msg
	out := map[string]any{"portfolio_id": p.GetId(), "portfolio_name": p.GetName(), "has_budget": p.GetBudgetAmount() != ""}
	if p.GetBudgetAmount() == "" {
		out["budget_note"] = "This portfolio has no budget. That is not a budget of zero."
		return out, nil
	}
	end := month.AddDate(0, 1, 0)
	report, err := c.Portfolio.GetSpendingReport(ctx, connect.NewRequest(&apiv1.GetSpendingReportRequest{
		PortfolioId: &portfolioID, QuoteAssetId: &p.BudgetCurrencyAssetId, From: timestamppb.New(month), To: timestamppb.New(end),
	}))
	if err != nil {
		return nil, err
	}
	plan, badPlan := decimal.NewFromString(p.GetBudgetAmount())
	total, badTotal := decimal.NewFromString(report.Msg.GetValue())
	oneOff, badOneOff := decimal.NewFromString(report.Msg.GetOneOffValue())
	if err := errors.Join(badPlan, badTotal, badOneOff); err != nil {
		return nil, fmt.Errorf("figures of the backend: %w", err)
	}
	spent := total.Sub(oneOff).Shift(-int32(report.Msg.GetValueDecimals())) // #nosec G115 -- a handful of decimals
	left := plan.Sub(spent)

	spending := spendingExtras(ctx, c, report.Msg)
	out["month"], out["currency"], out["rows_human"] = month.Format("2006-01"), spending["currency"], spending["rows_human"]
	out["plan_value_human"] = plan.String()
	out["one_off_value_human"], out["unclassified_value_human"] = spending["one_off_value_human"], spending["unclassified_value_human"]
	state := "over"
	if end.After(time.Now()) {
		state = "not over yet"
	}
	if spent.IsZero() && !zeroIsKnown(report.Msg, strings.EqualFold(fmt.Sprint(out["currency"]), "USD")) {
		out["budget_note"] = fmt.Sprintf("%s, %s. Budget %s %s. What was spent of it is NOT KNOWN, which is not zero: no regular "+
			"outflow with a value is recorded, and some may be missing. One-off spends of %s are not in it. %s",
			out["month"], state, plan, out["currency"], out["one_off_value_human"], spending["spending_note"])
		return out, nil
	}
	out["spent_value_human"], out["left_value_human"] = spent.String(), left.String()
	out["budget_note"] = fmt.Sprintf("%s, %s. Budget %s %s, spent %s, left %s (negative is overspent). In what was spent %s is unclassified "+
		"and may be no spending; one-off spends of %s are not in it. %s", out["month"], state, plan, out["currency"], spent, left,
		out["unclassified_value_human"], out["one_off_value_human"], spending["spending_note"])
	return out, nil
}

// zeroIsKnown reports whether a month without regular spending had none, rather
// than spending nobody saw. The web client has the same rule and the same test
// cases (budgetMonth); change both.
//
// A token without any price in dollars is spam sooner than money; in another
// currency a real coin may have no price. Warnings alone do not hide a zero: they
// are of what may be counted by mistake or has no known date.
func zeroIsKnown(r *apiv1.GetSpendingReportResponse, inDollars bool) bool {
	for _, u := range r.GetUnvalued() {
		if u.GetPriceGap() || !inDollars {
			return false
		}
	}
	return len(r.GetUnread()) == 0 && len(r.GetGaps()) == 0 && r.GetSkippedMovements() <= r.GetUndatedSkippedMovements()
}

// registerBudgetWriteTool wires the tool that sets a budget, under the same
// ENABLE_MUTATIONS gate as the other write tools.
func registerBudgetWriteTool(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_set_budget",
			writeTool(true, true),
			mcp.WithDescription("Set, change or remove the monthly budget of one portfolio. The amount is the USER's to "+
				"name: never set one you worked out yourself. It is a guide and stops nothing. Everybody who sees the "+
				"portfolio sees it, and the earlier one is not kept. The runway then also says how long the money lasts within the "+
				"budgets. "+
				"Simulation-first: dry_run defaults to true and answers with the current and the new budget; show both "+
				"and repeat with dry_run=false only after the user confirms."),
			mcp.WithString("portfolio_id", mcp.Required(), mcp.Description("Portfolio UUID, from eye_list_portfolios. The user's "+
				"own, or one they have edit access to.")),
			mcp.WithString("monthly_amount", mcp.Description("Positive monthly amount in units of currency, "+amountFormat+
				". Give it with currency, or pass remove=true instead.")),
			mcp.WithString("currency", mcp.Description("Currency of the amount: ticker (e.g. USD) or asset UUID. It must be "+
				"in the catalogue.")),
			mcp.WithBoolean("remove", mcp.Description("Remove the budget. Not together with monthly_amount or currency.")),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id, err := req.RequireString("portfolio_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			next := &apiv1.SetBudgetRequest{PortfolioId: id, MonthlyAmount: strings.TrimSpace(req.GetString("monthly_amount", "")),
				Currency: strings.TrimSpace(req.GetString("currency", "")), Remove: req.GetBool("remove", false)}
			// The backend checks the write; a plan it would refuse must not be shown.
			if set := positiveAmount(next.MonthlyAmount) && next.Currency != ""; set == next.Remove {
				return mcp.NewToolResultError("give monthly_amount, a positive " + amountFormat + ", with currency; or remove=true alone"), nil
			}
			out, err := setBudget(ctx, c, next, req.GetBool("dry_run", true)) // default to the safe path
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultJSON(out)
		},
	)
}

// setBudget plans or writes a budget. The RPC has no dry run, so the plan is
// composed here from the budget it would replace.
func setBudget(ctx context.Context, c *backend.Clients, next *apiv1.SetBudgetRequest, dryRun bool) (map[string]any, error) {
	current, err := c.Portfolio.GetPortfolio(ctx, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: next.PortfolioId}))
	if err != nil {
		return nil, err
	}
	was := current.Msg
	out := map[string]any{"dry_run": dryRun, "portfolio_id": next.PortfolioId, "portfolio_name": was.GetName(),
		"current": describeBudget(ctx, c, was.GetBudgetAmount(), was.GetBudgetCurrencyAssetId())}
	if !dryRun {
		resp, err := c.Portfolio.SetBudget(ctx, connect.NewRequest(next))
		if err != nil {
			return nil, err
		}
		out["new"] = describeBudget(ctx, c, resp.Msg.GetBudgetAmount(), resp.Msg.GetBudgetCurrencyAssetId())
		return out, nil
	}

	effect, planned, currencyID := "Everybody who sees the portfolio will see this budget. The earlier one is not kept.", "not set", ""
	if !next.Remove {
		asset, err := c.MarketData.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: next.Currency}))
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, fmt.Errorf("currency %s is not in the catalogue: %w", next.Currency, err)
		}
		if err != nil {
			return nil, err
		}
		currencyID, planned = asset.Msg.GetId(), next.MonthlyAmount+" "+asset.Msg.GetSymbol()+" a month"
	}
	switch {
	case next.Remove && was.GetBudgetAmount() == "",
		!next.Remove && was.GetBudgetCurrencyAssetId() == currencyID && sameDecimal(was.GetBudgetAmount(), next.MonthlyAmount):
		effect = "Nothing would change."
	case next.Remove:
		effect = "The portfolio will have no budget; the runway counts it by what is spent."
	}
	out["new"], out["effect"] = planned, effect
	out["confirm_with"] = "Repeat this call with dry_run=false to commit."
	return out, nil
}

func describeBudget(ctx context.Context, c *backend.Clients, amount, currencyAssetID string) string {
	if amount == "" {
		return "not set"
	}
	currency, _ := quoteLabel(ctx, c, currencyAssetID) // the id when it has no name to give
	return amount + " " + currency + " a month"
}

// addWithinBudgets replaces the raw second runway with one in currency units.
func addWithinBudgets(extras map[string]any, resp *apiv1.GetRunwayResponse) {
	within := resp.GetWithinBudgets()
	if within == nil {
		return
	}
	out := map[string]any{"months": runwayLength(within.GetMonths(), strings.Join(within.GetNotes(), "; ")), "notes": within.GetNotes()}
	if within.MonthlyValue != nil {
		out["monthly_value_human"] = scaledDecimal(within.GetMonthlyValue(), resp.GetValueDecimals())
		out["unbudgeted_value_human"] = scaledDecimal(within.GetUnbudgetedValue(), resp.GetValueDecimals())
	}
	extras["within_budgets"] = out
}

// withinBudgetsPhrase is the second runway in words, empty when there is none.
func withinBudgetsPhrase(resp *apiv1.GetRunwayResponse, currency string) string {
	within := resp.GetWithinBudgets()
	if within == nil {
		return ""
	}
	notes := strings.Join(within.GetNotes(), "; ")
	if within.MonthlyValue == nil {
		return "If the budgets are kept: " + lengthPhrase(within.GetMonths(), notes) + "."
	}
	phrase := fmt.Sprintf("If the budgets are kept: %s, at %s %s a month, of which %s is observed without a budget.", lengthPhrase(within.GetMonths(), notes),
		scaledDecimal(within.GetMonthlyValue(), resp.GetValueDecimals()), currency, scaledDecimal(within.GetUnbudgetedValue(), resp.GetValueDecimals()))
	if notes != "" {
		phrase += " Note: " + notes + "."
	}
	return phrase
}
