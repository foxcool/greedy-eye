package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// services is a list and cannot come from env, so a split process can only be
// configured through -c.
func TestGetConfigFileFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eye.yaml")
	require.NoError(t, os.WriteFile(path, []byte("services:\n  - type: portfolio\n"), 0o600))

	for _, args := range [][]string{{"-c", path}, {"--c", path}} {
		t.Run(args[0], func(t *testing.T) {
			orig := os.Args
			t.Cleanup(func() { os.Args = orig })
			os.Args = append([]string{"eye"}, args...)

			cfg, err := getConfig()
			require.NoError(t, err)
			require.Len(t, cfg.Services, 1)
			assert.Equal(t, ServiceConfigTypePortfolio, cfg.Services[0].Type)
		})
	}
}

// A chain's confirmations come from env as a per-chain key.
func TestGetConfigLedgerConfirmationsFromEnv(t *testing.T) {
	orig := os.Args
	t.Cleanup(func() { os.Args = orig })
	os.Args = []string{"eye"}
	t.Setenv("EYE_LEDGER_CONFIRMATIONS_POLYGON", "256")

	cfg, err := getConfig()
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"polygon": 256}, cfg.Ledger.Confirmations)
}

// The search for swaps runs unless it is switched off.
func TestGetConfigSwapSearch(t *testing.T) {
	orig := os.Args
	t.Cleanup(func() { os.Args = orig })
	os.Args = []string{"eye"}

	cfg, err := getConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Ledger.SwapSearch)

	t.Setenv("EYE_LEDGER_SWAPSEARCH", "false")
	cfg, err = getConfig()
	require.NoError(t, err)
	assert.False(t, cfg.Ledger.SwapSearch)
}

func TestYieldConfig(t *testing.T) {
	orig := os.Args
	t.Cleanup(func() { os.Args = orig })
	os.Args = []string{"eye"}

	cfg, err := getConfig()
	require.NoError(t, err)
	got, err := yieldConfig(cfg)
	require.NoError(t, err)
	assert.Equal(t, "50000000", got.MinSizeUSD.String())
	assert.Equal(t, "2", got.HighRateMultiple.String())
	assert.Equal(t, "0.5", got.RewardShare.String())
	assert.Equal(t, "5", got.HighPremium.String())
	assert.Equal(t, "1.5", got.AlertRatePoints.String())
	assert.Equal(t, "10", got.AlertOutflow1d.String())
	assert.Equal(t, "20", got.AlertOutflow7d.String())

	t.Setenv("EYE_YIELDS_MINSIZEUSD", "10000000")
	cfg, err = getConfig()
	require.NoError(t, err)
	got, err = yieldConfig(cfg)
	require.NoError(t, err)
	assert.Equal(t, "10000000", got.MinSizeUSD.String())

	for _, bad := range []string{"fifty million", "0"} {
		t.Setenv("EYE_YIELDS_MINSIZEUSD", bad)
		cfg, err = getConfig()
		require.NoError(t, err)
		_, err = yieldConfig(cfg)
		assert.ErrorContains(t, err, "yields", bad)
	}
}

func TestYieldConfig_Switches(t *testing.T) {
	orig := os.Args
	t.Cleanup(func() { os.Args = orig })
	os.Args = []string{"eye"}
	load := func(env map[string]string) (marketdata.YieldConfig, *Config, error) {
		for k, v := range env {
			t.Setenv(k, v)
		}
		cfg, err := getConfig()
		if err != nil {
			return marketdata.YieldConfig{}, nil, err
		}
		got, err := yieldConfig(cfg)
		return got, cfg, err
	}

	got, cfg, err := load(nil)
	require.NoError(t, err)
	assert.False(t, got.PoolsOff)
	assert.False(t, got.DepositsOff)
	assert.False(t, got.HistoryOff)
	assert.NotEmpty(t, cfg.yieldsCron())

	got, cfg, err = load(map[string]string{
		"EYE_YIELDS_POOLS": "false", "EYE_YIELDS_LENDINGDEPOSITS": "false", "EYE_YIELDS_RATEHISTORY": "false",
		"EYE_YIELDS_ALERTRATEPOINTS": "0", "EYE_YIELDS_ALERTOUTFLOW1D": "0", "EYE_YIELDS_ALERTOUTFLOW7D": "0",
	})
	require.NoError(t, err)
	assert.True(t, got.PoolsOff)
	assert.True(t, got.DepositsOff)
	assert.True(t, got.HistoryOff)
	assert.True(t, got.AlertRatePoints.IsZero() && got.AlertOutflow1d.IsZero() && got.AlertOutflow7d.IsZero())
	assert.Empty(t, cfg.yieldsCron(), "pools that are off are not recorded either")

	for _, key := range []string{"EYE_YIELDS_ALERTRATEPOINTS", "EYE_YIELDS_ALERTOUTFLOW1D", "EYE_YIELDS_ALERTOUTFLOW7D"} {
		for _, bad := range []string{"-1", "off", "NaN", ""} {
			t.Run(key+"="+bad, func(t *testing.T) {
				t.Setenv(key, bad)
				cfg, err := getConfig()
				require.NoError(t, err)
				_, err = yieldConfig(cfg)
				assert.Error(t, err)
			})
		}
	}
	t.Setenv("EYE_YIELDS_LENDINGDEPOSITS", "sometimes")
	_, err = getConfig()
	assert.Error(t, err)
}

