package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/adapter/coingecko"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/adapter/rss"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/execution"
	"github.com/foxcool/greedy-eye/internal/metrics"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/provider"
	"github.com/foxcool/greedy-eye/internal/scheduler"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/automation"
	"github.com/foxcool/greedy-eye/internal/service/credentials"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/service/settings"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/foxcool/greedy-eye/internal/store/postgres"
	"github.com/getsentry/sentry-go"
	"github.com/robfig/cron/v3"
)

const ServiceName = "EYE"

// version is stamped at link time by GoReleaser (see .goreleaser.yaml), so a
// live instance can say which build it runs. Unstamped binaries report "dev"
// rather than a release they are not.
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	config, err := getConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	log := createLogger(config.Logger.Level)

	if err := validateRemotes(config); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	if err := validateMetrics(config); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	// Init sentry
	if config.Sentry.DSN != "" {
		err := sentry.Init(sentry.ClientOptions{
			Dsn:              config.Sentry.DSN,
			TracesSampleRate: config.Sentry.TracesSampleRate,
		})
		if err != nil {
			return fmt.Errorf("init sentry: %w", err)
		}
	}

	// Initialize database pool
	if config.DB.URL == "" {
		return fmt.Errorf("database URL cannot be empty")
	}

	pool, err := postgres.NewPool(context.Background(), config.DB.URL)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}

	defer func() {
		log.Info("Closing DB connection, flushing Sentry events...")
		pool.Close()
		sentry.Flush(2 * time.Second)
		log.Info("Bye")
	}()

	// Setup HTTP mux
	mux := http.NewServeMux()

	healthBody, err := healthPayload(version)
	if err != nil {
		return fmt.Errorf("encode health response: %w", err)
	}
	mux.HandleFunc("GET /eye/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(healthBody); err != nil {
			log.Error("Failed to write health response", slog.Any("error", err))
		}
	})

	mdStore := postgres.NewMarketDataStore(pool)

	// One request budget per provider credential, shared by every client built
	// from it. Clients are short-lived — the credentials resolver makes a new
	// one per account, per sync — so the budget cannot live inside them: a
	// sweep over three accounts would otherwise triple the rate the provider
	// sees, which is exactly how the Subscan plan limit was tripped.
	// Spend is persisted because plan allowances are monthly: a deploy would
	// otherwise hand the process a fresh quota while the provider keeps
	// counting, and the real limit would arrive as a surprise.
	// No operator overrides from configuration: a custom budget belongs to the
	// account that owns the key (see accountLimit). Built-in plans live in
	// internal/adapter/ratelimit.
	rateLimits := ratelimit.NewRegistry(
		ratelimit.WithUsageStore(postgres.NewProviderUsageStore(pool)))
	if err := rateLimits.Start(context.Background()); err != nil {
		return fmt.Errorf("restore provider usage: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Stop already logs the spend it could not persist.
		_ = rateLimits.Stop(ctx)
	}()

	var stats *metrics.Metrics // nil is off
	if config.Metrics.Listen != "" {
		stats = metrics.New(rateLimits)
		metricsServer, err := serveMetrics(config.Metrics.Listen, stats, log)
		if err != nil {
			return err
		}
		defer func() { _ = metricsServer.Close() }()
	}

	// Initialize accounts.data encryption at rest (ADR-005)
	encryptor, err := buildEncryptor(config, log)
	if err != nil {
		return err
	}
	var portfolioStoreOpts []postgres.PortfolioStoreOption
	if encryptor != nil {
		portfolioStoreOpts = append(portfolioStoreOpts, postgres.WithEncryptor(encryptor))
	}

	portfolioStore := postgres.NewPortfolioStore(pool, portfolioStoreOpts...)

	// Converge rows sealed under a key being rotated out or in an old data
	// layout. No-op when there is neither.
	startRekey(context.Background(), pool, encryptor, log)

	// One registry builds every adapter, so nothing here imports an adapter
	// package, and the account form lists exactly what this build can construct.
	providers := provider.New(rateLimits).
		WithTInvestRetries(config.TInvest.RetryPerRequest, config.TInvest.RetryPerHour)

	credResolver := credentials.NewResolver(credentials.Config{
		Source:          portfolioStore,
		WalletSyncers:   providers.WalletSyncers(),
		TransferReaders: providers.TransferReaders(),
		ExchangeSyncers: providers.ExchangeSyncers(),
		BrokerSyncers:   providers.BrokerSyncers(),
		// What a token reaches, so an operator never types a broker's account
		// id copied off a phone screen.
		BrokerAccountListers: providers.BrokerAccountListers(),
		PriceProviders:       providers.PriceProviders(),
		MacroReaders:         providers.MacroReaders(),
		KeylessMacroReaders:  providers.KeylessMacroReaders(),
		// Readers that need no credential. Without these a fresh instance syncs
		// nothing at all: a syncer is chosen from accounts carrying
		// onchain_lookup, and the wallet account holds only an address.
		KeylessWalletSyncers:  providers.KeylessWalletSyncers(),
		KeylessPriceProviders: providers.KeylessPriceProviders(),
		Log:                   log,
	})

	// Which build, then which sources. The two are asked in one breath and for
	// the same reason: when the numbers stop moving, "is the fix even running"
	// has to be answerable before "did it work".
	log.Info("greedy-eye starting", slog.String("version", version))
	log.LogAttrs(context.Background(), slog.LevelInfo, "active features", featureSnapshot(config, encryptor)...)

	logProviderInventory(context.Background(), credResolver, log)

	// Register Connect handlers
	userStore := postgres.NewUserStore(pool)
	interceptor := connect.WithInterceptors(rpcInterceptors(stats.RPCInterceptor(), config.Security.ServiceToken, userStore, log)...)
	// Cross-domain reads go to a local handler or, for a domain in remotes:,
	// to a client of the process that serves it. Call sites are the same.
	logRemotes(config, log)
	rc := newRemotes(config.Remotes, config.Security.ServiceToken, log)
	yields, err := yieldConfig(config)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	referencePeriod, err := referencePricePeriod(config)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	mdHandler := marketdata.NewHandler(mdStore, log).
		WithProviderSource(credResolver).
		WithMacroSource(credResolver).
		WithYields(providers.YieldSource(), mdStore, yields).
		WithRetryPause(config.Yields.RetryPause).
		WithPayouts(mdStore).
		// The sweep interval is what a provider divides its remaining plan
		// allowance by, so it comes from the cron spec rather than a second
		// config key that could disagree with it.
		WithRefreshWindow(sweepWindow(config.Scheduler.PriceFetchCron)).
		WithHoldingProvenance(holdingProvenance(rc, portfolioStore)).
		WithCuratedCoinIDs(coingecko.CuratedCoinIDs()).
		WithReferenceRanking(credResolver).
		WithReferencePrices(mdStore, postgres.NewSettingsStore(pool), referencePeriod)
	stopReads := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mdHandler.StopReads(ctx); err != nil {
			log.Warn("market data reads did not stop", slog.Any("error", err))
		}
	}
	// Before the request budgets and the database, which these reads use.
	defer stopReads()
	automationStore := postgres.NewAutomationStore(pool)
	automationHandler := automation.NewHandler(automationStore, log)
	// Built before the loop because two other services read from it: valuation
	// rules are a stored setting, and a total and a heatmap have to answer under
	// the same ones. Registering its route stays inside the loop, so a
	// deployment that does not serve settings still lets the local handler
	// answer in-process — the same shape as mdHandler above.
	settingsHandler := settings.NewHandler(postgres.NewSettingsStore(pool), log)

	mdClient := pick[apiv1connect.MarketDataServiceClient](rc, ServiceConfigTypeMarketData,
		mdHandler, apiv1connect.NewMarketDataServiceClient)
	settingsClient := pick[apiv1connect.SettingsServiceClient](rc, ServiceConfigTypeSettings,
		settingsHandler, apiv1connect.NewSettingsServiceClient)

	// Built before the loop for the same reason: analytics reads holdings
	// through it.
	pHandler := portfolio.NewHandler(portfolioStore, log).
		WithMarketDataClient(mdClient).
		WithSettingsClient(settingsClient).
		WithWalletSyncerSource(credResolver).
		WithTransferReaderSource(credResolver).
		WithLedgerConfirmations(config.Ledger.Confirmations).
		WithSwapSearch(config.Ledger.SwapSearch).
		WithPayouts(portfolioStore, !config.Payouts.TInvest).
		WithExchangeSyncerSource(credResolver).
		WithBrokerSyncerSource(credResolver).
		WithIncomePayerRefs(providers.IncomePayerRefs()).
		WithRecordedTransfers(providers.RecordedTransfers()).
		WithBrokerAccountListerSource(credResolver).
		// The registry that builds the clients also describes them to the
		// account form, so the two cannot drift.
		WithProviderCatalog(providers).
		// Price sources are resolved and rate-limited in this process, so their
		// health can be read here; see GetAccountHealth.
		WithPriceSourceHealth(credResolver).
		WithSyncObserver(stats.ObserveSync)
	pClient := pick[apiv1connect.PortfolioServiceClient](rc, ServiceConfigTypePortfolio,
		pHandler, apiv1connect.NewPortfolioServiceClient)
	// Execution reads the rule's account and prices, and in paper mode writes
	// fills, through the same clients any other domain would use.
	automationHandler.
		WithPortfolioClient(pClient).
		WithMarketDataClient(mdClient).
		WithEngines(execution.NewEngines(execution.DCA{})).
		// A manual account is traded on paper: fills move its holdings and
		// nothing leaves the process.
		WithVenues(execution.Venues{apiv1.AccountType_ACCOUNT_TYPE_MANUAL: execution.NewPaperVenue(pClient)})
	// The balance sweep runs against the portfolio service in this process.
	// A deployment without one has no balances of its own to refresh, so the
	// job stays unregistered rather than reaching across the network for them.
	var balanceSweeper scheduler.BalanceSweeper
	// The news job runs only where analytics serves news.
	var newsIngester scheduler.NewsIngester
	for _, svc := range config.Services {
		switch svc.Type {
		case ServiceConfigTypeMarketData:
			path, handler := apiv1connect.NewMarketDataServiceHandler(mdHandler, interceptor)
			mux.Handle(path, handler)
		case ServiceConfigTypePortfolio:
			path, handler := apiv1connect.NewPortfolioServiceHandler(pHandler, interceptor)
			mux.Handle(path, handler)
			balanceSweeper = stats.WatchBalances(pHandler)
		case ServiceConfigTypeAutomation:
			path, handler := apiv1connect.NewAutomationServiceHandler(automationHandler, interceptor)
			mux.Handle(path, handler)
		case ServiceConfigTypeAnalytics:
			aHandler := analytics.NewHandler(pClient, log).
				WithMarketDataClient(mdClient).
				WithSettingsClient(settingsClient).
				WithMarketRankingSource(credResolver).
				WithMarketSnapshots(mdStore, rankingSwept(config, referencePeriod)).
				WithNews(postgres.NewNewsStore(pool), rss.NewClient(rss.Config{}))
			newsIngester = aHandler
			path, handler := apiv1connect.NewAnalyticsServiceHandler(aHandler, interceptor)
			mux.Handle(path, handler)
		case ServiceConfigTypeSettings:
			path, handler := apiv1connect.NewSettingsServiceHandler(settingsHandler, interceptor)
			mux.Handle(path, handler)
		default:
			log.Warn("unknown service type, skipping", slog.String("type", svc.Type))
			continue
		}
		log.Info("registered service", slog.String("type", svc.Type))
	}

	// Start background scheduler (periodic rules + price fetch)
	var sched *scheduler.Scheduler
	if config.Scheduler.Enabled {
		var prices scheduler.PriceFetcher = mdHandler
		if config.Scheduler.PriceFetchCron != "" {
			prices = stats.WatchPrices(mdHandler, log)
		}
		sched, err = scheduler.New(scheduler.Config{
			PriceFetchCron:  config.Scheduler.PriceFetchCron,
			RescoreCron:     config.Scheduler.RescoreCron,
			BalanceSyncCron: config.Scheduler.BalanceSyncCron,
			ConfirmCron:     config.Scheduler.ConfirmCron,
			NewsCron:        config.Scheduler.NewsCron,
			YieldsCron:      config.yieldsCron(),
			YieldHistory:    config.Yields.RateHistory,
			ReferenceCron:   config.Scheduler.ReferenceCron,
			PayoutsCron:     config.payoutsCron(),
		}, automationStore, automationHandler, prices, mdHandler, log)
		if err != nil {
			return fmt.Errorf("init scheduler: %w", err)
		}
		sched = sched.WithUsageReporter(rateLimits).WithConfirmer(automationHandler).WithYieldSnapshotter(mdHandler).WithReferenceSyncer(mdHandler).WithPayoutReader(mdHandler)
		if balanceSweeper != nil {
			sched = sched.WithBalanceSweeper(balanceSweeper, portfolio.SweepOpts{
				MaxAge: config.Scheduler.BalanceMaxAge,
				Limit:  config.Scheduler.BalanceAccountsPerSweep,
			})
		}
		if newsIngester != nil {
			sched = sched.WithNewsIngester(newsIngester)
		}
		if err := sched.Start(); err != nil {
			return fmt.Errorf("start scheduler: %w", err)
		}
		log.Info("scheduler started",
			slog.String("price_fetch_cron", config.Scheduler.PriceFetchCron),
			slog.String("rescore_cron", config.Scheduler.RescoreCron),
			slog.String("balance_sync_cron", config.Scheduler.BalanceSyncCron),
			slog.String("confirm_cron", config.Scheduler.ConfirmCron),
			slog.String("news_cron", config.Scheduler.NewsCron),
			slog.String("yields_cron", config.yieldsCron()),
			slog.String("reference_cron", config.Scheduler.ReferenceCron),
			slog.Duration("reference_price_period", referencePeriod),
			slog.String("payouts_cron", config.payoutsCron()),
			slog.Bool("balance_sweep_wired", balanceSweeper != nil),
			slog.Bool("news_wired", newsIngester != nil))
	}

	// Serve HTTP/1.1 and cleartext HTTP/2 (h2c) for Connect. Since Go 1.24 this
	// is native via http.Server.Protocols — no golang.org/x/net/http2/h2c
	// wrapper (deprecated) needed; the browser reaches Connect without a
	// grpc-web proxy behind the TLS-terminating edge.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Addr:              fmt.Sprintf(":%d", config.Server.Port),
		Handler:           mux,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second, // mitigate Slowloris (gosec G112)
	}

	// Start server in background
	errCh := make(chan error, 1)
	go func() {
		log.Info("HTTP server starting", slog.Int("port", config.Server.Port))
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("serve HTTP: %w", err)
		}
	}()

	// Wait for shutdown signal or error
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-quit:
		log.Info("Received shutdown signal", slog.String("signal", sig.String()))
	case err := <-errCh:
		return err
	}

	// Graceful shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Stop the scheduler first so no new in-process calls start while
	// the HTTP server drains.
	if sched != nil {
		sched.Stop(ctx)
	}

	// Before the server drains, which waits for the calls that wait for a read.
	stopReads()

	if err := server.Shutdown(ctx); err != nil {
		log.Error("HTTP server shutdown error", slog.Any("error", err))
		return err
	}

	log.Info("Server stopped gracefully")
	return nil
}

