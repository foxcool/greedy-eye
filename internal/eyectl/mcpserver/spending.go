package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// burnSettingKey is the one user setting this server writes. SetSetting itself
// is not exposed: a general settings writer would hand a client the dashboard
// and the valuation rules along with it.
const burnSettingKey = "burn.v1"

// crossChainSwapWarning is the known flaw of every spending figure: the backend
// guesses which outflows came back on another chain, and counts them until the
// user has confirmed it.
const crossChainSwapWarning = "Known flaw: a cross-chain swap leaves on one chain and comes back on another, so it counts " +
	"as spending until the outflow is marked own_transfer. `possible_swaps` in eye_spending_report and eye_get_burn is " +
	"the backend's guess of how much that is; it is INSIDE the sums, and when it is absent nobody looked. No tool here " +
	"names the pairs. A close time and value do not prove that two events are a pair: ask the user."

// parRule is the one assumption behind the values: what the backend does with a
// stablecoin it has no price for.
const parRule = "A known stablecoin with no price near the date of an outflow counts at par, one unit of the currency " +
	"it is pegged to; a stored price always wins and a counterfeit token stays unpriced. If the coin had lost its peg " +
	"while prices were missing, spending is overstated."

// neverPricedShown bounds the names of assets nothing prices: an old wallet
// holds hundreds of spam tokens.
const neverPricedShown = 10

// registerSpendingTools wires the read-only spending tools.
func registerSpendingTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_spending_report",
			readOnlyTool(),
			mcp.WithDescription("Sum what the user spent over a period: a row per month (UTC) x expense category, "+
				"each outflow valued in the display currency at its date. Spending is money that left the user's "+
				"accounts. Transfers between their own accounts, duplicates and fees are not in it. Outflows nobody "+
				"has classified ARE in the sum, in a row of their own (`unclassified`), because an exchange deposit "+
				"or an own transfer looks the same until the user says what it was. Report `spending_note` with the "+
				"total: it gives the unclassified part, what may be the user's own money, what is valued at par, the outflows with no price, which are "+
				"in no value, the outgoing movements the ledger could not record, which are in no row, and whether "+
				"portfolios excluded from totals are counted. "+
				parRule+" "+
				"The report does not know what it cannot see: a month whose transfer history was not read looks "+
				"cheap, not incomplete. eye_get_burn says which months are covered and whose spending nobody reads. "+
				crossChainSwapWarning+" Read-only."),
			mcp.WithString("from", mcp.Required(), mcp.Description("Start, inclusive, RFC 3339 (e.g. 2026-01-01T00:00:00Z).")),
			mcp.WithString("to", mcp.Required(), mcp.Description("End, exclusive, RFC 3339.")),
			mcp.WithString("quote_asset_id", mcp.Description("Display currency: asset UUID or ticker. Defaults to the instance's.")),
			mcp.WithBoolean("include_excluded_portfolios", mcp.Description(includeExcludedDescription)),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := spendingReportRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.Portfolio.GetSpendingReport(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, spendingExtras(ctx, c, resp.Msg))
		},
	)

	s.AddTool(
		mcp.NewTool("eye_get_burn",
			readOnlyTool(),
			mcp.WithDescription("Say what the user spends in a month. Two figures: the observed one, the average of the "+
				"covered months among the last six complete ones, without one-off spends; and the one set by hand, "+
				"which applies whenever it is set. `source` names the one that applies: OBSERVED, MANUAL or UNKNOWN. "+
				"NEVER quote a burn alone. Give with it the number of covered months, the share nobody has "+
				"classified (it counts as spending, so a high share means the burn is overstated) and the accounts "+
				"in `unread`, whose spending is missing from it, as are `skipped_movements`, which the ledger could not "+
				"record. `burn_note` says all of this: report it. "+
				"UNKNOWN is an answer. It is not an error and not zero: say that the burn is unknown and why, and do "+
				"not work one out from the months. A month that is not covered is left out of the average with its "+
				"`gaps`, and its value is incomplete. "+
				parRule+" "+
				crossChainSwapWarning+" Read-only; eye_set_manual_burn sets the figure by hand."),
			mcp.WithString("quote_asset_id", mcp.Description("Display currency: asset UUID or ticker. Defaults to the instance's.")),
			mcp.WithBoolean("include_excluded_portfolios", mcp.Description(includeExcludedDescription)),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			resp, err := c.Portfolio.GetBurn(ctx, connect.NewRequest(&apiv1.GetBurnRequest{
				QuoteAssetId:              optString(req.GetString("quote_asset_id", "")),
				IncludeExcludedPortfolios: new(req.GetBool("include_excluded_portfolios", false)),
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultProtoWith(resp.Msg, burnExtras(ctx, c, resp.Msg))
		},
	)
}

const includeExcludedDescription = "Also count the accounts of portfolios flagged excluded_from_totals (paper or model " +
	"money). Defaults to false."

// registerSpendingWriteTools wires the write tool for the burn set by hand.
// Registered under the same ENABLE_MUTATIONS gate as the other write tools.
func registerSpendingWriteTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_set_manual_burn",
			writeTool(true, true),
			mcp.WithDescription("Set or clear the monthly spending figure the USER chose. While it is set it applies "+
				"instead of the observed average (eye_get_burn returns both), so never set a figure you worked out "+
				"yourself, and not to fill in an UNKNOWN burn unless the user names the number. "+
				"Simulation-first: dry_run defaults to true and answers with the current and the new value; show "+
				"both and repeat with dry_run=false only after the user confirms. It replaces the value already "+
				"there, and the old one is not kept."),
			mcp.WithString("monthly_amount", mcp.Description("Positive monthly amount in units of currency, "+amountFormat+
				". Give it with currency, or pass clear=true instead.")),
			mcp.WithString("currency", mcp.Description("Currency of the amount: ticker (e.g. USD) or asset UUID. It must be "+
				"in the catalogue.")),
			mcp.WithBoolean("clear", mcp.Description("Remove the figure, so that the observed average applies again. "+
				"Not together with monthly_amount or currency.")),
			mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			next, err := manualBurnArgs(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			out, err := setManualBurn(ctx, c, next, req.GetBool("dry_run", true)) // default to the safe path
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultJSON(out)
		},
	)
}

