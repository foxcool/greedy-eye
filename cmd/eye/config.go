package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/json"
	"github.com/knadh/koanf/parsers/toml"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/shopspring/decimal"
	"github.com/spf13/pflag"
)

// Config is application config struct
type Config struct {
	Logger struct {
		Level string `koanf:"level"`
	} `koanf:"logger"`
	Sentry struct {
		DSN              string  `koanf:"dsn"`
		TracesSampleRate float64 `koanf:"tracesSampleRate"`
	} `koanf:"sentry"`
	DB struct {
		URL string `koanf:"url"`
	} `koanf:"db"`
	Server struct {
		Port int `koanf:"port"`
	} `koanf:"server"`
	Metrics struct {
		// Listen is the address GET /metrics is served on: ":9100". Empty is
		// off. Never the API's port, which the proxy publishes.
		Listen string `koanf:"listen"`
	} `koanf:"metrics"`
	Services []ServiceConfig `koanf:"services"`
	// Remotes maps a domain served by another process to its base URL
	// (http://host:port, h2c). A domain absent here is called in-process.
	// Setting any requires security.serviceToken.
	Remotes map[string]string `koanf:"remotes"`
	// Loopback lets a domain sit in services and remotes at once, so one
	// process calls itself over the wire. For test stands only: it proves
	// cross-domain calls survive serialization, and costs a hop per call.
	Loopback bool `koanf:"loopback"`
	Security struct {
		// MasterKey holds one or more base64-encoded 32-byte keys for
		// accounts.data encryption at rest (ADR-005), comma-separated. Empty =
		// plaintext mode.
		//
		// The FIRST key is current and the only one written with; any others are
		// accepted on read so rows sealed before a rotation stay readable.
		// Rotating is prepending a key and restarting — the rekey job re-seals
		// everything in the background and logs when the tail can be dropped.
		MasterKey string `koanf:"masterKey"`
		// ServiceToken is the secret sibling services present to each other in
		// a split deployment. Empty refuses every service call.
		ServiceToken string `koanf:"serviceToken"`
	} `koanf:"security"`
	Scheduler struct {
		Enabled bool `koanf:"enabled"`
		// PriceFetchCron is the cron spec for periodic external price
		// fetching. Empty disables the price job.
		// Key is lowercase on purpose: env vars produce lowercase koanf
		// keys, and a camelCase default key would shadow the env override.
		PriceFetchCron string `koanf:"pricefetchcron"`
		// RescoreCron is the cron spec for the catalogue identity-rescore job
		// (scam-filtering). Empty disables it. Lowercase key for the same
		// env-override reason as pricefetchcron.
		RescoreCron string `koanf:"rescorecron"`
		// BalanceSyncCron is the cron spec for the balance sweep: re-reading
		// the holdings of accounts nobody synced lately. Empty disables it,
		// which leaves amounts to be refreshed by hand while the price sweep
		// keeps re-pricing them hourly.
		BalanceSyncCron string `koanf:"balancesynccron"`
		// ConfirmCron is the cron spec for checking rule executions that wait
		// on a venue: a proposal for signatures, a transaction for its block.
		// Empty disables it. Lowercase key, as above.
		ConfirmCron string `koanf:"confirmcron"`
		// NewsCron is the cron spec for the news job. Empty disables it.
		// Lowercase key, as above.
		NewsCron string `koanf:"newscron"`
		// YieldsCron is the cron spec for the daily record of DeFi pools. Empty
		// disables it. Lowercase key, as above.
		YieldsCron string `koanf:"yieldscron"`
		// ReferenceCron is the cron spec for the job that keeps a catalogue row
		// for each of the 100 largest coins. Empty disables it. Lowercase key,
		// as above.
		ReferenceCron string `koanf:"referencecron"`
		// PayoutsCron is the cron spec for reading the payout schedules of held
		// papers. Empty disables it. Lowercase key, as above.
		PayoutsCron string `koanf:"payoutscron"`
		// ReferencePricePeriod is how often the price sweep also refreshes the
		// values of the 100 largest coins, in the request it already sends:
		// the market heatmap and the rows of coins nobody holds. "0" or empty
		// turns that off and leaves the rest of the sweep as it is.
		ReferencePricePeriod string `koanf:"referencepriceperiod"`
		// BalanceMaxAge is how old an account's newest holding may be before
		// the sweep re-reads it. Zero uses the service default (12h): an
		// amount changes when its owner moves money, not when a market ticks.
		BalanceMaxAge time.Duration `koanf:"balancemaxage"`
		// BalanceAccountsPerSweep caps how many accounts one fire syncs, which
		// is what keeps the sweep inside a metered provider plan. Zero uses the
		// service default (2). Accounts it skips stay stale and sort first next
		// fire.
		BalanceAccountsPerSweep int `koanf:"balanceaccountspersweep"`
	} `koanf:"scheduler"`
	// Yields is how rates are judged and recorded; see
	// marketdata.YieldConfig. Decimal strings, never floats.
	Yields struct {
		// Pools, LendingDeposits and RateHistory turn their requests off when false.
		Pools           bool `koanf:"pools"`
		LendingDeposits bool `koanf:"lendingdeposits"`
		RateHistory     bool `koanf:"ratehistory"`
		// Fred, Cbr, TInvest and Moex are asked by GetYieldRates unless false.
		// Prices, macro rates and account sync do not depend on them.
		Fred    bool `koanf:"fred"`
		Cbr     bool `koanf:"cbr"`
		TInvest bool `koanf:"tinvest"`
		Moex    bool `koanf:"moex"`
		// RetryPause is how long GetYieldRates and GetMacroRates do not ask a
		// source again after it failed. Zero asks on every call.
		RetryPause       time.Duration `koanf:"retrypause"`
		MinSizeUSD       string        `koanf:"minsizeusd"`
		HighRateMultiple string        `koanf:"highratemultiple"`
		RewardShare      string        `koanf:"rewardshare"`
		HighPremium      string        `koanf:"highpremium"`
		AlertRatePoints  string        `koanf:"alertratepoints"`
		AlertOutflow1d   string        `koanf:"alertoutflow1d"`
		AlertOutflow7d   string        `koanf:"alertoutflow7d"`
	} `koanf:"yields"`
	Payouts struct {
		// TInvest turns the only source of payout schedules off when false: it is
		// not asked, and GetUpcomingPayouts shows none of what was read. Both the
		// process that runs the scheduler and the one that serves portfolios read it.
		TInvest bool `koanf:"tinvest"`
	} `koanf:"payouts"`
	TInvest struct {
		// RetryPerRequest is how often a request the T-Invest gateway did not
		// answer (502, 503, 504, a stalled or cut answer) is asked again.
		RetryPerRequest int `koanf:"retryperrequest"`
		// RetryPerHour caps those retries for one token. Zero in either turns
		// retries off.
		RetryPerHour int `koanf:"retryperhour"`
	} `koanf:"tinvest"`
	Ledger struct {
		// Confirmations overrides, per chain, how many blocks behind the
		// head a wallet's transfer history is read, so a reorg cannot leave
		// an event behind: EYE_LEDGER_CONFIRMATIONS_POLYGON=256. A chain not
		// named keeps the service default.
		Confirmations map[string]uint64 `koanf:"confirmations"`
		// SwapSearch looks among the outflows for swaps whose proceeds came
		// back on another chain, and shows them beside spending for the owner
		// to confirm: EYE_LEDGER_SWAPSEARCH=false stops it. It asks no provider
		// and changes no sum either way.
		SwapSearch bool `koanf:"swapsearch"`
	} `koanf:"ledger"`
}

