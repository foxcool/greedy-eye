package analytics

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/quoting"
)

// withinBudgets is the second runway: what a month costs if every portfolio with a
// budget keeps to it, and the rest goes on as observed. Nil while none has one: it
// would only repeat the first.
func (h *Handler) withinBudgets(ctx context.Context, money liquiditySplit, portfolios []*apiv1.CountedPortfolio, income decimal.Decimal, in quoting.Currencies, scale uint32, includeExcluded bool) (*apiv1.RunwayWithinBudgets, error) {
	var currencies []string
	for _, p := range portfolios {
		if p.GetBudgetAmount() != "" {
			currencies = append(currencies, p.GetBudgetCurrencyAssetId())
		}
	}
	if len(currencies) == 0 {
		return nil, nil
	}
	prices, err := quoting.Prefetch(ctx, h.mdClient, currencies, in.Quote, in.Dollar)
	if err != nil {
		return nil, err
	}
	budgeted := decimal.Zero
	var except, notes []string
	for _, p := range portfolios {
		if p.GetBudgetAmount() == "" {
			continue
		}
		amount, err := decimal.NewFromString(p.GetBudgetAmount())
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("budget of portfolio %s: %w", p.GetId(), err))
		}
		rates, _, err := quoting.Candidates(ctx, prices, h.log, p.GetBudgetCurrencyAssetId(), in.Quote, in.Dollar)
		if err != nil {
			return nil, err
		}
		if len(rates) == 0 {
			notes = append(notes, fmt.Sprintf("the currency of the budget of %s has no current rate, so it counts by what is spent", p.GetName()))
			continue
		}
		budgeted, except = budgeted.Add(amount.Mul(quoting.Freshest(rates).Unit)), append(except, p.GetId())
	}
	rest, err := h.pfClient.GetBurn(ctx, connect.NewRequest(&apiv1.GetBurnRequest{
		QuoteAssetId: &in.Quote, IncludeExcludedPortfolios: &includeExcluded, ExceptPortfolioIds: except,
	}))
	if err != nil {
		return nil, err
	}
	out, err := buildWithinBudgets(money, budgeted, rest.Msg, income, scale)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out.Notes = append(notes, out.Notes...)
	return out, nil
}

// buildWithinBudgets adds what is observed without a budget to the budgets and
// divides the money by the sum. A figure known in part is given with a note; there
// is none only when too little is read to say how much a month is spent, and either
// spending was seen or no budget says anything: a zero would then rest on nothing.
func buildWithinBudgets(money liquiditySplit, budgeted decimal.Decimal, rest *apiv1.GetBurnResponse, income decimal.Decimal, scale uint32) (*apiv1.RunwayWithinBudgets, error) {
	out := &apiv1.RunwayWithinBudgets{}
	if rest.MonthlyValue == nil && (rest.GetRegularSpendingSeen() || budgeted.IsZero()) {
		out.Months = buildRunway(money, nil, income).withIncome
		out.Notes = []string{"what is spent without a budget is not known: " + rest.GetObservedUnknownReason()}
		return out, nil
	}
	observed := decimal.Zero
	if rest.MonthlyValue != nil {
		var err error
		if observed, err = unscaled(rest.GetMonthlyValue(), rest.GetValueDecimals()); err != nil {
			return nil, err
		}
	}
	if !rest.GetReadInFull() {
		out.Notes = []string{"not every account without a budget is read in full, so a month may cost more"}
	}
	// Rounded before it is used, so the months follow from the figure shown.
	monthly := budgeted.Add(observed).Round(entity.DecI32(scale))
	raw := func(d decimal.Decimal) *string { return new(d.Shift(entity.DecI32(scale)).Round(0).String()) }
	out.MonthlyValue, out.UnbudgetedValue = raw(monthly), raw(observed)
	out.Months = buildRunway(money, &monthly, income).withIncome
	return out, nil
}