func spendingReportRequest(req mcp.CallToolRequest) (*apiv1.GetSpendingReportRequest, error) {
	in := &apiv1.GetSpendingReportRequest{
		QuoteAssetId:              optString(req.GetString("quote_asset_id", "")),
		IncludeExcludedPortfolios: new(req.GetBool("include_excluded_portfolios", false)),
	}
	rawFrom, err := req.RequireString("from")
	if err != nil {
		return nil, err
	}
	rawTo, err := req.RequireString("to")
	if err != nil {
		return nil, err
	}
	if in.From, err = parseTimestamp(rawFrom); err != nil {
		return nil, fmt.Errorf("from: %w", err)
	}
	if in.To, err = parseTimestamp(rawTo); err != nil {
		return nil, fmt.Errorf("to: %w", err)
	}
	return in, nil
}

// spendingExtras adds the figures in currency units and a note on what they
// leave out or may overstate.
func spendingExtras(ctx context.Context, c *backend.Clients, resp *apiv1.GetSpendingReportResponse) map[string]any {
	vd := resp.GetValueDecimals()
	currency, failed := quoteLabel(ctx, c, resp.GetQuoteAssetId())
	labels, err := categoryLabels(ctx, c.Portfolio)
	if err != nil {
		failed = append(failed, fmt.Sprintf("categories: %v", err))
	}
	rows := make([]map[string]any, 0, len(resp.GetRows()))
	unvaluedEvents := 0
	for _, r := range resp.GetRows() {
		category := r.GetCategoryName()
		if label, ok := labels[r.GetCategoryId()]; ok {
			category = label
		}
		if r.GetUnclassified() {
			category = "unclassified"
		}
		row := map[string]any{
			"month":         r.GetMonth().AsTime().Format("2006-01"),
			"category":      category,
			"value":         scaledDecimal(r.GetValue(), vd),
			"one_off_value": scaledDecimal(r.GetOneOffValue(), vd),
			"events":        r.GetEvents(),
		}
		if n := r.GetUnvaluedEvents(); n > 0 {
			row["unvalued_events"] = n
			unvaluedEvents += int(n)
		}
		addPar(row, "", r.GetParEvents(), r.GetParValue(), vd)
		rows = append(rows, row)
	}
	extras := map[string]any{
		"currency":                 currency,
		"value_human":              scaledDecimal(resp.GetValue(), vd),
		"unclassified_value_human": scaledDecimal(resp.GetUnclassifiedValue(), vd),
		"one_off_value_human":      scaledDecimal(resp.GetOneOffValue(), vd),
		"rows_human":               rows,
		"spending_note":            spendingNote(resp, currency, unvaluedEvents),
	}
	addPar(extras, "", resp.GetParEvents(), resp.GetParValue(), vd)
	addPossibleSwaps(extras, resp.GetPossibleSwaps(), vd)
	addUnvalued(extras, resp.GetUnvalued())
	addNamesNote(extras, failed)
	return extras
}