// ServiceConfig is a config for a service
type ServiceConfig struct {
	Type       string            `koanf:"type"`
	Parameters map[string]string `koanf:"parameters"`
}

const (
	ServiceConfigTypeMarketData = "marketdata"
	ServiceConfigTypePortfolio  = "portfolio"
	ServiceConfigTypeAutomation = "automation"
	ServiceConfigTypeAnalytics  = "analytics"
	ServiceConfigTypeSettings   = "settings"
)

// serviceTypes lists every type above: what services and remotes may name.
var serviceTypes = []string{
	ServiceConfigTypeMarketData,
	ServiceConfigTypePortfolio,
	ServiceConfigTypeAutomation,
	ServiceConfigTypeAnalytics,
	ServiceConfigTypeSettings,
}

// referencePricePeriod parses scheduler.referencepriceperiod; zero is off. Under
// an hour is refused: a price counts as current that long, so nothing would be
// read more often.
func referencePricePeriod(config *Config) (time.Duration, error) {
	spec := strings.TrimSpace(config.Scheduler.ReferencePricePeriod)
	if spec == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(spec)
	if err != nil {
		return 0, fmt.Errorf("scheduler.referencepriceperiod: %w", err)
	}
	if d != 0 && d < time.Hour {
		return 0, fmt.Errorf("scheduler.referencepriceperiod %q: want 0 (off) or at least 1h", spec)
	}
	return d, nil
}

