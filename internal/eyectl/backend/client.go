// Package backend constructs typed Connect-RPC clients for the greedy-eye backend.
package backend

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// Clients bundles one typed client per backend service.
type Clients struct {
	MarketData apiv1connect.MarketDataServiceClient
	Portfolio  apiv1connect.PortfolioServiceClient
	Automation apiv1connect.AutomationServiceClient
	Analytics  apiv1connect.AnalyticsServiceClient
	Settings   apiv1connect.SettingsServiceClient
}

// New builds the backend clients according to the configured protocol; extra
// options apply to every one of them.
func New(cfg config.Config, extra ...connect.ClientOption) *Clients {
	rt, opts := transport(cfg)
	rt = noRedirects{rt}
	opts = append(opts, extra...) // outermost, so they see what the ones below return
	opts = append(opts, connect.WithInterceptors(outcomeInterceptor()))
	// The limits are http.Client timeouts and not context deadlines: connect would
	// send a deadline on to the backend, and handlers would start to work under it.
	httpClient := &http.Client{Transport: rt, Timeout: cfg.RequestTimeout}
	syncClient := &http.Client{Transport: rt, Timeout: cfg.SyncTimeout}
	base := strings.TrimRight(cfg.BackendURL, "/")

	if cfg.AuthToken != "" {
		opts = append(opts, connect.WithInterceptors(authInterceptor(cfg.AuthToken)))
	}

	return &Clients{
		MarketData: apiv1connect.NewMarketDataServiceClient(httpClient, base, opts...),
		Portfolio: portfolioClient{
			PortfolioServiceClient: apiv1connect.NewPortfolioServiceClient(httpClient, base, opts...),
			sync:                   apiv1connect.NewPortfolioServiceClient(syncClient, base, opts...),
		},
		Automation: apiv1connect.NewAutomationServiceClient(httpClient, base, opts...),
		Analytics:  apiv1connect.NewAnalyticsServiceClient(httpClient, base, opts...),
		Settings:   apiv1connect.NewSettingsServiceClient(httpClient, base, opts...),
	}
}

// redirectError is a redirect that was not followed. The backend sends none, so
// something in front of it answered and the call was not carried out.
type redirectError struct{ target string }

func (e *redirectError) Error() string {
	return fmt.Sprintf("the server answered with a redirect to %s, which is not followed: it would take the token there. "+
		"Set GREEDY_EYE_BACKEND_URL to the address of the backend itself", e.target)
}

// noRedirects turns every redirect into an error, so that the token and the
// request stay with the address in the configuration: http.Client would send both
// on, even from https to http. CheckRedirect is not enough: it is not called for a
// redirect without a usable Location.
type noRedirects struct{ next http.RoundTripper }

func (t noRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp.StatusCode < 300 || resp.StatusCode > 399 {
		return resp, err
	}
	_ = resp.Body.Close()
	// The address may hold a password or a token, so only a part of it is shown.
	target := "no usable address"
	if u, err := resp.Location(); err == nil {
		target = u.Scheme + "://" + u.Host + u.EscapedPath()
	}
	return nil, &redirectError{target}
}

// authInterceptor sets "Authorization: Bearer <token>" on every outbound request
// so the backend's psina ForwardAuth can resolve the caller. Unary only; the MCP
// tools make no streaming calls.
func authInterceptor(token string) connect.UnaryInterceptorFunc {
	bearer := "Bearer " + token
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", bearer)
			return next(ctx, req)
		}
	}
}

// portfolioClient gives an account sync its own time limit. A sync can read a
// wallet's whole transfer history, by a request or by going on with one asked
// for earlier, so every sync gets the long limit and nothing else does.
type portfolioClient struct {
	apiv1connect.PortfolioServiceClient
	sync apiv1connect.PortfolioServiceClient
}

func (c portfolioClient) SyncAccount(ctx context.Context, req *connect.Request[apiv1.SyncAccountRequest]) (*connect.Response[apiv1.SyncAccountResponse], error) {
	return c.sync.SyncAccount(ctx, req)
}

// transport returns the HTTP transport and connect options suited to the protocol.
//
//   - "connect" (default): plain transport, Connect protocol over HTTP/1.1.
//   - "grpc" over https://: the plain transport negotiates HTTP/2 via ALPN.
//   - "grpc" over http://:  needs an explicit h2c (cleartext HTTP/2) transport.
func transport(cfg config.Config) (http.RoundTripper, []connect.ClientOption) {
	if cfg.Protocol != "grpc" {
		return http.DefaultTransport, nil
	}
	opts := []connect.ClientOption{connect.WithGRPC()}
	if strings.HasPrefix(cfg.BackendURL, "http://") {
		return h2cTransport(), opts
	}
	return http.DefaultTransport, opts
}

// h2cTransport dials cleartext HTTP/2 (h2c) for plaintext gRPC backends.
func h2cTransport() *http.Transport {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Transport{Protocols: protocols}
}
