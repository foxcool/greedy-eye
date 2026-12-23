package tinvest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// catalogTTL is how long the instrument universe is reused. The universe
// changes when paper is listed or delisted, which is a daily event at most, and
// a stale entry costs a price rather than a wrong one — the price call names the
// FIGI and the exchange answers for it.
const catalogTTL = 12 * time.Hour

// catalog answers "which instrument is this ticker on this venue?" from a cached
// snapshot of the broker's tradable universe.
//
// Two calls fetch it whole (shares and funds), which is why it is a snapshot
// rather than a per-asset lookup: FindInstrument would be one request per asset
// per sweep, and the sweep exists precisely to bound what a provider is asked
// for.
type catalog struct {
	client *Client
	ttl    time.Duration

	mu sync.Mutex
	// parts are the lists the universe is made of, each kept until its own age
	// runs out. One gateway stall used to throw away the lists already read, so
	// with half the calls stalling a broker sync got through once in sixteen.
	parts [3]catalogPart
	// byFIGI holds every instrument in the universe.
	byFIGI map[string]Instrument
	// byTicker groups instruments sharing a ticker. A slice, not a single
	// value: the same ticker exists on several venues, and collapsing them is
	// exactly the silent pick this adapter must not make.
	byTicker map[string][]Instrument
	// offUniverse caches names of instruments the universe does not carry,
	// looked up one by one, each for the ttl. An empty name is an answer too:
	// the API has none.
	offUniverse map[string]offName
	// absent is when each held instrument was last looked for in a list read
	// after it was seen, and not found there: blocked paper stays absent for
	// good, and asking for the lists again on every sync would not find it.
	absent map[string]time.Time
}

type offName struct {
	name string
	at   time.Time
}

// catalogPart is one list of the universe and when it was read; a zero time
// means never.
type catalogPart struct {
	load        func(context.Context) ([]Instrument, error)
	instruments []Instrument
	loadedAt    time.Time
}

func newCatalog(c *Client) *catalog {
	// Bonds are in the universe because a bond POSITION needs a venue to take
	// its market from, and the portfolio response carries no venue. Prices are a
	// separate question: FetchPrices still speaks only for what it can quote.
	return &catalog{client: c, ttl: catalogTTL, absent: map[string]time.Time{}, offUniverse: map[string]offName{}, parts: [3]catalogPart{
		{load: c.Shares}, {load: c.Etfs}, {load: c.Bonds},
	}}
}

// partOf maps a position's instrument type to the list that would carry it.
func partOf(instrumentType string) (int, bool) {
	switch instrumentType {
	case InstrumentTypeShare:
		return 0, true
	case InstrumentTypeEtf:
		return 1, true
	case InstrumentTypeBond:
		return 2, true
	}
	return 0, false
}

// refreshFor reads again the lists that were loaded before `since` and lack a
// held instrument, so paper listed after they were read is not taken for paper
// the broker does not list. An instrument a fresh list lacks too is remembered
// and not looked for again within the ttl, which bounds the cost at one request
// per list each time an unseen instrument appears. A read that failed, or for
// which there was no time, proves nothing and is not remembered.
func (c *catalog) refreshFor(ctx context.Context, held []PortfolioPosition, since time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	missing := func(pos PortfolioPosition) (figi string, part int, ok bool) {
		part, ok = partOf(pos.InstrumentType)
		figi = strings.TrimSpace(pos.FIGI)
		_, known := c.byFIGI[figi]
		return figi, part, ok && !known && figi != "" && time.Since(c.absent[figi]) > c.ttl
	}
	var err error
	reread := false
	for _, pos := range held {
		if _, part, ok := missing(pos); ok && c.parts[part].loadedAt.Before(since) {
			// The list in hand stays: it is within its age, only not new enough
			// for this one instrument.
			if !roomForOptional(ctx) {
				err = fmt.Errorf("tinvest instrument catalog: no time left to read a list again")
				break
			}
			instruments, lerr := c.parts[part].load(ctx)
			if lerr == nil && len(instruments) == 0 {
				lerr = fmt.Errorf("tinvest instrument catalog: the list read again is empty")
			}
			if lerr != nil {
				err = lerr
				break
			}
			c.parts[part].instruments, c.parts[part].loadedAt = instruments, time.Now()
			reread = true
		}
	}
	if reread {
		c.index()
	}
	for _, pos := range held {
		if figi, part, ok := missing(pos); ok && !c.parts[part].loadedAt.Before(since) {
			c.absent[figi] = time.Now()
		}
	}
	return err
}

// warm loads the universe up front so a caller can fail on an unreachable API
// instead of meeting it once per row.
//
// Without it a 401 or a 429 arrives as a per-position error, gets counted as an
// unreadable position, and the sync returns a plausible portfolio of nothing
// with a nil error.
func (c *catalog) warm(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ensure(ctx)
}

// known looks an instrument up in an already-loaded universe. It never fetches:
// callers that need the universe say so with warm, so a lookup cannot turn into
// a network failure halfway through a loop.
func (c *catalog) known(figi string) (Instrument, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	inst, ok := c.byFIGI[strings.TrimSpace(figi)]
	return inst, ok
}

