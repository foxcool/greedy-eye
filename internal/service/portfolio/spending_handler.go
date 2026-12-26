package portfolio

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/quoting"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
)

// GetSpendingReport sums the caller's spending over a period by month and
// category. The sums are buildSpendingReport's; this gathers its inputs and
// serves its output.
func (h *Handler) GetSpendingReport(ctx context.Context, req *connect.Request[apiv1.GetSpendingReportRequest]) (*connect.Response[apiv1.GetSpendingReportResponse], error) {
	user, err := h.spendingCaller(ctx)
	if err != nil {
		return nil, err
	}
	if req.Msg.From == nil || req.Msg.To == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("from and to are required"))
	}
	scope, err := h.spendingScopeOf(ctx, user.ID, req.Msg.PortfolioId, req.Msg.GetIncludeExcludedPortfolios())
	if err != nil {
		return nil, err
	}
	from, to := req.Msg.From.AsTime(), req.Msg.To.AsTime()
	if !from.Before(to) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("from must be before to"))
	}
	if scope.quoteAssetID, err = h.displayAsset(ctx, req.Msg.GetQuoteAssetId()); err != nil {
		return nil, err
	}
	s, err := h.readSpending(ctx, scope, from, to)
	if err != nil {
		return nil, err
	}
	coverage, err := h.readSpendingCoverage(ctx, scope, completeMonths(from, to, time.Now()))
	if err != nil {
		return nil, toConnectError(err)
	}
	var categories []*entity.ExpenseCategory
	for _, part := range scope.over.parts {
		of, err := h.store.ListExpenseCategories(ctx, part.ownerID)
		if err != nil {
			return nil, toConnectError(err)
		}
		categories = append(categories, of...)
	}
	out := spendingReportToProto(s, scope, categories)
	out.Unread, out.Gaps = coverage.unread, periodGaps(from, to, time.Now(), coverage)
	out.Warnings = slices.Concat(out.Warnings, coverage.warnings, coverage.unrecorded)
	return connect.NewResponse(out), nil
}

// GetBurn returns the observed monthly spending, or says why there is none.
func (h *Handler) GetBurn(ctx context.Context, req *connect.Request[apiv1.GetBurnRequest]) (*connect.Response[apiv1.GetBurnResponse], error) {
	user, err := h.spendingCaller(ctx)
	if err != nil {
		return nil, err
	}
	if req.Msg.PortfolioId != nil && len(req.Msg.GetExceptPortfolioIds()) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio_id and except_portfolio_ids exclude each other"))
	}
	scope, err := h.spendingScopeOf(ctx, user.ID, req.Msg.PortfolioId, req.Msg.GetIncludeExcludedPortfolios())
	if err != nil {
		return nil, err
	}
	scope.except = req.Msg.GetExceptPortfolioIds()
	if scope.quoteAssetID, err = h.displayAsset(ctx, req.Msg.GetQuoteAssetId()); err != nil {
		return nil, err
	}

	now := time.Now()
	months := burnWindow(now)
	coverage, err := h.readSpendingCoverage(ctx, scope, months)
	if err != nil {
		return nil, toConnectError(err)
	}
	scope.over.drop(scope.except)
	s, err := h.readSpending(ctx, scope, months[0], monthOf(now))
	if err != nil {
		return nil, err
	}
	observed := buildObservedBurn(s.report, months, coverageGaps(months, coverage.histories, coverage.firstEvent))
	out := burnToProto(observed, coverage, s, scope)
	out.ReadInFull = coverage.readInFull(monthOf(now))
	return connect.NewResponse(out), nil
}

// spendingCaller is the user whose spending is reported: always the caller,
// unless they name a portfolio, which countedOne checks they may read.
func (h *Handler) spendingCaller(ctx context.Context) (*entity.User, error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	return user, nil
}

// spendingScope is what spending is counted and in what.
type spendingScope struct {
	over         counted
	quoteAssetID string
	// includeExcluded also counts portfolios of the caller's own that they left
	// out.
	includeExcluded bool
	// except is portfolios of over whose spending is not asked for.
	except []string
}