// addPossibleSwaps replaces the raw `possible_swaps` with one in currency units,
// a count of zero included. Without the search there is nothing to replace, and
// the field stays absent.
func addPossibleSwaps(out map[string]any, swaps *apiv1.PossibleSwaps, decimals uint32) {
	if swaps == nil {
		return
	}
	out["possible_swaps"] = map[string]any{
		"events": swaps.GetEvents(), "value_human": scaledDecimal(swaps.GetValue(), decimals), "unvalued_events": swaps.GetUnvaluedEvents(),
	}
}

// possibleSwapsPhrase says how much of the spending of a period may be the
// user's own money. Empty when the backend looked and found none.
func possibleSwapsPhrase(swaps *apiv1.PossibleSwaps, decimals uint32, currency, period string) string {
	if swaps == nil {
		return "The backend did not look for cross-chain swaps, so nothing says how much of this spending may be the user's own money."
	}
	if swaps.GetEvents() == 0 {
		return ""
	}
	phrase := fmt.Sprintf("%s %s of the spending of %s MAY BE THE USER'S OWN MONEY (%s): something of about the same worth came to "+
		"them on another chain soon after. It is a guess, so it is still counted; ask the user.",
		scaledDecimal(swaps.GetValue(), decimals), currency, period, plural(int(swaps.GetEvents()), "outflow"))
	if n := swaps.GetUnvaluedEvents(); n > 0 {
		phrase += fmt.Sprintf(" %d of these have a movement with no price, which adds nothing.", n)
	}
	return phrase
}

// addPar adds what rests on stablecoins valued at par; nothing does when there
// are no such outflows.
func addPar(out map[string]any, prefix string, events int32, value string, decimals uint32) {
	if events <= 0 {
		return
	}
	out[prefix+"par_events"] = events
	out[prefix+"par_value_human"] = scaledDecimal(value, decimals)
}