// instrument returns the instrument behind a FIGI, loading the universe if it
// is missing or stale. found is false when the universe does not carry it,
// which is the honest answer for delisted paper.
//
// The fetching counterpart of known: used by the price path, which meets one
// FIGI at a time and has nowhere earlier to warm from.
func (c *catalog) instrument(ctx context.Context, figi string) (Instrument, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensure(ctx); err != nil {
		return Instrument{}, false, err
	}
	inst, ok := c.byFIGI[strings.TrimSpace(figi)]
	return inst, ok, nil
}

// nameOffUniverse returns the name of an instrument the universe does not
// carry, asking the API for that one FIGI. Empty when the API does not know it
// either, or answered with no name; the error is the call's own.
func (c *catalog) nameOffUniverse(ctx context.Context, figi string) (string, error) {
	figi = strings.TrimSpace(figi)
	c.mu.Lock()
	cached, ok := c.offUniverse[figi]
	c.mu.Unlock()
	if ok && time.Since(cached.at) <= c.ttl {
		return cached.name, nil
	}
	// The lock is not held across the call: unlike the universe, one FIGI is
	// cheap, and a duplicate lookup costs one request rather than a download.
	inst, err := c.client.InstrumentByFIGI(ctx, figi)
	if err != nil && !errors.Is(err, errNotFound) {
		return "", err
	}
	name := strings.TrimSpace(inst.Name)
	c.mu.Lock()
	c.offUniverse[figi] = offName{name: name, at: time.Now()}
	c.mu.Unlock()
	return name, nil
}

// match resolves a ticker on one venue to exactly one instrument.
//
// exchanges scopes the search to the settlement venues the caller means, because
// a ticker is only unique inside one — SBER exists on MOEX and a US ticker can
// exist on both SPB and a dealer desk. A binding is made only when exactly one
// instrument answers: an ambiguous ticker is not a binding, and picking from two
// candidates silently is what personal-avm exists to prevent. The count comes
// back so the caller can say which of the two cases it hit.
func (c *catalog) match(ctx context.Context, ticker string, exchanges []string) (inst Instrument, candidates int, err error) {
	ticker = strings.ToUpper(strings.TrimSpace(ticker))
	if ticker == "" {
		return Instrument{}, 0, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensure(ctx); err != nil {
		return Instrument{}, 0, err
	}

	var found []Instrument
	for _, candidate := range c.byTicker[ticker] {
		if onVenue(candidate.RealExchange, exchanges) {
			found = append(found, candidate)
		}
	}
	if len(found) != 1 {
		return Instrument{}, len(found), nil
	}
	return found[0], 1, nil
}

// ensure loads the lists that are missing or past their age. The caller holds
// the lock, and it is held across the fetch on purpose: concurrent sweeps would
// otherwise each download the same universe to build the same map.
//
// A list past its age is never served, and the universe is not served without
// all of them. What was read before a failure is kept, so the next call asks
// only for the rest.
func (c *catalog) ensure(ctx context.Context) error {
	changed := false
	for i := range c.parts {
		part := &c.parts[i]
		if !part.loadedAt.IsZero() && time.Since(part.loadedAt) <= c.ttl {
			continue
		}
		instruments, err := part.load(ctx)
		if err != nil {
			return fmt.Errorf("tinvest instrument catalog: %w", err)
		}
		part.instruments, part.loadedAt = instruments, time.Now()
		changed = true
	}
	if !changed && c.byFIGI != nil {
		return nil
	}

	c.index()
	if len(c.byFIGI) == 0 {
		// A 200 with an empty body is not a universe. Accepted, it would make
		// every position miss the catalogue and take the guessed-market
		// fallback, while the sync reported itself understood in full — the
		// same silence warm() exists to end, one layer further down.
		err := fmt.Errorf("tinvest instrument catalog: empty universe (%d shares, %d etfs, %d bonds)",
			len(c.parts[0].instruments), len(c.parts[1].instruments), len(c.parts[2].instruments))
		c.byFIGI, c.byTicker = nil, nil
		for i := range c.parts {
			c.parts[i].loadedAt = time.Time{}
		}
		return err
	}
	return nil
}

// index rebuilds the lookups from the lists in hand.
func (c *catalog) index() {
	c.byFIGI = make(map[string]Instrument)
	c.byTicker = make(map[string][]Instrument)
	for _, part := range c.parts {
		for _, inst := range part.instruments {
			if inst.FIGI == "" {
				continue
			}
			c.byFIGI[inst.FIGI] = inst
			key := strings.ToUpper(strings.TrimSpace(inst.Ticker))
			if key == "" {
				continue
			}
			c.byTicker[key] = append(c.byTicker[key], inst)
		}
	}
}

func onVenue(realExchange string, allowed []string) bool {
	for _, want := range allowed {
		if strings.EqualFold(strings.TrimSpace(realExchange), want) {
			return true
		}
	}
	return false
}