// spendingScopeOf is over what the caller counts in their runway, or over the
// one portfolio they name.
func (h *Handler) spendingScopeOf(ctx context.Context, userID string, portfolioID *string, includeExcluded bool) (out spendingScope, err error) {
	out.includeExcluded = includeExcluded
	if portfolioID != nil {
		out.over, err = h.countedOne(ctx, *portfolioID)
	} else {
		out.over, err = h.countedFor(ctx, userID, inRunway, includeExcluded)
	}
	return out, err
}

// spending is a report with what it takes to serve it.
type spending struct {
	report  spendingReport
	skipped skippedMovements
	// swaps is, per month, the part of the report that may have come back to the
	// owner on another chain. It is in the report's sums. Nil when not looked for or when the search failed.
	swaps    map[time.Time]swapSum
	assets   map[string]*apiv1.Asset
	warnings []string
}

// readSpending builds the report over [from, to). The spending of each owner in
// scope is judged by what that owner knows (ADR-015, decision 9).
func (h *Handler) readSpending(ctx context.Context, scope spendingScope, from, to time.Time) (spending, error) {
	out := spending{skipped: skippedMovements{byMonth: map[time.Time]int{}}, assets: map[string]*apiv1.Asset{}}
	if !h.swapSearchOff {
		out.swaps = map[time.Time]swapSum{}
	}
	var judged []judgedOutflows
	var events []*entity.LedgerEvent
	for _, part := range scope.over.parts {
		known, gaps, err := h.ownerAddresses(ctx, part.ownerID)
		if err != nil {
			return spending{}, err
		}
		if part.foreign {
			gaps = gaps.forGuest()
		}
		sent, err := h.allLedgerEvents(ctx, ListLedgerOpts{
			In: &part.set, Outflows: true,
			ExcludeCounterparties: sortedKeys(known.own), ExecutedFrom: from, ExecutedTo: to, PageSize: maxImportBatch,
		})
		if err != nil {
			return spending{}, toConnectError(err)
		}
		skipped, err := h.readSkippedMovements(ctx, part.set, known.own, from, to)
		if err != nil {
			return spending{}, err
		}
		out.skipped.add(skipped)
		out.warnings = append(out.warnings, gaps.warnings("spending may include transfers between the owner's own accounts")...)
		if len(sent) == 0 {
			continue
		}
		judged, events = append(judged, judgedOutflows{events: sent, known: known}), append(events, sent...)
		if err := h.addSwaps(ctx, &out, scope, part, known, sent, from, to); err != nil {
			return spending{}, err
		}
	}
	slices.Sort(out.warnings)
	out.warnings = slices.Compact(out.warnings)
	if len(events) == 0 {
		return out, nil
	}
	var assetIDs []string
	for _, e := range events {
		for _, l := range e.Legs {
			assetIDs = append(assetIDs, l.AssetID)
		}
	}
	var err error
	if out.assets, err = h.assetsByID(ctx, assetIDs); err != nil {
		return spending{}, err
	}
	// Read on to the present, not to the last event: an asset first priced after
	// it was spent is still one we price, and the spend must not pass for spam.
	first, _ := eventSpan(events)
	prices, err := h.spendingPricesOf(ctx, out.assets, scope.quoteAssetID, first)
	if err != nil {
		return spending{}, err
	}
	out.report = buildSpendingReport(judged, prices)
	return out, nil
}