// rankingSwept reports whether this process's sweep keeps the market ranking
// current: it refreshes the values, and the reference job the membership.
func rankingSwept(config *Config, period time.Duration) bool {
	s := config.Scheduler
	return s.Enabled && s.PriceFetchCron != "" && s.ReferenceCron != "" && period > 0
}

// yieldsCron is when pools are recorded: never when reading them is off.
func (c *Config) yieldsCron() string {
	if !c.Yields.Pools {
		return ""
	}
	return c.Scheduler.YieldsCron
}

// payoutsCron is when payout schedules are read: never when their source is off.
func (c *Config) payoutsCron() string {
	if !c.Payouts.TInvest {
		return ""
	}
	return c.Scheduler.PayoutsCron
}

// yieldConfig parses the yields section.
func yieldConfig(config *Config) (marketdata.YieldConfig, error) {
	out := marketdata.YieldConfig{PoolsOff: !config.Yields.Pools, DepositsOff: !config.Yields.LendingDeposits, HistoryOff: !config.Yields.RateHistory}
	for source, on := range map[string]bool{
		"fred": config.Yields.Fred, "cbr": config.Yields.Cbr, "tinvest": config.Yields.TInvest, "moex": config.Yields.Moex,
	} {
		if !on {
			out.SourcesOff = append(out.SourcesOff, source)
		}
	}
	slices.Sort(out.SourcesOff)
	if config.Yields.RetryPause < 0 {
		return out, fmt.Errorf("yields.retrypause %s: must be 0 or more", config.Yields.RetryPause)
	}
	for _, f := range []struct {
		key, value string
		dst        *decimal.Decimal
	}{
		{"minsizeusd", config.Yields.MinSizeUSD, &out.MinSizeUSD},
		{"highratemultiple", config.Yields.HighRateMultiple, &out.HighRateMultiple},
		{"rewardshare", config.Yields.RewardShare, &out.RewardShare},
		{"highpremium", config.Yields.HighPremium, &out.HighPremium},
		{"alertratepoints", config.Yields.AlertRatePoints, &out.AlertRatePoints},
		{"alertoutflow1d", config.Yields.AlertOutflow1d, &out.AlertOutflow1d},
		{"alertoutflow7d", config.Yields.AlertOutflow7d, &out.AlertOutflow7d},
	} {
		d, err := decimal.NewFromString(f.value)
		if err != nil {
			return out, fmt.Errorf("yields.%s %q: %w", f.key, f.value, err)
		}
		*f.dst = d
	}
	if err := out.Validate(); err != nil {
		return out, fmt.Errorf("yields: %w", err)
	}
	return out, nil
}

