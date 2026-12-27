// Package scheduler runs background cron jobs inside the eye binary:
// periodic automation rules (by RuleSchedule.CronExpression) and external
// price fetching. Single-instance by design — on multi-instance deployments
// enable the scheduler on exactly one node via config.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/robfig/cron/v3"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/automation"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

const (
	// ruleReloadSpec controls how often active rules are re-read from the
	// store. Cheap full reload instead of CRUD hooks: rule mutations take
	// effect within a minute.
	ruleReloadSpec = "@every 1m"
	// jobTimeout bounds a single job fire (rule execution or price fetch).
	jobTimeout = 5 * time.Minute
	// balanceSyncTimeout bounds one balance sweep. A heavy multi-chain wallet
	// takes ~22s on its own (see portfolio.syncTimeout), and the sweep runs
	// several accounts in sequence, so it needs a longer leash than a price
	// fetch. Whatever it does not reach stays stale and is picked first next
	// fire — the bound exists to stop a wedged provider from holding the job
	// open until the following one, not to cut the work short.
	balanceSyncTimeout = 15 * time.Minute
	// yieldHistorySpec is how often pools without past rates are looked for. A run
	// that has none costs one query; one that is still reading is not run twice.
	yieldHistorySpec = "@every 5m"
	// rulePageSize is the page size used when listing active rules.
	rulePageSize = 200
)

// RuleStore lists rules for scheduling. Satisfied by automation.Store.
type RuleStore interface {
	ListRules(ctx context.Context, opts automation.ListRulesOpts) ([]*entity.Rule, string, error)
}

// RuleExecutor executes a rule. Satisfied by *automation.Handler.
type RuleExecutor interface {
	ExecuteRule(ctx context.Context, req *connect.Request[apiv1.ExecuteRuleRequest]) (*connect.Response[apiv1.ExecuteRuleResponse], error)
}

// PriceFetcher fetches prices from external providers. Satisfied by *marketdata.Handler.
type PriceFetcher interface {
	FetchExternalPrices(ctx context.Context, req *connect.Request[apiv1.FetchExternalPricesRequest]) (*connect.Response[apiv1.FetchExternalPricesResponse], error)
}

// AssetRescorer rescores the catalogue for scam-filtering identity verdicts.
// Satisfied by *marketdata.Handler; the concrete report is logged by the
// rescorer itself, so the scheduler only needs the error.
type AssetRescorer interface {
	RescoreAssets(ctx context.Context) (marketdata.RescoreReport, error)
}

// UsageReporter reports outbound provider spend. Satisfied by
// *ratelimit.Registry. Optional: nil simply leaves the counts out of the log.
type UsageReporter interface {
	Snapshot() []ratelimit.Usage
}

// WaitingConfirmer moves executions that wait on a venue: it asks where each
// waiting trade is and records what changed. Satisfied by *automation.Handler.
type WaitingConfirmer interface {
	ConfirmWaiting(ctx context.Context) (moved int, err error)
}

// BalanceSweeper re-reads the balances of accounts that went stale and reports
// what one run did. Satisfied by *portfolio.Handler; the report is logged
// through the sweeper itself so every caller reports a sweep identically.
type BalanceSweeper interface {
	SyncDueAccounts(ctx context.Context, opts portfolio.SweepOpts) (portfolio.SweepReport, error)
	LogSweepReport(report portfolio.SweepReport, elapsed time.Duration)
}

// NewsIngester reads the news sources that are due and stores what is new.
// Satisfied by *analytics.Handler.
type NewsIngester interface {
	IngestNews(ctx context.Context) (analytics.NewsReport, error)
}

// YieldSnapshotter writes the daily record of DeFi pools. Satisfied by
// *marketdata.Handler.
type YieldSnapshotter interface {
	SnapshotYields(ctx context.Context) (marketdata.YieldSnapshotReport, error)
	ReadRateHistory(ctx context.Context) (marketdata.RateHistoryReport, error)
}

// ReferenceSyncer keeps a catalogue row for each of the largest coins.
// Satisfied by *marketdata.Handler.
type ReferenceSyncer interface {
	SyncReferenceCatalogue(ctx context.Context) (marketdata.ReferenceReport, error)
}

// Config holds scheduler settings.
type Config struct {
	// PriceFetchCron is the cron spec for the external price fetch job.
	// Empty disables the job.
	PriceFetchCron string
	// RescoreCron is the cron spec for the catalogue identity-rescore job.
	// Empty disables the job.
	RescoreCron string
	// BalanceSyncCron is the cron spec for the balance sweep: re-reading the
	// holdings of accounts nobody synced lately. Empty disables the job, which
	// leaves amounts to be refreshed by hand.
	BalanceSyncCron string
	// ConfirmCron is the cron spec for checking executions that wait on a
	// venue (a proposal awaiting signatures, a transaction awaiting its
	// block). Empty disables it.
	ConfirmCron string
	// NewsCron is the cron spec for the news job. Empty disables it.
	NewsCron string
	// YieldsCron is the cron spec for the daily record of DeFi pools. Empty
	// disables it.
	YieldsCron string
	// YieldHistory reads the past rates of pools the daily record names. It does
	// nothing without YieldsCron.
	YieldHistory bool
	// ReferenceCron is the cron spec for the job that keeps a catalogue row for
	// each of the largest coins. Empty disables it.
	ReferenceCron string
	// PayoutsCron is the cron spec for reading the payout schedules of held papers.
	// Empty disables it.
	PayoutsCron string
}

