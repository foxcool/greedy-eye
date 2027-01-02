package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"strings"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/mark3labs/mcp-go/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// protoJSON renders a protobuf message as readable JSON using the proto field
// names (snake_case), so the model sees the same shape as the .proto schema.
var protoJSON = protojson.MarshalOptions{
	UseProtoNames:   true,
	EmitUnpopulated: false,
	Indent:          "  ",
}

// resultProto marshals a protobuf response message into a tool text result.
func resultProto(msg proto.Message) (*mcp.CallToolResult, error) {
	b, err := protoJSON.Marshal(msg)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to encode response: %v", err)), nil
	}
	return mcp.NewToolResultText(string(b)), nil
}

// resultProtoWith marshals a protobuf response and adds derived fields to the
// top level of the JSON object — a human-readable total, a coverage sentence.
// A field the model has to compute for itself is a field it reports wrong.
//
// Falls back to the plain proto rendering if either encoding step fails: the
// response itself is worth more than the enrichment.
func resultProtoWith(msg proto.Message, extra map[string]any) (*mcp.CallToolResult, error) {
	m, err := protoMap(msg)
	if err != nil {
		return resultProto(msg)
	}
	for k, v := range extra {
		if s, ok := v.(string); ok && s == "" {
			continue
		}
		m[k] = v
	}
	return resultJSON(m)
}

// resultProtoExplicit is resultProtoWith for a response whose zero values are
// answers: a false, an empty list or an empty page token is printed instead of
// left out. An unset optional field stays absent.
func resultProtoExplicit(msg proto.Message, extra map[string]any) (*mcp.CallToolResult, error) {
	opts := protoJSON
	opts.EmitUnpopulated = true
	raw, err := opts.Marshal(msg)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to encode response: %v", err)), nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to encode response: %v", err)), nil
	}
	maps.Copy(m, extra)
	return resultJSON(m)
}