// spendingNote says what the total rests on.
func spendingNote(resp *apiv1.GetSpendingReportResponse, currency string, unvaluedEvents int) string {
	parts := []string{portfolioModeNote(resp.GetIncludesExcludedPortfolios())}
	if len(resp.GetRows()) == 0 {
		parts = append(parts, "No outflow is recorded in this period. That is not proof that nothing was spent: "+
			"eye_get_burn says which months were read.")
	} else {
		vd := resp.GetValueDecimals()
		parts = append(parts, fmt.Sprintf("Total %s %s, of which %s (%s) is unclassified: it counts as spending and "+
			"may hold exchange deposits, own transfers and cross-chain swaps.",
			scaledDecimal(resp.GetValue(), vd), currency, scaledDecimal(resp.GetUnclassifiedValue(), vd),
			percentOf(resp.GetUnclassifiedValue(), resp.GetValue())))
	}
	if n := resp.GetParEvents(); n > 0 {
		parts = append(parts, fmt.Sprintf("%s %s of the total rests on %d outflow(s) of stablecoins valued at par, "+
			"for want of a price near their date; it is overstated if a coin had lost its peg then.",
			scaledDecimal(resp.GetParValue(), resp.GetValueDecimals()), currency, n))
	}
	if s := possibleSwapsPhrase(resp.GetPossibleSwaps(), resp.GetValueDecimals(), currency, "this period"); s != "" {
		parts = append(parts, s)
	}
	if unvaluedEvents > 0 {
		parts = append(parts, fmt.Sprintf("%d outflow(s) have a movement with no price near their date, which is in no value here.", unvaluedEvents))
	}
	if s := unvaluedPhrase(resp.GetUnvalued()); s != "" {
		parts = append(parts, s)
	}
	if n := len(resp.GetWarnings()); n > 0 {
		parts = append(parts, "Warnings: "+strings.Join(resp.GetWarnings(), "; ")+".")
	}
	return strings.Join(parts, " ")
}

func portfolioModeNote(included bool) string {
	if included {
		return "Accounts of portfolios excluded from totals ARE counted."
	}
	return "Accounts of portfolios excluded from totals are not counted."
}

// addUnvalued replaces the raw `unvalued` list with a short one. An asset with a
// price gap is always listed and keeps its id: its price is worth repairing.
// Assets nothing prices are counted, and only those with the most outflows are
// named.
func addUnvalued(extras map[string]any, unvalued []*apiv1.UnvaluedSpending) {
	if len(unvalued) == 0 {
		return
	}
	gaps := []map[string]any{}
	var never []*apiv1.UnvaluedSpending
	for _, u := range unvalued {
		if u.GetPriceGap() {
			gaps = append(gaps, map[string]any{"asset_id": u.GetAssetId(), "symbol": u.GetSymbol(), "outflows": u.GetEvents()})
			continue
		}
		never = append(never, u)
	}
	slices.SortStableFunc(never, func(a, b *apiv1.UnvaluedSpending) int { return cmp.Compare(b.GetEvents(), a.GetEvents()) })
	names := make([]string, 0, neverPricedShown)
	for _, u := range never[:min(len(never), neverPricedShown)] {
		names = append(names, fmt.Sprintf("%s (%d)", u.GetSymbol(), u.GetEvents()))
	}
	extras["unvalued"] = map[string]any{
		"price_gap":          gaps,
		"never_priced_count": len(never),
		"never_priced":       strings.Join(names, ", "),
	}
}

// unvaluedPhrase names the assets whose missing price hides real money and only
// counts the rest, which nothing prices: those are mostly spam tokens, and
// their names would bury the ones that matter.
func unvaluedPhrase(unvalued []*apiv1.UnvaluedSpending) string {
	var gaps []string
	neverAssets, neverEvents := 0, 0
	for _, u := range unvalued {
		if u.GetPriceGap() {
			gaps = append(gaps, fmt.Sprintf("%s (%d)", u.GetSymbol(), u.GetEvents()))
			continue
		}
		neverAssets++
		neverEvents += int(u.GetEvents())
	}
	var parts []string
	if len(gaps) > 0 {
		parts = append(parts, "Real money is missing: these assets do have prices, only none near the date of these "+
			"outflows (outflows in brackets): "+strings.Join(gaps, ", ")+".")
	}
	if neverAssets > 0 {
		named := "them"
		if neverAssets > neverPricedShown {
			named = fmt.Sprintf("the %d with the most", neverPricedShown)
		}
		parts = append(parts, fmt.Sprintf("%d asset(s) nothing prices, such as spam tokens, account for %d unvalued movement(s); "+
			"`unvalued.never_priced` names %s.", neverAssets, neverEvents, named))
	}
	return strings.Join(parts, " ")
}

