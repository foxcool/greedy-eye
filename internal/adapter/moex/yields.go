package moex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
)

// boardOFZ is the exchange's main board for government bonds.
const boardOFZ = "TQOB"

// maxBondBytes caps an answer; the widest of these requests returns under
// 100 kB.
const maxBondBytes = 8 << 20

// BondYields returns the fixed-coupon OFZ of the main board. The exchange says
// nothing about how risky an issuer is, so no corporate bond is returned.
func (p *Provider) BondYields(ctx context.Context) ([]entity.BondYield, error) {
	return p.client.OFZYields(ctx)
}

// OFZYields reads the yield to maturity of every fixed-coupon OFZ.
//
// The yield of today's last trade is taken; a bond that has not traded today
// keeps the one of the previous session's average price, dated by that session.
func (c *Client) OFZYields(ctx context.Context) ([]entity.BondYield, error) {
	doc, err := c.bondBlocks(ctx, "/boards/"+boardOFZ, url.Values{
		"securities.columns":        {"SECID,SHORTNAME,ISIN,MATDATE,YIELDATPREVWAPRICE,PREVDATE"},
		"marketdata_yields.columns": {"SECID,EFFECTIVEYIELD,TRADEMOMENT"},
	})
	if err != nil {
		return nil, err
	}

	today := make(map[string]map[string]json.RawMessage, len(doc.Yields.Data))
	for i := range doc.Yields.Data {
		r := doc.Yields.row(i)
		today[str(r["SECID"])] = r
	}
	var out []entity.BondYield
	for i := range doc.Securities.Data {
		s := doc.Securities.row(i)
		secID, maturity := str(s["SECID"]), day(str(s["MATDATE"]))
		if !entity.FixedCouponOFZ(secID) || maturity.IsZero() {
			continue
		}
		b := entity.BondYield{
			ID: secID, Kind: entity.YieldKindOFZ, Name: str(s["SHORTNAME"]), ISIN: str(s["ISIN"]),
			Currency: quoteSymbol, YieldTo: maturity, Maturity: maturity,
		}
		if last := num(today[secID]["EFFECTIVEYIELD"]); hasYield(last) {
			b.Yield, b.ObservedAt = &last.Decimal, stamp(str(today[secID]["TRADEMOMENT"]))
		} else if prev := num(s["YIELDATPREVWAPRICE"]); hasYield(prev) {
			b.Yield, b.ObservedAt = &prev.Decimal, day(str(s["PREVDATE"]))
		}
		out = append(out, b)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("moex: the answer has no fixed-coupon OFZ")
	}
	return out, nil
}

// hasYield tells a yield from the zero the exchange writes for a bond with no
// trade to calculate one from.
func hasYield(y decimal.NullDecimal) bool { return y.Valid && !y.Decimal.IsZero() }

// indexedNominal is how the exchange names a bond whose nominal follows
// inflation or gold.
const indexedNominal = "Линкер/облигация с индексируемым номиналом"

// amortizingNominal is how it names a bond that repays the nominal in parts.
const amortizingNominal = "Амортизируемая облигация"

// BondTerms reads what each bond's yield is calculated to, by exchange ticker.
// A plain bond the exchange states no yield date for is absent, and so is one it
// states no type for: that one may be indexed. An indexed or amortising one is
// present without a date too.
func (p *Provider) BondTerms(ctx context.Context, tickers []string) (map[string]entity.BondTerms, error) {
	out := make(map[string]entity.BondTerms, len(tickers))
	for batch := range slices.Chunk(tickers, batchSize) {
		doc, err := p.client.bondBlocks(ctx, "", url.Values{
			"securities":                {strings.Join(batch, ",")},
			"securities.columns":        {"SECID,BONDTYPE"},
			"marketdata_yields.columns": {"SECID,YIELDDATE,YIELDDATETYPE"},
		})
		if err != nil {
			return nil, err
		}
		typed := map[string]entity.BondTerms{}
		for i := range doc.Securities.Data {
			r := doc.Securities.row(i)
			secID, bondType := str(r["SECID"]), str(r["BONDTYPE"])
			if bondType == "" {
				continue
			}
			t := entity.BondTerms{Indexed: bondType == indexedNominal, Amortizing: bondType == amortizingNominal}
			typed[secID] = t
			if t.Indexed || t.Amortizing {
				out[secID] = t
			}
		}
		for i := range doc.Yields.Data {
			r := doc.Yields.row(i)
			secID, to := str(r["SECID"]), day(str(r["YIELDDATE"]))
			t, ok := typed[secID]
			if to.IsZero() || !ok {
				continue
			}
			t.YieldTo, t.Offer = to, str(r["YIELDDATETYPE"]) == "OFFER"
			out[secID] = t
		}
	}
	return out, nil
}

type bondBlocks struct {
	Securities issBlock `json:"securities"`
	Yields     issBlock `json:"marketdata_yields"`
}

// bondBlocks reads the description and the yields of bonds, on every board or
// on the one path names.
func (c *Client) bondBlocks(ctx context.Context, path string, query url.Values) (bondBlocks, error) {
	query.Set("iss.meta", "off")
	query.Set("iss.only", "securities,marketdata_yields")
	endpoint := fmt.Sprintf("%s/iss/engines/%s/markets/%s%s/securities.json", c.baseURL, EngineStock, MarketBonds, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return bondBlocks{}, fmt.Errorf("moex: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.requests.Do(c.httpClient, req)
	if err != nil {
		return bondBlocks{}, fmt.Errorf("moex: request bond yields: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return bondBlocks{}, fmt.Errorf("moex: bond yields answered %d", resp.StatusCode)
	}
	var doc bondBlocks
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBondBytes)).Decode(&doc); err != nil {
		return bondBlocks{}, fmt.Errorf("moex: decode bond yields: %w", err)
	}
	return doc, nil
}