// protoMap is a protobuf message as the JSON object resultProto would print.
func protoMap(msg proto.Message) (map[string]any, error) {
	raw, err := protoJSON.Marshal(msg)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// now is the clock the note dates itself against. A package variable so tests
// can pin it: an age rendered from the real clock is untestable.
var now = time.Now

// coverageNote states, in words, how much of a valuation actually had prices
// behind it and how much of it rests on prices that have gone quiet.
//
// The counts are in the response already, but a number in a nested JSON field is
// easy to summarise past: an assistant reading `total_value` reports a total,
// and if part of the portfolio silently stayed out of it, the user hears a
// complete answer to a question that was only partly answered. The sentence
// exists to make that impossible to miss, and it says what to do about it.
//
// Two kinds of doubt live here and they must never read as one. Unpriced
// holdings are OUT of the total: naming them tells the reader the total is
// short. Stale ones are IN it: they are named because the quote behind them is
// old, not because it is absent, and a reader who confuses the two subtracts
// the same doubt twice. Hence the explicit OUT/IN wording.
//
// Both dates are spoken whenever they exist, for the same reason: an unmentioned
// date reads as "current", and prices and quantities go stale independently.
//
// The reason breakdown counts only the disclosed sample, which is capped, so it
// is worded as a sample rather than as a total.
func coverageNote(cov *apiv1.ValuationCoverage) string {
	if cov == nil {
		return ""
	}
	if cov.GetUnpricedCount() == 0 && cov.GetPricedCount() == 0 {
		return "No holdings in scope: this result values nothing."
	}

	var parts []string
	if cov.GetUnpricedCount() == 0 {
		parts = append(parts, fmt.Sprintf(
			"Coverage: all %d holdings were priced; nothing is missing from this result.",
			cov.GetPricedCount()))
	} else {
		parts = append(parts, fmt.Sprintf(
			"Coverage: %d of %d holdings priced. %d holding(s) are OUT of the total — %s.",
			cov.GetPricedCount(), cov.GetPricedCount()+cov.GetUnpricedCount(),
			cov.GetUnpricedCount(), unpricedReasons(cov)))
	}

	if s := stalePhrase(cov); s != "" {
		parts = append(parts, s)
	}
	if d := datesPhrase(cov); d != "" {
		parts = append(parts, d)
	}
	if cov.GetUnpricedCount() > 0 {
		parts = append(parts, "Any total from this result covers priced holdings only; say so when reporting it.")
	}
	return strings.Join(parts, " ")
}

// unpricedPageNote says in words whether this page is the end of the walk.
//
// The rows alone cannot say it: a short page is ordinary here, because the tail
// is recomputed live and a holding priced since the last call simply stops
// appearing. Only an empty next_page_token ends the walk, and a reader who
// infers completeness from row count would announce a partial worklist as the
// whole one.
func unpricedPageNote(rows int, nextToken string) string {
	if rows == 0 && nextToken == "" {
		return "No unpriced holdings match: every position in scope has a usable quote."
	}
	if nextToken == "" {
		return fmt.Sprintf("%d holding(s) on this page, and this is the last page: the walk is complete.", rows)
	}
	return fmt.Sprintf(
		"%d holding(s) on this page, and MORE REMAIN — call again with page_token=%q. "+
			"Do not report this page as the full set. A page can also be shorter than asked, "+
			"since a holding priced since the last call drops out of the walk.", rows, nextToken)
}

// unpricedScopeNote says which positions the list is over, and so which count of
// unpriced ones it explains.
func unpricedScopeNote(asked *apiv1.ListUnpricedHoldingsRequest, scope apiv1.UnpricedScope) string {
	switch {
	case asked.GetPortfolioId() != "": // a backend that names no scope limits to it too
		return "Over the one portfolio asked for, whether or not the user counts it."
	case scope == apiv1.UnpricedScope_UNPRICED_SCOPE_MY_TOTAL:
		return "Over what the user counts in their total. Their runway may be over other portfolios: in_my_runway lists its gaps."
	case scope == apiv1.UnpricedScope_UNPRICED_SCOPE_MY_RUNWAY:
		return "Over what the user counts in their runway. Their total may be over other portfolios."
	}
	return "This backend lists every portfolio of the user's own, counted or not, and nobody else's, whatever in_my_runway says. " +
		"The list may disagree with the count of unpriced positions of the total and of the runway."
}

// unpricedReasons breaks the disclosed sample down by why each holding stayed
// out. Only non-empty buckets are spoken: a "0 have X" clause invites the reader
// to treat the absent case as meaningful.
//
// NEVER_PRICED is its own clause and must not fold into "no quote yet". They are
// different claims about where the gap lives — one says our pipeline has not
// reached the asset, the other says every source it has was asked and none ever
// answered. Collapsing them was a real defect: production reported nine ETFs as
// "no quote at all" while the field beside it said they had been asked since
// 2026-08-07.
//
// The same holds for the reasons added since: NO_CROSS_RATE is a priced position
// missing one exchange rate, AMBIGUOUS_TICKER one no source is asked about
// because another live asset claims its ticker. Folding either into "no quote
// yet" points the reader at coverage work that would not help.
func unpricedReasons(cov *apiv1.ValuationCoverage) string {
	var noQuote, thin, never, noCross, ambiguous int
	for _, u := range cov.GetUnpriced() {
		switch u.GetReason() {
		case apiv1.UnpricedReason_UNPRICED_REASON_THIN_MARKET:
			thin++
		case apiv1.UnpricedReason_UNPRICED_REASON_NEVER_PRICED:
			never++
		case apiv1.UnpricedReason_UNPRICED_REASON_NO_CROSS_RATE:
			noCross++
		case apiv1.UnpricedReason_UNPRICED_REASON_AMBIGUOUS_TICKER:
			ambiguous++
		default:
			noQuote++
		}
	}

	var clauses []string
	if noQuote > 0 {
		clauses = append(clauses, fmt.Sprintf("%d have no quote yet", noQuote))
	}
	if never > 0 {
		clauses = append(clauses, fmt.Sprintf(
			"%d have been asked of every source available and never answered (evidence of silence, not a delisting verdict)", never))
	}
	if thin > 0 {
		clauses = append(clauses, fmt.Sprintf("%d have a quote with no market behind it", thin))
	}
	if noCross > 0 {
		clauses = append(clauses, fmt.Sprintf(
			"%d are priced in a currency with no rate to this one (one exchange rate is missing, not coverage)", noCross))
	}
	if ambiguous > 0 {
		clauses = append(clauses, fmt.Sprintf(
			"%d share their ticker with another live asset on the same market, so no source is asked "+
				"(quarantining whichever claimant is the impostor settles it — the listed one may be the real asset)", ambiguous))
	}

	out := fmt.Sprintf("of the %d listed, %s", len(cov.GetUnpriced()), strings.Join(clauses, ", "))
	if len(clauses) == 0 {
		out = fmt.Sprintf("the %d listed carry no stated reason", len(cov.GetUnpriced()))
	}
	if cov.GetUnpricedTruncated() {
		// Naming the way out matters more than admitting the cap. "A capped
		// sample" told a reader the tail existed and left them no route to it,
		// so the tail went unworked — which is what the list is for.
		out += "; the list is a capped sample of a larger set — use eye_list_unpriced_holdings to walk all of them"
	}
	return out
}

// stalePhrase speaks the priced holdings whose quote is older than the
// instance's freshness policy. Silent when none are: a "0 stale" clause is noise
// that trains the reader to skip the sentence on the day it matters.
func stalePhrase(cov *apiv1.ValuationCoverage) string {
	if cov.GetStaleCount() == 0 {
		return ""
	}
	return fmt.Sprintf(
		"%d priced holding(s) are IN the total on a quote older than this instance's freshness policy — "+
			"they are named, not removed, so do not subtract them a second time.",
		cov.GetStaleCount())
}

// datesPhrase dates both axes of the total. A price and an amount go stale
// independently and only the price has a sweep watching it, so naming one and
// omitting the other invites the reader to assume the omitted one is current.
func datesPhrase(cov *apiv1.ValuationCoverage) string {
	var clauses []string
	if ts := cov.GetPricesAsOf(); ts.IsValid() {
		clauses = append(clauses, fmt.Sprintf("the oldest price behind it is from %s (%s)",
			ts.AsTime().UTC().Format(time.RFC3339), age(ts.AsTime())))
	}
	if ts := cov.GetAmountsAsOf(); ts.IsValid() {
		clauses = append(clauses, fmt.Sprintf("the quantities were last confirmed %s (%s)",
			ts.AsTime().UTC().Format(time.RFC3339), age(ts.AsTime())))
	} else if cov.GetPricedCount() > 0 {
		// The date covers synced amounts only, so it is absent when every counted
		// holding was entered by hand. Saying nothing here would read as "the
		// quantities are current" — the omission this whole sentence exists to
		// prevent — while a date would claim a confirmation nobody made.
		clauses = append(clauses, "no synced amount stands behind it — every holding in it was entered by hand, "+
			"so the quantities are as current as whoever last edited them")
	}
	if len(clauses) == 0 {
		return ""
	}
	return "Dating this total: " + strings.Join(clauses, ", ") + "."
}

// age renders how long ago t was, coarsely. The exact figure is in the
// timestamp beside it; this is the part a reader acts on.
func age(t time.Time) string {
	d := now().Sub(t)
	switch {
	case d < 0:
		return "in the future"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	default:
		return plural(int(d.Hours()/24), "day") + " ago"
	}
}

// plural renders a count with its unit, singular at one. The sentence this
// feeds is meant to be quoted verbatim by a model, and "1 hours ago" reads as
// output rather than as a statement someone stands behind.
func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// resultJSON marshals an arbitrary value (typically an enriched map) into a result.
func resultJSON(v any) (*mcp.CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to encode response: %v", err)), nil
	}
	return mcp.NewToolResultText(string(b)), nil
}

