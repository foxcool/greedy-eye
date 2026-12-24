package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// A plaintext gRPC backend speaks HTTP/2 without TLS; the client must not fall
// back to HTTP/1.1, which a gRPC server refuses.
func TestH2CClientSpeaksCleartextHTTP2(t *testing.T) {
	var proto int
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto = r.ProtoMajor
	}))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()

	resp, err := (&http.Client{Transport: h2cTransport()}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if proto != 2 {
		t.Fatalf("request arrived over HTTP/%d, want cleartext HTTP/2", proto)
	}
}

// slowBackend answers a sync after longer than the short limit of the test, and
// a list of portfolios never.
type slowBackend struct {
	apiv1connect.UnimplementedPortfolioServiceHandler
	deadlineSent bool
}

func (b *slowBackend) SyncAccount(ctx context.Context, _ *connect.Request[apiv1.SyncAccountRequest]) (*connect.Response[apiv1.SyncAccountResponse], error) {
	_, b.deadlineSent = ctx.Deadline()
	time.Sleep(300 * time.Millisecond)
	return connect.NewResponse(&apiv1.SyncAccountResponse{HoldingsUpserted: 7}), nil
}

func (b *slowBackend) ListPortfolios(ctx context.Context, _ *connect.Request[apiv1.ListPortfoliosRequest]) (*connect.Response[apiv1.ListPortfoliosResponse], error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestTimeouts: a sync outlives REQUEST_TIMEOUT, is still bounded by its own
// limit, and any other call fails fast, over each transport.
func TestTimeouts(t *testing.T) {
	for _, protocol := range []string{"connect", "grpc"} {
		t.Run(protocol, func(t *testing.T) {
			b := &slowBackend{}
			mux := http.NewServeMux()
			mux.Handle(apiv1connect.NewPortfolioServiceHandler(b))
			srv := httptest.NewUnstartedServer(mux)
			srv.Config.Protocols = new(http.Protocols)
			srv.Config.Protocols.SetHTTP1(true)
			srv.Config.Protocols.SetUnencryptedHTTP2(true)
			srv.Start()
			defer srv.Close()

			cfg := config.Config{BackendURL: srv.URL, Protocol: protocol, RequestTimeout: 100 * time.Millisecond, SyncTimeout: time.Minute}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			sync := func(cfg config.Config) (*connect.Response[apiv1.SyncAccountResponse], error) {
				return New(cfg).Portfolio.SyncAccount(context.Background(), connect.NewRequest(&apiv1.SyncAccountRequest{}))
			}

			resp, err := sync(cfg)
			if err != nil || resp.Msg.GetHoldingsUpserted() != 7 {
				t.Errorf("a sync longer than REQUEST_TIMEOUT: %v, %v", resp, err)
			}
			if b.deadlineSent {
				t.Error("the backend was given a deadline and would stop its work at it")
			}
			_, err = New(cfg).Portfolio.ListPortfolios(ctx, connect.NewRequest(&apiv1.ListPortfoliosRequest{}))
			if err == nil || ctx.Err() != nil {
				t.Errorf("another call is not bounded by REQUEST_TIMEOUT: %v", err)
			}
			cfg.SyncTimeout = 50 * time.Millisecond
			if _, err := sync(cfg); connect.CodeOf(err) != connect.CodeDeadlineExceeded {
				t.Errorf("a sync is not bounded by SYNC_TIMEOUT: %v", err)
			}
		})
	}
}
