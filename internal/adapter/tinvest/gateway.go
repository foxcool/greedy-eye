package tinvest

import (
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// RetryPolicy bounds how often a stalled request is asked again. A zero in
// either field turns retries off.
type RetryPolicy struct {
	PerRequest int
	// PerHour is the total for one token over any sixty minutes, whichever
	// account or job asks. It is what a gateway that stalls on everything costs.
	PerHour int
}

const (
	// troubleWindow and troubleCalls bound what Trouble judges by: the last
	// calls, none older than the window. A broker account is read twice a day,
	// so the window has to hold a day of it.
	troubleWindow = 24 * time.Hour
	troubleCalls  = 20
	// troubleMinFailed and troubleShare are when failures become trouble: at
	// least two, and a quarter of the calls. The gateway refuses about one call
	// in seven on an ordinary day (measured 2026-12-22) and half on a bad one.
	troubleMinFailed = 2
	troubleShare     = 4
)

// Gateway is what every client of one token shares: the retry allowance and
// the record of how its requests went. In memory only, so a restart forgets
// both.
type Gateway struct {
	policy RetryPolicy
	now    func() time.Time

	mu      sync.Mutex
	retries []time.Time
	calls   []gatewayCall
}

type gatewayCall struct {
	at  time.Time
	err string // empty: answered
}

// NewGateway starts an empty record under a retry policy.
func NewGateway(policy RetryPolicy) *Gateway {
	return &Gateway{policy: policy, now: time.Now}
}

// takeRetry spends one retry of the hour, or reports that none is left.
func (g *Gateway) takeRetry() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	for len(g.retries) > 0 && now.Sub(g.retries[0]) >= time.Hour {
		g.retries = g.retries[1:]
	}
	if len(g.retries) >= g.policy.PerHour {
		return false
	}
	g.retries = append(g.retries, now)
	return true
}

func (g *Gateway) note(err error) {
	call := gatewayCall{at: g.now()}
	if err != nil {
		call.err = err.Error()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, call)
	if len(g.calls) > troubleCalls {
		g.calls = g.calls[len(g.calls)-troubleCalls:]
	}
}

// Trouble implements entity.TroubleReporter.
func (g *Gateway) Trouble() (entity.ProviderTrouble, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out entity.ProviderTrouble
	oldest := g.now().Add(-troubleWindow)
	for _, c := range g.calls {
		if c.at.Before(oldest) {
			continue
		}
		out.Total++
		if c.err == "" {
			continue
		}
		if out.Failed == 0 {
			out.Since = c.at
		}
		out.Failed++
		out.LastError = c.err
	}
	return out, out.Failed >= troubleMinFailed && out.Failed*troubleShare >= out.Total
}

// Trouble reports how the requests of this account's token have been going.
func (s *BrokerSyncer) Trouble() (entity.ProviderTrouble, bool) { return s.client.gateway.Trouble() }

// Trouble reports how the requests of this provider's token have been going.
func (p *Provider) Trouble() (entity.ProviderTrouble, bool) { return p.client.gateway.Trouble() }

// stalledError is a request the gateway took and did not answer whole. Every
// call this client makes is a read, so asking again changes nothing there.
type stalledError struct{ err error }

func (e *stalledError) Error() string { return e.err.Error() }
func (e *stalledError) Unwrap() error { return e.err }

func stalledStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// stalledTransport reports whether a request that got no response had reached
// the gateway: the client's own timeout, which is as long as the gateway's and
// often fires first, or a connection dropped while waiting. A connection that
// was never made is a refusal, and a request our own limiter held back was
// never sent.
func stalledTransport(err error) bool {
	if errors.Is(err, ratelimit.ErrFrozen) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return false
	}
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout() ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}