// scaledDecimal converts a raw integer string scaled by `decimals` into a
// human-readable decimal string. greedy-eye stores balances and prices this way
// because on-chain uint256 values overflow int64. Returns the input unchanged
// if it is not a plain integer.
func scaledDecimal(raw string, decimals uint32) string {
	if raw == "" {
		return ""
	}
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok {
		return raw
	}
	if decimals == 0 {
		return n.String()
	}

	neg := n.Sign() < 0
	digits := new(big.Int).Abs(n).String()
	d := int(decimals)
	if len(digits) <= d {
		digits = strings.Repeat("0", d-len(digits)+1) + digits
	}

	intPart := digits[:len(digits)-d]
	fracPart := strings.TrimRight(digits[len(digits)-d:], "0")

	out := intPart
	if fracPart != "" {
		out += "." + fracPart
	}
	if neg {
		out = "-" + out
	}
	return out
}

// parseTimestamp parses an RFC3339 string into a protobuf Timestamp.
func parseTimestamp(s string) (*timestamppb.Timestamp, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fmt.Errorf("expected RFC3339 timestamp, got %q: %w", s, err)
	}
	return timestamppb.New(t), nil
}

// optString returns a pointer to s, or nil if s is empty. Useful for proto3
// `optional string` request fields where empty means "unset".
func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// optInt32 returns a pointer to int32(i), or nil if i == 0. The value is clamped
// to the int32 range so an out-of-range page size can never silently overflow
// (gosec G115).
func optInt32(i int) *int32 {
	if i == 0 {
		return nil
	}
	if i > math.MaxInt32 {
		i = math.MaxInt32
	} else if i < math.MinInt32 {
		i = math.MinInt32
	}
	v := int32(i)
	return &v
}

