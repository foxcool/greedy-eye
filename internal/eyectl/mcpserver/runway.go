package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// reasonNamesShown bounds the names listed for one reason.
const reasonNamesShown = 10

// registerRunwayTool wires the read-only runway tool.
func registerRunwayTool(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_get_runway",
			readOnlyTool(),
			mcp.WithDescription("Say how many months the user's money lasts. Three lengths: `months` is liquid money / "+
				"(burn - income); `months_without_income` is liquid money / burn, if the income stops; `stable_months` "+
				"is the liquid currencies and stablecoins / burn. "+
				"`within_budgets` has the first of them as it would be if every portfolio with a budget kept to it; what has "+
				"no budget counts by what is spent. When it is there give both, and say which is which: the first is what "+
				"happens, the second what is meant to. "+
				"ONLY LIQUID money is divided. Locked money (staked, unbonding, vesting) and unflagged money (its "+
				"source does not say how soon it can be spent, such as manual holdings) are shown beside it and are in "+
				"no length, so never divide the total. Liquid money is taken at market price, with no discount for how "+
				"hard it is to sell. "+
				"NEVER quote a length alone. Give with it the burn and its covered months, the price coverage "+
				"and the caveats: report `runway_note`, `coverage_note` and `notes`, and `burn.burn_note` for what the "+
				"burn rests on. A burn that misses spending makes every length too long. "+
				"Each length has its own status, and only KNOWN comes with a number. The others carry `why`: "+
				"BURN_UNKNOWN, INCOME_COVERS (the money does not run down), ZERO_BURN, UNPRICED, BEYOND_HORIZON (over "+
				"1200 months). None of them is zero months or an error: say which it is and why, and do not work out a "+
				"number yourself. "+
				"`includes_excluded_portfolios` says which portfolios are counted; say so too. "+
				"`burn.unread` and `coverage.unpriced` are grouped by reason, with a count and at most ten names each; "+
				"eye_get_burn has the burn's months and every unread account, eye_list_unpriced_holdings with in_my_runway "+
				"every unpriced holding. Read-only."),
			mcp.WithString("quote_asset_id", mcp.Description("Display currency: asset UUID or ticker. Defaults to the instance's.")),
			mcp.WithBoolean("include_excluded_portfolios", mcp.Description("Count every portfolio of the user's own, and "+
				"not only those they marked for their runway, in the liquid money, the income and the burn alike. Defaults to false.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			resp, err := c.Analytics.GetRunway(ctx, connect.NewRequest(&apiv1.GetRunwayRequest{
				QuoteAssetId:              optString(req.GetString("quote_asset_id", "")),
				IncludeExcludedPortfolios: new(req.GetBool("include_excluded_portfolios", false)),
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			extras, err := runwayExtras(ctx, c, resp.Msg)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("failed to encode response: %v", err)), nil
			}
			return resultProtoWith(resp.Msg, extras)
		},
	)
}

// runwayExtras adds the figures in currency units and the notes, and replaces
// the lengths, the burn and the coverage with forms that cannot be misread or
// run long.
func runwayExtras(ctx context.Context, c *backend.Clients, resp *apiv1.GetRunwayResponse) (map[string]any, error) {
	vd := resp.GetValueDecimals()
	currency, failed := quoteLabel(ctx, c, resp.GetQuoteAssetId())
	burn, err := runwayBurn(resp.GetBurn(), currency)
	if err != nil {
		return nil, err
	}
	burnReason := resp.GetBurn().GetObservedUnknownReason()
	extras := map[string]any{
		"currency":                     currency,
		"months":                       runwayLength(resp.GetMonths(), burnReason),
		"months_without_income":        runwayLength(resp.GetMonthsWithoutIncome(), burnReason),
		"stable_months":                runwayLength(resp.GetStableMonths(), burnReason),
		"total_value_human":            scaledDecimal(resp.GetTotalValue(), vd),
		"liquid_value_human":           scaledDecimal(resp.GetLiquidValue(), vd),
		"locked_value_human":           scaledDecimal(resp.GetLockedValue(), vd),
		"unflagged_value_human":        scaledDecimal(resp.GetUnflaggedValue(), vd),
		"liquid_stable_value_human":    scaledDecimal(resp.GetLiquidStableValue(), vd),
		"monthly_income_value_human":   scaledDecimal(resp.GetMonthlyIncomeValue(), vd),
		"income_net_value_human":       scaledDecimal(resp.GetIncomeNetValue(), vd),
		"excluded_value_human":         scaledDecimal(resp.GetExcludedValue(), vd),
		"burn":                         burn,
		"includes_excluded_portfolios": resp.GetIncludesExcludedPortfolios(), // proto JSON leaves a false out
		"coverage_note":                coverageNote(resp.GetCoverage()),
		"runway_note":                  runwayNote(resp, currency),
	}
	if cov := resp.GetCoverage(); cov != nil {
		if extras["coverage"], err = shortCoverage(cov); err != nil {
			return nil, err
		}
	}
	addWithinBudgets(extras, resp)
	addNamesNote(extras, failed)
	return extras, nil
}

