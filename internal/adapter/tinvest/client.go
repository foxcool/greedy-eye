// Package tinvest adapts the T-Invest API to a price provider, covering the
// instruments a Russian broker quotes: SPB Exchange listings, which have no
// ISS-style open endpoint at all, and MOEX listings as a second opinion.
//
// Two things make this adapter unlike the other price sources.
//
// It needs a broker token, which is a personal credential rather than a service
// key — the account is a `broker` carrying `market_data`, resolved through
// internal/service/credentials like any other.
//
// And its TLS chain does not verify against a standard trust store: the host
// certificate is issued by the Russian Trusted Root CA, which no operating
// system or Go distribution ships. That root is NOT vendored here. It is
// supplied by whoever adds the account (accounts.data[root_ca]) and
// trusted for this client alone — which trust anchors a service accepts is an
// operator's decision, not a library's, and a state certificate authority
// checked into a source tree would make it for everyone downstream.
package tinvest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/foxcool/greedy-eye/internal/adapter/internal/anchor"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/foxcool/greedy-eye/internal/spend"
)

// ProviderName is the canonical source identifier for T-Invest prices.
const ProviderName = "tinvest"

// RefSource is the namespace this provider's instrument ids live in, as stored
// in asset_external_refs.
//
// The ref is whatever the API calls a FIGI, and the 2026-08-31 capture shows
// that is three different things: a real Bloomberg FIGI, a synthetic T-Invest
// id (TCS00A1055Y4, TCSB43821012), or — for blocked foreign paper with no FIGI
// at all — the ISIN itself, repeated in the ticker field. All three are stable
// within this provider, which is what the namespace makes sufficient.
const RefSource = "tinvest"

const defaultBaseURL = "https://invest-public-api.tinkoff.ru/rest"

// The gRPC service paths the REST gateway exposes. Spelled in full because that
// is what the URL is: the gateway maps <fully.qualified.Service>/<Method> onto
// a POST with a JSON body.
const (
	pathShares          = "/tinkoff.public.invest.api.contract.v1.InstrumentsService/Shares"
	pathEtfs            = "/tinkoff.public.invest.api.contract.v1.InstrumentsService/Etfs"
	pathBonds           = "/tinkoff.public.invest.api.contract.v1.InstrumentsService/Bonds"
	pathInstrumentBy    = "/tinkoff.public.invest.api.contract.v1.InstrumentsService/GetInstrumentBy"
	pathLastPrices      = "/tinkoff.public.invest.api.contract.v1.MarketDataService/GetLastPrices"
	pathTradingStatuses = "/tinkoff.public.invest.api.contract.v1.MarketDataService/GetTradingStatuses"
	pathAccounts        = "/tinkoff.public.invest.api.contract.v1.UsersService/GetAccounts"
	pathPortfolio       = "/tinkoff.public.invest.api.contract.v1.OperationsService/GetPortfolio"
)

// instrumentStatusBase asks for the instruments available for trading through
// the API, rather than every instrument the broker has ever known. A universe
// that includes delisted paper would offer a FIGI for a ticker nobody can trade
// and make the binding look successful.
const instrumentStatusBase = "INSTRUMENT_STATUS_BASE"

// Config holds client configuration.
type Config struct {
	// Token is the broker's API token. Required: every method is authenticated.
	Token string

	// BaseURL selects the host. Empty means the production gateway.
	BaseURL string

	// RootCAPEM is the PEM the account holder supplies to verify the API host.
	//
	// Required unless Transport is set, and deliberately without a default: the
	// certificate chain of *.tinkoff.ru terminates in the Russian Trusted Root
	// CA, which no standard trust store carries. Whether to trust it is a
	// deployment decision. Its official publication is gu-st.ru, and the chain
	// the host presents carries the same root — SHA256
	// D2:6D:2D:02:31:B7:C3:9F:92:CC:73:85:12:BA:54:10:35:19:E4:40:5D:68:B5:BD:70:3E:97:88:CA:8E:CF:31
	// as measured 2026-08-09, which is worth checking before installing it.
	RootCAPEM []byte

	// Transport, when set, replaces the client's HTTP transport entirely,
	// RootCAPEM included. The shared provider rate budget
	// (internal/adapter/ratelimit) is injected here.
	//
	// A transport supplied here is used as given: the caller owns its TLS
	// configuration, and silently rewriting it would be a surprising way for a
	// rate limiter to change who is trusted.
	Transport http.RoundTripper

	// Gateway is shared by every client of the same token. Nil gives this
	// client one of its own that never retries.
	Gateway *Gateway
}