// syncNote says in words what a sync did and, more importantly, what it could
// not account for.
//
// The counts exist because a skip used to be silence: a position the source DID
// report and the instance could not name left no trace, and a snapshot missing
// one paper looks exactly like a snapshot missing nothing. The proto encoding
// drops a zero, so reading the counts off the response would make "nothing was
// skipped" indistinguishable from "this build does not count skips" — which is
// the ambiguity the fields were added to end. They are spoken here either way.
//
// The three are NOT symmetric and the note says so, because acting on them
// differs: a skip HOLDS BACK removals (paper that fell out of the catalogue is
// still owned, so the snapshot may not zero it), a defaulted market is a guess
// that holds nothing back, and a created account is neither — it is the fan-out
// of a broker credential reporting what it found.
func syncNote(resp *apiv1.SyncAccountResponse) string {
	if resp == nil {
		return ""
	}

	parts := []string{fmt.Sprintf(
		"Wrote or confirmed %d holding(s) and zeroed %d; %d asset(s) upserted.",
		resp.GetHoldingsUpserted(), resp.GetHoldingsZeroed(), resp.GetAssetsUpserted())}

	if n := resp.GetPositionsSkipped(); n > 0 {
		parts = append(parts, fmt.Sprintf(
			"%d position(s) the source reported could NOT be named, so this snapshot does not "+
				"speak for them and no holding was removed on its word. Report the number: the "+
				"holdings it wrote look complete either way.", n))
	} else {
		parts = append(parts, "No position was skipped: the snapshot speaks for everything the source reported.")
	}

	if n := resp.GetAssetsDefaultedMarket(); n > 0 {
		parts = append(parts, fmt.Sprintf(
			"%d asset(s) were filed under a market GUESSED from the row's currency rather than "+
				"resolved. The guess holds nothing back, and it is the one place this work "+
				"guesses at all.", n))
	}

	if n := resp.GetPositionsTypeMismatched(); n > 0 {
		parts = append(parts, fmt.Sprintf(
			"%d position(s) landed on an asset the catalogue holds under ANOTHER type than the "+
				"source declared. The holdings are written and the asset kept its type; the "+
				"server log names both types. Correcting one is an admin UpdateAsset, never a sync.", n))
	}

	if n := resp.GetAccountsCreated(); n > 0 {
		parts = append(parts, fmt.Sprintf(
			"%d account(s) were created: a broker credential reaches several brokerage accounts "+
				"and each gets its own local account, never merged. Two of them holding the same "+
				"share are two positions, and a transfer between them is an event.", n))
	}

	for _, d := range resp.GetDoubledPositions() {
		parts = append(parts, d.GetMessage()+". Ask the user which to delete; the sync removed nothing.")
	}

	if errs := resp.GetErrors(); len(errs) > 0 {
		parts = append(parts, fmt.Sprintf(
			"%d per-item error(s): the snapshot landed but could not vouch for every balance in it.", len(errs)))
	}

	if n := resp.GetLedgerEventsCreated(); n > 0 {
		parts = append(parts, fmt.Sprintf("%d ledger event(s) written from the wallet's transfer history.", n))
	}
	if errs := resp.GetLedgerErrors(); len(errs) > 0 {
		parts = append(parts, fmt.Sprintf(
			"%d chain(s) or movement(s) of the transfer history were not brought up to date (ledger_errors); "+
				"the balances above are complete without them. Report them by chain.", len(errs)))
	}

	return strings.Join(parts, " ")
}