// burnExtras adds the figures in currency units and the note that has to go
// with them.
func burnExtras(ctx context.Context, c *backend.Clients, resp *apiv1.GetBurnResponse) map[string]any {
	vd := resp.GetValueDecimals()
	currency, failed := quoteLabel(ctx, c, resp.GetQuoteAssetId())
	months := make([]map[string]any, 0, len(resp.GetMonths()))
	for _, m := range resp.GetMonths() {
		month := map[string]any{
			"month":              m.GetMonth().AsTime().Format("2006-01"),
			"covered":            m.GetCovered(),
			"value":              scaledDecimal(m.GetValue(), vd),
			"unclassified_value": scaledDecimal(m.GetUnclassifiedValue(), vd),
			"one_off_value":      scaledDecimal(m.GetOneOffValue(), vd),
		}
		if len(m.GetGaps()) > 0 {
			month["gaps"] = m.GetGaps()
		}
		if m.GetUnvaluedEvents() > 0 {
			month["unvalued_events"] = m.GetUnvaluedEvents()
		}
		addPar(month, "", m.GetParEvents(), m.GetParValue(), vd)
		if m.GetSkippedMovements() > 0 {
			month["skipped_movements"] = m.GetSkippedMovements()
		}
		if m.GetPossibleSwaps().GetEvents() > 0 {
			addPossibleSwaps(month, m.GetPossibleSwaps(), vd)
		}
		months = append(months, month)
	}
	extras := map[string]any{
		"currency":     currency,
		"months_human": months,
		"burn_note":    burnNote(resp, currency, unreadPhrase(resp.GetUnread())),
	}
	addBurnFigures(extras, resp)
	addNamesNote(extras, failed)
	return extras
}

// addBurnFigures adds the figures of a burn in currency units and cuts its
// `unvalued` list. A figure that is absent stays absent.
func addBurnFigures(extras map[string]any, resp *apiv1.GetBurnResponse) {
	vd := resp.GetValueDecimals()
	addUnvalued(extras, resp.GetUnvalued())
	addPossibleSwaps(extras, resp.GetPossibleSwaps(), vd)
	for key, value := range map[string]*string{
		"monthly_value_human":                resp.MonthlyValue,
		"observed_monthly_value_human":       resp.ObservedMonthlyValue,
		"observed_unclassified_value_human":  resp.ObservedUnclassifiedValue,
		"manual_monthly_value_human":         resp.ManualMonthlyValue,
		"observed_possible_swap_value_human": resp.ObservedPossibleSwapValue,
	} {
		if value != nil {
			extras[key] = scaledDecimal(*value, vd)
		}
	}
	// Without an observed average there is no part of it to show.
	if resp.ObservedParValue != nil {
		addPar(extras, "observed_", resp.GetObservedParEvents(), resp.GetObservedParValue(), vd)
	}
}

