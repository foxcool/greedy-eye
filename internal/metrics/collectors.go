package metrics

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
)

// maxKeysPerProvider is how many keys of one provider get a label of their own,
// in the order of first use. Users add keys, so without a cap the label has no
// bound. The requests of the rest are summed under otherKeys.
const (
	maxKeysPerProvider = 10
	otherKeys          = "other"
)

// KeyStatsSource is the request budget of every provider key. Satisfied by
// *ratelimit.Registry.
type KeyStatsSource interface {
	Stats() []ratelimit.KeyStats
}

var (
	requestsDesc = prometheus.NewDesc("eye_provider_requests_total",
		"Requests to providers by how they ended. key is the fingerprint stored in provider_usage, or keyless.",
		[]string{"provider", "key", "outcome"}, nil)
	planRequestsDesc = prometheus.NewDesc("eye_provider_plan_requests",
		"Requests a key has spent of its plan in the current calendar period (UTC), as the quota gate counts them.",
		[]string{"provider", "key", "period"}, nil)
	planLimitDesc = prometheus.NewDesc("eye_provider_plan_limit",
		"Requests the key's plan allows per period; unattended work stops at 80% of it.",
		[]string{"provider", "key", "period"}, nil)
	blockedDesc = prometheus.NewDesc("eye_provider_key_blocked",
		"1 while a key is paused after refusals (paused) or was refused itself (rejected).",
		[]string{"provider", "key", "reason"}, nil)

	sourceSuccessDesc = prometheus.NewDesc("eye_price_source_last_success_timestamp_seconds",
		"When a configured price source last returned a price.",
		[]string{"source"}, nil)
	pricedAssetsDesc = prometheus.NewDesc("eye_priced_assets",
		"Assets the configured sources have ever priced: fetched within 48 hours (fresh) or not (stale).",
		[]string{"state"}, nil)
)

// keyCollector reads the request budgets at scrape time.
type keyCollector struct{ source KeyStatsSource }

func (keyCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- requestsDesc
	ch <- planRequestsDesc
	ch <- planLimitDesc
	ch <- blockedDesc
}

func (c keyCollector) Collect(ch chan<- prometheus.Metric) {
	seen := map[string]int{}
	rest := map[string]map[ratelimit.Outcome]int64{}
	for _, k := range c.source.Stats() {
		// Stats keeps the order of first use, so a key never moves between its
		// own label and the shared one, and the sums never go back.
		if seen[k.Provider]++; seen[k.Provider] > maxKeysPerProvider {
			if rest[k.Provider] == nil {
				rest[k.Provider] = map[ratelimit.Outcome]int64{}
			}
			for o, n := range k.Outcomes {
				rest[k.Provider][o] += n
			}
			continue
		}
		sendOutcomes(ch, k.Provider, k.Fingerprint, k.Outcomes)
		for _, p := range k.Plan {
			ch <- gauge(planRequestsDesc, float64(p.Requests), k.Provider, k.Fingerprint, string(p.Period))
			ch <- gauge(planLimitDesc, float64(p.Limit), k.Provider, k.Fingerprint, string(p.Period))
		}
		ch <- gauge(blockedDesc, flag(k.Paused), k.Provider, k.Fingerprint, "paused")
		ch <- gauge(blockedDesc, flag(k.Rejected), k.Provider, k.Fingerprint, "rejected")
	}
	for provider, outcomes := range rest {
		sendOutcomes(ch, provider, otherKeys, outcomes)
	}
}

func sendOutcomes(ch chan<- prometheus.Metric, provider, key string, outcomes map[ratelimit.Outcome]int64) {
	for o, n := range outcomes {
		ch <- prometheus.MustNewConstMetric(requestsDesc, prometheus.CounterValue, float64(n), provider, key, string(o))
	}
}

// coverageCollector reports the coverage read after the last price sweep, and
// nothing in a process that sweeps no prices.
type coverageCollector struct {
	last *atomic.Pointer[marketdata.PriceCoverage]
}

func (coverageCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- sourceSuccessDesc
	ch <- pricedAssetsDesc
}

func (c coverageCollector) Collect(ch chan<- prometheus.Metric) {
	last := c.last.Load()
	if last == nil {
		return
	}
	for source, at := range last.LastSuccess {
		ch <- gauge(sourceSuccessDesc, float64(at.Unix()), source)
	}
	ch <- gauge(pricedAssetsDesc, float64(last.Fresh), "fresh")
	ch <- gauge(pricedAssetsDesc, float64(last.EverPriced-last.Fresh), "stale")
}

func gauge(desc *prometheus.Desc, v float64, labels ...string) prometheus.Metric {
	return prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, v, labels...)
}

func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}