// healthNote says in words which accounts and sources are not doing their job
// and why, one sentence each, and says so when none are: an empty list is the
// answer "everything is fine" only if it is spoken.
func healthNote(resp *apiv1.GetAccountHealthResponse) string {
	if resp == nil {
		return ""
	}

	var parts []string
	unwell, disabled := 0, 0
	for _, a := range resp.GetAccounts() {
		switch a.GetState() {
		case apiv1.HealthState_HEALTH_STATE_OK:
			continue
		case apiv1.HealthState_HEALTH_STATE_DISABLED:
			// The owner's choice, not a fault: named, but kept out of the
			// count of accounts that should be working and are not.
			disabled++
		default:
			unwell++
		}
		if a.GetState() == apiv1.HealthState_HEALTH_STATE_DISABLED {
			parts = append(parts, disabledAccountPhrase(a))
			continue
		}
		parts = append(parts, fmt.Sprintf("Account %q is %s: %s.",
			a.GetAccountName(), healthWord(a.GetState()), reasonsPhrase(a.GetReasons())))
	}
	active := len(resp.GetAccounts()) - disabled
	noun := "account"
	if disabled > 0 {
		noun = "active account"
	}
	switch {
	case len(resp.GetAccounts()) == 0:
		parts = append(parts, "No account to report on.")
	case active == 0 && len(resp.GetAccounts()) > 1:
		parts = append(parts, "Every account reported is disabled by its owner.")
	case active == 0:
		// One account asked for and named above; nothing to sum up.
	case unwell == 0:
		parts = append(parts, fmt.Sprintf("All %s OK.", plural(active, noun)))
	default:
		parts = append(parts, fmt.Sprintf("%d of %s OK.", active-unwell, plural(active, noun)))
	}

	if resp.GetSourcesState() == apiv1.HealthState_HEALTH_STATE_UNKNOWN && len(resp.GetSources()) == 0 {
		parts = append(parts, "Price sources: this instance cannot tell whether they are usable; do not read that as fine.")
		return strings.Join(parts, " ")
	}
	sick := 0
	for _, src := range resp.GetSources() {
		if src.GetState() == apiv1.HealthState_HEALTH_STATE_OK {
			continue
		}
		sick++
		if src.GetState() == apiv1.HealthState_HEALTH_STATE_DISABLED {
			// Unlike an account, a source in this state IS a gap: nothing
			// prices what only it covered. The owner's choice explains the
			// gap; it does not make it fine.
			parts = append(parts, fmt.Sprintf("Price source %s has no enabled account to serve it, so what only it prices goes unpriced: %s.",
				src.GetProvider(), reasonsPhrase(src.GetReasons())))
			continue
		}
		parts = append(parts, fmt.Sprintf("Price source %s is %s: %s.",
			src.GetProvider(), healthWord(src.GetState()), reasonsPhrase(src.GetReasons())))
	}
	switch {
	case len(resp.GetSources()) == 0:
		parts = append(parts, "No price source is reachable: nothing can be priced.")
	case sick == 0:
		parts = append(parts, fmt.Sprintf("All %s usable.", plural(len(resp.GetSources()), "price source")))
	}
	return strings.Join(parts, " ")
}

