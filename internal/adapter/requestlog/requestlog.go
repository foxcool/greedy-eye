// Package requestlog remembers how a provider's recent requests went, so that
// health can be read from the work already done and never costs a request.
package requestlog

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/foxcool/greedy-eye/internal/adapter/internal/urlerr"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/spend"
)

const (
	// Window and Calls bound what Trouble judges by: the last calls, none older
	// than the window. A broker account is read twice a day, so the window has
	// to hold a day of it.
	Window = 24 * time.Hour
	Calls  = 20
	// minFailed and failedShare are when failures become trouble: at least two,
	// and a quarter of the calls. The T-Invest gateway refuses about one call in
	// seven on an ordinary day (measured 2026-12-22) and half on a bad one.
	minFailed   = 2
	failedShare = 4
	// recovered is how many answers in a row end an outage.
	recovered = 3
)

// Log is the record of one credential's requests, shared by every client of it.
// In memory only, so a restart forgets it.
type Log struct {
	now func() time.Time

	mu    sync.Mutex
	calls []call
	asked time.Time // the last request, whatever came of it
}

type call struct {
	at  time.Time
	err error // nil: answered
}

// New starts an empty record. A nil clock means time.Now.
func New(now func() time.Time) *Log {
	if now == nil {
		now = time.Now
	}
	return &Log{now: now}
}

// Note records a request: a nil err is one the provider answered. The request's
// address is kept out of the record: it may carry a key.
func (l *Log) Note(err error) {
	err = urlerr.Strip(err)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.add(err)
}

func (l *Log) add(err error) {
	l.asked = l.now()
	l.calls = append(l.calls, call{at: l.asked, err: err})
	if len(l.calls) > Calls {
		l.calls = l.calls[len(l.calls)-Calls:]
	}
}

// noteAnswered records an answer. The third in a row ends an outage: failures
// that came two or more together are forgotten. One answer is not enough, since a
// pass over several endpoints may meet one that works every time. A lone failure
// between answers stays, to be judged by its share.
func (l *Log) noteAnswered() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.add(nil)
	failed := func(i int) bool { return i >= 0 && i < len(l.calls) && l.calls[i].err != nil }
	for i := len(l.calls) - recovered; i < len(l.calls); i++ {
		if i < 0 || failed(i) {
			return
		}
	}
	kept := make([]call, 0, len(l.calls))
	for i, c := range l.calls {
		if !failed(i) || !failed(i-1) && !failed(i+1) {
			kept = append(kept, c)
		}
	}
	l.calls = kept
}

// noteAsked records that the provider was asked and its reply proves neither
// health nor failure.
func (l *Log) noteAsked() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = l.now()
}

// Trouble implements entity.TroubleReporter.
func (l *Log) Trouble() (entity.ProviderTrouble, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out entity.ProviderTrouble
	oldest := l.now().Add(-Window)
	out.Asked = l.asked.After(oldest)
	for _, c := range l.calls {
		if c.at.Before(oldest) {
			continue
		}
		out.Total++
		if c.err == nil {
			continue
		}
		if out.Failed == 0 {
			out.Since = c.at
		}
		out.Failed++
		out.LastError = c.err.Error()
	}
	return out, out.Failed >= minFailed && out.Failed*failedShare >= out.Total
}

// LastFailure is the newest failure on record, nil when there is none.
func (l *Log) LastFailure() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.calls) - 1; i >= 0; i-- {
		if l.calls[i].err != nil {
			return l.calls[i].err
		}
	}
	return nil
}

// Do makes the request and records how it went.
//
// A caller that gave up and a request our own limiter held back say nothing
// about the provider and are not recorded.
func (l *Log) Do(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req) // #nosec G704 -- each adapter builds the request for its own fixed host
	switch {
	case err != nil:
		if req.Context().Err() == nil && !spend.KeyRefused(err) && !errors.Is(err, ratelimit.ErrNotSent) {
			l.Note(err)
		}
		return nil, err
	case refused(resp.StatusCode):
		l.Note(fmt.Errorf("unexpected status %d", resp.StatusCode))
	case resp.StatusCode >= http.StatusBadRequest:
		l.noteAsked()
	default:
		resp.Body = &watchedBody{ReadCloser: resp.Body, log: l, req: req}
	}
	return resp, nil
}

// refused reports whether a status means the provider does not serve us: its
// own failure, a dead key, or a block of this host. Any other error is about the
// one request, or asks us to slow down, which is the rate limiter's to report: it
// is not a failure, and not proof of health either.
func refused(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusUnavailableForLegalReasons:
		return true
	}
	return status >= http.StatusInternalServerError
}

// watchedBody records the request once its body has been read, since a provider
// can stall in the middle of an answer. Used by one goroutine, as any body is.
type watchedBody struct {
	io.ReadCloser
	log   *Log
	req   *http.Request
	noted bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.note(err)
	}
	return n, err
}

func (b *watchedBody) Close() error {
	b.note(nil)
	return b.ReadCloser.Close()
}

func (b *watchedBody) note(err error) {
	if b.noted {
		return
	}
	b.noted = true
	switch {
	case err == nil || errors.Is(err, io.EOF):
		b.log.noteAnswered()
	case b.req.Context().Err() == nil:
		b.log.Note(fmt.Errorf("read response: %w", err))
	}
}