// requestTimeout is as long as the gateway's own, after which it answers 504.
const requestTimeout = 30 * time.Second

// errNotFound is the API saying it does not know what was asked for.
var errNotFound = errors.New("not found")

// optionalRoom is what must be left before the caller's deadline for a request
// the work could do without: its own timeout, and as much again to finish and
// write what was read.
const optionalRoom = 2 * requestTimeout

func roomForOptional(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || time.Until(deadline) >= optionalRoom)
}

// Client talks to the T-Invest REST gateway.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
	gateway    *Gateway
}

// ErrNoRootCA reports that the account has not supplied the certificate
// authority the API host's chain terminates in. It is a refusal to build the
// client, not a warning: without it every request fails inside TLS, which
// surfaces as an opaque handshake error at sweep time instead of a configuration
// problem naming the account.
var ErrNoRootCA = errors.New(
	"tinvest: no root CA on the account (data[root_ca]): the API host's chain " +
		"terminates in a CA no standard trust store carries")

// ErrBadBaseURL reports that the configured host is not a URL this client can
// send a request to. It exists so the failure reads as configuration: without
// it a typo is concatenated onto a service path and handed to net/http, which
// answers either a generic "build request" error or, worse, a connection
// failure indistinguishable from the broker being down.
var ErrBadBaseURL = errors.New("tinvest: base URL is not usable")

// NewClient creates a T-Invest client. It fails when the base URL is not one
// requests can be built from, or when the operator has supplied neither a trust
// anchor nor a transport of their own.
func NewClient(cfg Config) (*Client, error) {
	if err := CheckBaseURL(cfg.BaseURL); err != nil {
		return nil, err
	}
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	transport := cfg.Transport
	if transport == nil {
		var err error
		if transport, err = TLSTransport(cfg.RootCAPEM); err != nil {
			return nil, err
		}
	}

	gateway := cfg.Gateway
	if gateway == nil {
		gateway = NewGateway(RetryPolicy{})
	}

	return &Client{
		gateway:    gateway,
		baseURL:    strings.TrimSuffix(baseURL, "/"),
		token:      cfg.Token,
		httpClient: &http.Client{Timeout: requestTimeout, Transport: transport},
	}, nil
}

// CheckBaseURL rejects a host requests cannot be built from, naming what is
// wrong with it. An empty value is valid and selects the production gateway.
//
// Exported so the provider registry can ask BEFORE it builds a TLS transport.
// The other order reports the wrong fault: a typo in the URL, on an account
// with no trust anchor, comes back as "no root CA configured" — telling the
// operator to fix a field they did not touch.
//
// A path is allowed and not stripped: the gateway serves under /rest, which is
// why defaultBaseURL carries one, and service paths are appended to whatever is
// given. Query and fragment are refused instead of ignored — appending a
// service path after "?x=1" produces a URL that neither fails nor works, and
// silently dropping the part the operator typed is its own kind of lie.
func CheckBaseURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrBadBaseURL, raw, err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		// http is deliberate: it is what lets an instance point at a local
		// server replaying captured responses, which is the only way to
		// exercise the mapping without the live broker. The sandbox is not an
		// alternative — it answers different methods entirely.
		return fmt.Errorf("%w: %q: scheme must be http or https, got %q", ErrBadBaseURL, raw, u.Scheme)
	case u.Host == "":
		return fmt.Errorf("%w: %q: no host", ErrBadBaseURL, raw)
	case u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("%w: %q: a query or fragment cannot carry a service path", ErrBadBaseURL, raw)
	}
	return nil
}

