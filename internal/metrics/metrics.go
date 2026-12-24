// Package metrics exposes what this process counts to Prometheus.
//
// A scrape reads memory: it asks no provider and no database. What another
// package counts already (provider spend, the balance queue, price coverage) is
// read from there, never counted a second time here.
//
// Labels carry no account, address, amount or user, and every label has a bounded
// set of values; docs/monitoring.md states the worst case of each.
//
// A nil *Metrics is metrics turned off: its methods observe nothing.
package metrics

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/scheduler"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

// coverageTimeout bounds the one aggregate query made at start and after each
// price sweep.
const coverageTimeout = 10 * time.Second

// Metrics holds this process's metrics.
type Metrics struct {
	registry *prometheus.Registry

	rpcDuration  *prometheus.HistogramVec
	rpcErrors    *prometheus.CounterVec
	syncDuration *prometheus.HistogramVec
	syncAccounts *prometheus.GaugeVec
	// lastSweep has no labels; as a vector it stays absent until the first
	// sweep instead of reporting 1970.
	lastSweep *prometheus.GaugeVec
	coverage  atomic.Pointer[marketdata.PriceCoverage]
}

// New builds the metrics of a process whose provider requests go through keys.
func New(keys KeyStatsSource) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		rpcDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "eye_rpc_duration_seconds",
			Help: "Duration of served RPCs, failed ones included.",
			// 10 is the web client's default deadline, 180 the limit of a sync.
			Buckets: []float64{0.05, 0.1, 0.5, 1, 2.5, 10, 30, 180},
		}, []string{"method"}),
		rpcErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "eye_rpc_errors_total",
			Help: "Served RPCs that returned an error, by Connect code. All RPCs are eye_rpc_duration_seconds_count.",
		}, []string{"method", "code"}),
		syncDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "eye_account_sync_duration_seconds",
			Help: "Duration of account syncs, swept and requested, by kind of account and outcome.",
			// A heavy wallet takes about 22 s; a sync is cut off at 180.
			Buckets: []float64{1, 2.5, 5, 10, 20, 30, 60, 120, 180},
		}, []string{"kind", "outcome"}),
		syncAccounts: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "eye_sync_accounts",
			Help: "Accounts the last balance sweep found waiting (stale) or held back after repeated failures (standing_down).",
		}, []string{"state"}),
		lastSweep: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "eye_price_sweep_last_run_timestamp_seconds",
			Help: "When a price sweep of this process last ran to its end, whether or not it priced anything.",
		}, nil),
	}
	m.registry.MustRegister(m.rpcDuration, m.rpcErrors, m.syncDuration, m.syncAccounts, m.lastSweep,
		keyCollector{keys}, coverageCollector{&m.coverage})
	return m
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler(log *slog.Logger) http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelError),
	})
}

// RPCInterceptor times every served RPC. Outermost, it also sees calls the
// identity interceptors refuse.
func (m *Metrics) RPCInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		if m == nil {
			return next
		}
		return func(ctx context.Context, req connect.AnyRequest) (resp connect.AnyResponse, err error) {
			start := time.Now()
			// Deferred, so a handler that panics is counted too; its caller
			// gets no code at all, and internal is what comes closest.
			code := connect.CodeInternal
			defer func() {
				// Method names are unique across the services, and only
				// registered procedures get here.
				procedure := req.Spec().Procedure
				method := procedure[strings.LastIndex(procedure, "/")+1:]
				m.rpcDuration.WithLabelValues(method).Observe(time.Since(start).Seconds())
				if code != 0 {
					m.rpcErrors.WithLabelValues(method, code.String()).Inc()
				}
			}()
			resp, err = next(ctx, req)
			code = sentCode(err)
			return resp, err
		}
	}
}

