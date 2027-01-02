package marketdata

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Publishers of bond yields, by provider slug.
const (
	bondBroker   = "tinvest"
	bondExchange = "moex"
)

// bondReadTimeout bounds a shared read of bonds: the broker takes the universe
// and a few batches of yields, each up to its own 30-second limit.
const bondReadTimeout = 2*time.Minute + 30*time.Second

const (
	unreadable = "the publisher could not be read right now"
	turnedOff  = "turned off in this instance's settings"
	notReadYet = "not read yet: the publisher is slow to answer and is still being read, ask again in a minute"
)

// BondYieldReader is implemented by price providers that also state what bonds
// yield.
type BondYieldReader interface {
	BondYields(ctx context.Context) ([]entity.BondYield, error)
}

// BondTermReader is implemented by an exchange that states what each bond's
// yield is calculated to, by its ticker. A bond it does not settle is absent.
type BondTermReader interface {
	BondTerms(ctx context.Context, tickers []string) (map[string]entity.BondTerms, error)
}

// treasurySeries are the constant maturities listed. Like macroSeries, but not
// among them: GetMacroRates returns all of its own by default.
var treasurySeries = []struct {
	macroSeriesDef
	name string
	days int
}{
	{fredSeries("DGS3MO"), "US Treasury, 3 months", 91},
	{fredSeries("DGS1"), "US Treasury, 1 year", 365},
	{fredSeries("DGS2"), "US Treasury, 2 years", 730},
	{fredSeries("DGS5"), "US Treasury, 5 years", 1826},
	{fredSeries("DGS10"), "US Treasury, 10 years", 3652},
	{fredSeries("DGS30"), "US Treasury, 30 years", 10957},
}

func fredSeries(id string) macroSeriesDef {
	return macroSeriesDef{id: id, provider: "fred", ref: id, missingReason: macroSeries[0].missingReason}
}

var (
	keyRateSeries = macroSeries[1]
	ruoniaSeries  = macroSeriesDef{"ruonia", "cbr", "ruonia", macroSeries[1].missingReason}
)

// yieldPublishers are the readers this answer may use, by provider slug.
type yieldPublishers struct {
	macro  map[string]MacroReader
	prices map[string][]PriceProvider
}

// yieldPublishersFor resolves the instance's own publishers, those unattended
// work uses, and then the caller's. Rates are public figures shown to every
// signed-in user, so one user's view does not depend on having an account; what
// the accounts hold never leaves the adapters.
//
// The caller's price providers stand behind the instance's and are asked when
// those fail: the instance always has the keyless exchange, which cannot be read
// without the root certificate an account carries.
func (h *Handler) yieldPublishersFor(ctx context.Context) (yieldPublishers, error) {
	out := yieldPublishers{macro: map[string]MacroReader{}, prices: map[string][]PriceProvider{}}
	users := []string{""}
	if caller := callerOf(ctx); caller != "" {
		users = append(users, caller)
	}
	for _, id := range users {
		if h.macroSource != nil {
			readers, err := h.macroSource.MacroReadersFor(ctx, id)
			if err != nil {
				return out, err
			}
			for slug, reader := range readers {
				if _, held := out.macro[slug]; !held {
					out.macro[slug] = reader
				}
			}
		}
		if h.providerSource != nil {
			providers, err := h.providerSource.PriceProvidersFor(ctx, id)
			if err != nil {
				return out, err
			}
			for _, slug := range []string{bondBroker, bondExchange} {
				for _, p := range providers[slug] {
					// The operator's accounts are the instance's too.
					if !slices.Contains(out.prices[slug], p) {
						out.prices[slug] = append(out.prices[slug], p)
					}
				}
			}
		}
	}
	return out, nil
}

// refreshed is what one read of a source came to.
type refreshed[T any] struct {
	entry cachedRead[T]
	// known is false when there is nothing to serve, for reason.
	known  bool
	reason string
	// failed: the latest read that ended did not succeed. underWay: one goes on, and
	// this caller has its answer without it.
	failed, underWay bool
}

