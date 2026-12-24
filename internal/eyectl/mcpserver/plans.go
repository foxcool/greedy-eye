package mcpserver

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
)

// Plans for writes whose RPC has no dry run. They are composed from reads, so
// each also says what it cannot foretell.

const planOnly = "Nothing is written yet. Repeat this call with dry_run=false to commit."

// planManualAccount describes the account that would be created. A commit always
// creates one, so an account that already has the name is what to look at first.
func planManualAccount(ctx context.Context, c *backend.Clients, account *apiv1.Account) (map[string]any, error) {
	plan := map[string]any{"dry_run": true, "action": "create_manual_account", "name": account.GetName(), "confirm_with": planOnly}
	if account.Description != nil {
		plan["description"] = account.GetDescription()
	}
	if id := account.GetPortfolioId(); id != "" {
		resp, err := c.Portfolio.GetPortfolio(ctx, connect.NewRequest(&apiv1.GetPortfolioRequest{Id: id}))
		if err != nil {
			return nil, fmt.Errorf("portfolio %s: %w", id, err)
		}
		plan["portfolio_id"], plan["portfolio"] = id, resp.Msg.GetName()
	}
	names, err := accountNames(ctx, c.Portfolio)
	if err != nil {
		return nil, err
	}
	var same []string
	for id, name := range names {
		if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(account.GetName())) {
			same = append(same, id)
		}
	}
	if len(same) > 0 {
		slices.Sort(same)
		plan["warning"] = fmt.Sprintf("An account with this name already exists (id %s). A commit creates another one.", strings.Join(same, ", "))
	}
	return plan, nil
}

// planPriceFetch describes what a fetch would ask. How many requests that takes
// and what prices come back is known only to the backend while it runs.
func planPriceFetch(ctx context.Context, c *backend.Clients, in *apiv1.FetchExternalPricesRequest) (map[string]any, error) {
	sched, err := c.MarketData.GetSweepSchedule(ctx, connect.NewRequest(&apiv1.GetSweepScheduleRequest{}))
	if err != nil {
		return nil, err
	}
	plan := map[string]any{
		"dry_run": true,
		"action":  "fetch_external_prices",
		"cannot_say": "How many provider requests this spends, which prices come back and which are stored: the backend " +
			"has no dry run for a fetch.",
		"requires":     "An administrator: the backend refuses a price fetch by anyone else. This plan does not check who is asking.",
		"confirm_with": planOnly,
	}

	sources, known := []map[string]any{}, map[string]bool{}
	for _, s := range sched.Msg.GetSources() {
		known[s.GetSourceId()] = true
		if len(in.GetSourceIds()) > 0 && !slices.Contains(in.GetSourceIds(), s.GetSourceId()) {
			continue
		}
		row := map[string]any{"source_id": s.GetSourceId()}
		if len(in.GetAssetIds()) == 0 { // the schedule does not hold back an asset asked for by name
			row["due_now"], row["never_attempted"], row["deferred"] = s.GetDueNow(), s.GetNeverAttempted(), s.GetDeferred()
		}
		// The backend skips such a source in a sweep only. Assets asked for by
		// name are sent to it all the same, so there the reason is a warning.
		switch {
		case s.SkipReason == nil:
		case len(in.GetAssetIds()) == 0:
			row["skip_reason"] = s.GetSkipReason()
		default:
			row["warning"] = fmt.Sprintf("A sweep would skip this source (%s), but assets asked for by name are still "+
				"requested from it, and that spends its quota.", s.GetSkipReason())
		}
		sources = append(sources, row)
	}
	for _, id := range in.GetSourceIds() {
		if !known[id] {
			sources = append(sources, map[string]any{"source_id": id, "error": "not a price source of this instance: it would not be asked"})
		}
	}
	plan["sources"] = sources

	if len(in.GetAssetIds()) == 0 {
		plan["scope"] = "A sweep: each source is asked only for assets that are due, within its plan's share for this interval."
		return plan, nil
	}
	plan["scope"] = fmt.Sprintf("%s by name, priced however fresh their prices are.", plural(len(in.GetAssetIds()), "asset"))
	labels, err := assetLabels(ctx, c.MarketData, in.GetAssetIds())
	if err != nil {
		return nil, err
	}
	assets := make([]map[string]any, 0, len(in.GetAssetIds()))
	for _, id := range in.GetAssetIds() {
		row := map[string]any{"asset_id": id}
		if label, ok := labels[id]; ok {
			row["asset"] = label
		} else {
			row["error"] = "no such asset: it would not be priced"
		}
		assets = append(assets, row)
	}
	plan["assets"] = assets
	return plan, nil
}

// planSync describes the account a sync would re-read, and refuses what the
// backend would refuse. What the source holds is known only by asking it, which
// is the sync itself.
func planSync(ctx context.Context, c *backend.Clients, in *apiv1.SyncAccountRequest) (map[string]any, error) {
	resp, err := c.Portfolio.GetAccount(ctx, connect.NewRequest(&apiv1.GetAccountRequest{Id: in.GetAccountId()}))
	if err != nil {
		return nil, err
	}
	account := resp.Msg
	const wallet, exchange, broker = apiv1.AccountType_ACCOUNT_TYPE_WALLET, apiv1.AccountType_ACCOUNT_TYPE_EXCHANGE, apiv1.AccountType_ACCOUNT_TYPE_BROKER
	kind := enumShort(account.GetType().String(), "ACCOUNT_TYPE_")
	switch t := account.GetType(); {
	case t != wallet && t != exchange && t != broker:
		return nil, fmt.Errorf("account %q cannot be synced: it is a %s account, and only wallet, exchange and broker accounts have a source", account.GetName(), kind)
	case account.GetDisabled():
		return nil, fmt.Errorf("account %q is disabled by its owner and cannot be synced", account.GetName())
	case in.GetBackfillLedger() && t == exchange:
		return nil, fmt.Errorf("backfill_ledger reads a wallet's or a broker's history; account %q is an exchange account", account.GetName())
	}
	holdings, err := countHoldings(ctx, c.Portfolio, &apiv1.ListHoldingsRequest{AccountId: &in.AccountId})
	if err != nil {
		return nil, err
	}
	effect := "Asks the account's provider, spending its quota. Holdings are rewritten to what it reports, and ones it no longer " +
		"reports can be zeroed. Then the prices of the assets it found are requested from the price sources, however fresh they " +
		"are, which spends the quota of those sources too."
	switch {
	case in.GetBackfillLedger():
		effect += " The history is read into the ledger as well, from its start, which spends far more quota than the balances."
		if account.GetType() == wallet {
			effect += " A chain whose history was read before is not read again: it only goes on from where it stopped."
		}
	case account.GetType() == wallet:
		effect += " If the wallet's transfer history was ever asked for, the sync goes on reading it into the ledger, and an " +
			"unfinished one can spend far more quota than the balances. This plan cannot tell whether it was."
	case account.GetType() == broker:
		effect += " The broker's income history is read on into the ledger as well, the whole of it on the first sync."
	}
	if account.GetType() == broker {
		effect += " If the account holds only a credential, every brokerage account that it opens is synced, and missing local accounts are created."
	}
	return map[string]any{
		"dry_run":         true,
		"action":          "sync_account",
		"account_id":      account.GetId(),
		"account":         account.GetName(),
		"type":            kind,
		"holdings_now":    holdings,
		"backfill_ledger": in.GetBackfillLedger(),
		"effect":          effect,
		"cannot_say": "Which holdings would change, and to what: only the provider knows, asking it is the sync itself, and the " +
			"backend has no dry run for it.",
		"confirm_with": planOnly,
	}, nil
}
