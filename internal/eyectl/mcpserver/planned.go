package mcpserver

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// Planned expenses and the forecast built on them.

const (
	// maxForecastMonths and maxPlanNote repeat the backend's bounds. The write
	// RPCs have no dry run, so a plan must refuse what the write would refuse.
	maxForecastMonths = 120
	maxPlanNote       = 512
)

// registerPlannedTools wires the read-only tools.
func registerPlannedTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_list_planned_expenses",
			readOnlyTool(),
			mcp.WithDescription("List the one-off expenses the user expects, by date, past ones included. Each row has "+
				"the id, date, amount, currency, category and note; `overdue` is true when the date is before today "+
				"(UTC). An overdue plan is in no forecast. Report `list_note`. Read-only."),
		),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			resp, err := c.Portfolio.ListPlannedExpenses(ctx, connect.NewRequest(&apiv1.ListPlannedExpensesRequest{}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultJSON(plannedList(ctx, c, resp.Msg.GetPlannedExpenses()))
		},
	)

	s.AddTool(
		mcp.NewTool("eye_get_expense_forecast",
			readOnlyTool(),
			mcp.WithDescription("Say how much money the user needs for the next N months: the monthly burn times N plus the "+
				"planned one-off expenses of that time, in one currency at today's rates. "+
				"NEVER quote the total alone. Report `forecast_note` with it: it names the plans the total leaves out. "+
				"`status` does NOT cover all of them. COMPLETE means that the burn and every plan of the period are in "+
				"the total, and there can still be OVERDUE plans, dated before today, which are in no figure: check "+
				"`overdue_count` whatever the status. PLANS_UNVALUED means that some plans have no rate today, so more "+
				"is needed than the total says. BURN_UNKNOWN means that there is no total: `planned_value_human` alone "+
				"is not the money needed, and do not work out a total yourself. "+
				"The total rests on the burn and inherits its doubts: report `burn.burn_note` too. For an overdue plan "+
				"ask the user whether it was paid. Read-only."),
			mcp.WithNumber("months", mcp.Required(), mcp.Description("How many months ahead, a whole number from 1 to 120. "+
				"Today is counted; the same day N months ahead is not."), mcp.Min(1), mcp.Max(maxForecastMonths)),
			mcp.WithString("quote_asset_id", mcp.Description("Display currency: asset UUID or ticker. Defaults to the instance's.")),
			mcp.WithBoolean("include_excluded_portfolios", mcp.Description("Also count in the burn the accounts of portfolios "+
				"flagged excluded_from_totals (paper or model money). Plans belong to no portfolio. Defaults to false.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// Not RequireInt: it cuts 1.5 down to 1.
			months, err := req.RequireFloat("months")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if months != math.Trunc(months) || months < 1 || months > maxForecastMonths {
				return mcp.NewToolResultError(fmt.Sprintf("months must be a whole number from 1 to %d", maxForecastMonths)), nil
			}
			resp, err := c.Portfolio.GetExpenseForecast(ctx, connect.NewRequest(&apiv1.GetExpenseForecastRequest{
				Months:                    int32(months),
				QuoteAssetId:              optString(req.GetString("quote_asset_id", "")),
				IncludeExcludedPortfolios: new(req.GetBool("include_excluded_portfolios", false)),
			}))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			extras, err := forecastExtras(ctx, c, resp.Msg)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("failed to encode response: %v", err)), nil
			}
			return resultProtoWith(resp.Msg, extras)
		},
	)
}