// disabledAccountPhrase names a stood-down account by the reason's kind, not
// by trusting the server's wording to carry the word "disabled".
func disabledAccountPhrase(a *apiv1.AccountHealth) string {
	var since string
	for _, r := range a.GetReasons() {
		if r.GetKind() == apiv1.HealthReasonKind_HEALTH_REASON_KIND_DISABLED && r.GetSince() != nil {
			since = " since " + r.GetSince().AsTime().UTC().Format(time.RFC3339)
		}
	}
	phrase := fmt.Sprintf("Account %q is disabled by its owner%s: nothing syncs it or takes it as a provider.",
		a.GetAccountName(), since)
	for _, r := range a.GetReasons() {
		if r.GetKind() == apiv1.HealthReasonKind_HEALTH_REASON_KIND_DOUBLED_POSITIONS {
			phrase += " Its positions still count: " + r.GetMessage() + "."
		}
	}
	return phrase
}

// healthWord is a state as the note says it.
func healthWord(s apiv1.HealthState) string {
	switch s {
	case apiv1.HealthState_HEALTH_STATE_DEGRADED:
		return "degraded"
	case apiv1.HealthState_HEALTH_STATE_UNUSABLE:
		return "unusable"
	case apiv1.HealthState_HEALTH_STATE_OK:
		return "OK"
	case apiv1.HealthState_HEALTH_STATE_DISABLED:
		return "disabled by its owner"
	default:
		return "of unknown health"
	}
}

// reasonsPhrase joins the server's messages, adding the deadline where there
// is one: "until when" is what decides whether to wait or to act.
func reasonsPhrase(reasons []*apiv1.HealthReason) string {
	out := make([]string, 0, len(reasons))
	for _, r := range reasons {
		msg := r.GetMessage()
		if u := r.GetUntil(); u != nil {
			msg += " (until " + u.AsTime().UTC().Format(time.RFC3339) + ")"
		}
		out = append(out, msg)
	}
	return strings.Join(out, "; ")
}

// refuseEmpty refuses an argument that is given and empty. Left out it means
// everything the user counts, which is not what an id lost on the way asked for.
func refuseEmpty(req mcp.CallToolRequest, names ...string) error {
	for _, name := range names {
		if v, given := req.GetArguments()[name]; given && v == "" {
			return fmt.Errorf("%s is empty: name one, or leave it out for everything the user counts", name)
		}
	}
	return nil
}

// namelessRefusal explains the refusal of a server from before a figure could be
// asked for without naming a portfolio. A newer one never names portfolio_id in
// the refusal of a request that has none.
func namelessRefusal(err error) error {
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "portfolio_id") {
		return err
	}
	return fmt.Errorf("this server is too old to answer for everything the user counts: name a portfolio_id "+
		"(eye_list_portfolios lists them), or update the server (%w)", err)
}

// scopeNote says what a figure is over: the one portfolio or account named, or
// what the user counts in their total or runway.
func scopeNote(named bool, figure string, portfolios []*apiv1.CountedPortfolio, lost []string) string {
	if named {
		return "Over what was named alone, whether or not the user counts it."
	}
	names := make([]string, 0, len(portfolios))
	for _, p := range portfolios {
		names = append(names, p.GetName())
	}
	over := "no portfolio"
	if len(names) > 0 {
		over = "portfolios " + strings.Join(names, ", ")
	}
	note := fmt.Sprintf("Over what the user counts in their %s: %s, and their accounts in no portfolio.", figure, over)
	if len(lost) > 0 {
		note += fmt.Sprintf(" %d portfolio(s) they marked are no longer open to them, so this is over fewer than before.", len(lost))
	}
	return note
}