// InsecureBaseURL reports whether a base URL is served without TLS, and so has
// no certificate for a trust anchor to verify.
//
// Exported because the caller that decides whether to demand a root CA is the
// provider registry, which holds the account: asking for an anchor to check a
// plaintext connection would make the local-replay case impossible, and
// answering that question inside NewClient would hide it from the place the
// account's fields are read.
func InsecureBaseURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "http"
}

// TLSTransport builds the transport that verifies the API host against the
// operator's anchor.
//
// Exported because the rate limiter wraps a base transport rather than
// replacing it: composing them anywhere else would mean passing a ready
// Transport into Config, where it silently takes precedence over RootCAPEM and
// the connection quietly falls back to the system trust store. Building the
// verified transport first and letting the limiter wrap it keeps one place
// responsible for who is trusted.
func TLSTransport(rootCAPEM []byte) (http.RoundTripper, error) {
	if len(rootCAPEM) == 0 {
		return nil, ErrNoRootCA
	}
	t, err := anchor.Transport(rootCAPEM)
	if err != nil {
		return nil, fmt.Errorf("tinvest: %w", err)
	}
	return t, nil
}

// Quotation is the API's money type: an integer part and a billionths part,
// either of which may be negative.
type Quotation struct {
	Units string `json:"units"` // int64 over JSON, so a string
	Nano  int32  `json:"nano"`
}

// Decimal converts a quotation to an exact decimal. No float is involved: this
// is money, and 0.1 is not representable in binary floating point.
func (q Quotation) Decimal() (decimal.Decimal, bool) {
	units := decimal.Zero
	if q.Units != "" {
		parsed, err := amount.ParseProvider(q.Units)
		if err != nil {
			return decimal.Zero, false
		}
		units = parsed
	}
	// Units and nano carry the same sign, so adding is correct for negatives:
	// -1.5 arrives as units -1, nano -500000000.
	return units.Add(decimal.New(int64(q.Nano), -9)), true
}

// Instrument is one tradable security, flattened from the Share and Etf
// messages, which agree on every field this adapter reads.
type Instrument struct {
	FIGI string `json:"figi"`
	// UID is the API's own identifier, stable across a FIGI reassignment.
	UID    string `json:"uid"`
	Ticker string `json:"ticker"`
	// Name is the instrument's human-readable name. Unused while this adapter
	// only quoted prices; a position that creates a catalogue row needs it,
	// because a ticker alone makes an asset nobody can recognise later.
	Name      string `json:"name"`
	ClassCode string `json:"classCode"`
	// Currency is what the instrument is quoted in, lowercase in the API
	// ("usd", "rub"). SPB quotes foreign shares in dollars and domestic paper in
	// roubles, so this varies within a single response.
	Currency string `json:"currency"`
	// Exchange is the trading section, e.g. "SPB_MORNING", "MOEX".
	Exchange string `json:"exchange"`
	// RealExchange is where settlement actually happens, and it is the field
	// that answers "which of our markets is this?". The section in Exchange
	// varies by session (SPB_MORNING, MOEX_EVENING_WEEKEND) and the class code
	// varies by instrument segment, while this enum has four members and names
	// the venue outright.
	RealExchange string `json:"realExchange"`
	// Lot is how many pieces one lot contains. Load-bearing: a portfolio
	// reports quantity in pieces but blockedLots in LOTS, and the two differ by
	// this factor — the capture has DASB at 10000 pieces to 1 lot.
	Lot int `json:"lot"`
	// TradingStatus is the instrument's current trading mode, as the CATALOGUE
	// last saw it — a snapshot up to catalogTTL old. It is the fallback for the
	// live status of the same name and never decides alone: refusesToTrade
	// reads it only when the status call did not answer, and a refusal only
	// matters beside a print older than noTradeHorizon.
	TradingStatus string `json:"tradingStatus"`
	// APITradeAvailableFlag reports whether the instrument can be traded through
	// the API at all. False covers blocked and delisted paper.
	APITradeAvailableFlag bool `json:"apiTradeAvailableFlag"`
	// BlockedTCAFlag marks an instrument blocked by the broker.
	BlockedTCAFlag bool `json:"blockedTcaFlag"`
}