// addSwaps adds what of the part's outflows may have come back. For what the
// caller has, wherever it came back; for one portfolio or somebody else's, only
// in the same portfolios: an arrival elsewhere is not a guest's to know of, and a
// portfolio has one answer for all who read it.
func (h *Handler) addSwaps(ctx context.Context, out *spending, scope spendingScope, part countedPart, known addresses, sent []*entity.LedgerEvent, from, to time.Time) error {
	if out.swaps == nil {
		return nil
	}
	var within *AccountSet
	if part.foreign || scope.over.one {
		within = &part.set
	}
	found, err := h.searchSwaps(ctx, part.ownerID, within, scope.quoteAssetID, known, from, to, "")
	switch {
	case err == nil:
		for month, sum := range sumSwaps(found.swaps, sent) {
			out.swaps[month] = out.swaps[month].plus(sum)
		}
	case ctx.Err() != nil:
		return err // nobody waits for the sums any more
	default:
		// The search is a hint beside sums it does not change, so it does
		// not take them down with it.
		h.log.Warn("search for swaps failed", "user_id", part.ownerID, "error", err)
		out.swaps = nil
		out.warnings = append(out.warnings,
			"the search for swaps across chains failed, so spending that may be the owner's own transfers is not shown apart")
	}
	return nil
}

// spendingPricesOf reads what buildSpendingReport asks about prices, for dates
// from first to now.
func (h *Handler) spendingPricesOf(ctx context.Context, assets map[string]*apiv1.Asset, quoteAssetID string, first time.Time) (spendingPrices, error) {
	prices, err := h.datedPricesOf(ctx, assets, quoteAssetID, first, time.Now())
	if err != nil {
		return spendingPrices{}, err
	}
	stored, par, err := h.stablecoinPrices(ctx, assets, quoteAssetID, first)
	if err != nil {
		return spendingPrices{}, err
	}
	at := func(assetID string, on time.Time) (decimal.Decimal, bool) {
		if unit, ok := prices.at(assetID, on); ok {
			return unit, true
		}
		return stored(assetID, on)
	}
	// A currency or a listed stablecoin is real money whatever prices are held:
	// with no rate at all its spend is a gap and not a token nobody prices.
	has := func(assetID string) bool { return isStable(assets[assetID]) || prices.has(assetID) }
	return spendingPrices{at: at, par: par, has: has}, nil
}

// stablecoinPrices values listed stablecoins the display currency has no price
// for, through the currency each is pegged to and by the rate rule every
// currency goes by. stored is the coin's own price in that currency near the
// date; par is one unit of it, for a date with no price at all. Neither answers
// when the currency has no rate.
//
// shortcut: if a coin loses its peg while the instance holds no price for it,
// its spends are overstated at par. That shortens a runway rather than
// lengthening it; revisit if a listed coin breaks.
func (h *Handler) stablecoinPrices(ctx context.Context, assets map[string]*apiv1.Asset, quoteAssetID string, from time.Time) (stored, par eventPrice, err error) {
	type peg struct {
		coins    datedPrices // in the peg currency
		rates    datedPrices // the peg currency in the display one
		currency string      // its asset id
	}
	byCurrency := map[string]map[string]*apiv1.Asset{}
	for id, a := range assets {
		if currency, ok := peggedTo(a); ok {
			if byCurrency[currency] == nil {
				byCurrency[currency] = map[string]*apiv1.Asset{}
			}
			byCurrency[currency][id] = a
		}
	}
	pegs := map[string]peg{} // by coin asset id
	now := time.Now()
	for currency, coins := range byCurrency {
		id, err := quoting.ResolveQuote(ctx, h.mdClient, currency)
		if connect.CodeOf(err) == connect.CodeNotFound {
			continue // a catalogue without the currency has no rate for it either
		}
		if err != nil {
			return nil, nil, err
		}
		p := peg{currency: id}
		if p.coins, err = h.datedPricesOf(ctx, coins, id, from, now); err != nil {
			return nil, nil, err
		}
		currencies, err := h.assetsByID(ctx, []string{id})
		if err != nil {
			return nil, nil, err
		}
		if p.rates, err = h.datedPricesOf(ctx, currencies, quoteAssetID, from, now); err != nil {
			return nil, nil, err
		}
		for coin := range coins {
			pegs[coin] = p
		}
	}
	par = func(assetID string, at time.Time) (decimal.Decimal, bool) {
		p, ok := pegs[assetID]
		if !ok {
			return decimal.Zero, false
		}
		return p.rates.at(p.currency, at)
	}
	stored = func(assetID string, at time.Time) (decimal.Decimal, bool) {
		rate, ok := par(assetID, at)
		if !ok {
			return decimal.Zero, false
		}
		unit, ok := pegs[assetID].coins.at(assetID, at)
		return unit.Mul(rate), ok
	}
	return stored, par, nil
}