// incomeReportRequest maps the tool's arguments onto GetIncomeReport. The
// backend refuses both targets too; saying so here names the argument rather
// than the RPC.
func incomeReportRequest(req mcp.CallToolRequest) (*apiv1.GetIncomeReportRequest, error) {
	if err := refuseEmpty(req, "portfolio_id", "account_id"); err != nil {
		return nil, err
	}
	portfolioID, accountID := req.GetString("portfolio_id", ""), req.GetString("account_id", "")
	if portfolioID != "" && accountID != "" {
		return nil, errors.New("portfolio_id and account_id exclude each other")
	}
	rawFrom, err := req.RequireString("from")
	if err != nil {
		return nil, err
	}
	rawTo, err := req.RequireString("to")
	if err != nil {
		return nil, err
	}
	from, err := parseTimestamp(rawFrom)
	if err != nil {
		return nil, fmt.Errorf("from: %w", err)
	}
	to, err := parseTimestamp(rawTo)
	if err != nil {
		return nil, fmt.Errorf("to: %w", err)
	}
	return &apiv1.GetIncomeReportRequest{
		PortfolioId:  optString(portfolioID),
		AccountId:    optString(accountID),
		From:         from,
		To:           to,
		QuoteAssetId: optString(req.GetString("quote_asset_id", "")),
	}, nil
}

// incomeReportExtras adds human-readable totals and rows beside the raw scaled
// integers, and a note on what the values leave out.
func incomeReportExtras(resp *apiv1.GetIncomeReportResponse) map[string]any {
	vd := resp.GetValueDecimals()
	rows := make([]map[string]any, 0, len(resp.GetRows()))
	for _, r := range resp.GetRows() {
		rows = append(rows, map[string]any{
			"month":       r.GetMonth().AsTime().Format("2006-01"),
			"income_kind": enumShort(r.GetIncomeKind().String(), "INCOME_KIND_"),
			"symbol":      r.GetSymbol(),
			"gross":       scaledDecimal(r.GetGrossAmount(), r.GetDecimals()),
			"tax":         scaledDecimal(r.GetTaxAmount(), r.GetDecimals()),
			"net":         scaledDecimal(r.GetNetAmount(), r.GetDecimals()),
			"net_value":   scaledDecimal(r.GetNetValue(), vd),
		})
	}
	return map[string]any{
		"gross_value_human": scaledDecimal(resp.GetGrossValue(), vd),
		"tax_value_human":   scaledDecimal(resp.GetTaxValue(), vd),
		"net_value_human":   scaledDecimal(resp.GetNetValue(), vd),
		"rows_human":        rows,
		"income_note":       incomeNote(resp),
	}
}

// incomeNote says whether the values cover every income event of the period.
func incomeNote(resp *apiv1.GetIncomeReportResponse) string {
	if len(resp.GetRows()) == 0 {
		return "No income was recorded in this period."
	}
	// One entry per unpriced asset of an event: an event whose payment and
	// tax are both unpriced is listed twice and is still one event.
	events := map[string]bool{}
	for _, u := range resp.GetUnvalued() {
		events[u.GetEventId()] = true
	}
	if n := len(events); n > 0 {
		return fmt.Sprintf("%d income event(s) had no price on their date: they are in the amounts and NOT in "+
			"the values or totals, which therefore understate the income. They are listed in `unvalued`.", n)
	}
	return "Every income event of the period is valued; the totals cover all of it."
}

// enumShort is an enum name without its type prefix, lower case.
func enumShort(name, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(name, prefix))
}