// ruleEntry tracks a scheduled rule so reloads can diff instead of rebuild.
type ruleEntry struct {
	id   cron.EntryID
	spec string
}

// Scheduler owns the cron instance and its jobs.
type Scheduler struct {
	cfg       Config
	cron      *cron.Cron
	rules     RuleStore
	exec      RuleExecutor
	prices    PriceFetcher
	rescorer  AssetRescorer
	usage     UsageReporter
	balances  BalanceSweeper
	confirmer WaitingConfirmer
	news      NewsIngester
	yields    YieldSnapshotter
	reference ReferenceSyncer
	payouts   PayoutScheduleReader
	sweepOpts portfolio.SweepOpts
	log       *slog.Logger

	// stopping ends the jobs that take longer than a shutdown may.
	stopping context.Context
	stop     context.CancelFunc

	mu      sync.Mutex
	entries map[string]ruleEntry // rule ID -> scheduled entry
}

// New validates the config and builds a stopped scheduler.
func New(cfg Config, rules RuleStore, exec RuleExecutor, prices PriceFetcher, rescorer AssetRescorer, log *slog.Logger) (*Scheduler, error) {
	if cfg.PriceFetchCron != "" {
		if _, err := cron.ParseStandard(cfg.PriceFetchCron); err != nil {
			return nil, fmt.Errorf("invalid priceFetchCron %q: %w", cfg.PriceFetchCron, err)
		}
	}
	if cfg.RescoreCron != "" {
		if _, err := cron.ParseStandard(cfg.RescoreCron); err != nil {
			return nil, fmt.Errorf("invalid rescoreCron %q: %w", cfg.RescoreCron, err)
		}
		// Rescore is turned off by an empty rescoreCron, not by a missing rescorer.
		if rescorer == nil {
			return nil, fmt.Errorf("rescoreCron %q is set but no rescorer was given", cfg.RescoreCron)
		}
	}
	if cfg.BalanceSyncCron != "" {
		if _, err := cron.ParseStandard(cfg.BalanceSyncCron); err != nil {
			return nil, fmt.Errorf("invalid balanceSyncCron %q: %w", cfg.BalanceSyncCron, err)
		}
	}
	if cfg.ConfirmCron != "" {
		if _, err := cron.ParseStandard(cfg.ConfirmCron); err != nil {
			return nil, fmt.Errorf("invalid confirmCron %q: %w", cfg.ConfirmCron, err)
		}
	}
	if cfg.NewsCron != "" {
		if _, err := cron.ParseStandard(cfg.NewsCron); err != nil {
			return nil, fmt.Errorf("invalid newsCron %q: %w", cfg.NewsCron, err)
		}
	}
	if cfg.YieldsCron != "" {
		if _, err := cron.ParseStandard(cfg.YieldsCron); err != nil {
			return nil, fmt.Errorf("invalid yieldsCron %q: %w", cfg.YieldsCron, err)
		}
	}
	if cfg.ReferenceCron != "" {
		if _, err := cron.ParseStandard(cfg.ReferenceCron); err != nil {
			return nil, fmt.Errorf("invalid referenceCron %q: %w", cfg.ReferenceCron, err)
		}
	}
	if cfg.PayoutsCron != "" {
		if _, err := cron.ParseStandard(cfg.PayoutsCron); err != nil {
			return nil, fmt.Errorf("invalid payoutsCron %q: %w", cfg.PayoutsCron, err)
		}
	}
	cl := &cronLogger{log: log}
	stopping, stop := context.WithCancel(context.Background())
	return &Scheduler{
		cfg:      cfg,
		cron:     cron.New(cron.WithChain(cron.Recover(cl), cron.SkipIfStillRunning(cl))),
		rules:    rules,
		exec:     exec,
		prices:   prices,
		rescorer: rescorer,
		log:      log,
		stopping: stopping,
		stop:     stop,
		entries:  make(map[string]ruleEntry),
	}, nil
}

// WithUsageReporter makes the price job log what each run cost the provider
// and what the period has cost so far. Optional: without it the job runs
// unchanged, just without the numbers.
func (s *Scheduler) WithUsageReporter(u UsageReporter) *Scheduler {
	s.usage = u
	return s
}