// runwayLength is one length: a number with KNOWN, otherwise the reason there
// is none. burnUnknown is why the burn it divides by is not known. Any other
// pairing from the backend loses the number, not the reason.
func runwayLength(m *apiv1.RunwayMonths, burnUnknown string) map[string]any {
	out := map[string]any{"status": m.GetStatus().String()}
	if why := noLengthReason(m, burnUnknown); why != "" {
		out["why"] = why
	} else {
		out["months"] = m.GetMonths()
	}
	return out
}

// noLengthReason says why a length has no number; empty when it has one.
func noLengthReason(m *apiv1.RunwayMonths, burnUnknown string) string {
	switch m.GetStatus() {
	case apiv1.RunwayStatus_RUNWAY_STATUS_KNOWN:
		if m.GetMonths() == "" {
			return "the backend sent no number with it"
		}
		return ""
	case apiv1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN:
		if burnUnknown == "" {
			return "the burn is unknown"
		}
		return "the burn is unknown: " + burnUnknown
	case apiv1.RunwayStatus_RUNWAY_STATUS_INCOME_COVERS:
		return "the income is at least the burn, so the money does not run down"
	case apiv1.RunwayStatus_RUNWAY_STATUS_ZERO_BURN:
		return "the burn is zero, which more often means spending nobody sees than none at all"
	case apiv1.RunwayStatus_RUNWAY_STATUS_UNPRICED:
		return "such money is held but none of it has a usable price: the amount is unknown, not zero"
	case apiv1.RunwayStatus_RUNWAY_STATUS_BEYOND_HORIZON:
		return "it is over 1200 months, too long for a number to mean anything"
	default:
		return "the backend gave no reason this server knows"
	}
}

func lengthPhrase(m *apiv1.RunwayMonths, burnUnknown string) string {
	if why := noLengthReason(m, burnUnknown); why != "" {
		return fmt.Sprintf("no number (%s: %s)", strings.TrimPrefix(m.GetStatus().String(), "RUNWAY_STATUS_"), why)
	}
	return m.GetMonths() + " months"
}

// runwayNote is the runway in words: the lengths with the money and the burn
// they are made of.
func runwayNote(resp *apiv1.GetRunwayResponse, currency string) string {
	vd := resp.GetValueDecimals()
	burn := resp.GetBurn()
	length := func(m *apiv1.RunwayMonths) string { return lengthPhrase(m, burn.GetObservedUnknownReason()) }
	parts := []string{
		fmt.Sprintf("Runway: %s. If the income stops: %s. On the stable part alone: %s.",
			length(resp.GetMonths()), length(resp.GetMonthsWithoutIncome()), length(resp.GetStableMonths())),
		fmt.Sprintf("Only the liquid %s %s is divided, of which %s is stable. Not in it, of a total of %s: %s locked and %s "+
			"unflagged, whose source does not say how soon it can be spent.",
			scaledDecimal(resp.GetLiquidValue(), vd), currency, scaledDecimal(resp.GetLiquidStableValue(), vd),
			scaledDecimal(resp.GetTotalValue(), vd), scaledDecimal(resp.GetLockedValue(), vd),
			scaledDecimal(resp.GetUnflaggedValue(), vd)),
	}

	covered := fmt.Sprintf("%d of the last %d complete months are covered", burn.GetCoveredMonths(), len(burn.GetMonths()))
	switch burn.GetSource() {
	case apiv1.BurnSource_BURN_SOURCE_OBSERVED:
		parts = append(parts, fmt.Sprintf("Burn: %s %s a month, the observed average (%s).",
			scaledDecimal(burn.GetMonthlyValue(), burn.GetValueDecimals()), currency, covered))
	default:
		parts = append(parts, fmt.Sprintf("Burn: UNKNOWN (%s).", covered))
	}
	if n := len(burn.GetUnread()); n > 0 && burn.GetSource() == apiv1.BurnSource_BURN_SOURCE_OBSERVED {
		parts = append(parts, fmt.Sprintf("It misses what is spent from the %d place(s) in `burn.unread`, so the lengths may be too long.", n))
	}

	if n := burn.GetSkippedMovements(); n > 0 && burn.GetSource() == apiv1.BurnSource_BURN_SOURCE_OBSERVED {
		parts = append(parts, fmt.Sprintf("It also misses %s that the ledger could not record, so the lengths may be too long.",
			plural(int(n), "outgoing movement")))
	}
	if burn.GetPossibleSwaps().GetEvents() > 0 && burn.ObservedPossibleSwapValue != nil &&
		burn.GetSource() == apiv1.BurnSource_BURN_SOURCE_OBSERVED {
		parts = append(parts, fmt.Sprintf("But %s %s a month of that burn may be the user's own money come back on another chain, "+
			"so the lengths may also be too short.", scaledDecimal(burn.GetObservedPossibleSwapValue(), burn.GetValueDecimals()), currency))
	}

	income := fmt.Sprintf("Income: %s %s a month, net", scaledDecimal(resp.GetMonthlyIncomeValue(), vd), currency)
	if from, to := resp.GetIncomeFrom(), resp.GetIncomeTo(); from.IsValid() && to.IsValid() {
		income += fmt.Sprintf(", averaged from %s up to %s", from.AsTime().Format(time.DateOnly), to.AsTime().Format(time.DateOnly))
	}
	parts = append(parts, income+".")
	if n := resp.GetUnvaluedIncomeEvents(); n > 0 {
		parts = append(parts, fmt.Sprintf("%d income event(s) are not fully valued in it.", n))
	}
	if within := withinBudgetsPhrase(resp, currency); within != "" {
		parts = append(parts, within)
	}
	parts = append(parts, portfolioModeNote(resp.GetIncludesExcludedPortfolios()))
	return strings.Join(parts, " ")
}

