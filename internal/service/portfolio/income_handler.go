package portfolio

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/foxcool/greedy-eye/internal/quoting"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// incomeValueDecimals scales report values, as resultDecimals scales a
	// portfolio total: cents of the display currency.
	incomeValueDecimals = 2

	// incomePriceWindow is how far from an event a price may lie and still
	// stand for the event's date. Daily prices miss weekends and holidays; a
	// price further off than this describes another market.
	incomePriceWindow = 3 * 24 * time.Hour

	// incomeRateLookback is how old the last rate before an event may be and
	// still be taken as the rate in force.
	incomeRateLookback = pricefresh.MarketPause

	// cbrSource is the price source of central bank rates.
	cbrSource = "cbr"

	historyPageSize = 1000
)

// GetIncomeReport sums the income events of one portfolio, of one account or, with
// neither named, of what the caller counts in their runway over a period, valued
// in the display currency at each event's date. The sums are
// buildIncomeReport's; this gathers its inputs and serves its output.
func (h *Handler) GetIncomeReport(ctx context.Context, req *connect.Request[apiv1.GetIncomeReportRequest]) (*connect.Response[apiv1.GetIncomeReportResponse], error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	// Scoped by the ownership check of the named portfolio or account below,
	// not by the caller's id: that check lets an admin read one they do not
	// own, as ListHoldings does, and a user filter on top would answer empty.
	opts := ListLedgerOpts{Kind: entity.LedgerKindIncome, PageSize: maxImportBatch}
	var (
		over counted
		err  error
	)
	switch portfolioID, accountID := req.Msg.GetPortfolioId(), req.Msg.GetAccountId(); {
	case portfolioID != "" && accountID != "":
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio_id and account_id exclude each other"))
	case portfolioID != "":
		over, err = h.countedOne(ctx, portfolioID)
	case accountID != "":
		// Whatever portfolio it is in: one part, narrowed to the account.
		over = counted{one: true, parts: []countedPart{{}}}
		_, err = h.ownedAccount(ctx, accountID)
		opts.AccountID = accountID
	case req.Msg.PortfolioId != nil || req.Msg.AccountId != nil:
		// An id that got lost on the way is not a request for everything.
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio_id or account_id is empty: leave both out for everything in the runway"))
	default:
		over, err = h.countedFor(ctx, user.ID, inRunway, req.Msg.GetIncludeExcludedPortfolios())
	}
	if err != nil {
		return nil, err
	}

	if req.Msg.From == nil || req.Msg.To == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("from and to are required"))
	}
	opts.PayerAssetID = req.Msg.GetAssetId()
	opts.ExecutedFrom, opts.ExecutedTo = req.Msg.From.AsTime(), req.Msg.To.AsTime()
	if !opts.ExecutedFrom.Before(opts.ExecutedTo) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("from must be before to"))
	}

	display, err := h.displayAsset(ctx, req.Msg.GetQuoteAssetId())
	if err != nil {
		return nil, err
	}
	var events []*entity.LedgerEvent
	var unresolved []*apiv1.UnresolvedPayer
	for _, part := range over.parts {
		if opts.AccountID == "" {
			opts.In = &part.set
		}
		of, err := h.allLedgerEvents(ctx, opts)
		if err != nil {
			return nil, toConnectError(err)
		}
		events = append(events, of...)
		payers := h.unresolvedPayersOf(of)
		if part.foreign {
			payers = unresolvedPayersForGuest(payers)
		}
		unresolved = append(unresolved, payers...)
	}

	var legIDs, payerIDs []string
	for _, e := range events {
		for _, l := range e.Legs {
			legIDs = append(legIDs, l.AssetID)
		}
		if e.PayerAssetID != "" {
			payerIDs = append(payerIDs, e.PayerAssetID)
		}
	}
	assets, err := h.assetsByID(ctx, legIDs)
	if err != nil {
		return nil, err
	}
	// Apart from assets: what is in there gets priced, and a payer is not
	// what an event moved.
	payers, err := h.assetsByID(ctx, payerIDs)
	if err != nil {
		return nil, err
	}
	first, last := eventSpan(events)
	prices, err := h.datedPricesOf(ctx, assets, display, first, last)
	if err != nil {
		return nil, err
	}
	report := buildIncomeReport(events, prices.at)
	out := incomeReportToProto(report, assets, payers, display.id)
	out.UnresolvedPayers = unresolved
	if !over.one {
		out.IncludesExcludedPortfolios = req.Msg.GetIncludeExcludedPortfolios()
		out.LostPortfolioIds, out.Portfolios = over.lost, over.toProto()
	}
	return connect.NewResponse(out), nil
}