func createLogger(level string) *slog.Logger {
	var logLevel slog.Level
	switch strings.ToLower(level) {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
}

func loggingInterceptor(log *slog.Logger) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			start := time.Now()
			resp, err := next(ctx, req)
			attrs := []any{
				slog.String("procedure", req.Spec().Procedure),
				slog.Duration("duration", time.Since(start)),
				slog.Bool("error", err != nil),
			}
			if err != nil {
				attrs = append(attrs, slog.String("error_msg", err.Error()))
			}
			log.Info("request", attrs...)
			return resp, err
		}
	}
}

// rpcInterceptors is what every request to every service passes, outermost first.
func rpcInterceptors(stats connect.Interceptor, serviceToken string, users middleware.UserProvisioner, log *slog.Logger) []connect.Interceptor {
	return []connect.Interceptor{
		stats,
		middleware.ServiceIdentityInterceptor(serviceToken),
		middleware.UserProvisioningInterceptor(users, log),
		loggingInterceptor(log),
		callerInterceptor(),
		middleware.TimestampInterceptor(),
	}
}

// callerInterceptor names the RPC as the caller of whatever provider requests it
// makes, so a plan's spend can be traced to the procedure that spent it.
// A call that arrives already named came from a sibling carrying its caller
// (middleware.HeaderSpendCaller); the hop is transport, not a new entry point,
// so it keeps the name it would have had in one process.
func callerInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if spend.CallerFromContext(ctx) != spend.Unlabelled {
				return next(ctx, req)
			}
			return next(spend.WithCaller(ctx, rpcCaller(req.Spec().Procedure)), req)
		}
	}
}

