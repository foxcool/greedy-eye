package tinvest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
)

const (
	pathMarketValues = "/tinkoff.public.invest.api.contract.v1.MarketDataService/GetMarketValues"
	valueYield       = "INSTRUMENT_VALUE_YIELD"
	riskLevelLow     = "RISK_LEVEL_LOW"
	// yieldBatch is how many instruments one request names.
	yieldBatch = 100
)

// bondFacts is what the bond universe says beyond an Instrument.
type bondFacts struct {
	Instrument
	ISIN    string `json:"isin"`
	Sector  string `json:"sector"`
	Nominal struct {
		Currency string `json:"currency"`
	} `json:"nominal"`
	MaturityDate time.Time `json:"maturityDate"`
	// CallDate is present on a bond that may end before its maturity. Compared
	// with the exchange's calendar on 2026-12-22, for an offer to sell back it
	// is 2 to 6 days before the offer; for other bonds it is another event.
	CallDate           time.Time `json:"callDate"`
	FloatingCouponFlag bool      `json:"floatingCouponFlag"`
	PerpetualFlag      bool      `json:"perpetualFlag"`
	AmortizationFlag   bool      `json:"amortizationFlag"`
	LiquidityFlag      bool      `json:"liquidityFlag"`
	RiskLevel          string    `json:"riskLevel"`
}

// kind says which group a bond is listed in; ok is false when in none.
//
// A corporate bond is listed when the broker rates its risk low and its trading
// liquid, and its coupon is fixed and its term finite. The rating describes the
// bond, not the issuer: one issuer has bonds at every level.
func (b bondFacts) kind() (kind entity.YieldKind, ok bool) {
	switch {
	case b.RealExchange != RealExchangeMOEX, b.BlockedTCAFlag:
		return "", false
	case entity.FixedCouponOFZ(b.Ticker):
		return entity.YieldKindOFZ, true
	case b.Sector == "government", b.Sector == "municipal", b.Sector == "":
		return "", false
	}
	return entity.YieldKindCorporate, b.RiskLevel == riskLevelLow && b.LiquidityFlag && !b.FloatingCouponFlag && !b.PerpetualFlag
}

// marketValue is one requested value of one instrument.
type marketValue struct {
	Type  string    `json:"type"`
	Value Quotation `json:"value"`
	Time  time.Time `json:"time"`
}

// BondYields returns fixed-coupon OFZ and the corporate bonds that pass kind,
// each with the yield the broker states.
//
// The broker calculates it to the offer when the holder may sell the bond back
// and mostly to the maturity otherwise, and does not say which: YieldTo is left
// zero for a bond with a call date.
func (p *Provider) BondYields(ctx context.Context) ([]entity.BondYield, error) {
	var universe struct {
		Instruments []bondFacts `json:"instruments"`
	}
	if err := p.client.post(ctx, pathBonds, map[string]string{"instrumentStatus": instrumentStatusBase}, &universe); err != nil {
		return nil, err
	}
	var out []entity.BondYield
	var uids []string
	seen := map[string]bool{}
	for _, b := range universe.Instruments {
		kind, ok := b.kind()
		// A bond traded on two boards is two rows; the first in scope stands.
		if !ok || b.UID == "" || seen[b.Ticker] {
			continue
		}
		seen[b.Ticker] = true
		y := entity.BondYield{
			ID: b.Ticker, Kind: kind, Name: b.Name, ISIN: b.ISIN,
			Currency: strings.ToUpper(b.Nominal.Currency),
			Maturity: b.MaturityDate, Call: b.CallDate, Amortizing: b.AmortizationFlag,
		}
		if b.CallDate.IsZero() {
			y.YieldTo = b.MaturityDate
		}
		out, uids = append(out, y), append(uids, b.UID)
	}
	if len(out) == 0 {
		return nil, errors.New("tinvest: the bond universe has no bond in scope")
	}

	yields := make(map[string]marketValue, len(uids))
	for batch := range slices.Chunk(uids, yieldBatch) {
		var answer struct {
			Instruments []struct {
				UID    string        `json:"instrumentUid"`
				Values []marketValue `json:"values"`
			} `json:"instruments"`
		}
		req := map[string]any{"instrumentId": batch, "values": []string{valueYield}}
		if err := p.client.post(ctx, pathMarketValues, req, &answer); err != nil {
			return nil, fmt.Errorf("bond yields: %w", err)
		}
		for _, inst := range answer.Instruments {
			for _, v := range inst.Values {
				if v.Type == valueYield {
					yields[inst.UID] = v
				}
			}
		}
	}
	for i := range out {
		v, stated := yields[uids[i]]
		if d, ok := v.Value.Decimal(); stated && ok {
			out[i].Yield, out[i].ObservedAt = &d, v.Time
		}
	}
	return out, nil
}
