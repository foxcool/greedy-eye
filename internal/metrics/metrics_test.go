package metrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

var quiet = slog.New(slog.DiscardHandler)

type fakeKeys []ratelimit.KeyStats

func (f fakeKeys) Stats() []ratelimit.KeyStats { return f }

type fakePrices struct {
	coverage *marketdata.PriceCoverage
	err      error
}

func (f *fakePrices) FetchExternalPrices(context.Context, *connect.Request[apiv1.FetchExternalPricesRequest]) (*connect.Response[apiv1.FetchExternalPricesResponse], error) {
	return connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), f.err
}

func (f *fakePrices) PriceCoverage(context.Context) (*marketdata.PriceCoverage, error) {
	return f.coverage, f.err
}

type fakeBalances struct{ logged int }

func (*fakeBalances) SyncDueAccounts(context.Context, portfolio.SweepOpts) (portfolio.SweepReport, error) {
	return portfolio.SweepReport{}, nil
}
func (f *fakeBalances) LogSweepReport(portfolio.SweepReport, time.Duration) { f.logged++ }

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler(quiet).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String()
}

type refusingSettings struct {
	apiv1connect.UnimplementedSettingsServiceHandler
}

func (refusingSettings) GetSetting(context.Context, *connect.Request[apiv1.GetSettingRequest]) (*connect.Response[apiv1.GetSettingResponse], error) {
	return nil, connect.NewError(connect.CodeNotFound, errors.New("account Savings of user 42"))
}

// used returns metrics in which every family has a value.
func used(t *testing.T) *Metrics {
	t.Helper()
	m := New(fakeKeys{{
		Provider: "coingecko", Fingerprint: "0011223344556677",
		Outcomes: map[ratelimit.Outcome]int64{ratelimit.OutcomeOK: 5},
		Plan:     []ratelimit.PlanSpend{{Period: ratelimit.QuotaMonth, Requests: 7, Limit: 10}},
		Paused:   true,
	}})

	path, h := apiv1connect.NewSettingsServiceHandler(refusingSettings{}, connect.WithInterceptors(m.RPCInterceptor()))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, err := apiv1connect.NewSettingsServiceClient(srv.Client(), srv.URL).
		GetSetting(context.Background(), connect.NewRequest(&apiv1.GetSettingRequest{}))
	require.Error(t, err)

	b := &fakeBalances{}
	w := m.WatchBalances(b)
	w.LogSweepReport(portfolio.SweepReport{Stale: 3, Deferred: 2}, 0)
	w.LogSweepReport(portfolio.SweepReport{Stale: -1, Deferred: -1}, 0) // could not count
	require.Equal(t, 2, b.logged, "the report is still logged")
	m.ObserveSync(entity.AccountTypeWallet, portfolio.SyncNoFresher, 22*time.Second)
	m.ObserveSync(entity.AccountTypeManual, portfolio.SyncFailed, time.Second)

	p := m.WatchPrices(&fakePrices{coverage: &marketdata.PriceCoverage{
		LastSuccess: map[string]time.Time{"coingecko": time.Unix(1700000000, 0)}, EverPriced: 10, Fresh: 8,
	}}, quiet)
	_, err = p.FetchExternalPrices(context.Background(), connect.NewRequest(&apiv1.FetchExternalPricesRequest{}))
	require.NoError(t, err)
	return m
}

func TestScrape(t *testing.T) {
	m := used(t)
	out := scrape(t, m)
	for _, line := range []string{
		`eye_provider_requests_total{key="0011223344556677",outcome="ok",provider="coingecko"} 5`,
		`eye_provider_plan_requests{key="0011223344556677",period="month",provider="coingecko"} 7`,
		`eye_provider_plan_limit{key="0011223344556677",period="month",provider="coingecko"} 10`,
		`eye_provider_key_blocked{key="0011223344556677",provider="coingecko",reason="paused"} 1`,
		`eye_provider_key_blocked{key="0011223344556677",provider="coingecko",reason="rejected"} 0`,
		`eye_rpc_duration_seconds_count{method="GetSetting"} 1`,
		`eye_rpc_errors_total{code="not_found",method="GetSetting"} 1`,
		`eye_sync_accounts{state="stale"} 3`,
		`eye_sync_accounts{state="standing_down"} 2`,
		`eye_account_sync_duration_seconds_count{kind="wallet",outcome="no_fresher"} 1`,
		`eye_account_sync_duration_seconds_count{kind="broker",outcome="failed"} 0`,
		`eye_price_source_last_success_timestamp_seconds{source="coingecko"} 1.7e+09`,
		`eye_priced_assets{state="fresh"} 8`,
		`eye_priced_assets{state="stale"} 2`,
	} {
		assert.Contains(t, out, line+"\n")
	}
	assert.NotContains(t, out, "manual", "a manual account does not sync")
	assert.NotContains(t, out, "Savings", "an error's text never reaches a label")

	problems, err := testutil.GatherAndLint(m.registry)
	require.NoError(t, err)
	assert.Empty(t, problems)
}