// rpcCaller turns "/eye.v1.MarketDataService/FetchExternalPrices" into
// "rpc:FetchExternalPrices": method names are unique across the services.
func rpcCaller(procedure string) string {
	return "rpc:" + procedure[strings.LastIndex(procedure, "/")+1:]
}

// healthPayload is the body of GET /eye/health, carrying the build version so a
// deploy can be verified directly. status and service keep their existing
// values for whatever already matches on them. JSON-encoded because ver comes
// from a link-time flag and may contain a quote.
func healthPayload(ver string) ([]byte, error) {
	return json.Marshal(map[string]string{
		"status":  "ok",
		"service": "greedy-eye",
		"version": ver,
	})
}

// logProviderInventory logs, once at startup, every provider with whether
// unattended work resolves it and from which kind of account, then the
// market-data accounts it skipped. Credentials live in the database, so a missing key
// would otherwise surface only as a silent sweep hours later.
// Resolved with no user in context: the scheduler's own view.
func logProviderInventory(ctx context.Context, resolver *credentials.Resolver, log *slog.Logger) {
	inventory, err := resolver.Inventory(ctx)
	if err != nil {
		log.Error("could not take stock of providers", slog.Any("error", err))
		return
	}

	// One line, so one boot's answer can be grepped and diffed against the next.
	attrs := make([]any, 0, len(inventory.Providers))
	for _, p := range inventory.Providers {
		attrs = append(attrs, slog.String(p.Provider, p.String()))
	}
	log.Info("provider inventory without a user", slog.Group("providers", attrs...))

	for _, s := range inventory.Skipped {
		if s.Kind == entity.SkipDisabled {
			// The owner's decision, not a fault: named, not warned about.
			log.Info("a disabled account carrying market data is not used",
				slog.String("provider", s.Provider),
				slog.String("account_id", s.AccountID))
			continue
		}
		log.Warn("an account carrying market data is not used by unattended work",
			slog.String("provider", s.Provider),
			slog.String("account_id", s.AccountID),
			slog.String("reason", s.Reason))
	}
}

// sweepWindow is how long the price job waits between runs, read off its own
// cron spec by asking when it would fire twice. An unparsable or disabled spec
// yields zero, which leaves sweeps unbudgeted rather than guessing.
func sweepWindow(spec string) time.Duration {
	if spec == "" {
		return 0
	}
	sched, err := cron.ParseStandard(spec)
	if err != nil {
		return 0
	}
	first := sched.Next(time.Now())
	return sched.Next(first).Sub(first)
}