// burnNote is the burn in words, always with what it rests on: a bare number
// read out of the fields is the mistake this sentence exists to prevent. unread
// names the accounts whose spending is not seen, empty when there are none.
func burnNote(resp *apiv1.GetBurnResponse, currency, unread string) string {
	vd := resp.GetValueDecimals()
	var parts []string
	manual := ""
	if resp.GetManualAmount() != "" {
		manual = resp.GetManualAmount() + " " + resp.GetManualCurrency()
	}

	switch resp.GetSource() {
	case apiv1.BurnSource_BURN_SOURCE_MANUAL:
		parts = append(parts, fmt.Sprintf("Burn: %s %s a month, the figure set by hand (%s). It applies instead of the observed one.",
			scaledDecimal(resp.GetMonthlyValue(), vd), currency, manual))
	case apiv1.BurnSource_BURN_SOURCE_OBSERVED:
		parts = append(parts, fmt.Sprintf("Burn: %s %s a month, the observed average.", scaledDecimal(resp.GetMonthlyValue(), vd), currency))
	default:
		parts = append(parts, "Burn: UNKNOWN. That is not zero and not an error; do not estimate one from the months.")
		if resp.GetManualUnknownReason() != "" {
			parts = append(parts, fmt.Sprintf("A figure is set by hand (%s) but has no value here: %s. The observed average "+
				"does not stand in for it.", manual, resp.GetManualUnknownReason()))
		}
	}

	if resp.ObservedMonthlyValue != nil {
		parts = append(parts, fmt.Sprintf("Observed: %s %s a month over %d of the last %d complete months, one-off spends left out. "+
			"%s of it is unclassified and counts as spending; the higher that share, the more the burn may be overstated.",
			scaledDecimal(resp.GetObservedMonthlyValue(), vd), currency, resp.GetCoveredMonths(), len(resp.GetMonths()),
			sharePercent(resp.GetObservedUnclassifiedShare())))
		if n := resp.GetObservedParEvents(); n > 0 && resp.ObservedParValue != nil {
			parts = append(parts, fmt.Sprintf("%s %s a month of the observed average rests on stablecoins valued at par "+
				"(%d outflow(s) in the covered months with no price near their date); it is overstated if a coin had lost "+
				"its peg then.", scaledDecimal(resp.GetObservedParValue(), vd), currency, n))
		}
	} else {
		parts = append(parts, fmt.Sprintf("No observed average: %s. Covered months: %d of %d.",
			resp.GetObservedUnknownReason(), resp.GetCoveredMonths(), len(resp.GetMonths())))
	}

	period := fmt.Sprintf("the last %d complete months", len(resp.GetMonths()))
	if s := possibleSwapsPhrase(resp.GetPossibleSwaps(), vd, currency, period); s != "" {
		parts = append(parts, s)
		if resp.GetPossibleSwaps() != nil && resp.ObservedPossibleSwapValue != nil {
			parts = append(parts, fmt.Sprintf("%s %s a month of the observed average rests on it.",
				scaledDecimal(resp.GetObservedPossibleSwapValue(), vd), currency))
		}
	}

	var uncovered []string
	for _, m := range resp.GetMonths() {
		if !m.GetCovered() {
			uncovered = append(uncovered, fmt.Sprintf("%s (%s)", m.GetMonth().AsTime().Format("2006-01"), strings.Join(m.GetGaps(), "; ")))
		}
	}
	if len(uncovered) > 0 {
		parts = append(parts, "Not covered, left out of the average: "+strings.Join(uncovered, ", ")+".")
	}

	if unread != "" {
		parts = append(parts, "Spending from these is not seen and is missing from the observed figure: "+unread+".")
	} else {
		parts = append(parts, "No account is known to be unread.")
	}
	if s := unvaluedPhrase(resp.GetUnvalued()); s != "" {
		parts = append(parts, s)
	}
	if len(resp.GetWarnings()) > 0 {
		parts = append(parts, "Warnings: "+strings.Join(resp.GetWarnings(), "; ")+".")
	}
	parts = append(parts, portfolioModeNote(resp.GetIncludesExcludedPortfolios()))
	return strings.Join(parts, " ")
}

// unreadPhrase names every account whose spending is not seen, with the reason.
func unreadPhrase(unread []*apiv1.UnreadSpending) string {
	names := make([]string, 0, len(unread))
	for _, u := range unread {
		names = append(names, fmt.Sprintf("%s (%s)", unreadName(u), u.GetReason()))
	}
	return strings.Join(names, ", ")
}

func unreadName(u *apiv1.UnreadSpending) string {
	name := fmt.Sprintf("%q", u.GetAccountName())
	if u.GetChain() != "" {
		name += " on " + u.GetChain()
	}
	return name
}