// LastPrice is the most recent price of one instrument.
type LastPrice struct {
	FIGI          string    `json:"figi"`
	Price         Quotation `json:"price"`
	Time          time.Time `json:"time"`
	Ticker        string    `json:"ticker"`
	ClassCode     string    `json:"classCode"`
	InstrumentUID string    `json:"instrumentUid"`
	// LastPriceType tells an exchange print from a dealer quote.
	LastPriceType string `json:"lastPriceType"`
}

// TradingStatus is one instrument's trading mode at the moment of asking.
type TradingStatus struct {
	FIGI                  string `json:"figi"`
	TradingStatus         string `json:"tradingStatus"`
	APITradeAvailableFlag bool   `json:"apiTradeAvailableFlag"`
	InstrumentUID         string `json:"instrumentUid"`
}

// LastPriceExchange is the price type produced by a trade on the exchange, as
// opposed to LAST_PRICE_DEALER, which a market maker states.
const LastPriceExchange = "LAST_PRICE_EXCHANGE"

// noTradeHorizon is how long an instrument may go untraded before a refusal to
// trade it reads as the end of its market rather than the end of a session.
//
// MEASURED, NOT GUESSED, in the manner ADR-009 chose its own threshold, and the
// distribution has the same shape: print ages fall into two groups with nothing
// between them. Paper still admitted to a market was hours old; paper frozen by
// the 2022 sanctions was years old. There was no middle to argue about.
//
// So the number is chosen against the CALENDAR rather than against a sample that
// would be different on another instance: it has to clear the longest scheduled
// closure of the venues read here, which is the Russian New Year break — about
// nine calendar days between the last December session and the first January
// one. Thirty days clears that threefold and is still far below anything a
// genuinely dead listing produces.
//
// TWO DAYS WOULD NOT DO, and this is the correction that produced the constant:
// pricefresh.DefaultMaxAge was the first choice, on the reasoning that it was
// picked to clear a weekend. It clears a weekend of QUOTES, which a daily rate
// supplies — not a weekend of TRADES. MOEX stands from Friday's evening close,
// about 20:50 UTC, to Monday's opening auction near 07:00 UTC: roughly 58 hours.
// An instrument outside the extended sessions wears NOT_AVAILABLE_FOR_TRADING
// for that whole stretch, so a 48-hour window would have zeroed its turnover
// every Sunday evening and released it every Monday morning — personal-5be7
// again, moved a day later and made harder to see.
const noTradeHorizon = 30 * 24 * time.Hour

