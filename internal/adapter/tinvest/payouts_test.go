package tinvest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// servePayouts answers a request by "<method>/<figi>" as the broker does: a paper
// with no answer is 404, but one with coupons and no events has none.
func servePayouts(t *testing.T, answers map[string]json.RawMessage) (p *Provider, asked *[]string) {
	t.Helper()
	asked = &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := map[string]string{}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "2026-01-01T00:00:00Z", req["from"])
		assert.Equal(t, "2028-01-01T00:00:00Z", req["to"])
		method, figi := path.Base(r.URL.Path), req["instrumentId"]
		*asked = append(*asked, method+"/"+figi)
		body, ok := answers[method+"/"+figi]
		switch {
		case string(body) == `"stalled"`:
			w.WriteHeader(http.StatusGatewayTimeout)
		case !ok && method == "GetBondEvents":
			body = json.RawMessage(`{"events":[]}`)
		case !ok:
			w.WriteHeader(http.StatusNotFound)
			body = json.RawMessage(`{"code":5,"message":"Instrument not found","description":"50002"}`)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{Token: "secret-token", BaseURL: srv.URL, Transport: http.DefaultTransport})
	require.NoError(t, err)
	return NewProvider(c), asked
}

// payoutRow is a payout in words: kind, due, record, declared, amount, type.
type payoutRow [6]string

func readRows(t *testing.T, p *Provider, paper entity.PaperRef) []payoutRow {
	t.Helper()
	got, err := p.Payouts(t.Context(), paper, on("2026-01-01"), on("2028-01-01"))
	require.NoError(t, err)
	var out []payoutRow
	for _, g := range got {
		row := payoutRow{string(g.Kind), dated(g.DueOn), dated(g.RecordOn), dated(g.DeclaredOn), "unknown", g.SourceType}
		if g.Amount != nil {
			row[4] = g.Amount.String() + " " + g.Currency
		} else {
			assert.Empty(t, g.Currency)
		}
		out = append(out, row)
	}
	return out
}

func dated(d time.Time) string {
	if d.IsZero() {
		return ""
	}
	return d.Format(time.DateOnly)
}

func on(date string) time.Time {
	d, err := time.Parse(time.DateOnly, date)
	if err != nil {
		panic(err)
	}
	return d
}

// TestPayouts_LiveAnswer: the answers were captured from the broker on 2026-12-27
// and cut to a few rows and the fields read here, with createdAt; the values are
// unchanged.
func TestPayouts_LiveAnswer(t *testing.T) {
	var answers map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(liveFile(t, "payouts_live.json"), &answers))
	p, asked := servePayouts(t, answers)

	assert.Equal(t, []payoutRow{
		{"dividend", "2026-12-15", "2026-12-09", "2026-11-21", "535 RUB", ""},
		{"dividend", "2026-05-19", "2026-05-04", "2026-04-29", "278 RUB", ""},
		{"dividend", "2026-01-22", "2026-01-12", "2026-01-10", "397 RUB", ""},
	}, readRows(t, p, entity.PaperRef{Ref: "BBG004731032"}))
	assert.Equal(t, []payoutRow{
		{"dividend", "2027-02-01", "2027-01-18", "2026-11-20", "7 RUB", ""},
		{"dividend", "2026-07-24", "2026-07-09", "2026-07-07", "35 RUB", ""},
	}, readRows(t, p, entity.PaperRef{Ref: "BBG004S681W1"}))
	assert.Equal(t, []payoutRow{
		{"dividend", "2026-11-19", "2026-11-13", "2026-11-10", "0.27 USD", ""},
		{"dividend", "2026-05-14", "2026-05-12", "2026-05-09", "0.27 USD", ""},
	}, readRows(t, p, entity.PaperRef{Ref: "US0378331005"}), "a blocked paper named by its ISIN")
	assert.Empty(t, readRows(t, p, entity.PaperRef{Ref: "IE00BD3QFB18"}), "a blocked fund: an answer, and nothing in it")

	*asked = nil
	assert.Equal(t, []payoutRow{
		{"coupon", "2027-01-09", "2027-01-08", "", "14.01 RUB", "COUPON_TYPE_FLOATING"},
		{"coupon", "2027-02-09", "2027-02-08", "", "unknown", "COUPON_TYPE_FLOATING"},
	}, readRows(t, p, entity.PaperRef{Ref: "TCSM9910GRU7", Bond: true}), "a coupon not set yet is not zero")
	assert.Equal(t, []string{"GetBondCoupons/TCSM9910GRU7", "GetBondEvents/TCSM9910GRU7"}, *asked)
	assert.Equal(t, []payoutRow{
		{"offer", "2027-02-18", "", "", "unknown", "O"},
		{"offer", "2027-02-18", "", "", "unknown", "C"},
		{"coupon", "2027-02-18", "2027-02-17", "", "16.4 RUB", "COUPON_TYPE_VARIABLE"},
		{"coupon", "2027-03-22", "2027-03-19", "", "unknown", "COUPON_TYPE_VARIABLE"},
		{"coupon", "2027-06-18", "2027-06-17", "", "unknown", "COUPON_TYPE_VARIABLE"},
	}, readRows(t, p, entity.PaperRef{Ref: "TCS00A10AT27", Bond: true}), "a coupon of a Saturday is paid on Monday")
	assert.Equal(t, []payoutRow{
		{"offer", "2027-03-24", "", "", "unknown", "C"},
		{"coupon", "2027-01-25", "2027-01-22", "", "20.14 RUB", "COUPON_TYPE_FIX"},
		{"coupon", "2027-02-24", "2027-02-20", "", "20.14 RUB", "COUPON_TYPE_FIX"},
	}, readRows(t, p, entity.PaperRef{Ref: "TCS00A10B7W1", Bond: true}), "the maturity is no payout here")

	_, err := p.Payouts(t.Context(), entity.PaperRef{Ref: "US0000000000"}, on("2026-01-01"), on("2028-01-01"))
	require.ErrorIs(t, err, entity.ErrUnknownPaper)
}