// unresolvedPayersOf counts the events whose paying paper the catalogue lacks.
func (h *Handler) unresolvedPayersOf(events []*entity.LedgerEvent) []*apiv1.UnresolvedPayer {
	unresolved := unresolvedPayers{}
	for _, e := range events {
		if e.PayerAssetID != "" {
			continue
		}
		ref, err := h.recordedPayerRef(e)
		if err != nil {
			h.log.Warn("income event payer not readable", "event_id", e.ID, "error", err)
		} else if ref != (payerRef{}) {
			unresolved[ref]++
		}
	}
	return unresolved.toProto()
}

// displayCurrency is the asset a report is valued in, and whether it is the
// dollar, which has nothing to be converted through.
type displayCurrency struct {
	id     string
	dollar bool
}

// displayAsset is the asset a report is valued in: the requested one (an id or a
// symbol), or the caller's display currency when none is named.
func (h *Handler) displayAsset(ctx context.Context, requested string) (displayCurrency, error) {
	if requested == "" {
		requested = pricefresh.PolicyFrom(ctx, h.setClient, h.log).QuoteAsset()
	}
	resp, err := h.mdClient.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: requested}))
	if err != nil {
		return displayCurrency{}, err
	}
	isDollar := resp.Msg.GetType() == apiv1.AssetType_ASSET_TYPE_FOREX && resp.Msg.GetSymbol() == dollarSymbol
	return displayCurrency{id: resp.Msg.GetId(), dollar: isDollar}, nil
}

// allLedgerEvents reads every event opts selects, across pages.
func (h *Handler) allLedgerEvents(ctx context.Context, opts ListLedgerOpts) ([]*entity.LedgerEvent, error) {
	var events []*entity.LedgerEvent
	for {
		page, next, err := h.store.ListLedgerEvents(ctx, opts)
		if err != nil {
			return nil, err
		}
		events = append(events, page...)
		if next == "" {
			return events, nil
		}
		opts.PageToken = next
	}
}

// assetsByID loads each named asset once, for its type and symbol.
func (h *Handler) assetsByID(ctx context.Context, ids []string) (map[string]*apiv1.Asset, error) {
	assets := map[string]*apiv1.Asset{}
	for _, id := range ids {
		if _, seen := assets[id]; seen {
			continue
		}
		resp, err := h.mdClient.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: id}))
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("get asset %s: %w", id, err))
		}
		assets[id] = resp.Msg
	}
	return assets, nil
}

// datedPrice is one unit price of an asset in the display currency.
type datedPrice struct {
	at   time.Time
	unit decimal.Decimal
}

// eventSpan is when the earliest and the latest of the events happened.
func eventSpan(events []*entity.LedgerEvent) (first, last time.Time) {
	for i, e := range events {
		if i == 0 {
			first, last = e.ExecutedAt, e.ExecutedAt
			continue
		}
		first, last = minTime(first, e.ExecutedAt), maxTime(last, e.ExecutedAt)
	}
	return first, last
}

// dollarSymbol is the currency sources quote most assets in and every stored
// central bank rate is in.
const dollarSymbol = "USD"

// datedPrices is the stored prices of some assets over a period, and the rule for
// which of them stands for a date.
type datedPrices struct {
	quoteAssetID string
	assets       map[string]*apiv1.Asset
	series       map[string][]datedPrice // in the display currency
	// inDollars is the prices in dollars and dollar the rate of the dollar in the
	// display currency. Both are empty when that is the dollar itself.
	inDollars map[string][]datedPrice
	dollar    []datedPrice
}

// datedPricesOf reads the prices that can stand for a date in [first, last]: those
// in the display currency and, when it is another one, those in dollars with the
// dollar's rate. The reads go by asset, however many events there are.
//
// shortcut: the dollar is the only currency crossed through, so an asset quoted
// in neither it nor the display currency has no price here. Upgrade when such
// assets are spent or paid as income.
func (h *Handler) datedPricesOf(ctx context.Context, assets map[string]*apiv1.Asset, display displayCurrency, first, last time.Time) (datedPrices, error) {
	quoteAssetID := display.id
	out := datedPrices{quoteAssetID: quoteAssetID, assets: assets, series: map[string][]datedPrice{}, inDollars: map[string][]datedPrice{}}
	if len(assets) == 0 {
		return out, nil
	}
	var (
		dollarID string // stays empty when nothing is to be converted
		err      error
	)
	if !display.dollar {
		dollarID, err = quoting.ResolveQuote(ctx, h.mdClient, dollarSymbol)
		if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return datedPrices{}, err
		}
	}
	crossed := dollarID != "" && dollarID != quoteAssetID // a catalogue without the dollar has no price in it
	if crossed {
		if out.dollar, err = h.currencySeries(ctx, dollarID, quoteAssetID, first, last); err != nil {
			return datedPrices{}, err
		}
	}
	for assetID, asset := range assets {
		if assetID == quoteAssetID {
			continue
		}
		if out.series[assetID], err = h.assetSeries(ctx, asset, assetID, quoteAssetID, first, last); err != nil {
			return datedPrices{}, err
		}
		if !crossed || assetID == dollarID {
			continue
		}
		if out.inDollars[assetID], err = h.assetSeries(ctx, asset, assetID, dollarID, first, last); err != nil {
			return datedPrices{}, err
		}
	}
	return out, nil
}