// refresh serves key from the cache or re-reads it, waiting for the read as long as
// ctx lasts. A nil fetch means the publisher cannot be asked, for missingReason.
//
// A publisher that is off gives nothing, not even what is in memory: that may have
// been read for GetMacroRates, which the switch does not concern.
func refresh[T any](ctx context.Context, h *Handler, cache *readCache[T], source, key, missingReason string,
	fetch func(context.Context) (T, error),
) refreshed[T] {
	if h.yields.cfg.isOff(source) {
		return refreshed[T]{reason: turnedOff}
	}
	entry, known, fresh := cache.get(key)
	out := refreshed[T]{entry: entry, known: known, reason: missingReason, failed: !fresh}
	if fresh || fetch == nil {
		return out
	}
	read, err := cache.read(ctx, key, callerOf(ctx), func(ctx context.Context) (T, error) {
		value, err := fetch(ctx)
		if err != nil {
			// Logged here: the callers may have stopped waiting for it.
			h.warnRead("yield source refresh failed", err, "source", source, "key", key, "in_memory", known)
		}
		return value, err
	})
	switch {
	case err == nil:
		// An old entry is what those get who did not start the read.
		return refreshed[T]{entry: read, known: true, underWay: read.expired || !cache.withinTTL(read)}
	case errors.Is(err, errUnderWay):
		out.underWay, out.failed, out.reason = true, cache.failing(key, callerOf(ctx)), notReadYet
	default:
		out.underWay, out.reason = cache.reading(key), readFailure(source, err)
	}
	return out
}

// note adds a read to the status of its source. One status may cover several reads:
// it is available when any of them has something to serve, and its refresh failed
// when any of them did.
func note[T any](h *Handler, status *apiv1.YieldSource, r refreshed[T]) {
	if h.yields.cfg.isOff(status.Source) {
		turnOff(status)
		return
	}
	status.RefreshFailed = status.RefreshFailed || r.failed
	switch {
	case r.known:
		status.Available, status.UnavailableReason = true, nil
		if status.ReadAt == nil || r.entry.readAt.Before(status.ReadAt.AsTime()) {
			status.ReadAt = timestamppb.New(r.entry.readAt)
		}
	case !status.Available:
		status.UnavailableReason = &r.reason
	}
}

// noteUnread names a kind of which the source is still being read. The name is what
// tells a client to ask again, so it is set with nothing to show as well.
func noteUnread(status *apiv1.YieldSource, kind entity.YieldKind) {
	if k := yieldKindToProto[kind]; !slices.Contains(status.UnreadKinds, k) {
		status.UnreadKinds = append(status.UnreadKinds, k)
	}
}

// turnOff marks a source nobody asked.
func turnOff(status *apiv1.YieldSource) {
	reason := turnedOff
	status.TurnedOff, status.UnavailableReason = true, &reason
}

// readFailure names a failure a person can act on; the rest is in the log.
func readFailure(source string, err error) string {
	var untrusted *tls.CertificateVerificationError
	if errors.As(err, &untrusted) {
		return "its certificate is signed by an authority this instance does not trust: " +
			"put the root certificate in root_ca on an account with provider \"" + source + "\""
	}
	return unreadable
}

// readSeries reads macro series of one publisher, by series id, all at once: a series
// that hangs must not keep the others from this answer. kind is what the publisher is
// named unread by, also for a series that is only a base of premiums.
func (h *Handler) readSeries(ctx context.Context, readers map[string]MacroReader, defs []macroSeriesDef, kind entity.YieldKind) (map[string]cachedRead[entity.MacroObservation], *apiv1.YieldSource) {
	ctx, cancel := context.WithTimeout(ctx, yieldPatience)
	defer cancel()
	reads := make([]refreshed[entity.MacroObservation], len(defs))
	var wg sync.WaitGroup
	for i, def := range defs {
		var fetch func(context.Context) (entity.MacroObservation, error)
		if reader, ok := readers[def.provider]; ok {
			fetch = func(ctx context.Context) (entity.MacroObservation, error) { return reader.Latest(ctx, def.ref) }
		}
		wg.Go(func() { reads[i] = refresh(ctx, h, h.macro, def.provider, def.id, def.missingReason, fetch) })
	}
	wg.Wait()

	status := &apiv1.YieldSource{Source: defs[0].provider}
	out := map[string]cachedRead[entity.MacroObservation]{}
	for i, def := range defs {
		note(h, status, reads[i])
		switch {
		case reads[i].known:
			out[def.id] = reads[i].entry
		case reads[i].underWay:
			noteUnread(status, kind)
		}
	}
	return out, status
}

// bondReading is the listed bonds with what read them.
type bondReading struct {
	bonds   []sourcedBond
	sources []*apiv1.YieldSource
}

