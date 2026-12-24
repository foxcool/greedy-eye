package portfolio

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/burn"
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
	scope := spendingScope{userID: user.ID, includeExcluded: req.Msg.GetIncludeExcludedPortfolios()}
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
	categories, err := h.store.ListExpenseCategories(ctx, user.ID)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(spendingReportToProto(s, scope, categories)), nil
}

// GetBurn returns the observed monthly spending and the figure set by hand,
// and says which applies: the one set by hand whenever there is one.
func (h *Handler) GetBurn(ctx context.Context, req *connect.Request[apiv1.GetBurnRequest]) (*connect.Response[apiv1.GetBurnResponse], error) {
	user, err := h.spendingCaller(ctx)
	if err != nil {
		return nil, err
	}
	scope := spendingScope{userID: user.ID, includeExcluded: req.Msg.GetIncludeExcludedPortfolios()}
	if scope.quoteAssetID, err = h.displayAsset(ctx, req.Msg.GetQuoteAssetId()); err != nil {
		return nil, err
	}

	now := time.Now()
	manual, err := h.readManualBurn(ctx, scope.quoteAssetID, now)
	if err != nil {
		return nil, err
	}
	coverage, err := h.readSpendingCoverage(ctx, scope)
	if err != nil {
		return nil, toConnectError(err)
	}
	months := burnWindow(now)
	s, err := h.readSpending(ctx, scope, months[0], monthOf(now))
	if err != nil {
		return nil, err
	}
	observed := buildObservedBurn(s.report, months, coverageGaps(months, coverage.histories, coverage.firstEvent))
	return connect.NewResponse(burnToProto(observed, manual, coverage, s, scope)), nil
}

// spendingCaller is the user whose spending is reported: always the caller. No
// field of either request names an owner or an account, so there is nothing to
// point at somebody else's, an administrator included.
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