// peggedTo is the currency an asset is a listed stablecoin of. The coin id bound
// to the asset decides, never its symbol: a ledger is full of tokens that call
// themselves USDT. A quarantined asset is not what it claims to be, whatever id
// it carries.
func peggedTo(a *apiv1.Asset) (string, bool) {
	if scamfilter.Quarantines(scamfilter.Verdict(a.GetIdentityVerdict())) {
		return "", false
	}
	for _, ref := range a.GetExternalRefs() {
		if ref.GetSource() == entity.SourceCoinGecko {
			if currency, ok := entity.StablecoinPeg(ref.GetRef()); ok {
				return currency, true
			}
		}
	}
	return "", false
}

// spendingCoverage is what the ledger can vouch for: the histories it reads,
// since when, and whose spending it does not see at all.
type spendingCoverage struct {
	histories  []readHistory
	firstEvent time.Time
	unread     []*apiv1.UnreadSpending
	// elsewhere is how many of unread are of accounts that are not counted.
	elsewhere int
	warnings  []string
	// unrecorded names the manual accounts with months nothing was recorded for.
	unrecorded []string
}

// readSpendingCoverage reads how far the transfer history of each account in
// scope goes. Only a wallet with a cursor has a history that can fall short; an
// account nothing reads is named and holds no month back, or one exchange
// account would keep the burn unknown for good. A service account holds nothing
// and is not named. Nor is a manual one, recorded by hand, unless it is in a
// portfolio excluded from totals and has no event at all: a request that
// includes that portfolio counts its money, so it must hear that the spending is
// missing.
//
// Of the portfolios in scope.except only their first event counts. The ledger began
// with the whole set, so what is left has the months the whole has, though its own
// first event be later or it have no wallet at all.
//
// A manual account whose spending is recorded has no reader to say how far it
// goes, so of months, which are complete ones, those with no record on it are
// named (unrecordedMonths). They stay covered: a month may just have been quiet.
//
// A guest is told which account falls short and not why: how it is read is its
// owner's to know.
func (h *Handler) readSpendingCoverage(ctx context.Context, scope spendingScope, months []time.Time) (spendingCoverage, error) {
	var out spendingCoverage
	for _, part := range scope.over.parts {
		of, err := h.partCoverage(ctx, part, scope, months)
		if err != nil {
			return out, err
		}
		if part.foreign {
			of.forGuest()
		}
		out.histories = append(out.histories, of.histories...)
		out.unread, out.elsewhere = append(out.unread, of.unread...), out.elsewhere+of.elsewhere
		out.warnings = append(out.warnings, of.warnings...)
		out.unrecorded = append(out.unrecorded, of.unrecorded...)
		out.sawEvent(of.firstEvent)
	}
	return out, nil
}