type sourcedBond struct {
	entity.BondYield
	source string
	readAt time.Time
	// termsUnconfirmed is set by withTerms.
	termsUnconfirmed bool
}

// exchangeTerms is the exchange's answer about the bonds it was asked about. One
// asked about and absent from terms is one the exchange does not settle.
type exchangeTerms struct {
	asked map[string]bool
	terms map[string]entity.BondTerms
}

// readBonds reads OFZ and corporate bonds from the broker. The exchange gives
// the OFZ when the broker has no current answer, and the yield of single OFZ the
// broker states none for. Corporate bonds have no second source: the exchange
// does not rate risk.
//
// The exchange is not asked in the place of a broker that is merely slow: that would
// be a request more whenever it is.
func (h *Handler) readBonds(ctx context.Context, publishers yieldPublishers, corporates bool) bondReading {
	broker := &apiv1.YieldSource{Source: bondBroker}
	exchange := &apiv1.YieldSource{Source: bondExchange}
	out := bondReading{sources: []*apiv1.YieldSource{broker}}

	wait, cancel := context.WithTimeout(ctx, brokerPatience)
	defer cancel()
	fromBroker := refresh(wait, h, h.yields.bonds, bondBroker, bondBroker,
		"no T-Invest account: add a broker account with provider \"tinvest\", its token and root_ca",
		firstAnswer(publishers.prices[bondBroker], BondYieldReader.BondYields))
	note(h, broker, fromBroker)
	if fromBroker.underWay && !fromBroker.known {
		noteUnread(broker, entity.YieldKindOFZ)
		if corporates {
			noteUnread(broker, entity.YieldKindCorporate)
		}
	}
	brokerBonds := fromBroker.entry
	ofz := sourced(kindOnly(brokerBonds.value, entity.YieldKindOFZ), bondBroker, brokerBonds.readAt)
	corporate := sourced(kindOnly(brokerBonds.value, entity.YieldKindCorporate), bondBroker, brokerBonds.readAt)

	// Both reads of the exchange share one patience.
	wait, cancel = context.WithTimeout(ctx, yieldPatience)
	defer cancel()
	_, inMemory, _ := h.yields.bonds.get(bondExchange)
	firstRead := fromBroker.underWay && !fromBroker.known && !fromBroker.failed
	noYield := func(b sourcedBond) bool { return b.Yield == nil }
	if (len(ofz) == 0 || broker.RefreshFailed || slices.ContainsFunc(ofz, noYield)) && (!firstRead || inMemory) {
		out.sources = append(out.sources, exchange)
		fromExchange := refresh(wait, h, h.yields.bonds, bondExchange, bondExchange, unreadable,
			firstAnswer(publishers.prices[bondExchange], BondYieldReader.BondYields))
		note(h, exchange, fromExchange)
		if fromExchange.underWay && !fromExchange.known {
			noteUnread(exchange, entity.YieldKindOFZ)
		}
		if read := fromExchange.entry; fromExchange.known {
			second := sourced(read.value, bondExchange, read.readAt)
			// Of two last known answers the later one is better.
			if len(ofz) == 0 || broker.RefreshFailed && read.readAt.After(brokerBonds.readAt) {
				ofz = second
			} else {
				fillYields(ofz, second)
			}
		}
	}
	out.bonds = ofz
	if !corporates || len(corporate) == 0 {
		return out
	}
	if !slices.Contains(out.sources, exchange) {
		out.sources = append(out.sources, exchange)
	}
	return bondReading{append(out.bonds, h.withTerms(wait, corporate, publishers, exchange)...), out.sources}
}