func TestYieldConfig_SourcesAndPause(t *testing.T) {
	orig := os.Args
	t.Cleanup(func() { os.Args = orig })
	os.Args = []string{"eye"}
	cfg, err := getConfig()
	require.NoError(t, err)
	got, err := yieldConfig(cfg)
	require.NoError(t, err)
	assert.Empty(t, got.SourcesOff, "every source is on by default")
	assert.Equal(t, time.Minute, cfg.Yields.RetryPause)

	for env, source := range map[string]string{
		"EYE_YIELDS_FRED": "fred", "EYE_YIELDS_CBR": "cbr", "EYE_YIELDS_TINVEST": "tinvest", "EYE_YIELDS_MOEX": "moex",
	} {
		t.Run(source, func(t *testing.T) {
			t.Setenv(env, "false")
			cfg, err := getConfig()
			require.NoError(t, err)
			got, err := yieldConfig(cfg)
			require.NoError(t, err)
			assert.Equal(t, []string{source}, got.SourcesOff)
		})
	}
	for value, ok := range map[string]bool{"0": true, "90s": true, "-1m": false, "soon": false} {
		t.Run("pause "+value, func(t *testing.T) {
			t.Setenv("EYE_YIELDS_RETRYPAUSE", value)
			cfg, err := getConfig()
			if err == nil {
				_, err = yieldConfig(cfg)
			}
			assert.Equal(t, ok, err == nil, "%v", err)
		})
	}
}

func TestReferencePricePeriod(t *testing.T) {
	orig := os.Args
	t.Cleanup(func() { os.Args = orig })
	os.Args = []string{"eye"}

	cfg, err := getConfig()
	require.NoError(t, err)
	period, err := referencePricePeriod(cfg)
	require.NoError(t, err)
	assert.Equal(t, time.Hour, period, "hourly by default")
	assert.True(t, rankingSwept(cfg, period))

	for spec, want := range map[string]time.Duration{"4h": 4 * time.Hour, "0": 0, "": 0} {
		t.Setenv("EYE_SCHEDULER_REFERENCEPRICEPERIOD", spec)
		cfg, err = getConfig()
		require.NoError(t, err)
		period, err = referencePricePeriod(cfg)
		require.NoError(t, err, spec)
		assert.Equal(t, want, period, spec)
		assert.Equal(t, want > 0, rankingSwept(cfg, period), spec)
		assert.NotEmpty(t, cfg.Scheduler.PriceFetchCron, "the sweep itself is not touched")
	}
	for _, bad := range []string{"30m", "-1h", "hourly"} {
		t.Setenv("EYE_SCHEDULER_REFERENCEPRICEPERIOD", bad)
		cfg, err = getConfig()
		require.NoError(t, err)
		_, err = referencePricePeriod(cfg)
		assert.ErrorContains(t, err, "referencepriceperiod", bad)
	}
}

// With a part of the refresh missing the map would freeze, so it reads the
// source itself.
func TestRankingSwept_NeedsEveryPart(t *testing.T) {
	for name, off := range map[string]func(*Config){
		"scheduler":     func(c *Config) { c.Scheduler.Enabled = false },
		"price sweep":   func(c *Config) { c.Scheduler.PriceFetchCron = "" },
		"reference job": func(c *Config) { c.Scheduler.ReferenceCron = "" },
	} {
		c := monolithConfig()
		require.True(t, rankingSwept(c, time.Hour))
		off(c)
		assert.False(t, rankingSwept(c, time.Hour), name)
	}
}

func TestGetConfigTInvestRetries(t *testing.T) {
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"eye"}

	config, err := getConfig()
	require.NoError(t, err)
	assert.Equal(t, 1, config.TInvest.RetryPerRequest)
	assert.Equal(t, 4, config.TInvest.RetryPerHour)

	t.Setenv("EYE_TINVEST_RETRYPERREQUEST", "0")
	t.Setenv("EYE_TINVEST_RETRYPERHOUR", "2")
	config, err = getConfig()
	require.NoError(t, err)
	assert.Zero(t, config.TInvest.RetryPerRequest)
	assert.Equal(t, 2, config.TInvest.RetryPerHour)

	t.Setenv("EYE_TINVEST_RETRYPERHOUR", "-1")
	_, err = getConfig()
	require.Error(t, err)
}

func TestPayoutsSwitch(t *testing.T) {
	cfg, err := getConfig()
	require.NoError(t, err)
	assert.NotEmpty(t, cfg.payoutsCron())

	t.Setenv("EYE_YIELDS_TINVEST", "false")
	cfg, err = getConfig()
	require.NoError(t, err)
	assert.NotEmpty(t, cfg.payoutsCron(), "another switch")

	t.Setenv("EYE_PAYOUTS_TINVEST", "false")
	cfg, err = getConfig()
	require.NoError(t, err)
	assert.Empty(t, cfg.payoutsCron())
}