func (h *Handler) partCoverage(ctx context.Context, part countedPart, scope spendingScope, months []time.Time) (spendingCoverage, error) {
	var out, left spendingCoverage
	accounts, err := h.allAccountsOf(ctx, part.ownerID)
	if err != nil {
		return out, err
	}
	for _, a := range accounts {
		if !part.has(a.PortfolioID) || a.Type == entity.AccountTypeService {
			continue
		}
		excluded := part.excluded(a.PortfolioID)
		if part.foreign {
			a.Name = nameForGuest(a)
		}
		into := &out
		if slices.Contains(scope.except, a.PortfolioID) {
			into = &left
		}
		named := len(into.unread)
		switch {
		case a.Type == entity.AccountTypeManual:
			silent, err := h.unrecordedMonths(ctx, a, months)
			if err != nil {
				return out, err
			}
			if silent != "" {
				into.unrecorded = append(into.unrecorded, silent)
			}
			if !excluded {
				continue
			}
			recorded, _, err := h.store.ListLedgerEvents(ctx, ListLedgerOpts{AccountID: a.ID, PageSize: 1})
			if err != nil {
				return out, err
			}
			if len(recorded) == 0 {
				into.addUnread(a.ID, a.Name, "", "it is a manual account and nothing was ever recorded on it")
			}
		case a.Disabled():
			into.addUnread(a.ID, a.Name, "", "the account is disabled, so nothing reads its transfers")
		case a.Type != entity.AccountTypeWallet:
			into.addUnread(a.ID, a.Name, "", fmt.Sprintf("withdrawals from an account of type %s are not read", a.Type))
		default:
			if err := h.addWalletCoverage(ctx, a, into); err != nil {
				return out, err
			}
		}
		for _, u := range into.unread[named:] {
			u.InExcludedPortfolio = excluded
		}
	}
	out.sawEvent(left.firstEvent)
	unreadable, err := h.store.ListUnreadableAccounts(ctx, part.ownerID)
	if err != nil {
		return out, err
	}
	for _, u := range unreadable {
		// The owner is told of every one, in scope or not, as it needs repair.
		in := part.has(u.PortfolioID) && !slices.Contains(scope.except, u.PortfolioID)
		if !in && !part.foreign && !scope.over.one {
			out.elsewhere++
		}
		if in || !part.foreign && !scope.over.one {
			name := u.Name
			if part.foreign {
				// What to leave out of the name is in the data that cannot be read.
				name = "account"
			}
			out.addUnread(u.ID, name, "", "its stored settings cannot be read, so nothing reads its transfers")
		}
	}
	return out, nil
}

// unrecordedMonths says in one line which of the months have no record at all on
// a manual account spending is recorded on, before its first record and after its
// last as well; empty when there are none. An account with no outflow on it, such
// as one a broker's trades are kept on, is not where spending is looked for.
func (h *Handler) unrecordedMonths(ctx context.Context, a *entity.Account, months []time.Time) (string, error) {
	if len(months) == 0 {
		return "", nil
	}
	spent, _, err := h.store.ListLedgerEvents(ctx, ListLedgerOpts{AccountID: a.ID, Outflows: true, PageSize: 1})
	if err != nil || len(spent) == 0 {
		return "", err
	}
	events, err := h.allLedgerEvents(ctx, ListLedgerOpts{
		AccountID: a.ID, ExecutedFrom: months[0], ExecutedTo: months[len(months)-1].AddDate(0, 1, 0), PageSize: maxImportBatch,
	})
	if err != nil {
		return "", err
	}
	recorded := map[time.Time]bool{}
	for _, e := range events {
		recorded[monthOf(e.ExecutedAt)] = true
	}
	var silent []string
	for _, m := range months {
		if !recorded[m] {
			silent = append(silent, m.Format("2006-01"))
		}
	}
	if len(silent) == 0 {
		return "", nil
	}
	return fmt.Sprintf("%s: nothing is recorded in %s; either nothing happened there, or a statement was not imported and more was spent than shown",
		a.Name, strings.Join(silent, ", ")), nil
}

// sawEvent keeps the earliest first event.
func (c *spendingCoverage) sawEvent(at time.Time) {
	if !at.IsZero() && (c.firstEvent.IsZero() || at.Before(c.firstEvent)) {
		c.firstEvent = at
	}
}

func (c *spendingCoverage) forGuest() {
	for _, u := range c.unread {
		u.Reason = "what was spent from it may be missing"
	}
	for i := range c.histories {
		c.histories[i].forGuest = true
	}
	if len(c.warnings) > 0 {
		c.warnings = []string{"some movements are not visible, so a swap may read as spending"}
	}
}

func (c *spendingCoverage) addUnread(accountID, name, chain, reason string) {
	c.unread = append(c.unread, &apiv1.UnreadSpending{AccountId: accountID, AccountName: name, Chain: chain, Reason: reason})
}