// assetSeries reads the prices of the asset in the base that can stand for a date
// in [first, last].
func (h *Handler) assetSeries(ctx context.Context, asset *apiv1.Asset, assetID, baseID string, first, last time.Time) ([]datedPrice, error) {
	if asset.Type == apiv1.AssetType_ASSET_TYPE_FOREX {
		return h.currencySeries(ctx, assetID, baseID, first, last)
	}
	return h.priceSeries(ctx, assetID, baseID, "", first.Add(-incomePriceWindow), last.Add(incomePriceWindow))
}

// currencySeries reads the central bank's rates of a currency in the base, by the
// inverse pair when it holds no other.
func (h *Handler) currencySeries(ctx context.Context, assetID, baseID string, first, last time.Time) ([]datedPrice, error) {
	from, to := first.Add(-incomeRateLookback), last.Add(time.Second)
	rates, err := h.priceSeries(ctx, assetID, baseID, cbrSource, from, to)
	if err != nil || len(rates) > 0 {
		return rates, err
	}
	return h.inverseSeries(ctx, assetID, baseID, from, to)
}

// at decides which price stands for a date.
//
// A currency is valued at the central bank rate in force on that date: the
// last rate set at or before it, the way an accountant would, if it is no older
// than incomeRateLookback. Anything else takes the price nearest the date
// within incomePriceWindow, whatever source wrote it. With no such price in the
// display currency the one in dollars stands, at the dollar's rate in force on
// the date; without that rate there is no price. The display currency is worth
// one of itself.
func (p datedPrices) at(assetID string, at time.Time) (decimal.Decimal, bool) {
	if assetID == p.quoteAssetID {
		return decimal.NewFromInt(1), true
	}
	if unit, ok := p.pick(assetID, p.series[assetID], at); ok {
		return unit, true
	}
	rate, ok := rateInForce(p.dollar, at)
	if !ok {
		return decimal.Zero, false
	}
	unit, ok := p.pick(assetID, p.inDollars[assetID], at)
	return unit.Mul(rate), ok
}

// pick is the price of the series that stands for a date, by the asset's type.
func (p datedPrices) pick(assetID string, prices []datedPrice, at time.Time) (decimal.Decimal, bool) {
	if asset := p.assets[assetID]; asset != nil && asset.Type == apiv1.AssetType_ASSET_TYPE_FOREX {
		return rateInForce(prices, at)
	}
	return nearestPrice(prices, at, incomePriceWindow)
}

// has reports whether the asset has any price in the period. One in dollars is
// enough, whether or not the dollar has a rate: what is missing then is the rate.
func (p datedPrices) has(assetID string) bool {
	return assetID == p.quoteAssetID || len(p.series[assetID]) > 0 || len(p.inDollars[assetID]) > 0
}

// rateInForce is the last price set at or before at, unless it is older than
// incomeRateLookback (see there). Prices are sorted by time.
func rateInForce(prices []datedPrice, at time.Time) (decimal.Decimal, bool) {
	i, _ := slices.BinarySearchFunc(prices, at, func(p datedPrice, t time.Time) int {
		if p.at.After(t) {
			return 1
		}
		return -1
	})
	if i == 0 {
		return decimal.Zero, false
	}
	p := prices[i-1]
	if at.Sub(p.at) > incomeRateLookback {
		return decimal.Zero, false
	}
	return p.unit, true
}

// nearestPrice is the price closest to at within window. prices are sorted by time.
func nearestPrice(prices []datedPrice, at time.Time, window time.Duration) (decimal.Decimal, bool) {
	best, found := time.Duration(0), false
	var unit decimal.Decimal
	for _, p := range prices {
		d := p.at.Sub(at).Abs()
		if d > window || (found && d >= best) {
			continue
		}
		best, unit, found = d, p.unit, true
	}
	return unit, found
}