// withTerms gives corporate bonds the date the exchange states their yield is
// calculated to, and drops those whose nominal is indexed.
//
// Only the exchange knows of an indexed nominal and of every offer. A bond it has
// not settled within the TTL therefore loses the broker's date, which is only the
// maturity assumed, and with it the term and the premium. An old date goes too:
// the offer may have passed since. The type of a bond does not change, so the
// last answer about that counts however old. Once a newer answer leaves the bond
// out, its type is unknown again and it is listed as unconfirmed.
func (h *Handler) withTerms(ctx context.Context, bonds []sourcedBond, publishers yieldPublishers, exchange *apiv1.YieldSource) []sourcedBond {
	asked := make(map[string]bool, len(bonds))
	for _, b := range bonds {
		asked[b.ID] = true
	}
	// Bonds appear between two reads, and an answer that was never asked about
	// one says nothing of it, however fresh.
	cached, known, _ := h.yields.terms.get(bondExchange)
	if known && slices.ContainsFunc(bonds, func(b sourcedBond) bool { return !cached.value.asked[b.ID] }) {
		h.yields.terms.expire(bondExchange)
	}
	tickers := slices.Sorted(maps.Keys(asked))
	confirmed := refresh(ctx, h, h.yields.terms, bondExchange, bondExchange, unreadable,
		firstAnswer(publishers.prices[bondExchange], func(r BondTermReader, ctx context.Context) (exchangeTerms, error) {
			terms, err := r.BondTerms(ctx, tickers)
			return exchangeTerms{asked, terms}, err
		}))
	note(h, exchange, confirmed)
	read := confirmed.entry
	current := h.yields.terms.withinTTL(read)
	// Old terms confirm as little as none, and so do those of other bonds.
	unasked := func(b sourcedBond) bool { return !read.value.asked[b.ID] }
	if confirmed.underWay && (!current || slices.ContainsFunc(bonds, unasked)) {
		noteUnread(exchange, entity.YieldKindCorporate)
	}

	var out []sourcedBond
	for _, b := range bonds {
		t := read.value.terms[b.ID]
		if t.Indexed {
			continue
		}
		b.Amortizing = b.Amortizing || t.Amortizing
		b.YieldTo, b.Offer = time.Time{}, time.Time{}
		b.termsUnconfirmed = !current || t.YieldTo.IsZero()
		if !b.termsUnconfirmed {
			b.YieldTo = t.YieldTo
			if t.Offer {
				b.Offer = t.YieldTo
			}
		}
		out = append(out, b)
	}
	return out
}

func sourced(bonds []entity.BondYield, source string, readAt time.Time) []sourcedBond {
	out := make([]sourcedBond, len(bonds))
	for i, b := range bonds {
		out[i] = sourcedBond{BondYield: b, source: source, readAt: readAt}
	}
	return out
}

// fillYields replaces each bond that has no yield by the same one of second,
// when that has it.
func fillYields(bonds, second []sourcedBond) {
	for i, b := range bonds {
		if b.Yield != nil {
			continue
		}
		if j := slices.IndexFunc(second, func(s sourcedBond) bool { return s.ID == b.ID && s.Yield != nil }); j >= 0 {
			bonds[i] = second[j]
		}
	}
}

func kindOnly(bonds []entity.BondYield, kind entity.YieldKind) []entity.BondYield {
	var out []entity.BondYield
	for _, b := range bonds {
		if b.Kind == kind {
			out = append(out, b)
		}
	}
	return out
}

// firstAnswer returns a read that asks each provider able to answer in turn until
// one does, or nil when none is able.
func firstAnswer[R, T any](providers []PriceProvider, ask func(R, context.Context) (T, error)) func(context.Context) (T, error) {
	var readers []R
	for _, p := range providers {
		if r, ok := p.(R); ok {
			readers = append(readers, r)
		}
	}
	if len(readers) == 0 {
		return nil
	}
	return func(ctx context.Context) (answer T, err error) {
		var errs []error
		for _, r := range readers {
			if answer, err = ask(r, ctx); err == nil {
				return answer, nil
			}
			errs = append(errs, err)
		}
		return answer, errors.Join(errs...)
	}
}

// term is the days from today to the day the yield runs to; ok is false when
// that day is not known.
func (b sourcedBond) term(today time.Time) (days int, ok bool) {
	if b.YieldTo.IsZero() {
		return 0, false
	}
	return daysBetween(today, b.YieldTo), true
}