// WithBalanceSweeper enables the balance sweep. Without it BalanceSyncCron is
// inert: a deployment that runs no portfolio service has no balances to refresh.
// Zero opts mean the sweep's own defaults for staleness and per-fire budget.
func (s *Scheduler) WithBalanceSweeper(b BalanceSweeper, opts portfolio.SweepOpts) *Scheduler {
	s.balances = b
	s.sweepOpts = opts
	return s
}

// WithConfirmer enables checking waiting executions. ConfirmCron set without
// it is refused at Start: a schedule with nothing to run is a wiring mistake.
func (s *Scheduler) WithConfirmer(c WaitingConfirmer) *Scheduler {
	s.confirmer = c
	return s
}

// WithNewsIngester enables the news job. Without it NewsCron is inert: a
// deployment that does not serve analytics has no news to ingest.
func (s *Scheduler) WithNewsIngester(n NewsIngester) *Scheduler {
	s.news = n
	return s
}

// WithYieldSnapshotter enables the daily record of DeFi pools. YieldsCron set
// without it is refused at Start: a schedule with nothing to run is a wiring
// mistake.
func (s *Scheduler) WithYieldSnapshotter(y YieldSnapshotter) *Scheduler {
	s.yields = y
	return s
}

// WithReferenceSyncer enables the reference catalogue job. ReferenceCron set
// without it is refused at Start: a schedule with nothing to run is a wiring
// mistake.
func (s *Scheduler) WithReferenceSyncer(r ReferenceSyncer) *Scheduler {
	s.reference = r
	return s
}

// Start registers the static jobs, performs the initial rule load and starts
// the cron loop. Missed fires during downtime are skipped, never caught up:
// a stale trade plan is worse than no trade.
func (s *Scheduler) Start() error {
	if s.cfg.PriceFetchCron != "" {
		if _, err := s.cron.AddFunc(s.cfg.PriceFetchCron, s.fetchPrices); err != nil {
			return fmt.Errorf("register price fetch job: %w", err)
		}
	}
	if s.cfg.RescoreCron != "" {
		if _, err := s.cron.AddFunc(s.cfg.RescoreCron, s.rescoreAssets); err != nil {
			return fmt.Errorf("register asset rescore job: %w", err)
		}
	}
	if s.cfg.ConfirmCron != "" {
		if s.confirmer == nil {
			return fmt.Errorf("confirmCron %q is set but no confirmer was given", s.cfg.ConfirmCron)
		}
		if _, err := s.cron.AddFunc(s.cfg.ConfirmCron, s.confirmWaiting); err != nil {
			return fmt.Errorf("register waiting execution job: %w", err)
		}
	}
	if s.cfg.BalanceSyncCron != "" && s.balances != nil {
		if _, err := s.cron.AddFunc(s.cfg.BalanceSyncCron, s.syncBalances); err != nil {
			return fmt.Errorf("register balance sync job: %w", err)
		}
	}
	if s.cfg.NewsCron != "" && s.news != nil {
		if _, err := s.cron.AddFunc(s.cfg.NewsCron, s.ingestNews); err != nil {
			return fmt.Errorf("register news job: %w", err)
		}
	}
	if s.cfg.YieldsCron != "" {
		if s.yields == nil {
			return fmt.Errorf("yieldsCron %q is set but no snapshotter was given", s.cfg.YieldsCron)
		}
		if _, err := s.cron.AddFunc(s.cfg.YieldsCron, s.snapshotYields); err != nil {
			return fmt.Errorf("register yields job: %w", err)
		}
		if s.cfg.YieldHistory {
			if _, err := s.cron.AddFunc(yieldHistorySpec, s.readYieldHistory); err != nil {
				return fmt.Errorf("register yield history job: %w", err)
			}
		}
	}
	if s.cfg.ReferenceCron != "" {
		if s.reference == nil {
			return fmt.Errorf("referenceCron %q is set but no reference syncer was given", s.cfg.ReferenceCron)
		}
		if _, err := s.cron.AddFunc(s.cfg.ReferenceCron, s.syncReference); err != nil {
			return fmt.Errorf("register reference job: %w", err)
		}
	}
	if s.cfg.PayoutsCron != "" {
		if s.payouts == nil {
			return fmt.Errorf("payoutsCron %q is set but no reader was given", s.cfg.PayoutsCron)
		}
		if _, err := s.cron.AddFunc(s.cfg.PayoutsCron, s.readPayouts); err != nil {
			return fmt.Errorf("register payouts job: %w", err)
		}
	}
	if _, err := s.cron.AddFunc(ruleReloadSpec, func() { s.reloadRules(context.Background()) }); err != nil {
		return fmt.Errorf("register rule reload job: %w", err)
	}
	s.reloadRules(context.Background())
	s.cron.Start()
	return nil
}

// Stop halts new fires and waits for running jobs until ctx expires.
func (s *Scheduler) Stop(ctx context.Context) {
	stopped := s.cron.Stop()
	s.stop()
	select {
	case <-stopped.Done():
	case <-ctx.Done():
		s.log.Warn("scheduler stopped with jobs still running")
	}
}