// What the capture has no example of, written after the contract.
func TestPayouts_NotCaptured(t *testing.T) {
	answers := map[string]json.RawMessage{
		"GetDividends/S": json.RawMessage(`{"dividends":[
			{"dividendNet":{"currency":"rub","units":"7","nano":0},"recordDate":"2027-07-07T00:00:00Z","paymentDate":"1970-01-01T00:00:00Z"},
			{"dividendNet":{"currency":"rub","units":"3","nano":0},"recordDate":"2027-07-07T00:00:00Z"},
			{"dividendNet":{"currency":"rub","units":"0","nano":0},"recordDate":"2027-10-01T00:00:00Z","dividendType":"Cancelled"},
			{"dividendNet":{"currency":"rub","units":"9","nano":0}}]}`),
		"GetBondCoupons/B": json.RawMessage(`{"events":[]}`),
		"GetBondEvents/B": json.RawMessage(`{"events":[{"eventNumber":1,"eventDate":"2027-03-24T00:00:00Z","eventType":"EVENT_TYPE_CALL","operationType":"C"},
			{"eventNumber":1,"eventDate":"2027-03-24T00:00:00Z","eventType":"EVENT_TYPE_CALL","operationType":"C"}]}`),
	}
	p, _ := servePayouts(t, answers)
	assert.Equal(t, []payoutRow{
		{"dividend", "", "2027-07-07", "", "7 RUB", ""},
		{"dividend", "", "2027-07-07", "", "3 RUB", ""},
		{"dividend", "", "2027-10-01", "", "unknown", "Cancelled"},
	}, readRows(t, p, entity.PaperRef{Ref: "S"}), "the epoch is no date, and one with no date has no place in a calendar")
	got, err := p.Payouts(t.Context(), entity.PaperRef{Ref: "S"}, on("2026-01-01"), on("2028-01-01"))
	require.NoError(t, err)
	assert.False(t, got[0].Cancelled)
	assert.True(t, got[2].Cancelled)
	assert.Len(t, readRows(t, p, entity.PaperRef{Ref: "B", Bond: true}), 1, "an exact repeat of an offer is one offer")

	answers["GetBondCoupons/N"] = json.RawMessage(`{"events":[
		{"couponNumber":"0","couponDate":"2027-01-23T00:00:00Z"},{"couponNumber":"0","couponDate":"2027-02-22T00:00:00Z"},{"couponNumber":"0","couponDate":"2027-03-24T00:00:00Z"}]}`)
	answers["GetBondEvents/N"] = json.RawMessage(`{"events":[
		{"eventDate":"2027-01-23T00:00:00Z","payDate":"2027-01-25T00:00:00Z","eventType":"EVENT_TYPE_CPN"},
		{"eventDate":"2027-02-22T00:00:00Z","payDate":"2027-02-24T00:00:00Z","eventType":"EVENT_TYPE_CPN"}]}`)
	assert.Equal(t, []payoutRow{
		{"coupon", "2027-01-25", "", "", "unknown", ""},
		{"coupon", "2027-02-24", "", "", "unknown", ""},
		{"coupon", "2027-03-24", "", "", "unknown", ""},
	}, readRows(t, p, entity.PaperRef{Ref: "N", Bond: true}), "coupons of one number keep their own days, and one with no event its nominal day")

	answers["GetBondEvents/B"] = json.RawMessage(`"stalled"`)
	_, err = p.Payouts(t.Context(), entity.PaperRef{Ref: "B", Bond: true}, on("2026-01-01"), on("2028-01-01"))
	require.ErrorContains(t, err, "504", "coupons without the events are half an answer")
	assert.NotContains(t, err.Error(), "secret-token")
}
