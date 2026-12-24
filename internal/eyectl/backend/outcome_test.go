package backend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// TestUnknownOutcome: a write is unknown when it was sent and the backend did
// not say how it ended, over each protocol. Anything else is known.
func TestUnknownOutcome(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "from the proxy", code) }
	}
	answer := func(code connect.Code) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_ = connect.NewErrorWriter().Write(w, r, connect.NewError(code, errors.New("from the backend")))
		}
	}
	for _, protocol := range []string{"connect", "grpc"} {
		for _, tc := range []struct {
			name    string
			handler http.HandlerFunc
			unknown bool
		}{
			{"the time ran out", func(http.ResponseWriter, *http.Request) { time.Sleep(200 * time.Millisecond) }, true},
			{"the connection broke", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true},
			{"a proxy gave up waiting", status(http.StatusGatewayTimeout), true},
			{"a proxy lost the backend", status(http.StatusBadGateway), true},
			{"a proxy refused the token", status(http.StatusUnauthorized), false},
			{"the backend's work was cut short", answer(connect.CodeDeadlineExceeded), true},
			{"the backend refused", answer(connect.CodePermissionDenied), false},
			{"the backend failed", answer(connect.CodeInternal), false},
			{"nobody listens", nil, false},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				srv := httptest.NewUnstartedServer(tc.handler)
				srv.Config.Protocols = new(http.Protocols)
				srv.Config.Protocols.SetHTTP1(true)
				srv.Config.Protocols.SetUnencryptedHTTP2(true)
				srv.Start()
				defer srv.Close()
				if tc.handler == nil {
					srv.Close()
				}
				c := New(config.Config{BackendURL: srv.URL, Protocol: protocol, RequestTimeout: 100 * time.Millisecond, SyncTimeout: time.Minute})

				_, err := c.Portfolio.CreateAccount(context.Background(), connect.NewRequest(&apiv1.CreateAccountRequest{}))
				var unknown *UnknownOutcomeError
				if err == nil || errors.As(err, &unknown) != tc.unknown {
					t.Errorf("a write: unknown must be %t, got %v", tc.unknown, err)
				}
				// The same trouble leaves nothing open for a read and for a plan.
				_, read := c.Portfolio.ListPortfolios(context.Background(), connect.NewRequest(&apiv1.ListPortfoliosRequest{}))
				_, plan := c.Portfolio.ImportPositions(context.Background(), connect.NewRequest(&apiv1.ImportPositionsRequest{DryRun: true}))
				for _, err := range []error{read, plan} {
					if err == nil || errors.As(err, &unknown) {
						t.Errorf("a read or a plan: got %v", err)
					}
				}
			})
		}
	}
}