// A process reports only what it does: no sweep, no price or sync series.
func TestAnIdleProcessReportsNothingItDoesNotDo(t *testing.T) {
	assert.NotContains(t, scrape(t, New(fakeKeys{})), "eye_")
}

// A failed read keeps the last answer, which goes on ageing, and a failed sweep
// is not a sweep that ran.
func TestFailedSweepKeepsTheLastCoverage(t *testing.T) {
	m := New(fakeKeys{})
	f := &fakePrices{coverage: &marketdata.PriceCoverage{EverPriced: 4, Fresh: 4}}
	m.WatchPrices(f, quiet)
	require.Eventually(t, func() bool { return m.coverage.Load() != nil }, time.Second, time.Millisecond,
		"the coverage is read at start, before any sweep")
	p := m.WatchPrices(&fakePrices{err: errors.New("down")}, quiet)
	_, err := p.FetchExternalPrices(context.Background(), nil)
	require.Error(t, err)
	out := scrape(t, m)
	assert.Contains(t, out, `eye_priced_assets{state="fresh"} 4`)
	assert.NotContains(t, out, "eye_price_sweep_last_run_timestamp_seconds")
}

// The code counted is the one the caller gets, and a panic is an error too.
func TestRPCErrorCodes(t *testing.T) {
	m := New(fakeKeys{})
	call := func(next connect.UnaryFunc) {
		defer func() { _ = recover() }()
		_, _ = m.RPCInterceptor()(next)(context.Background(), connect.NewRequest(&struct{}{}))
	}
	for _, err := range []error{
		fmt.Errorf("query: %w", context.Canceled), fmt.Errorf("query: %w", context.DeadlineExceeded),
		connect.NewError(connect.CodeNotFound, context.Canceled), errors.New("plain"), nil,
	} {
		call(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) { return nil, err })
	}
	call(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) { panic("bug") })

	out := scrape(t, m)
	for _, code := range []string{"canceled", "deadline_exceeded", "not_found", "unknown", "internal"} {
		assert.Contains(t, out, `eye_rpc_errors_total{code="`+code+`",method=""} 1`+"\n")
	}
	assert.Contains(t, out, `eye_rpc_duration_seconds_count{method=""} 6`+"\n")
}

// Users add keys without limit, so the label has one, and the rest is summed.
func TestKeysPerProviderAreCapped(t *testing.T) {
	var keys fakeKeys
	for i := range maxKeysPerProvider + 3 {
		keys = append(keys, ratelimit.KeyStats{Provider: "moralis", Fingerprint: fmt.Sprintf("fp%02d", i),
			Outcomes: map[ratelimit.Outcome]int64{ratelimit.OutcomeOK: 2}})
	}
	out := scrape(t, New(keys))
	assert.Equal(t, maxKeysPerProvider+1, strings.Count(out, "\neye_provider_requests_total{"))
	assert.Contains(t, out, `eye_provider_requests_total{key="other",outcome="ok",provider="moralis"} 6`)
	assert.Contains(t, out, `key="fp09"`)
	assert.NotContains(t, out, `key="fp10"`)
}

func TestNilMetricsObserveNothing(t *testing.T) {
	var m *Metrics
	f, b := &fakePrices{}, &fakeBalances{}
	assert.Equal(t, any(f), any(m.WatchPrices(f, quiet)))
	assert.Equal(t, any(b), any(m.WatchBalances(b)))
	m.ObserveSync(entity.AccountTypeWallet, portfolio.SyncOK, time.Second)
	_, err := m.RPCInterceptor()(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) { return nil, nil })(context.Background(), nil)
	assert.NoError(t, err)
}

// The dashboard, the alerts and the docs may name only metrics that exist, and
// the docs must name them all.
func TestMonitoringFilesNameRealMetrics(t *testing.T) {
	exposed := map[string]bool{}
	for _, l := range regexp.MustCompile(`(?m)^# TYPE (\S+)`).FindAllStringSubmatch(scrape(t, used(t)), -1) {
		exposed[l[1]] = true
	}
	require.Len(t, exposed, 11)

	for _, file := range []string{"deploy/monitoring/alerts.yaml", "deploy/monitoring/dashboard.json", "docs/monitoring.md"} {
		text, err := os.ReadFile("../../" + file)
		require.NoError(t, err)
		named := map[string]bool{}
		for _, name := range regexp.MustCompile(`\beye_[a-z_]+`).FindAllString(string(text), -1) {
			if !exposed[name] {
				name = regexp.MustCompile(`_(bucket|count|sum)$`).ReplaceAllString(name, "")
			}
			assert.True(t, exposed[name], "%s names %s, which is not exposed", file, name)
			named[name] = true
		}
		require.NotEmpty(t, named, file)
		if strings.HasSuffix(file, ".md") {
			assert.Len(t, named, len(exposed), "docs must describe every metric")
		}
	}
}