// registerPlannedWriteTools wires the write tools, behind the same
// ENABLE_MUTATIONS gate as the others.
func registerPlannedWriteTools(s *server.MCPServer, c *backend.Clients) {
	dryRun := mcp.WithBoolean("dry_run", mcp.Description("Plan without writing. Defaults to true — pass false only to commit a confirmed plan."))

	s.AddTool(
		mcp.NewTool("eye_create_planned_expense",
			writeTool(false, false),
			mcp.WithDescription("Record a one-off expense the user expects on a date, so that eye_get_expense_forecast counts "+
				"it. It is a note about the future: no money moves and no outflow is recorded. NEVER guess the amount, "+
				"date, currency or category: ask the user. Ordinary monthly spending is already in the burn, so do not "+
				"plan it here. Simulation-first: dry_run defaults to true; show the plan and repeat with dry_run=false "+
				"after the user confirms. Every commit writes a new plan, so commit once, and after an unclear failure "+
				"look with eye_list_planned_expenses before trying again."),
			mcp.WithString("date", mcp.Required(), mcp.Description("The day it is expected, YYYY-MM-DD.")),
			mcp.WithString("amount", mcp.Required(), mcp.Description("Positive amount in units of the currency, "+amountFormat+".")),
			mcp.WithString("currency", mcp.Required(), mcp.Description("A currency or a listed stablecoin: asset UUID or ticker.")),
			mcp.WithString("category_id", mcp.Required(), mcp.Description("Expense category UUID (eye_list_expense_categories).")),
			mcp.WithString("note", mcp.Description("Free text, at most 512 characters.")),
			dryRun,
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, fields, err := plannedArgs(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			for _, f := range plannedFields[:4] { // all but the note
				if !fields[f.path] {
					return mcp.NewToolResultError(f.arg + " is required"), nil
				}
			}
			out, err := createPlanned(ctx, c, in, req.GetBool("dry_run", true)) // default to the safe path
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultJSON(out)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_update_planned_expense",
			writeTool(true, true),
			mcp.WithDescription("Change a planned expense: move the date of one that was not paid in time, or correct its "+
				"amount, currency, category or note. Only the arguments given are written. Simulation-first: dry_run "+
				"defaults to true and shows the plan as it is and as it would be; repeat with dry_run=false after the "+
				"user confirms. The old values are not kept."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Planned expense UUID (eye_list_planned_expenses).")),
			mcp.WithString("date", mcp.Description("New day, YYYY-MM-DD.")),
			mcp.WithString("amount", mcp.Description("New positive amount in units of the currency, "+amountFormat+".")),
			mcp.WithString("currency", mcp.Description("New currency or listed stablecoin: asset UUID or ticker. The amount is not converted.")),
			mcp.WithString("category_id", mcp.Description("New expense category UUID.")),
			mcp.WithString("note", mcp.Description("New note, at most 512 characters. An empty string removes it; omit it to keep the note.")),
			dryRun,
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, fields, err := plannedArgs(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if in.Id, err = req.RequireString("id"); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if len(fields) == 0 {
				return mcp.NewToolResultError("nothing to change: give at least one of date, amount, currency, category_id, note"), nil
			}
			out, err := updatePlanned(ctx, c, in, fields, req.GetBool("dry_run", true)) // default to the safe path
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultJSON(out)
		},
	)

	s.AddTool(
		mcp.NewTool("eye_delete_planned_expense",
			writeTool(true, true),
			mcp.WithDescription("Delete a planned expense that was paid or is no longer expected. When it was paid, first "+
				"record its outflow as a one-off spend (eye_classify_outflows with kind one_off, or eye_import_outflow "+
				"with one_off=true): nothing links a plan to an outflow, and ordinary spending would raise the burn. "+
				"Simulation-first: dry_run defaults to true and shows the plan; repeat with dry_run=false after the user "+
				"confirms. A deleted plan cannot be restored."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Planned expense UUID (eye_list_planned_expenses).")),
			dryRun,
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id, err := req.RequireString("id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			out, err := deletePlanned(ctx, c, id, req.GetBool("dry_run", true)) // default to the safe path
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultJSON(out)
		},
	)
}

// plannedFields maps the tool arguments onto the PlannedExpense field paths. The
// optional note comes last.
var plannedFields = []struct {
	arg, path string
	dst       func(*apiv1.PlannedExpense) *string
}{
	{"date", "date", func(p *apiv1.PlannedExpense) *string { return &p.Date }},
	{"amount", "amount", func(p *apiv1.PlannedExpense) *string { return &p.Amount }},
	{"currency", "currency_asset_id", func(p *apiv1.PlannedExpense) *string { return &p.CurrencyAssetId }},
	{"category_id", "category_id", func(p *apiv1.PlannedExpense) *string { return &p.CategoryId }},
	{"note", "note", func(p *apiv1.PlannedExpense) *string { return &p.Note }},
}

// plannedArgs reads the fields given and says which they were. A value of the
// wrong type is refused: read as absent, it would leave an update half done.
func plannedArgs(req mcp.CallToolRequest) (*apiv1.PlannedExpense, map[string]bool, error) {
	out, given := &apiv1.PlannedExpense{}, map[string]bool{}
	for _, f := range plannedFields {
		raw, ok := req.GetArguments()[f.arg]
		if !ok || raw == nil {
			continue
		}
		text, ok := raw.(string)
		if !ok {
			return nil, nil, fmt.Errorf("%s must be a string", f.arg)
		}
		text = strings.TrimSpace(text)
		if text == "" && f.arg != "note" {
			return nil, nil, fmt.Errorf("%s is empty", f.arg)
		}
		*f.dst(out) = text
		given[f.path] = true
	}
	if given["date"] {
		if _, err := time.Parse(time.DateOnly, out.GetDate()); err != nil {
			return nil, nil, fmt.Errorf("date %q is not a YYYY-MM-DD day", out.GetDate())
		}
	}
	if given["amount"] && !positiveAmount(out.GetAmount()) {
		return nil, nil, fmt.Errorf("amount %q is not a positive %s", out.GetAmount(), amountFormat)
	}
	if utf8.RuneCountInString(out.GetNote()) > maxPlanNote {
		return nil, nil, fmt.Errorf("note is longer than %d characters", maxPlanNote)
	}
	return out, given, nil
}

// createPlanned plans or writes a new expense.
func createPlanned(ctx context.Context, c *backend.Clients, in *apiv1.PlannedExpense, dryRun bool) (map[string]any, error) {
	if !dryRun {
		resp, err := c.Portfolio.CreatePlannedExpense(ctx, connect.NewRequest(&apiv1.CreatePlannedExpenseRequest{
			Date: in.GetDate(), Amount: in.GetAmount(), CurrencyAssetId: in.GetCurrencyAssetId(),
			CategoryId: in.GetCategoryId(), Note: in.GetNote(),
		}))
		if err != nil {
			return nil, err
		}
		return writtenPlan(ctx, c, "created", resp.Msg), nil
	}

	warnings, err := resolvePlanned(ctx, c, in)
	if err != nil {
		return nil, err
	}
	// A repeated commit writes a second plan, so one that is already there is
	// shown before the user agrees to it.
	existing, err := c.Portfolio.ListPlannedExpenses(ctx, connect.NewRequest(&apiv1.ListPlannedExpensesRequest{}))
	if err != nil {
		return nil, err
	}
	for _, p := range existing.Msg.GetPlannedExpenses() {
		if p.GetDate() == in.GetDate() && p.GetCurrencyAssetId() == in.GetCurrencyAssetId() && sameDecimal(p.GetAmount(), in.GetAmount()) {
			warnings = append(warnings, fmt.Sprintf("A plan with this date, amount and currency already exists (id %s).", p.GetId()))
		}
	}
	names := readPlanNames(ctx, c, in)
	return planAnswer("create", map[string]any{"new": plannedRow(in, names)}, in, warnings, names), nil
}

// updatePlanned plans or writes a change of the given fields.
func updatePlanned(ctx context.Context, c *backend.Clients, in *apiv1.PlannedExpense, fields map[string]bool, dryRun bool) (map[string]any, error) {
	if !dryRun {
		mask := &fieldmaskpb.FieldMask{}
		for _, f := range plannedFields {
			if fields[f.path] {
				mask.Paths = append(mask.Paths, f.path)
			}
		}
		resp, err := c.Portfolio.UpdatePlannedExpense(ctx, connect.NewRequest(&apiv1.UpdatePlannedExpenseRequest{
			PlannedExpense: in, UpdateMask: mask,
		}))
		if err != nil {
			return nil, err
		}
		return writtenPlan(ctx, c, "updated", resp.Msg), nil
	}

	current, err := c.Portfolio.GetPlannedExpense(ctx, connect.NewRequest(&apiv1.GetPlannedExpenseRequest{Id: in.GetId()}))
	if err != nil {
		return nil, err
	}
	warnings, err := resolvePlanned(ctx, c, in)
	if err != nil {
		return nil, err
	}
	for _, f := range plannedFields {
		if !fields[f.path] {
			*f.dst(in) = *f.dst(current.Msg)
		}
	}
	names := readPlanNames(ctx, c, current.Msg, in)
	return planAnswer("update", map[string]any{
		"current": plannedRow(current.Msg, names), "new": plannedRow(in, names),
	}, in, warnings, names), nil
}

// deletePlanned plans or makes a deletion. The plan is read first either way, so
// that the answer names what was deleted.
func deletePlanned(ctx context.Context, c *backend.Clients, id string, dryRun bool) (map[string]any, error) {
	current, err := c.Portfolio.GetPlannedExpense(ctx, connect.NewRequest(&apiv1.GetPlannedExpenseRequest{Id: id}))
	if err != nil {
		return nil, err
	}
	if !dryRun {
		if _, err := c.Portfolio.DeletePlannedExpense(ctx, connect.NewRequest(&apiv1.DeletePlannedExpenseRequest{Id: id})); err != nil {
			return nil, err
		}
		return writtenPlan(ctx, c, "deleted", current.Msg), nil
	}
	names := readPlanNames(ctx, c, current.Msg)
	return planAnswer("delete", map[string]any{"current": plannedRow(current.Msg, names)}, nil, nil, names), nil
}

// resolvePlanned checks the currency and the category of in, those that are set,
// by the lookups the write makes, and replaces a ticker by the id it means.
func resolvePlanned(ctx context.Context, c *backend.Clients, in *apiv1.PlannedExpense) ([]string, error) {
	var warnings []string
	if named := in.GetCurrencyAssetId(); named != "" {
		asset, err := c.MarketData.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: named}))
		if err != nil {
			return nil, fmt.Errorf("currency %s: %w", named, err)
		}
		in.CurrencyAssetId = asset.Msg.GetId()
		if asset.Msg.GetType() != apiv1.AssetType_ASSET_TYPE_FOREX {
			// Which coins are listed stablecoins is the backend's own list.
			warnings = append(warnings, fmt.Sprintf("%s (%s) is not a currency. The backend takes it only when it is a "+
				"listed stablecoin; otherwise the commit is refused.", asset.Msg.GetSymbol(), asset.Msg.GetName()))
		}
	}
	if named := in.GetCategoryId(); named != "" {
		labels, err := categoryLabels(ctx, c.Portfolio)
		if err != nil {
			return nil, err
		}
		if _, ok := labels[strings.ToLower(named)]; !ok {
			return nil, fmt.Errorf("expense category %s not found (eye_list_expense_categories)", named)
		}
		in.CategoryId = strings.ToLower(named)
	}
	return warnings, nil
}

// planAnswer is the answer of a call that wrote nothing. next is the plan as the
// commit would leave it, nil when it would leave none.
func planAnswer(action string, rows map[string]any, next *apiv1.PlannedExpense, warnings []string, names planNames) map[string]any {
	if next != nil && isOverdue(next) {
		warnings = append(warnings, fmt.Sprintf("%s is before today: the plan would be overdue and in no forecast.", next.GetDate()))
	}
	out := map[string]any{
		"dry_run":      true,
		"action":       action,
		"confirm_with": "Nothing is written yet. Repeat this call with dry_run=false to commit.",
	}
	for k, v := range rows {
		out[k] = v
	}
	if len(warnings) > 0 {
		out["warnings"] = warnings
	}
	addNamesNote(out, names.failed)
	return out
}

// writtenPlan is the answer of a call that wrote: done says what happened to p.
func writtenPlan(ctx context.Context, c *backend.Clients, done string, p *apiv1.PlannedExpense) map[string]any {
	names := readPlanNames(ctx, c, p)
	out := map[string]any{"dry_run": false, done: plannedRow(p, names)}
	addNamesNote(out, names.failed)
	return out
}

// planNames labels the currencies and categories of plans. Reading them is an
// enrichment: a failure is named in failed and the rows keep their ids.
type planNames struct {
	currencies, categories map[string]string
	failed                 []string
}

func readPlanNames(ctx context.Context, c *backend.Clients, plans ...*apiv1.PlannedExpense) planNames {
	var names planNames
	if len(plans) == 0 {
		return names
	}
	ids := make([]string, 0, len(plans))
	for _, p := range plans {
		ids = append(ids, p.GetCurrencyAssetId())
	}
	var err error
	if names.currencies, err = assetLabels(ctx, c.MarketData, ids); err != nil {
		names.failed = append(names.failed, fmt.Sprintf("currencies: %v", err))
	}
	if names.categories, err = categoryLabels(ctx, c.Portfolio); err != nil {
		names.failed = append(names.failed, fmt.Sprintf("categories: %v", err))
	}
	return names
}

// plannedRow is a plan as its owner would recognise it.
func plannedRow(p *apiv1.PlannedExpense, names planNames) map[string]any {
	row := map[string]any{
		"date":              p.GetDate(),
		"amount":            p.GetAmount(),
		"currency_asset_id": p.GetCurrencyAssetId(),
		"category_id":       p.GetCategoryId(),
	}
	for key, value := range map[string]string{
		"id": p.GetId(), "note": p.GetNote(),
		"currency": names.currencies[p.GetCurrencyAssetId()], "category": names.categories[p.GetCategoryId()],
	} {
		if value != "" {
			row[key] = value
		}
	}
	return row
}

// isOverdue tells a plan dated before today, by the UTC day the backend uses.
func isOverdue(p *apiv1.PlannedExpense) bool {
	return p.GetDate() < now().UTC().Format(time.DateOnly)
}

// plannedList renders every plan and says how many are overdue.
func plannedList(ctx context.Context, c *backend.Clients, plans []*apiv1.PlannedExpense) map[string]any {
	names := readPlanNames(ctx, c, plans...)
	rows, overdue := make([]map[string]any, 0, len(plans)), 0
	for _, p := range plans {
		row := plannedRow(p, names)
		row["overdue"] = isOverdue(p)
		if isOverdue(p) {
			overdue++
		}
		rows = append(rows, row)
	}
	note := "No expense is planned."
	if len(plans) > 0 {
		note = fmt.Sprintf("%s planned, %d of them overdue.", plural(len(plans), "expense"), overdue)
	}
	if overdue > 0 {
		note += " " + overdueAdvice
	}
	out := map[string]any{"planned_expenses": rows, "list_note": note}
	addNamesNote(out, names.failed)
	return out
}

const overdueAdvice = "Ask the user about each overdue plan: delete one that was paid, move the date of one that was not."

// forecastExtras adds the figures in currency units and the note, and replaces
// the plans and the burn with short forms. The two lists a total leaves out are
// always there, empty or not, with their counts.
func forecastExtras(ctx context.Context, c *backend.Clients, resp *apiv1.GetExpenseForecastResponse) (map[string]any, error) {
	vd := resp.GetValueDecimals()
	currency, failed := quoteLabel(ctx, c, resp.GetQuoteAssetId())
	burn, err := runwayBurn(resp.GetBurn(), currency)
	if err != nil {
		return nil, err
	}
	names := planNames{}
	if len(resp.GetPlanned())+len(resp.GetUnvalued())+len(resp.GetOverdue()) > 0 {
		if names.categories, err = categoryLabels(ctx, c.Portfolio); err != nil {
			failed = append(failed, fmt.Sprintf("categories: %v", err))
		}
	}
	rows := func(plans []*apiv1.ForecastPlan) []map[string]any {
		out := make([]map[string]any, 0, len(plans))
		for _, p := range plans {
			row := plannedRow(p.GetPlannedExpense(), names)
			row["currency"] = p.GetCurrencySymbol()
			if p.Value != nil {
				row["value_human"] = scaledDecimal(p.GetValue(), vd)
			}
			out = append(out, row)
		}
		return out
	}
	extras := map[string]any{
		"currency": currency,
		"status":   resp.GetStatus().String(),
		// Both are empty with an unknown burn, and an empty text is not printed.
		"total_value_human":   scaledDecimal(resp.GetTotalValue(), vd),
		"burn_value_human":    scaledDecimal(resp.GetBurnValue(), vd),
		"planned_value_human": scaledDecimal(resp.GetPlannedValue(), vd),
		"planned":             rows(resp.GetPlanned()),
		"unvalued":            rows(resp.GetUnvalued()),
		"unvalued_count":      len(resp.GetUnvalued()),
		"overdue":             rows(resp.GetOverdue()),
		"overdue_count":       len(resp.GetOverdue()),
		"burn":                burn,
		"forecast_note":       forecastNote(resp, currency),
	}
	addNamesNote(extras, failed)
	return extras, nil
}

// forecastNote is the forecast in words. The gaps are read from the lists and
// not from the status, which says nothing of overdue plans and names only one
// gap of several.
func forecastNote(resp *apiv1.GetExpenseForecastResponse, currency string) string {
	vd := resp.GetValueDecimals()
	period := fmt.Sprintf("%s, from %s up to but not including %s",
		plural(int(resp.GetMonths()), "month"), resp.GetHorizonFrom(), resp.GetHorizonTo())
	planned := fmt.Sprintf("%s %s planned (%s)", scaledDecimal(resp.GetPlannedValue(), vd), currency, plural(len(resp.GetPlanned()), "expense"))

	var parts []string
	figure := "total"
	if resp.TotalValue != nil {
		parts = append(parts, fmt.Sprintf("Needed for %s: %s %s = burn %s %s + %s.", period,
			scaledDecimal(resp.GetTotalValue(), vd), currency, scaledDecimal(resp.GetBurnValue(), vd), currency, planned))
	} else {
		figure = "planned part"
		reason := resp.GetStatusReason()
		if reason == "" {
			reason = "the backend gave no reason"
		}
		parts = append(parts, fmt.Sprintf("NO TOTAL for %s: the burn is UNKNOWN (%s), which is not zero. Known is only the "+
			"planned part, %s; it is not the money needed.", period, reason, planned))
	}
	if n := len(resp.GetUnvalued()); n > 0 {
		parts = append(parts, fmt.Sprintf("NOT IN the %s, for want of a rate today: %s: %s. More is needed than it says.",
			figure, plural(n, "plan"), forecastPlansPhrase(resp.GetUnvalued())))
	}
	if n := len(resp.GetOverdue()); n > 0 {
		parts = append(parts, fmt.Sprintf("OVERDUE and in no figure here: %s: %s. %s",
			plural(n, "plan"), forecastPlansPhrase(resp.GetOverdue()), overdueAdvice))
	} else {
		parts = append(parts, "No plan is overdue.")
	}
	if resp.TotalValue != nil {
		if strings.Trim(resp.GetBurnValue(), "0") == "" {
			parts = append(parts, "The burn is zero, which more often means spending nobody sees than none at all.")
		}
		if n := len(resp.GetBurn().GetUnread()); n > 0 && resp.GetBurn().GetSource() == apiv1.BurnSource_BURN_SOURCE_OBSERVED {
			parts = append(parts, fmt.Sprintf("The burn misses what is spent from the %s in `burn.unread`, so the total may be too low.",
				plural(n, "place")))
		}
		if n := resp.GetBurn().GetSkippedMovements(); n > 0 && resp.GetBurn().GetSource() == apiv1.BurnSource_BURN_SOURCE_OBSERVED {
			parts = append(parts, fmt.Sprintf("The burn also misses %s that the ledger could not record, so the total may be too low.",
				plural(int(n), "outgoing movement")))
		}
	}
	return strings.Join(parts, " ")
}

// forecastPlansPhrase names plans by date and amount, the first few of many.
func forecastPlansPhrase(plans []*apiv1.ForecastPlan) string {
	names := make([]string, 0, min(len(plans), reasonNamesShown))
	for _, p := range plans[:min(len(plans), reasonNamesShown)] {
		e := p.GetPlannedExpense()
		names = append(names, fmt.Sprintf("%s %s %s", e.GetDate(), e.GetAmount(), p.GetCurrencySymbol()))
	}
	phrase := strings.Join(names, ", ")
	if more := len(plans) - len(names); more > 0 {
		phrase += fmt.Sprintf(" and %d more", more)
	}
	return phrase
}
