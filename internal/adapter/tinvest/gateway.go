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
	"github.com/foxcool/greedy-eye/internal/adapter/requestlog"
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

// Gateway is what every client of one token shares: the retry allowance and
// the record of how its requests went. In memory only, so a restart forgets
// both.
type Gateway struct {
	policy RetryPolicy
	now    func() time.Time

	requests *requestlog.Log

	mu      sync.Mutex
	retries []time.Time
}

// NewGateway starts an empty record under a retry policy.
func NewGateway(policy RetryPolicy) *Gateway {
	g := &Gateway{policy: policy, now: time.Now}
	g.requests = requestlog.New(func() time.Time { return g.now() })
	return g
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

func (g *Gateway) note(err error) { g.requests.Note(err) }

// Trouble implements entity.TroubleReporter.
func (g *Gateway) Trouble() (entity.ProviderTrouble, bool) { return g.requests.Trouble() }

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
	if errors.Is(err, ratelimit.ErrNotSent) {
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
