package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// Yield rates and the alerts on them. The backend answers with every pool and
// bond at once, hundreds of rows, so both answers are cut here to a size a model
// can read, and what was cut is counted.

const (
	yieldRowsShown   = 10
	yieldAlertsShown = 20
	// poolSource is the backend's name for the publisher of DeFi pools.
	poolSource = "defillama"
)

// registerYieldTools wires the read-only yield tools.
func registerYieldTools(s *server.MCPServer, c *backend.Clients) {
	s.AddTool(
		mcp.NewTool("eye_get_yield_rates",
			readOnlyTool(),
			mcp.WithDescription("Show what instruments pay per year: DeFi pools of one stablecoin, liquid staking, US Treasuries, "+
				"the rouble money market (RUONIA), OFZ and corporate bonds. This is an observation of the market, not of what the user holds. "+
				"A HIGH RATE IS A SIGN OF RISK, not a better offer. This tool never advises where to invest: do not rank by "+
				"rate, do not pick a best one and do not suggest moving money on its answer. "+
				"Rates are percent per year. Each has its premium in points over a risk-free rate of the SAME currency; "+
				"never compare or add rates in different currencies. A missing premium is not zero: `no_premium` says why, "+
				"for example a corporate bond whose terms the exchange has not confirmed. `marks` name the reasons for "+
				"care, and `as_of` dates the value. "+
				"Report `yield_note`: it names stale and unavailable sources, unusually high rates and pools paid mostly "+
				"in reward tokens, over ALL matching rates and not only the ones shown. "+
				"Without arguments it shows the first 10 of each kind, pools largest first and bonds by term, and `total` "+
				"says how many there are. To see more, name one kind and raise `limit`. Read-only."),
			mcp.WithArray("kinds", mcp.Description("Only these kinds. Omit for all."),
				mcp.WithStringEnumItems(enumChoices(apiv1.YieldKind(0).Descriptor()))),
			mcp.WithArray("chains", mcp.Description("Only pools on these chains, as the source names them (\"Ethereum\"), in any "+
				"case. Leaves out every kind that is not a pool."), mcp.WithStringItems()),
			mcp.WithArray("protocols", mcp.Description("Only pools of these protocols, as the source names them (\"aave-v3\"), in "+
				"any case. Leaves out every kind that is not a pool."), mcp.WithStringItems()),
			mcp.WithString("min_size_usd", mcp.Description("Smallest pool to list, in dollars, as a decimal string. Defaults to "+
				"the instance's setting, returned as `min_size_usd`.")),
			mcp.WithNumber("limit", mcp.Description("Rates shown per kind. Defaults to 10. A row takes about 500 bytes, so "+
				"raise it for one kind at a time."), mcp.Min(1)),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, limit, err := yieldRatesRequest(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.MarketData.GetYieldRates(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultCompact(yieldRates(in, resp.Msg, limit))
		},
	)

	s.AddTool(
		mcp.NewTool("eye_get_yield_alerts",
			readOnlyTool(),
			mcp.WithDescription("List events at the watched DeFi pools: `rate_jump`, a base rate far from its 30-day mean two days in a "+
				"row, and `outflow`, money leaving fast. One event is one alert until it ends. An alert is a reason to look "+
				"and not advice to buy, sell or move money. "+
				"Checks run once a day. Without arguments it lists the events that are open now. To learn what is NEW, pass "+
				"the time of the previous request as raised_since together with include_ended=true, or an event that began "+
				"and ended in between is missed. "+
				"Report `alert_note`. An empty list does not mean that all is well: `stale` says that the daily record has "+
				"stopped, and `checks` counts the pools that could not be measured, with the reason. "+
				"`at_start` has the figures of the day the event began; an open event also has `latest`, what the last check "+
				"said. `measured` says what an outflow was counted in: `deposits` of a pool that lends, `coins` staked, or "+
				"`size`, where new loans of a lending pool look like an outflow. `ended_because` other than `ordinary` means "+
				"that a return to normal was not measured. Read-only."),
			mcp.WithString("raised_since", mcp.Description("Only alerts raised at this time or later, RFC 3339.")),
			mcp.WithBoolean("include_ended", mcp.Description("Also list events that are over; without raised_since, those raised "+
				"in the last 30 days. Defaults to false.")),
			mcp.WithNumber("limit", mcp.Description("Alerts shown, newest first. Defaults to 20; `alerts_total` counts all."), mcp.Min(1)),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in := &apiv1.GetYieldAlertsRequest{}
			// Not GetBool: it reads "yes" as false, and ended events go missing.
			if raw := req.GetArguments()["include_ended"]; raw != nil {
				ended, err := req.RequireBool("include_ended")
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				in.IncludeEnded = ended
			}
			since, err := textArg(req, "raised_since")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if since != "" {
				if in.RaisedSince, err = parseTimestamp(since); err != nil {
					return mcp.NewToolResultError(fmt.Sprintf("raised_since: %v", err)), nil
				}
			}
			limit, err := limitArg(req, yieldAlertsShown)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp, err := c.MarketData.GetYieldAlerts(ctx, connect.NewRequest(in))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return resultCompact(yieldAlerts(in, resp.Msg, limit))
		},
	)
}

// resultCompact is resultJSON without the indentation, which takes a third of
// an answer made of many short rows.
func resultCompact(v any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to encode response: %v", err)), nil
	}
	return mcp.NewToolResultText(string(b)), nil
}

// textArg reads an optional string. A value of another type is refused: read as
// absent, it would silently widen the answer.
func textArg(req mcp.CallToolRequest, name string) (string, error) {
	raw, given := req.GetArguments()[name]
	if !given || raw == nil {
		return "", nil
	}
	text, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return strings.TrimSpace(text), nil
}

// listArg reads an optional list of strings, as strictly as textArg.
func listArg(req mcp.CallToolRequest, name string) ([]string, error) {
	if raw, given := req.GetArguments()[name]; !given || raw == nil {
		return nil, nil
	}
	return req.RequireStringSlice(name)
}

func limitArg(req mcp.CallToolRequest, byDefault int) (int, error) {
	if raw, given := req.GetArguments()["limit"]; !given || raw == nil {
		return byDefault, nil
	}
	n, err := req.RequireFloat("limit")
	if err != nil {
		return 0, err
	}
	if n != math.Trunc(n) || n < 1 || n > math.MaxInt32 {
		return 0, errors.New("limit must be a whole number of at least 1")
	}
	return int(n), nil
}

func yieldRatesRequest(req mcp.CallToolRequest) (*apiv1.GetYieldRatesRequest, int, error) {
	in := &apiv1.GetYieldRatesRequest{}
	kinds, err := listArg(req, "kinds")
	if err != nil {
		return nil, 0, err
	}
	for _, raw := range kinds {
		v, err := resolveEnum(apiv1.YieldKind(0).Descriptor(), "kinds", raw)
		if err != nil {
			return nil, 0, err
		}
		in.Kinds = append(in.Kinds, apiv1.YieldKind(v.Number()))
	}
	if in.Chains, err = listArg(req, "chains"); err != nil {
		return nil, 0, err
	}
	if in.Protocols, err = listArg(req, "protocols"); err != nil {
		return nil, 0, err
	}
	size, err := textArg(req, "min_size_usd")
	if err != nil {
		return nil, 0, err
	}
	in.MinSizeUsd = optString(size)
	limit, err := limitArg(req, yieldRowsShown)
	return in, limit, err
}

func yieldKindName(k apiv1.YieldKind) string { return enumShort(k.String(), "YIELD_KIND_") }

// yieldRates groups the rates by kind, in the backend's order, and shows the
// first limit of each.
func yieldRates(in *apiv1.GetYieldRatesRequest, resp *apiv1.GetYieldRatesResponse, limit int) map[string]any {
	byKind := map[apiv1.YieldKind][]*apiv1.YieldRate{}
	var order []apiv1.YieldKind
	for _, r := range resp.GetRates() {
		if byKind[r.GetKind()] == nil {
			order = append(order, r.GetKind())
		}
		byKind[r.GetKind()] = append(byKind[r.GetKind()], r)
	}
	kinds := make([]map[string]any, 0, len(order))
	for _, k := range order {
		all := byKind[k]
		rows := make([]map[string]any, 0, min(limit, len(all)))
		for _, r := range all[:min(limit, len(all))] {
			rows = append(rows, yieldRow(r))
		}
		kind := map[string]any{"kind": yieldKindName(k), "total": len(all), "shown": len(rows), "rates": rows}
		for _, g := range resp.GetGroups() {
			if g.GetKind() == k && g.MedianRate != nil {
				kind["median_rate"], kind["median_over"] = g.GetMedianRate(), plural(int(g.GetCount()), "pool")
			}
		}
		kinds = append(kinds, kind)
	}
	sources := make([]map[string]any, 0, len(resp.GetSources()))
	for _, src := range resp.GetSources() {
		row := map[string]any{"source": src.GetSource(), "available": src.GetAvailable(), "refresh_failed": src.GetRefreshFailed()}
		if src.GetTurnedOff() {
			row["turned_off"] = true
		}
		if src.UnavailableReason != nil {
			row["unavailable_reason"] = src.GetUnavailableReason()
		}
		if src.GetReadAt().IsValid() {
			row["read_at"] = utcTime(src.GetReadAt())
		}
		if unread := unreadKinds(src); len(unread) > 0 {
			row["unread_kinds"] = unread
		}
		sources = append(sources, row)
	}
	return map[string]any{
		"kinds":        kinds,
		"sources":      sources,
		"min_size_usd": resp.GetMinSizeUsd(),
		"yield_note":   yieldNote(in, resp, limit),
	}
}

func unreadKinds(src *apiv1.YieldSource) []string {
	var out []string
	for _, k := range src.GetUnreadKinds() {
		out = append(out, yieldKindName(k))
	}
	return out
}

func utcTime(ts *timestamppb.Timestamp) string { return ts.AsTime().UTC().Format(time.RFC3339) }

// yieldRow is one rate. A field the source did not state is left out: a missing
// rate or premium is not zero.
func yieldRow(r *apiv1.YieldRate) map[string]any {
	row := map[string]any{"id": r.GetId(), "name": r.GetName(), "source": r.GetSource()}
	put := func(key string, value *string) {
		if value != nil && *value != "" {
			row[key] = *value
		}
	}
	put("currency", r.Currency)
	put("rate", r.Rate)
	// The publisher's own date says more than the time it was read.
	if r.GetObservationDate() != "" {
		row["as_of"] = r.GetObservationDate()
	} else if r.GetReadAt().IsValid() {
		row["as_of"] = utcTime(r.GetReadAt())
	}
	if p := r.GetPremium(); p != nil {
		row["premium_points"] = p.GetPoints()
		row["risk_free_rate"] = p.GetRiskFreeRate()
		row["premium_over"] = enumShort(p.GetBasis().String(), "RISK_FREE_BASIS_")
	} else {
		row["no_premium"] = noPremiumReason(r)
	}
	if p := r.GetPool(); p != nil {
		row["chain"], row["protocol"], row["size_usd"] = p.GetChain(), p.GetProtocol(), p.GetSizeUsd()
		put("pool_note", p.Note)
		put("base_rate", p.BaseRate)
		put("reward_rate", p.RewardRate)
	}
	if b := r.GetBond(); b != nil {
		put("isin", b.Isin)
		put("yield_to_date", b.YieldToDate)
		put("maturity_date", b.MaturityDate)
		put("offer_date", b.OfferDate)
		put("call_date", b.CallDate)
		if b.TermDays != nil {
			row["term_days"] = b.GetTermDays()
		}
	}
	var marks []string
	for _, m := range yieldMarks {
		if m.has(r) {
			marks = append(marks, m.name)
		}
	}
	if marks != nil {
		row["marks"] = marks
	}
	return row
}

// yieldMarks are the reasons for care a rate can carry, with what the note says
// of them.
var yieldMarks = []struct {
	name, meaning string
	has           func(*apiv1.YieldRate) bool
}{
	{"unusually_high", "UNUSUALLY HIGH for their kind, a sign of risk", func(r *apiv1.YieldRate) bool { return r.GetPool().GetUnusuallyHigh() }},
	{"mostly_rewards", "paid MOSTLY IN REWARD TOKENS, which can stop or lose their price", func(r *apiv1.YieldRate) bool { return r.GetPool().GetMostlyRewards() }},
	{"high_premium", "with a premium above this instance's limit, a sign of risk", func(r *apiv1.YieldRate) bool { return r.GetBond().GetHighPremium() }},
	{"not_found", "NO LONGER LISTED by the source, shown with the last recorded values, which does not say where the money went",
		(*apiv1.YieldRate).GetNotFound},
	{"terms_unconfirmed", "with terms the exchange has not confirmed: the yield may run to an offer nobody mentioned",
		func(r *apiv1.YieldRate) bool { return r.GetBond().GetTermsUnconfirmed() }},
	{"amortizing", "repaying the nominal in parts", func(r *apiv1.YieldRate) bool { return r.GetBond().GetAmortizing() }},
}

// noPremiumReason says why a rate has no premium. The backend gives no reason
// field, only the facts it left the premium out for.
func noPremiumReason(r *apiv1.YieldRate) string {
	bond, currency := r.GetBond(), r.GetCurrency()
	switch {
	case bond.GetTermsUnconfirmed():
		return "the exchange has not confirmed the bond's terms, so the day the yield runs to is not known"
	case bond.GetAmortizing():
		return "the nominal is repaid in parts, so no single term describes the bond"
	case r.Rate == nil:
		return "the source states no rate"
	case currency == "" && r.GetKind() == apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING:
		return "it is earned in a coin, which has no risk-free rate"
	case currency == "":
		return "the source does not settle the currency"
	case bond != nil && bond.TermDays == nil:
		return "the term is not known"
	case currency == "USD" || currency == "RUB":
		return "the risk-free rate in " + currency + " was not read"
	default:
		return "there is no risk-free rate in " + currency + " here"
	}
}

// yieldNote says in words what the rates rest on. It covers every rate of the
// answer, the ones not shown included: a cut must not hide a warning.
func yieldNote(in *apiv1.GetYieldRatesRequest, resp *apiv1.GetYieldRatesResponse, limit int) string {
	parts := []string{"A high rate is a sign of risk, and nothing here is advice to invest. Rates in different currencies do not compare."}
	for _, src := range resp.GetSources() {
		if unread := unreadKinds(src); len(unread) > 0 && src.GetAvailable() {
			missing := "The rest is still being read: some rates are missing or unconfirmed, ask again in a minute."
			if src.GetSource() == poolSource {
				missing = "Only pools this instance had recorded are listed, others are missing."
			}
			parts = append(parts, fmt.Sprintf("NOT READ IN FULL: %s of %s. %s", strings.Join(unread, ", "), src.GetSource(), missing))
		}
		switch {
		case src.GetTurnedOff():
			parts = append(parts, fmt.Sprintf("TURNED OFF in this instance's settings: %s. Nobody asked it, and what rests on it is missing.", src.GetSource()))
		case !src.GetAvailable():
			reason := src.GetUnavailableReason()
			if reason == "" {
				reason = "no reason given"
			}
			parts = append(parts, fmt.Sprintf("NO DATA from %s (%s): what rests on it is missing.", src.GetSource(), reason))
		case src.GetRefreshFailed():
			when := "an unknown time"
			if src.GetReadAt().IsValid() {
				when = fmt.Sprintf("%s (%s)", utcTime(src.GetReadAt()), age(src.GetReadAt().AsTime()))
			}
			parts = append(parts, fmt.Sprintf("STALE: %s could not be read again, its rates are the last known ones, from %s.", src.GetSource(), when))
		}
	}

	totals := map[apiv1.YieldKind]int{}
	var marked, unmeasured reasonGroups
	for _, r := range resp.GetRates() {
		totals[r.GetKind()]++
		for _, m := range yieldMarks {
			if m.has(r) {
				marked.add(m.meaning, yieldName(r))
			}
		}
		if r.GetPremium() == nil {
			unmeasured.add(noPremiumReason(r), yieldName(r))
		}
	}
	var cut, missing []string
	for _, k := range wantedYieldKinds(in) {
		switch n := totals[k]; {
		case n == 0:
			missing = append(missing, yieldKindName(k))
		case n > limit:
			cut = append(cut, fmt.Sprintf("%d of %d %s", limit, n, yieldKindName(k)))
		}
	}
	if len(missing) > 0 {
		parts = append(parts, "No rate matches for: "+strings.Join(missing, ", ")+".")
	}
	if len(cut) > 0 {
		parts = append(parts, "Shown are only "+strings.Join(cut, ", ")+"; name one kind and raise `limit` to see the rest.")
	}
	for _, g := range marked {
		parts = append(parts, fmt.Sprintf("%s %s: %s.", plural(g.Count, "rate"), g.Reason, g.names()))
	}
	if len(unmeasured) > 0 {
		reasons := make([]string, 0, len(unmeasured))
		for _, g := range unmeasured {
			reasons = append(reasons, fmt.Sprintf("%d because %s", g.Count, g.Reason))
		}
		parts = append(parts, "NO PREMIUM, which is not a premium of zero: "+strings.Join(reasons, "; ")+".")
	}
	return strings.Join(parts, " ")
}

// wantedYieldKinds are the kinds the request can return: all when it names none,
// and only pools when it filters by chain or protocol.
func wantedYieldKinds(in *apiv1.GetYieldRatesRequest) []apiv1.YieldKind {
	var out []apiv1.YieldKind
	values := apiv1.YieldKind(0).Descriptor().Values()
	for i := range values.Len() {
		k := apiv1.YieldKind(values.Get(i).Number())
		pool := k == apiv1.YieldKind_YIELD_KIND_STABLECOIN || k == apiv1.YieldKind_YIELD_KIND_LIQUID_STAKING
		if k == 0 || !pool && len(in.GetChains())+len(in.GetProtocols()) > 0 ||
			len(in.GetKinds()) > 0 && !slices.Contains(in.GetKinds(), k) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// yieldName tells a rate from others of the same name: many pools hold USDC.
func yieldName(r *apiv1.YieldRate) string {
	if p := r.GetPool(); p != nil {
		return poolName(r.GetName(), p.GetProtocol(), p.GetChain())
	}
	return r.GetName()
}

func poolName(name, protocol, chain string) string {
	return fmt.Sprintf("%s at %s on %s", name, protocol, chain)
}

// yieldAlerts shows the newest limit alerts and counts the checks, which come
// two for every watched pool.
func yieldAlerts(in *apiv1.GetYieldAlertsRequest, resp *apiv1.GetYieldAlertsResponse, limit int) map[string]any {
	type event struct {
		pool string
		kind apiv1.YieldAlertKind
	}
	latest := make(map[event]*apiv1.YieldAlertCheck, len(resp.GetChecks()))
	for _, c := range resp.GetChecks() {
		latest[event{c.GetPoolId(), c.GetKind()}] = c
	}
	rows := make([]map[string]any, 0, min(limit, len(resp.GetAlerts())))
	for _, a := range resp.GetAlerts()[:min(limit, len(resp.GetAlerts()))] {
		row := yieldAlertRow(a)
		// A check of the pool today is not about an event that is over: the pool may
		// have a new one open.
		if check := latest[event{a.GetPoolId(), a.GetKind()}]; check != nil && a.EndedOn == nil {
			now := map[string]any{"state": enumShort(check.GetState().String(), "YIELD_ALERT_STATE_")}
			if check.GetReason() != "" {
				now["reason"] = check.GetReason()
			}
			if figures := yieldFigures(check.GetMeasure()); figures != nil {
				now["figures"] = figures
			}
			row["latest"] = now
		}
		rows = append(rows, row)
	}
	checks := countYieldChecks(resp.GetChecks())
	out := map[string]any{
		"alerts":       rows,
		"alerts_total": len(resp.GetAlerts()),
		"checks":       checks,
		"stale":        resp.GetStale(),
		"alert_note":   yieldAlertNote(in, resp, checks, len(rows)),
	}
	if resp.CheckedOn != nil {
		out["checked_on"] = resp.GetCheckedOn()
	}
	return out
}

func yieldAlertRow(a *apiv1.YieldAlert) map[string]any {
	row := map[string]any{
		"kind":            enumShort(a.GetKind().String(), "YIELD_ALERT_KIND_"),
		"pool_id":         a.GetPoolId(),
		"pool_kind":       yieldKindName(a.GetPoolKind()),
		"name":            a.GetName(),
		"chain":           a.GetChain(),
		"protocol":        a.GetProtocol(),
		"open":            a.EndedOn == nil,
		"started_on":      a.GetStartedOn(),
		"last_checked_on": a.GetLastCheckedOn(),
		"raised_at":       utcTime(a.GetRaisedAt()),
	}
	if a.GetNote() != "" {
		row["pool_note"] = a.GetNote()
	}
	if a.EndedOn != nil {
		row["ended_on"], row["ended_because"] = a.GetEndedOn(), endedBecause(a)
	}
	if figures := yieldFigures(a.GetMeasure()); figures != nil {
		row["at_start"] = figures
	}
	return row
}

func endedBecause(a *apiv1.YieldAlert) string {
	return enumShort(a.GetEndedBecause().String(), "YIELD_ALERT_END_")
}

// yieldFigures are the numbers of one measure, nil when nothing was measured. An
// absent change is a period that could not be measured, so it stays absent.
func yieldFigures(m *apiv1.YieldAlertMeasure) map[string]any {
	if r := m.GetRate(); r != nil {
		return map[string]any{
			"base_rate": r.GetBaseRate(), "mean_rate": r.GetMeanRate(), "points_from_mean": r.GetPoints(),
			"mean_from_publisher": r.GetMeanFromPublisher(),
		}
	}
	o := m.GetOutflow()
	if o == nil {
		return nil
	}
	out := map[string]any{"measured": enumShort(o.GetMeasured().String(), "OUTFLOW_MEASURE_")}
	if o.Change_1DPercent != nil {
		out["change_1d_percent"] = o.GetChange_1DPercent()
	}
	if o.Change_7DPercent != nil {
		out["change_7d_percent"] = o.GetChange_7DPercent()
	}
	return out
}

// yieldCheckCount is what the last day's checks of one kind said.
type yieldCheckCount struct {
	Kind          string         `json:"kind"`
	Pools         int            `json:"pools"`
	Ordinary      int            `json:"ordinary"`
	OverLimit     int            `json:"over_limit"`
	NotEnoughData int            `json:"not_enough_data"`
	Reasons       map[string]int `json:"not_enough_data_reasons,omitempty"`
}

func countYieldChecks(checks []*apiv1.YieldAlertCheck) []*yieldCheckCount {
	out := []*yieldCheckCount{}
	for _, c := range checks {
		kind := enumShort(c.GetKind().String(), "YIELD_ALERT_KIND_")
		i := slices.IndexFunc(out, func(have *yieldCheckCount) bool { return have.Kind == kind })
		if i < 0 {
			i, out = len(out), append(out, &yieldCheckCount{Kind: kind, Reasons: map[string]int{}})
		}
		count := out[i]
		count.Pools++
		switch c.GetState() {
		case apiv1.YieldAlertState_YIELD_ALERT_STATE_ORDINARY:
			count.Ordinary++
		case apiv1.YieldAlertState_YIELD_ALERT_STATE_OVER_LIMIT:
			count.OverLimit++
		default: // a state this build does not know is not a statement that all is well
			count.NotEnoughData++
			reason := c.GetReason()
			if reason == "" {
				reason = "no reason given"
			}
			count.Reasons[reason]++
		}
	}
	return out
}

// countsPhrase is the reasons with their counts, in a stable order.
func countsPhrase(counts map[string]int) string {
	parts := make([]string, 0, len(counts))
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s: %d", reason, counts[reason]))
	}
	return strings.Join(parts, "; ")
}

// yieldAlertNote says what the list covers and what it cannot say.
func yieldAlertNote(in *apiv1.GetYieldAlertsRequest, resp *apiv1.GetYieldAlertsResponse, checks []*yieldCheckCount, shown int) string {
	var parts []string
	switch {
	case resp.CheckedOn == nil:
		parts = append(parts, "NOTHING IS ON RECORD yet, so nothing was checked.")
	case resp.GetStale():
		parts = append(parts, fmt.Sprintf("STALE: the last recorded day is %s. The source has not answered since, so no newer event can be here.",
			resp.GetCheckedOn()))
	default:
		parts = append(parts, fmt.Sprintf("Last checked: %s.", resp.GetCheckedOn()))
	}

	scope := "open now"
	if in.GetIncludeEnded() {
		scope = "open or ended"
	}
	switch {
	case in.RaisedSince != nil:
		scope += ", raised since " + utcTime(in.GetRaisedSince())
	case in.GetIncludeEnded():
		scope += ", raised in the last 30 days"
	}
	total, ended, outflows, bySize := len(resp.GetAlerts()), 0, 0, 0
	unresolved := map[string]int{}
	for _, a := range resp.GetAlerts() {
		if a.EndedOn != nil {
			ended++
			if a.GetEndedBecause() != apiv1.YieldAlertEnd_YIELD_ALERT_END_ORDINARY {
				unresolved[endedBecause(a)]++
			}
		}
		if a.GetKind() == apiv1.YieldAlertKind_YIELD_ALERT_KIND_OUTFLOW {
			outflows++
			if a.GetMeasure().GetOutflow().GetMeasured() == apiv1.OutflowMeasure_OUTFLOW_MEASURE_SIZE {
				bySize++
			}
		}
	}
	if total == 0 {
		parts = append(parts, fmt.Sprintf("No alert (%s).", scope))
	} else {
		parts = append(parts, fmt.Sprintf("%s (%s): %d outflow, %d rate jump; %d ended.", plural(total, "alert"), scope, outflows, total-outflows, ended))
	}
	if len(unresolved) > 0 {
		parts = append(parts, fmt.Sprintf("Of the ended, these did not end by a measured return to normal: %s.", countsPhrase(unresolved)))
	}
	if shown < total {
		parts = append(parts, fmt.Sprintf("Shown are the newest %d; raise `limit` to see the rest.", shown))
	}
	if in.RaisedSince != nil && !in.GetIncludeEnded() {
		parts = append(parts, "Events that have ended since then are NOT listed: pass include_ended=true for them.")
	}
	for _, c := range checks {
		if c.NotEnoughData > 0 {
			parts = append(parts, fmt.Sprintf("NOT MEASURED for %s: %d of %d pools (%s). That does not mean that they are calm.",
				c.Kind, c.NotEnoughData, c.Pools, countsPhrase(c.Reasons)))
		}
	}
	if resp.CheckedOn != nil {
		for _, kind := range []string{"rate_jump", "outflow"} {
			if !slices.ContainsFunc(checks, func(c *yieldCheckCount) bool { return c.Kind == kind }) {
				parts = append(parts, fmt.Sprintf("NOBODY CHECKS for %s: the rule is turned off in this instance's settings, or no pool is watched.", kind))
			}
		}
	}
	if outflows > 0 {
		parts = append(parts, "An outflow does not say where the money went.")
	}
	if bySize > 0 {
		parts = append(parts, fmt.Sprintf("%s counted in the size of the pool: if it lends, that can be new loans as well as withdrawals.",
			plural(bySize, "outflow")))
	}
	return strings.Join(parts, " ")
}