func getConfig() (*Config, error) {
	var err error
	k := koanf.New(".")

	// Default values

	defaults := map[string]any{
		"sentry.tracesSampleRate": 1.0,
		"server.port":             8080,
		"scheduler.enabled":       true,
		"ledger.swapsearch":       true,
		// Hourly. The sweep no longer re-prices the whole catalogue: it takes
		// what is due, oldest first, within the share of the provider's plan
		// this interval affords. Fifteen minutes was what burned CoinGecko's
		// monthly free quota in eight days.
		"scheduler.pricefetchcron": "0 * * * *",
		// Daily at 03:00; catalogue identity rescore is cheap and idempotent.
		"scheduler.rescorecron": "0 3 * * *",
		// Hourly, offset from the price sweep so the two do not contend for the
		// same provider allowance in the same minute. The interval is not the
		// refresh rate: each fire takes the two stalest accounts, and an account
		// is due only once its balances are older than balancemaxage (12h). What
		// the cron sets is how often the system gets a chance to catch up.
		"scheduler.balancesynccron": "30 * * * *",
		// Every five minutes: a pass reads only executions that are waiting,
		// and a signed trade should not look unsigned for long.
		"scheduler.confirmcron": "*/5 * * * *",
		// Every five minutes: a fire reads only sources whose own cron came due,
		// so this is the granularity of a source's schedule, not its rate.
		"scheduler.newscron": "*/5 * * * *",
		// Four times a day, although a day gets one row per pool: the first run
		// writes it and the later ones repair a run the source failed.
		"scheduler.yieldscron": "10 1,7,13,19 * * *",
		// Daily, one ranking request, shortly before the 03:00 price sweep so a
		// new row is priced within minutes.
		"scheduler.referencecron":        "45 2 * * *",
		"scheduler.referencepriceperiod": "1h",
		// Four times a day, although a paper is read once: the later runs read the
		// papers that failed or are new.
		"scheduler.payoutscron":  "25 2,8,14,20 * * *",
		"payouts.tinvest":        true,
		"yields.pools":           true,
		"yields.lendingdeposits": true,
		"yields.ratehistory":     true,
		"yields.fred":            true,
		"yields.cbr":             true,
		"yields.tinvest":         true,
		"yields.moex":            true,
		// As long as the pause after a refusal in the shared request budget. Longer
		// would hold back a source that answers every other time, shorter would let
		// a page that is reloaded wait again.
		"yields.retrypause":       "1m",
		"tinvest.retryperrequest": 1,
		"tinvest.retryperhour":    4,
		"yields.minsizeusd":       "50000000",
		"yields.highratemultiple": "2",
		"yields.rewardshare":      "0.5",
		"yields.highpremium":      "5",
		"yields.alertratepoints":  "1.5",
		"yields.alertoutflow1d":   "10",
		"yields.alertoutflow7d":   "20",
		"services": []any{
			map[string]any{"type": ServiceConfigTypeMarketData},
			map[string]any{"type": ServiceConfigTypePortfolio},
			map[string]any{"type": ServiceConfigTypeAutomation},
			map[string]any{"type": ServiceConfigTypeAnalytics},
			map[string]any{"type": ServiceConfigTypeSettings},
		},
	}
	err = k.Load(confmap.Provider(defaults, "."), nil)
	if err != nil {
		return nil, fmt.Errorf("can't load default config parameters: %w", err)
	}

	// Load command line and configs

	f := pflag.NewFlagSet("config", pflag.ContinueOnError)
	f.Usage = func() {
		fmt.Println(f.FlagUsages())
		os.Exit(0)
	}
	f.StringP("c", "c", "", "Path to config file")
	err = f.Parse(os.Args[1:])
	if err != nil {
		return nil, fmt.Errorf("can't parse command line arguments: %w", err)
	}

	// Load the config files provided in the commandline.
	cFile, _ := f.GetString("c")
	switch {
	case strings.HasSuffix(cFile, "toml"):
		if err := k.Load(file.Provider(cFile), toml.Parser()); err != nil {
			return nil, fmt.Errorf("error loading file: %w", err)
		}
	case strings.HasSuffix(cFile, "yaml"):
		if err := k.Load(file.Provider(cFile), yaml.Parser()); err != nil {
			return nil, fmt.Errorf("error loading file: %w", err)
		}
	case strings.HasSuffix(cFile, "json"):
		if err := k.Load(file.Provider(cFile), json.Parser()); err != nil {
			return nil, fmt.Errorf("error loading file: %w", err)
		}
	}

	// Load ENV

	err = k.Load(env.Provider(ServiceName+"_", ".", func(s string) string {
		return strings.ReplaceAll(strings.ToLower(
			strings.TrimPrefix(s, ServiceName+"_")), "_", ".")
	}), nil)
	if err != nil {
		return nil, fmt.Errorf("can't load env variables: %w", err)
	}

	// Unmarshal configs to struct
	var config Config
	err = k.Unmarshal("", &config)
	if err != nil {
		return nil, fmt.Errorf("can't unmarshal config: %w", err)
	}
	if config.TInvest.RetryPerRequest < 0 || config.TInvest.RetryPerHour < 0 {
		return nil, errors.New("tinvest.retryperrequest and tinvest.retryperhour must not be negative")
	}

	return &config, nil
}
