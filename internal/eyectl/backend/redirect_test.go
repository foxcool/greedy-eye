package backend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// TestRedirectIsNotFollowed: neither the token nor the request goes to the
// address a redirect names, over either protocol and with either time limit. The
// error names that address, and a write is known not to have been done.
func TestRedirectIsNotFollowed(t *testing.T) {
	reached := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer target.Close()

	calls := map[string]func(*Clients) error{
		"read": func(c *Clients) error {
			_, err := c.Portfolio.ListPortfolios(context.Background(), connect.NewRequest(&apiv1.ListPortfoliosRequest{}))
			return err
		},
		"write": func(c *Clients) error {
			_, err := c.Portfolio.SetBudget(context.Background(), connect.NewRequest(&apiv1.SetBudgetRequest{PortfolioId: "p"}))
			return err
		},
		"sync": func(c *Clients) error {
			_, err := c.Portfolio.SyncAccount(context.Background(), connect.NewRequest(&apiv1.SyncAccountRequest{}))
			return err
		},
	}
	for _, protocol := range []string{"connect", "grpc"} {
		for _, status := range []int{301, 302, 303, 307, 308} {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.Path, status)
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			old := http.DefaultTransport
			http.DefaultTransport = srv.Client().Transport
			c := New(config.Config{BackendURL: srv.URL, AuthToken: "psn_test", Protocol: protocol, RequestTimeout: 5 * time.Second, SyncTimeout: 5 * time.Second})
			for name, call := range calls {
				reached = false
				err := call(c)
				if reached {
					t.Errorf("%s, %d, %s: the redirect was followed", protocol, status, name)
				}
				if err == nil || !strings.Contains(err.Error(), "redirect to "+target.URL) {
					t.Errorf("%s, %d, %s: the error does not name the address: %v", protocol, status, name, err)
				}
				var unknown *UnknownOutcomeError
				if errors.As(err, &unknown) {
					t.Errorf("%s, %d, %s: a redirected call was not carried out: %v", protocol, status, name, err)
				}
			}
			http.DefaultTransport = old
			srv.Close()
		}
	}
}

// TestRedirectAddress: a write answered with any redirect, one without a usable
// address too, is known not to have been done, and the error repeats no secret
// that the address may hold.
func TestRedirectAddress(t *testing.T) {
	const secret = "hunter2"
	for _, protocol := range []string{"connect", "grpc"} {
		for _, status := range []int{300, 301, 302, 303, 304, 307, 308} {
			for location, says := range map[string]string{
				"":                         "no usable address",
				"http://" + secret + "@[x": "no usable address",
				"https://user:" + secret + "@eye.example.com/login?token=" + secret + "#" + secret: "redirect to https://eye.example.com/login,",
			} {
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if location != "" {
						w.Header().Set("Location", location)
					}
					w.WriteHeader(status)
				}))
				srv.Config.Protocols = new(http.Protocols)
				srv.Config.Protocols.SetHTTP1(true)
				srv.Config.Protocols.SetUnencryptedHTTP2(true)
				srv.Start()
				c := New(config.Config{BackendURL: srv.URL, AuthToken: "psn_test", Protocol: protocol, RequestTimeout: 5 * time.Second, SyncTimeout: 5 * time.Second})
				_, err := c.Portfolio.SetBudget(context.Background(), connect.NewRequest(&apiv1.SetBudgetRequest{PortfolioId: "p"}))
				srv.Close()
				var unknown *UnknownOutcomeError
				if err == nil || errors.As(err, &unknown) || !strings.Contains(err.Error(), says) || strings.Contains(err.Error(), secret) {
					t.Errorf("%s, %d to %q: %v, want %q", protocol, status, location, err, says)
				}
			}
		}
	}
}