// The trading-status enum, in full. It is spelled out rather than matched by
// prefix because the adapter reads it as a WHITELIST — refusesToTrade treats
// anything not named here as a refusal — and a whitelist is only as honest as
// its list.
//
// Note the DEALER_ dialect. The venue answers in it outside the main session —
// a liquid share was observed in DEALER_NORMAL_TRADING while the main session
// was shut — so every state it duplicates has to appear twice, or the same
// instrument reads differently depending on the hour it was asked.
const (
	StatusUnspecified                = "SECURITY_TRADING_STATUS_UNSPECIFIED"
	StatusNotAvailableForTrading     = "SECURITY_TRADING_STATUS_NOT_AVAILABLE_FOR_TRADING"
	StatusOpeningPeriod              = "SECURITY_TRADING_STATUS_OPENING_PERIOD"
	StatusClosingPeriod              = "SECURITY_TRADING_STATUS_CLOSING_PERIOD"
	StatusBreakInTrading             = "SECURITY_TRADING_STATUS_BREAK_IN_TRADING"
	StatusNormalTrading              = "SECURITY_TRADING_STATUS_NORMAL_TRADING"
	StatusClosingAuction             = "SECURITY_TRADING_STATUS_CLOSING_AUCTION"
	StatusDarkPoolAuction            = "SECURITY_TRADING_STATUS_DARK_POOL_AUCTION"
	StatusDiscreteAuction            = "SECURITY_TRADING_STATUS_DISCRETE_AUCTION"
	StatusOpeningAuction             = "SECURITY_TRADING_STATUS_OPENING_AUCTION_PERIOD"
	StatusClosingAuctionPriceTrading = "SECURITY_TRADING_STATUS_TRADING_AT_CLOSING_AUCTION_PRICE"
	StatusSessionAssigned            = "SECURITY_TRADING_STATUS_SESSION_ASSIGNED"
	StatusSessionClose               = "SECURITY_TRADING_STATUS_SESSION_CLOSE"
	StatusSessionOpen                = "SECURITY_TRADING_STATUS_SESSION_OPEN"
	StatusDealerNormalTrading        = "SECURITY_TRADING_STATUS_DEALER_NORMAL_TRADING"
	StatusDealerBreakInTrading       = "SECURITY_TRADING_STATUS_DEALER_BREAK_IN_TRADING"
	StatusDealerNotAvailable         = "SECURITY_TRADING_STATUS_DEALER_NOT_AVAILABLE_FOR_TRADING"
)

// RealExchange values, the settlement venue behind an instrument. RTS is the
// SPB Exchange under its historical name.
const (
	RealExchangeMOEX = "REAL_EXCHANGE_MOEX"
	RealExchangeRTS  = "REAL_EXCHANGE_RTS"
)

// Shares lists the tradable shares universe.
func (c *Client) Shares(ctx context.Context) ([]Instrument, error) {
	return c.instruments(ctx, pathShares)
}

// Etfs lists the tradable exchange-traded funds universe.
func (c *Client) Etfs(ctx context.Context) ([]Instrument, error) {
	return c.instruments(ctx, pathEtfs)
}

// InstrumentByFIGI returns one instrument whatever its trading status.
//
// The universe lists only what the API can trade, so blocked paper on an
// over-the-counter board (SPBXM_OTC, FINEX_OTC) is absent from it while the
// broker still reports the position — with the ISIN as its ticker. This call
// answers for such paper too, and it is the only place its name is found.
func (c *Client) InstrumentByFIGI(ctx context.Context, figi string) (Instrument, error) {
	var out struct {
		Instrument Instrument `json:"instrument"`
	}
	req := map[string]string{"idType": "INSTRUMENT_ID_TYPE_FIGI", "id": figi}
	if err := c.post(ctx, pathInstrumentBy, req, &out); err != nil {
		return Instrument{}, err
	}
	return out.Instrument, nil
}

func (c *Client) instruments(ctx context.Context, path string) ([]Instrument, error) {
	var out struct {
		Instruments []Instrument `json:"instruments"`
	}
	req := map[string]string{"instrumentStatus": instrumentStatusBase}
	if err := c.post(ctx, path, req, &out); err != nil {
		return nil, err
	}
	return out.Instruments, nil
}

// LastPrices returns the last price of each instrument named, by FIGI.
//
// Instruments the API does not answer for are simply absent — asking for a FIGI
// it does not know is not an error, and treating it as one would cost the batch
// every price it did return.
func (c *Client) LastPrices(ctx context.Context, figis []string) ([]LastPrice, error) {
	if len(figis) == 0 {
		return nil, nil
	}
	var out struct {
		LastPrices []LastPrice `json:"lastPrices"`
	}
	if err := c.post(ctx, pathLastPrices, map[string]any{"instrumentId": figis}, &out); err != nil {
		return nil, err
	}
	return out.LastPrices, nil
}

