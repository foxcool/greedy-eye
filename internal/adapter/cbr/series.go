package cbr

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// Series names for Latest.
const (
	// SeriesKeyRate is the Bank of Russia key rate.
	SeriesKeyRate = "key_rate"
	// SeriesRUONIA is the weighted rate of overnight unsecured rouble loans
	// between banks, published for a business day on the next one.
	SeriesRUONIA = "ruonia"
)

// seriesPath is the publisher's web service. Neither series has a plain XML
// feed like the daily rates; the service is the official machine-readable
// source, and answers a SOAP call only.
const seriesPath = "/DailyInfoWebServ/DailyInfo.asmx"

// seriesLookback is how far back the request reaches. It covers the longest
// break in publication, the New Year holidays, with a margin.
const seriesLookback = 14 * 24 * time.Hour

const seriesEnvelope = `<?xml version="1.0" encoding="utf-8"?>` +
	`<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body>` +
	`<%[1]s xmlns="http://web.cbr.ru/"><fromDate>%[2]s</fromDate><ToDate>%[3]s</ToDate></%[1]s>` +
	`</soap:Body></soap:Envelope>`

// seriesOperations maps a series to the service's operation.
var seriesOperations = map[string]string{
	SeriesKeyRate: "KeyRate",
	SeriesRUONIA:  "Ruonia",
}

// seriesRow is one print. The operations name the same two fields differently,
// and only one pair is present in an answer.
type seriesRow struct {
	KeyRateDate string `xml:"DT"`
	KeyRate     string `xml:"Rate"`
	RuoniaDate  string `xml:"D0"`
	Ruonia      string `xml:"ruo"`
}

// seriesResponse picks the rows out of the dataset wrapped in the SOAP reply.
// The schema block that precedes the data is ignored.
type seriesResponse struct {
	KeyRate []seriesRow `xml:"Body>KeyRateResponse>KeyRateResult>diffgram>KeyRate>KR"`
	Ruonia  []seriesRow `xml:"Body>RuoniaResponse>RuoniaResult>diffgram>Ruonia>ro"`
}

// Latest returns the newest print of a named series. An unknown name is a
// caller's mistake and is refused rather than answered with a different number.
func (c *Client) Latest(ctx context.Context, series string) (entity.MacroObservation, error) {
	operation, ok := seriesOperations[series]
	if !ok {
		return entity.MacroObservation{}, fmt.Errorf("cbr: unknown series %q", series)
	}

	now := time.Now().In(moscow)
	body := fmt.Sprintf(seriesEnvelope, operation,
		now.Add(-seriesLookback).Format(time.DateOnly), now.Format(time.DateOnly))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+seriesPath, strings.NewReader(body))
	if err != nil {
		return entity.MacroObservation{}, fmt.Errorf("cbr: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPAction", `"http://web.cbr.ru/`+operation+`"`)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return entity.MacroObservation{}, fmt.Errorf("cbr: request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return entity.MacroObservation{}, fmt.Errorf("cbr: unexpected status %d", resp.StatusCode)
	}

	var doc seriesResponse
	dec := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	dec.CharsetReader = charsetReader
	if err := dec.Decode(&doc); err != nil {
		return entity.MacroObservation{}, fmt.Errorf("cbr: decode: %w", err)
	}

	// Rows are not relied on to arrive newest-first.
	var (
		best  entity.MacroObservation
		found bool
	)
	for _, row := range append(doc.KeyRate, doc.Ruonia...) {
		date, err := time.Parse(time.RFC3339, strings.TrimSpace(row.KeyRateDate+row.RuoniaDate))
		if err != nil {
			continue
		}
		rate, err := amount.ParseProvider(strings.TrimSpace(row.KeyRate + row.Ruonia))
		if err != nil {
			continue
		}
		if !found || date.After(best.Date) {
			best, found = entity.MacroObservation{Value: rate, Date: date}, true
		}
	}
	if !found {
		return entity.MacroObservation{}, fmt.Errorf("cbr: no %s in the last %d days", series, int(seriesLookback.Hours()/24))
	}
	return best, nil
}