// quoteLabel names the display currency, falling back to its id.
func quoteLabel(ctx context.Context, c *backend.Clients, id string) (string, []string) {
	resp, err := c.MarketData.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: id}))
	if err != nil {
		return id, []string{fmt.Sprintf("currency: %v", err)}
	}
	if symbol := resp.Msg.GetSymbol(); symbol != "" {
		return symbol, nil
	}
	return id, nil
}

func addNamesNote(extras map[string]any, failed []string) {
	if len(failed) > 0 {
		extras["names_note"] = "Some names could not be read: " + strings.Join(failed, "; ")
	}
}

// percentOf is part/whole in percent; a zero whole has no share.
func percentOf(part, whole string) string {
	p, okP := new(big.Rat).SetString(part)
	w, okW := new(big.Rat).SetString(whole)
	if !okP || !okW || w.Sign() == 0 {
		return "no share"
	}
	return percent(p.Quo(p, w))
}

// sharePercent renders a decimal fraction as percent.
func sharePercent(share string) string {
	r, ok := new(big.Rat).SetString(share)
	if !ok {
		return "An unknown share"
	}
	return percent(r)
}

func percent(r *big.Rat) string {
	return r.Mul(r, big.NewRat(100, 1)).FloatString(2) + "%"
}

// manualBurnValue is the stored shape of the setting; the zero value encodes to
// the empty object that means none is set.
type manualBurnValue struct {
	MonthlyAmount string `json:"monthly_amount,omitempty"`
	Currency      string `json:"currency,omitempty"`
}

func (v manualBurnValue) isSet() bool { return v != manualBurnValue{} }

// describe is the value as the plan shows it.
func (v manualBurnValue) describe() string {
	if !v.isSet() {
		return "not set"
	}
	return v.MonthlyAmount + " " + v.Currency + " a month"
}

// amountPattern repeats the backend's rule for an amount. Other tools leave
// amounts to the backend, but an RPC with no dry run needs the check here:
// without it a confirmed plan could be one the write refuses.
var amountPattern = regexp.MustCompile(`^[0-9]{1,50}(\.[0-9]{1,36})?$`)

func positiveAmount(s string) bool {
	return amountPattern.MatchString(s) && strings.Trim(s, "0.") != ""
}

// sameDecimal compares two plain decimals by value: "10" and "10.00" are one.
func sameDecimal(a, b string) bool {
	x, okX := new(big.Rat).SetString(a)
	y, okY := new(big.Rat).SetString(b)
	return okX && okY && x.Cmp(y) == 0
}

func (v manualBurnValue) validate() error {
	if v.MonthlyAmount == "" || v.Currency == "" {
		return errors.New("monthly_amount and currency are required together, or clear=true to remove the figure")
	}
	if !positiveAmount(v.MonthlyAmount) {
		return fmt.Errorf("monthly_amount %q is not a positive %s", v.MonthlyAmount, amountFormat)
	}
	return nil
}

// manualBurnArgs reads what to store: an amount with its currency, or nothing.
// The arguments are type-checked here because the typed getters turn a value of
// the wrong type into the default, and an empty value is what clears the figure.
func manualBurnArgs(req mcp.CallToolRequest) (manualBurnValue, error) {
	var v manualBurnValue
	args := req.GetArguments()
	for _, f := range []struct {
		name string
		dst  *string
	}{{"monthly_amount", &v.MonthlyAmount}, {"currency", &v.Currency}} {
		raw, given := args[f.name]
		if !given || raw == nil {
			continue
		}
		text, ok := raw.(string)
		if !ok {
			return v, fmt.Errorf("%s must be a string", f.name)
		}
		*f.dst = strings.TrimSpace(text)
	}
	clearFigure := false
	if raw, given := args["clear"]; given && raw != nil {
		var ok bool
		if clearFigure, ok = raw.(bool); !ok {
			return v, errors.New("clear must be true or false")
		}
	}
	if clearFigure {
		if v.isSet() {
			return v, errors.New("clear=true takes no monthly_amount or currency")
		}
		return v, nil
	}
	return v, v.validate()
}