// addWalletCoverage adds one wallet's chains: a history for each that has a
// cursor, and an unread entry for each it holds something on that has none.
func (h *Handler) addWalletCoverage(ctx context.Context, a *entity.Account, out *spendingCoverage) error {
	cursors, err := h.store.ListLedgerCursors(ctx, a.ID)
	if err != nil {
		return err
	}
	if len(cursors) == 0 {
		out.addUnread(a.ID, a.Name, "", "its transfer history has not been read")
		return nil
	}
	own := normalizedAddresses(walletAddresses(a))
	read := map[string]bool{}
	for _, c := range cursors {
		read[c.Chain] = true
		history := readHistory{name: a.Name + " on " + c.Chain}
		// An address the cursor does not speak for has had nothing read.
		if isSubset(own, c.Addresses) {
			history.coveredUntil = c.CoveredUntil
		}
		out.histories = append(out.histories, history)
		if c.Incomplete != "" {
			out.warnings = append(out.warnings, fmt.Sprintf(
				"%s: %s, so a swap whose proceeds are not visible there reads as spending", history.name, c.Incomplete))
		}
	}

	holdings, err := h.allHoldings(ctx, ListHoldingsOpts{AccountID: a.ID})
	if err != nil {
		return err
	}
	var missing []string
	for _, hld := range holdings {
		if hld.Chain != "" && !read[hld.Chain] && !hld.Amount.IsZero() && !hld.Excluded() {
			read[hld.Chain] = true
			missing = append(missing, hld.Chain)
		}
	}
	slices.Sort(missing)
	for _, chain := range missing {
		out.addUnread(a.ID, a.Name, chain, "the transfer history of this chain has not been read")
	}

	oldest, _, err := h.store.ListLedgerEvents(ctx, ListLedgerOpts{AccountID: a.ID, PageSize: 1})
	if err != nil {
		return err
	}
	if len(oldest) > 0 {
		out.sawEvent(oldest[0].ExecutedAt)
	}
	return nil
}

// spendingCents is a value as the API carries it: an integer scaled by
// incomeValueDecimals.
func spendingCents(d decimal.Decimal) string { return d.Shift(incomeValueDecimals).Round(0).String() }

func spendingReportToProto(s spending, scope spendingScope, categories []*entity.ExpenseCategory) *apiv1.GetSpendingReportResponse {
	byID := make(map[string]*entity.ExpenseCategory, len(categories))
	for _, c := range categories {
		byID[c.ID] = c
	}
	out := &apiv1.GetSpendingReportResponse{
		QuoteAssetId: scope.quoteAssetID, ValueDecimals: incomeValueDecimals,
		Unvalued:                   unvaluedToProto(s),
		IncludesExcludedPortfolios: scope.includeExcluded,
		LostPortfolioIds:           scope.over.lost,
		Warnings:                   slices.Concat(scope.over.lostNote(), s.warnings, s.skipped.warnings("what was spent may be higher than shown")),
		SkippedMovements:           intToI32(s.skipped.total),
		UndatedSkippedMovements:    intToI32(s.skipped.undated()),
		PossibleSwaps:              s.possibleSwaps(),
		TransfersToOthers:          s.report.toOthers.toProto(),
	}
	var total, unclassified, oneOff decimal.Decimal
	var par parSpending
	for _, r := range s.report.rows {
		rowPar := r.parRegular.plus(r.parOneOff)
		row := &apiv1.SpendingReportRow{
			Month:          timestamppb.New(r.month),
			Unclassified:   r.categoryID == "",
			CategoryId:     r.categoryID,
			Value:          spendingCents(r.value()),
			OneOffValue:    spendingCents(r.oneOff),
			Events:         int32(r.events),         // #nosec G115 -- bounded by the event count
			UnvaluedEvents: int32(r.unvaluedEvents), // #nosec G115 -- bounded by the event count
			ParEvents:      int32(rowPar.events),    // #nosec G115 -- bounded by the event count
			ParValue:       spendingCents(rowPar.value),
		}
		if c := byID[r.categoryID]; c != nil {
			row.CategoryName, row.ParentCategoryId = c.Name, c.ParentID
		}
		total, oneOff, par = total.Add(r.value()), oneOff.Add(r.oneOff), par.plus(rowPar)
		if row.Unclassified {
			unclassified = unclassified.Add(r.value())
		}
		out.Rows = append(out.Rows, row)
	}
	out.Value, out.UnclassifiedValue, out.OneOffValue = spendingCents(total), spendingCents(unclassified), spendingCents(oneOff)
	out.ParEvents, out.ParValue = int32(par.events), spendingCents(par.value) // #nosec G115 -- bounded by the event count
	return out
}