// priceSeries reads the asset's price history in the base over [from, to),
// sorted by time; source empty means any.
func (h *Handler) priceSeries(ctx context.Context, assetID, baseID, source string, from, to time.Time) ([]datedPrice, error) {
	req := &apiv1.ListPriceHistoryRequest{
		AssetId: assetID, BaseAssetId: baseID,
		To: timestamppb.New(to),
	}
	if !from.IsZero() {
		req.From = timestamppb.New(from)
	}
	pageSize := int32(historyPageSize)
	req.PageSize = &pageSize
	if source != "" {
		req.SourceId = &source
	}
	var out []datedPrice
	for {
		resp, err := h.mdClient.ListPriceHistory(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("price history of %s: %w", assetID, err))
		}
		for _, p := range resp.Msg.Prices {
			last, err := decimal.NewFromString(p.Last)
			if err != nil || !last.IsPositive() {
				continue // a malformed or zero price is no price
			}
			out = append(out, datedPrice{at: p.Timestamp.AsTime(), unit: last.Shift(-int32(p.Decimals))}) // #nosec G115 -- decimals are small
		}
		if resp.Msg.NextPageToken == "" {
			break
		}
		req.PageToken = &resp.Msg.NextPageToken
	}
	slices.SortFunc(out, func(a, b datedPrice) int { return a.at.Compare(b.at) })
	return out, nil
}

// inverseSeries prices a currency through the central bank's rate of the
// display currency in it: RUB in USD is one over USD in RUB.
func (h *Handler) inverseSeries(ctx context.Context, assetID, quoteAssetID string, from, to time.Time) ([]datedPrice, error) {
	inverse, err := h.priceSeries(ctx, quoteAssetID, assetID, cbrSource, from, to)
	if err != nil {
		return nil, err
	}
	for i := range inverse {
		inverse[i].unit = decimal.NewFromInt(1).DivRound(inverse[i].unit, 16)
	}
	return inverse, nil
}

func incomeReportToProto(r incomeReport, assets, payers map[string]*apiv1.Asset, quoteAssetID string) *apiv1.GetIncomeReportResponse {
	symbol := func(id string) string {
		if a := assets[id]; a != nil {
			return a.GetSymbol()
		}
		return ""
	}
	payerSymbol := func(id string) string {
		if a := payers[id]; a != nil {
			return a.GetSymbol()
		}
		return ""
	}
	// Values are rounded to cents once, per row, and everything above a row is
	// added up from those cents: a net that is not gross minus tax, or a total
	// that is not the sum of its rows, is a number disagreeing with its parts.
	cents := func(d decimal.Decimal) decimal.Decimal { return d.Shift(incomeValueDecimals).Round(0) }
	var grossTotal, taxTotal decimal.Decimal

	out := &apiv1.GetIncomeReportResponse{QuoteAssetId: quoteAssetID, ValueDecimals: incomeValueDecimals}
	for _, row := range r.rows {
		amount := func(d decimal.Decimal) string { return d.Shift(entity.DecI32(row.decimals)).Round(0).String() }
		gross, tax := cents(row.grossValue), cents(row.taxValue)
		grossTotal, taxTotal = grossTotal.Add(gross), taxTotal.Add(tax)
		out.Rows = append(out.Rows, &apiv1.IncomeReportRow{
			Month:          timestamppb.New(row.month),
			IncomeKind:     incomeKindToProto[row.kind],
			AssetId:        row.assetID,
			Symbol:         symbol(row.assetID),
			GrossAmount:    amount(row.gross),
			TaxAmount:      amount(row.tax),
			NetAmount:      amount(row.net()),
			Decimals:       row.decimals,
			GrossValue:     gross.String(),
			TaxValue:       tax.String(),
			NetValue:       gross.Sub(tax).String(),
			UnvaluedEvents: int32(row.unvaluedEvents), // #nosec G115 -- bounded by the event count
			PayerAssetId:   row.payerID,
			PayerSymbol:    payerSymbol(row.payerID),
		})
	}
	out.GrossValue, out.TaxValue, out.NetValue = grossTotal.String(), taxTotal.String(), grossTotal.Sub(taxTotal).String()
	for _, u := range r.unvalued {
		out.Unvalued = append(out.Unvalued, &apiv1.UnvaluedIncome{
			EventId: u.eventID, ExecutedAt: timestamppb.New(u.executedAt),
			AssetId: u.assetID, Symbol: symbol(u.assetID),
		})
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