// setManualBurn plans or writes the figure. The RPC has no dry run, so the plan
// is composed here from the setting it would replace.
func setManualBurn(ctx context.Context, c *backend.Clients, next manualBurnValue, dryRun bool) (map[string]any, error) {
	current, err := currentManualBurn(ctx, c)
	if err != nil {
		return nil, err
	}
	// The backend stores any currency and only fails to value it afterwards,
	// which turns the burn UNKNOWN. Asking for the burn in that currency tells
	// before the write, by the lookup that will value it.
	if next.isSet() {
		_, err := c.Portfolio.GetBurn(ctx, connect.NewRequest(&apiv1.GetBurnRequest{QuoteAssetId: &next.Currency}))
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, fmt.Errorf("currency %s is not in the catalogue, so a burn in it would be UNKNOWN: %w", next.Currency, err)
		}
		// FailedPrecondition is a stored setting nobody can read; replacing it is
		// the repair, so it must not stop the write.
		if err != nil && connect.CodeOf(err) != connect.CodeFailedPrecondition {
			return nil, err
		}
	}

	out := map[string]any{"dry_run": dryRun, "current": current, "new": next.describe()}
	if dryRun {
		effect := "While it is set, this figure applies instead of the observed average."
		if !next.isSet() {
			effect = "No figure is set by hand any more; the observed average applies, or the burn is UNKNOWN when there is none."
		}
		if current == next.describe() {
			effect = "Nothing would change."
		}
		out["effect"] = effect
		out["confirm_with"] = "Repeat this call with dry_run=false to commit."
		return out, nil
	}

	value, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	if _, err := c.Settings.SetSetting(ctx, connect.NewRequest(&apiv1.SetSettingRequest{
		Key: burnSettingKey, Value: string(value),
	})); err != nil {
		return nil, err
	}
	// The write is done; failing to read the result back must not hide that.
	burn, err := c.Portfolio.GetBurn(ctx, connect.NewRequest(&apiv1.GetBurnRequest{}))
	if err != nil {
		out["burn_note"] = fmt.Sprintf("The figure is written, but the burn could not be read back: %v", err)
		return out, nil
	}
	currency, failed := quoteLabel(ctx, c, burn.Msg.GetQuoteAssetId())
	out["burn_note"] = burnNote(burn.Msg, currency, unreadPhrase(burn.Msg.GetUnread()))
	addNamesNote(out, failed)
	return out, nil
}

// currentManualBurn describes the figure stored now. One that does not parse is
// shown as stored: it is what the write would replace.
func currentManualBurn(ctx context.Context, c *backend.Clients) (string, error) {
	resp, err := c.Settings.GetSetting(ctx, connect.NewRequest(&apiv1.GetSettingRequest{Key: burnSettingKey}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return manualBurnValue{}.describe(), nil
	}
	if err != nil {
		return "", err
	}
	raw := resp.Msg.GetSetting().GetValue()
	v, err := parseManualBurn(raw)
	if err != nil {
		return "unreadable: " + raw, nil
	}
	return v.describe(), nil
}

// parseManualBurn reads the stored setting as strictly as the backend does: a
// value it refuses must not be shown as "not set".
func parseManualBurn(raw string) (manualBurnValue, error) {
	var v *manualBurnValue
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return manualBurnValue{}, err
	}
	if v == nil {
		return manualBurnValue{}, errors.New("null is not an object")
	}
	if !v.isSet() {
		return *v, nil
	}
	v.MonthlyAmount, v.Currency = strings.TrimSpace(v.MonthlyAmount), strings.TrimSpace(v.Currency)
	return *v, v.validate()
}