// runwayBurn is the burn as eye_get_burn gives it, without its months and with
// the unread accounts grouped.
func runwayBurn(resp *apiv1.GetBurnResponse, currency string) (map[string]any, error) {
	short := &apiv1.GetBurnResponse{}
	proto.Merge(short, resp)
	short.Months, short.Unread, short.Unvalued = nil, nil, nil
	out, err := protoMap(short)
	if err != nil {
		return nil, err
	}
	var unread reasonGroups
	for _, u := range resp.GetUnread() {
		unread.add(u.GetReason(), unreadName(u))
	}
	out["source"] = resp.GetSource().String()
	out["covered_months"] = resp.GetCoveredMonths()
	out["includes_excluded_portfolios"] = resp.GetIncludesExcludedPortfolios()
	out["burn_note"] = burnNote(resp, currency, unread.phrase())
	if len(unread) > 0 {
		out["unread"] = unread
	}
	addBurnFigures(out, resp)
	return out, nil
}

// shortCoverage is the coverage with its unpriced holdings grouped. The backend
// caps that list, so the group counts are of the sample; unpriced_count is exact.
func shortCoverage(cov *apiv1.ValuationCoverage) (map[string]any, error) {
	short := &apiv1.ValuationCoverage{}
	proto.Merge(short, cov)
	short.Unpriced = nil
	out, err := protoMap(short)
	if err != nil {
		return nil, err
	}
	var unpriced reasonGroups
	for _, u := range cov.GetUnpriced() {
		unpriced.add(u.GetReason().String(), u.GetSymbol())
	}
	if len(unpriced) > 0 {
		out["unpriced"] = unpriced
	}
	return out, nil
}

// reasonGroup counts everything that shares a reason and names the first few.
type reasonGroup struct {
	Reason string   `json:"reason"`
	Count  int      `json:"count"`
	Names  []string `json:"names"`
}

type reasonGroups []*reasonGroup

func (g *reasonGroups) add(reason, name string) {
	var group *reasonGroup
	for _, have := range *g {
		if have.Reason == reason {
			group = have
		}
	}
	if group == nil {
		group = &reasonGroup{Reason: reason}
		*g = append(*g, group)
	}
	group.Count++
	if len(group.Names) < reasonNamesShown {
		group.Names = append(group.Names, name)
	}
}

// phrase is the groups in words, empty when there are none.
func (g reasonGroups) phrase() string {
	parts := make([]string, 0, len(g))
	for _, group := range g {
		parts = append(parts, fmt.Sprintf("%s (%s)", group.names(), group.Reason))
	}
	return strings.Join(parts, "; ")
}

// names are the names kept, with how many were not.
func (g *reasonGroup) names() string {
	names := strings.Join(g.Names, ", ")
	if more := g.Count - len(g.Names); more > 0 {
		names += fmt.Sprintf(" and %d more", more)
	}
	return names
}