func daysBetween(from, to time.Time) int {
	day := func(t time.Time) time.Time {
		y, m, d := t.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	return int(day(to).Sub(day(from)).Hours() / 24)
}

// ofzCurve is the rouble risk-free curve: every listed OFZ with a yield.
func ofzCurve(bonds []sourcedBond, today time.Time) []curvePoint {
	var out []curvePoint
	for _, b := range bonds {
		if days, ok := b.term(today); ok && days > 0 && b.Kind == entity.YieldKindOFZ && b.Yield != nil {
			out = append(out, curvePoint{days, *b.Yield})
		}
	}
	return out
}

// bondRates lists one kind of bond by term, those of unknown term by maturity.
func bondRates(bonds []sourcedBond, kind entity.YieldKind, today time.Time, base riskFree, highPremium decimal.Decimal) []*apiv1.YieldRate {
	ends := func(b sourcedBond) time.Time {
		if b.YieldTo.IsZero() {
			return b.Maturity
		}
		return b.YieldTo
	}
	var listed []sourcedBond
	for _, b := range bonds {
		if b.Kind == kind && daysBetween(today, ends(b)) > 0 {
			listed = append(listed, b)
		}
	}
	slices.SortFunc(listed, func(a, b sourcedBond) int {
		return cmp.Or(ends(a).Compare(ends(b)), cmp.Compare(a.ID, b.ID))
	})
	out := make([]*apiv1.YieldRate, 0, len(listed))
	for _, b := range listed {
		out = append(out, bondToProto(b, today, base, highPremium))
	}
	return out
}

func bondToProto(b sourcedBond, today time.Time, base riskFree, highPremium decimal.Decimal) *apiv1.YieldRate {
	details := &apiv1.Bond{
		Isin:         nonEmpty(b.ISIN),
		YieldToDate:  dateString(b.YieldTo),
		MaturityDate: dateString(b.Maturity),
		OfferDate:    dateString(b.Offer),
		CallDate:     dateString(b.Call),
		Amortizing:   b.Amortizing,

		TermsUnconfirmed: b.termsUnconfirmed,
	}
	rate := &apiv1.YieldRate{
		Id: b.ID, Kind: yieldKindToProto[b.Kind], Source: b.source, Name: b.Name,
		Currency: nonEmpty(b.Currency), Rate: decimalString(b.Yield), ReadAt: timestamppb.New(b.readAt),
		ObservationDate: dateString(b.ObservedAt),
		Details:         &apiv1.YieldRate_Bond{Bond: details},
	}
	days, ok := b.term(today)
	if !ok {
		return rate
	}
	details.TermDays = termDays(days)
	if b.Amortizing {
		return rate
	}
	riskFreeRate, basis := base.forTerm(b.Currency, days)
	rate.Premium = premium(b.Yield, riskFreeRate, basis)
	if rate.Premium != nil && b.Kind == entity.YieldKindCorporate && b.Currency == "RUB" {
		high := b.Yield.Sub(*riskFreeRate).GreaterThan(highPremium)
		details.HighPremium = &high
	}
	return rate
}

// treasuryRates lists the Treasury rates that were read, shortest first.
func treasuryRates(read map[string]cachedRead[entity.MacroObservation], base riskFree) []*apiv1.YieldRate {
	var out []*apiv1.YieldRate
	for _, s := range treasurySeries {
		if obs, ok := read[s.id]; ok {
			r := seriesRate(s.macroSeriesDef, obs, entity.YieldKindTreasury, s.name, "USD")
			r.Details = &apiv1.YieldRate_Bond{Bond: &apiv1.Bond{TermDays: termDays(s.days)}}
			riskFreeRate, basis := base.forTerm("USD", s.days)
			r.Premium = premium(&obs.value.Value, riskFreeRate, basis)
			out = append(out, r)
		}
	}
	return out
}

// moneyMarketRates lists RUONIA against the key rate: both are overnight.
func moneyMarketRates(read map[string]cachedRead[entity.MacroObservation], base riskFree) []*apiv1.YieldRate {
	obs, ok := read[ruoniaSeries.id]
	if !ok {
		return nil
	}
	r := seriesRate(ruoniaSeries, obs, entity.YieldKindMoneyMarket, "RUONIA", "RUB")
	r.Premium = premium(&obs.value.Value, base.keyRate, apiv1.RiskFreeBasis_RISK_FREE_BASIS_CBR_KEY_RATE)
	return []*apiv1.YieldRate{r}
}

func seriesRate(def macroSeriesDef, read cachedRead[entity.MacroObservation], kind entity.YieldKind, name, currency string) *apiv1.YieldRate {
	return &apiv1.YieldRate{
		Id: def.id, Kind: yieldKindToProto[kind], Source: def.provider, Name: name, Currency: &currency,
		Rate: decimalString(&read.value.Value), ReadAt: timestamppb.New(read.readAt),
		ObservationDate: dateString(read.value.Date),
	}
}

func termDays(days int) *uint32 {
	d := uint32(max(days, 0)) // #nosec G115 -- a term of at most decades
	return &d
}

func dateString(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.Format(time.DateOnly)
	return &s
}