// sentCode is the code the caller receives, zero for success. connect gives a bare
// context error its own code, but only after the interceptors.
func sentCode(err error) connect.Code {
	var coded *connect.Error
	switch {
	case err == nil:
		return 0
	case errors.As(err, &coded):
		return coded.Code()
	case errors.Is(err, context.Canceled):
		return connect.CodeCanceled
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return connect.CodeDeadlineExceeded
	default:
		return connect.CodeUnknown
	}
}

// syncKinds are the kinds of account that sync.
var syncKinds = []entity.AccountType{entity.AccountTypeWallet, entity.AccountTypeExchange, entity.AccountTypeBroker}

// ObserveSync is a portfolio.SyncObserver.
func (m *Metrics) ObserveSync(kind entity.AccountType, outcome portfolio.SyncOutcome, took time.Duration) {
	if m == nil {
		return
	}
	for _, k := range syncKinds {
		if k == kind {
			m.syncDuration.WithLabelValues(kind.String(), string(outcome)).Observe(took.Seconds())
		}
	}
}

// WatchBalances returns b with the queue each sweep reports kept as gauges.
// Called where accounts are served, it also creates every sync series at zero:
// increase() does not see a counter that appears at one, so the first failure
// after a start would be missed.
func (m *Metrics) WatchBalances(b scheduler.BalanceSweeper) scheduler.BalanceSweeper {
	if m == nil {
		return b
	}
	for _, k := range syncKinds {
		for _, o := range portfolio.SyncOutcomes {
			m.syncDuration.WithLabelValues(k.String(), string(o))
		}
	}
	return watchedBalances{b, m}
}

type watchedBalances struct {
	scheduler.BalanceSweeper
	m *Metrics
}

func (w watchedBalances) LogSweepReport(report portfolio.SweepReport, elapsed time.Duration) {
	// Negative is the report's "could not count"; the last known number stays.
	if report.Stale >= 0 {
		w.m.syncAccounts.WithLabelValues("stale").Set(float64(report.Stale))
	}
	if report.Deferred >= 0 {
		w.m.syncAccounts.WithLabelValues("standing_down").Set(float64(report.Deferred))
	}
	w.BalanceSweeper.LogSweepReport(report, elapsed)
}

// PriceSource sweeps prices and says how current they are. Satisfied by
// *marketdata.Handler.
type PriceSource interface {
	scheduler.PriceFetcher
	PriceCoverage(ctx context.Context) (*marketdata.PriceCoverage, error)
}

// WatchPrices returns p with price coverage re-read after each sweep. It reads
// it once at start too, since the log outlives a restart, and in the background:
// a slow database must not hold up the API.
func (m *Metrics) WatchPrices(p PriceSource, log *slog.Logger) scheduler.PriceFetcher {
	if m == nil {
		return p
	}
	w := &watchedPrices{PriceSource: p, m: m, log: log}
	go w.readCoverage(context.Background())
	return w
}

type watchedPrices struct {
	PriceSource
	m   *Metrics
	log *slog.Logger
	// reading keeps a slow read at start from replacing a later answer.
	reading sync.Mutex
}

func (w *watchedPrices) FetchExternalPrices(ctx context.Context, req *connect.Request[apiv1.FetchExternalPricesRequest]) (*connect.Response[apiv1.FetchExternalPricesResponse], error) {
	resp, err := w.PriceSource.FetchExternalPrices(ctx, req)
	if err == nil {
		w.m.lastSweep.WithLabelValues().SetToCurrentTime()
	}
	// The sweep may have used up its own deadline.
	w.readCoverage(context.WithoutCancel(ctx))
	return resp, err
}

func (w *watchedPrices) readCoverage(ctx context.Context) {
	w.reading.Lock()
	defer w.reading.Unlock()
	ctx, cancel := context.WithTimeout(ctx, coverageTimeout)
	defer cancel()
	c, err := w.PriceCoverage(ctx)
	if err != nil {
		// The last known answer stays and keeps ageing.
		w.log.Warn("metrics: price coverage not read", slog.Any("error", err))
		return
	}
	w.m.coverage.Store(c)
}