// spendingScope is whose spending is counted and in what.
type spendingScope struct {
	userID       string
	quoteAssetID string
	// includeExcluded also counts accounts of portfolios excluded from totals.
	includeExcluded bool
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

// readSpending builds the report over [from, to).
func (h *Handler) readSpending(ctx context.Context, scope spendingScope, from, to time.Time) (spending, error) {
	own, gaps, err := h.ownerAddresses(ctx, scope.userID)
	if err != nil {
		return spending{}, err
	}
	events, err := h.allLedgerEvents(ctx, ListLedgerOpts{
		UserID: scope.userID, Outflows: true, OmitExcludedFromTotals: !scope.includeExcluded,
		ExcludeCounterparties: sortedKeys(own.own), ExecutedFrom: from, ExecutedTo: to, PageSize: maxImportBatch,
	})
	if err != nil {
		return spending{}, toConnectError(err)
	}
	skipped, err := h.readSkippedMovements(ctx, scope, own.own, from, to)
	if err != nil {
		return spending{}, err
	}
	out := spending{
		skipped:  skipped,
		assets:   map[string]*apiv1.Asset{},
		warnings: gaps.warnings("spending may include transfers between the owner's own accounts"),
	}
	if !h.swapSearchOff {
		out.swaps = map[time.Time]swapSum{}
	}
	if len(events) == 0 {
		return out, nil
	}
	if !h.swapSearchOff {
		found, err := h.searchSwaps(ctx, scope.userID, scope.quoteAssetID, own, from, to, "")
		switch {
		case err == nil:
			out.swaps = sumSwaps(found.swaps, events)
		case ctx.Err() != nil:
			return spending{}, err // nobody waits for the sums any more
		default:
			// The search is a hint beside sums it does not change, so it does
			// not take them down with it.
			h.log.Warn("search for swaps failed", "user_id", scope.userID, "error", err)
			out.swaps = nil
			out.warnings = append(out.warnings,
				"the search for swaps across chains failed, so spending that may be the owner's own transfers is not shown apart")
		}
	}
	var assetIDs []string
	for _, e := range events {
		for _, l := range e.Legs {
			assetIDs = append(assetIDs, l.AssetID)
		}
	}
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
	out.report = buildSpendingReport(events, own, prices)
	return out, nil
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
	// A listed stablecoin is real money whatever prices are held: with no rate
	// for its currency either, its spend is a gap and not a token nobody prices.
	has := func(assetID string) bool {
		_, listed := peggedTo(assets[assetID])
		return listed || prices.has(assetID)
	}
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
	warnings   []string
}

// readSpendingCoverage reads how far the transfer history of each account in
// scope goes. Only a wallet with a cursor has a history that can fall short; an
// account nothing reads is named and holds no month back, or one exchange
// account would keep the burn unknown for good. A service account holds nothing
// and is not named. Nor is a manual one, recorded by hand, unless it is in a
// portfolio excluded from totals and has no event at all: a request that
// includes that portfolio counts its money, so it must hear that the spending is
// missing.
func (h *Handler) readSpendingCoverage(ctx context.Context, scope spendingScope) (spendingCoverage, error) {
	var out spendingCoverage
	excluded, err := h.portfoliosExcludedFromTotals(ctx, scope.userID)
	if err != nil {
		return out, err
	}
	accounts, err := h.allAccountsOf(ctx, scope.userID)
	if err != nil {
		return out, err
	}
	for _, a := range accounts {
		if excluded[a.PortfolioID] && !scope.includeExcluded || a.Type == entity.AccountTypeService {
			continue
		}
		named := len(out.unread)
		switch {
		case a.Type == entity.AccountTypeManual:
			if !excluded[a.PortfolioID] {
				continue
			}
			recorded, _, err := h.store.ListLedgerEvents(ctx, ListLedgerOpts{AccountID: a.ID, PageSize: 1})
			if err != nil {
				return out, err
			}
			if len(recorded) == 0 {
				out.addUnread(a.ID, a.Name, "", "it is a manual account and nothing was ever recorded on it")
			}
		case a.Disabled():
			out.addUnread(a.ID, a.Name, "", "the account is disabled, so nothing reads its transfers")
		case a.Type != entity.AccountTypeWallet:
			out.addUnread(a.ID, a.Name, "", fmt.Sprintf("withdrawals from an account of type %s are not read", a.Type))
		default:
			if err := h.addWalletCoverage(ctx, a, &out); err != nil {
				return out, err
			}
		}
		for _, u := range out.unread[named:] {
			u.InExcludedPortfolio = excluded[a.PortfolioID]
		}
	}
	unreadable, err := h.store.ListUnreadableAccounts(ctx, scope.userID)
	if err != nil {
		return out, err
	}
	for _, u := range unreadable {
		out.addUnread(u.ID, u.Name, "", "its stored settings cannot be read, so nothing reads its transfers")
	}
	return out, nil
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
	if len(oldest) > 0 && (out.firstEvent.IsZero() || oldest[0].ExecutedAt.Before(out.firstEvent)) {
		out.firstEvent = oldest[0].ExecutedAt
	}
	return nil
}

// portfoliosExcludedFromTotals is the ids of the user's portfolios flagged so.
func (h *Handler) portfoliosExcludedFromTotals(ctx context.Context, userID string) (map[string]bool, error) {
	out := map[string]bool{}
	opts := ListPortfoliosOpts{UserID: userID, PageSize: healthAccountsPageSize}
	for {
		page, next, err := h.store.ListPortfolios(ctx, opts)
		if err != nil {
			return nil, err
		}
		for _, p := range page {
			if p.ExcludedFromTotals {
				out[p.ID] = true
			}
		}
		if next == "" {
			return out, nil
		}
		opts.PageToken = next
	}
}

// manualBurn is the figure set by hand. override is nil when none is set;
// reason says why a set one has no value in the display currency.
type manualBurn struct {
	override *burn.Override
	monthly  decimal.Decimal
	reason   string
}

// readManualBurn reads the caller's override and values it at today's rate. A
// setting that cannot be read is an error and not an absence: the caller chose a
// figure, and the observed one must not quietly take its place.
func (h *Handler) readManualBurn(ctx context.Context, quoteAssetID string, now time.Time) (manualBurn, error) {
	if h.setClient == nil {
		return manualBurn{}, nil
	}
	resp, err := h.setClient.GetSetting(ctx, connect.NewRequest(&apiv1.GetSettingRequest{Key: burn.SettingKey}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return manualBurn{}, nil
	}
	if err != nil {
		return manualBurn{}, connect.NewError(connect.CodeInternal, fmt.Errorf("read the burn setting: %w", err))
	}
	override, err := burn.ParseOverride([]byte(resp.Msg.GetSetting().GetValue()))
	if err != nil {
		return manualBurn{}, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if override == nil {
		return manualBurn{}, nil
	}

	out := manualBurn{override: override}
	currencyID, err := quoting.ResolveQuote(ctx, h.mdClient, override.Currency)
	if connect.CodeOf(err) == connect.CodeNotFound {
		out.reason = fmt.Sprintf("currency %s is not in the catalogue", override.Currency)
		return out, nil
	}
	if err != nil {
		return manualBurn{}, err
	}
	assets, err := h.assetsByID(ctx, []string{currencyID})
	if err != nil {
		return manualBurn{}, err
	}
	prices, err := h.datedPricesOf(ctx, assets, quoteAssetID, now, now)
	if err != nil {
		return manualBurn{}, err
	}
	unit, ok := prices.at(currencyID, now)
	if !ok {
		out.reason = fmt.Sprintf("%s has no current rate to the display currency", override.Currency)
		return out, nil
	}
	out.monthly = override.Monthly.Mul(unit).Round(incomeValueDecimals)
	return out, nil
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
		Warnings:                   slices.Concat(s.warnings, s.skipped.warnings("what was spent may be higher than shown")),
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

func burnToProto(observed observedBurn, manual manualBurn, coverage spendingCoverage, s spending, scope spendingScope) *apiv1.GetBurnResponse {
	out := &apiv1.GetBurnResponse{
		QuoteAssetId: scope.quoteAssetID, ValueDecimals: incomeValueDecimals,
		CoveredMonths:              int32(observed.covered), // #nosec G115 -- at most burnWindowMonths
		ObservedUnknownReason:      observed.reason,
		ManualUnknownReason:        manual.reason,
		Unvalued:                   unvaluedToProto(s),
		Unread:                     coverage.unread,
		IncludesExcludedPortfolios: scope.includeExcluded,
		Warnings: slices.Concat(s.warnings, coverage.warnings, s.skipped.warnings(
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
	if manual.override != nil {
		out.ManualAmount, out.ManualCurrency = manual.override.Monthly.String(), manual.override.Currency
		if manual.reason == "" {
			out.ManualMonthlyValue = new(spendingCents(manual.monthly))
		}
	}
	switch {
	case out.ManualMonthlyValue != nil:
		out.Source, out.MonthlyValue = apiv1.BurnSource_BURN_SOURCE_MANUAL, out.ManualMonthlyValue
	case manual.override == nil && observed.known:
		out.Source, out.MonthlyValue = apiv1.BurnSource_BURN_SOURCE_OBSERVED, out.ObservedMonthlyValue
	default:
		out.Source = apiv1.BurnSource_BURN_SOURCE_UNKNOWN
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