// TradingStatuses reports whether each instrument is currently trading.
func (c *Client) TradingStatuses(ctx context.Context, figis []string) ([]TradingStatus, error) {
	if len(figis) == 0 {
		return nil, nil
	}
	var out struct {
		TradingStatuses []TradingStatus `json:"tradingStatuses"`
	}
	if err := c.post(ctx, pathTradingStatuses, map[string]any{"instrumentId": figis}, &out); err != nil {
		return nil, err
	}
	return out.TradingStatuses, nil
}

// apiError is the gateway's error envelope, e.g.
// {"code":16,"message":"Authentication token is missing or invalid","description":"40003"}.
type apiError struct {
	Code        int    `json:"code"`
	Message     string `json:"message"`
	Description string `json:"description"`
}

func (c *Client) post(ctx context.Context, path string, payload, out any) error {
	if c.token == "" {
		return fmt.Errorf("tinvest: no API token configured")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("tinvest: encode request: %w", err)
	}

	for retried := 0; ; retried++ {
		raw, err := c.send(ctx, path, body)
		if err == nil {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("tinvest: decode %s response: %w", path, err)
			}
			return nil
		}
		if !c.mayRetry(ctx, err, retried) {
			return err
		}
		slog.WarnContext(ctx, "tinvest: the gateway did not answer, asking once more",
			slog.String("path", path), slog.Any("error", err))
	}
}

// mayRetry spends a retry on a stalled request. One that could outlast the
// caller's deadline is not made: it would take the time the rest of the
// caller's work needs.
func (c *Client) mayRetry(ctx context.Context, err error, retried int) bool {
	var stalled *stalledError
	if !errors.As(err, &stalled) || retried >= c.gateway.policy.PerRequest || !roomForOptional(ctx) {
		return false
	}
	return c.gateway.takeRetry()
}

// send makes one request, records how it went, and returns the whole body.
func (c *Client) send(ctx context.Context, path string, body []byte) (raw []byte, err error) {
	sent, answered := true, false
	defer func() {
		switch {
		case err == nil || answered:
			c.gateway.note(nil)
		case sent && ctx.Err() == nil:
			// A caller out of time and a request our own limiter held back say
			// nothing about the gateway.
			c.gateway.note(err)
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		sent = false
		return nil, fmt.Errorf("tinvest: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		err = fmt.Errorf("tinvest: %s: %w", path, err)
		if stalledTransport(err) {
			return nil, &stalledError{err}
		}
		sent = !spend.KeyRefused(err) && !errors.Is(err, ratelimit.ErrNotSent)
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		// The envelope is read for its message, never echoed whole: the token
		// is in the request, and a verbose error is the classic way for one to
		// reach a log.
		var e apiError
		raw, _ = io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		msg := fmt.Sprintf("unexpected status %d", resp.StatusCode)
		if json.Unmarshal(raw, &e) == nil && e.Message != "" {
			msg = fmt.Sprintf("status %d: %s", resp.StatusCode, e.Message)
		}
		if spend.RejectsCredential(resp.StatusCode) {
			// Typed, so a caller holding another token can move on to it.
			return nil, fmt.Errorf("tinvest: %s: %s: %w", path, msg, spend.ErrCredentialRejected)
		}
		err = fmt.Errorf("tinvest: %s: %s", path, msg)
		if stalledStatus(resp.StatusCode) {
			return nil, &stalledError{err}
		}
		// Any other refusal is about this request: the gateway did its work.
		answered = resp.StatusCode < http.StatusInternalServerError
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %w", errNotFound, err)
		}
		return nil, err
	}

	if raw, err = io.ReadAll(resp.Body); err != nil {
		return nil, &stalledError{fmt.Errorf("tinvest: read %s response: %w", path, err)}
	}
	return raw, nil
}