func unvaluedToProto(s spending) []*apiv1.UnvaluedSpending {
	var out []*apiv1.UnvaluedSpending
	for _, u := range s.report.unvalued {
		out = append(out, &apiv1.UnvaluedSpending{
			AssetId: u.assetID, Symbol: s.assets[u.assetID].GetSymbol(),
			Events: int32(u.events), PriceGap: u.gap, // #nosec G115 -- bounded by the event count
		})
	}
	return out
}

func burnToProto(observed observedBurn, coverage spendingCoverage, s spending, scope spendingScope) *apiv1.GetBurnResponse {
	out := &apiv1.GetBurnResponse{
		QuoteAssetId: scope.quoteAssetID, ValueDecimals: incomeValueDecimals,
		RegularSpendingSeen:        observed.seen,
		CoveredMonths:              int32(observed.covered), // #nosec G115 -- at most burnWindowMonths
		ObservedUnknownReason:      observed.reason,
		Unvalued:                   unvaluedToProto(s),
		Unread:                     coverage.unread,
		IncludesExcludedPortfolios: scope.includeExcluded,
		LostPortfolioIds:           scope.over.lost,
		Warnings: slices.Concat(scope.over.lostNote(), s.warnings, coverage.warnings, coverage.unrecorded, s.skipped.warnings(
			"they do not make a month uncovered, but what was spent, and so the observed burn, may be higher than shown")),
		SkippedMovements:        intToI32(s.skipped.total),
		UndatedSkippedMovements: intToI32(s.skipped.undated()),
		PossibleSwaps:           s.possibleSwaps(),
		TransfersToOthers:       s.report.toOthers.toProto(),
	}
	if observed.known {
		out.ObservedMonthlyValue = new(spendingCents(observed.monthly))
		out.ObservedUnclassifiedValue = new(spendingCents(observed.unclassified))
		out.ObservedUnclassifiedShare = new(observed.share.StringFixed(burnShareDecimals))
		out.ObservedParEvents = int32(observed.par.events) // #nosec G115 -- bounded by the event count
		out.ObservedParValue = new(spendingCents(observed.par.value))
		if s.swaps != nil {
			var swaps decimal.Decimal
			for _, m := range observed.months {
				if len(m.gaps) == 0 {
					swaps = swaps.Add(s.swaps[m.month].value)
				}
			}
			out.ObservedPossibleSwapValue = new(spendingCents(swaps.DivRound(decimal.NewFromInt(int64(observed.covered)), incomeValueDecimals)))
		}
	}
	out.Source = apiv1.BurnSource_BURN_SOURCE_UNKNOWN
	if observed.known {
		out.Source, out.MonthlyValue = apiv1.BurnSource_BURN_SOURCE_OBSERVED, out.ObservedMonthlyValue
	}
	for _, m := range observed.months {
		month := &apiv1.BurnMonth{
			Month: timestamppb.New(m.month), Covered: len(m.gaps) == 0, Gaps: m.gaps,
			Value: spendingCents(m.regular), UnclassifiedValue: spendingCents(m.unclassified), OneOffValue: spendingCents(m.oneOff),
			UnvaluedEvents: int32(m.unvaluedEvents), // #nosec G115 -- bounded by the event count
			ParEvents:      int32(m.par.events),     // #nosec G115 -- bounded by the event count
			ParValue:       spendingCents(m.par.value),

			SkippedMovements: intToI32(s.skipped.byMonth[m.month]),
		}
		if s.swaps != nil {
			month.PossibleSwaps = swapSumToProto(s.swaps[m.month])
		}
		out.Months = append(out.Months, month)
	}
	return out
}
