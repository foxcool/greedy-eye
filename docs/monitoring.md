# Monitoring

The backend can expose metrics for Prometheus. They are off by default. The first set
covers failures this system has already had, each of which was found by reading logs.

## Connect it

1. **Turn metrics on** in every backend process and restart it:

   ```bash
   EYE_METRICS_LISTEN=:9100
   ```

   `GET /metrics` is then served on that port and nowhere else. The port must differ
   from the API's: the proxy publishes that one. The backend refuses to start if they
   are the same or if the port is taken.

2. **Do not publish the port.** There is no authentication on it. Give it no `ports:`
   entry and no proxy route, and let Prometheus reach it over a private container
   network. If the backend runs on a host directly, bind it to one address:
   `EYE_METRICS_LISTEN=127.0.0.1:9100`.

3. **Scrape it:**

   ```yaml
   scrape_configs:
     - job_name: greedy-eye
       scrape_interval: 1m
       static_configs:
         - targets: ["eye:9100"]
   rule_files:
     - alerts.yaml
   ```

4. **Load the files** from `deploy/monitoring/`: `alerts.yaml` into Prometheus,
   `dashboard.json` into Grafana (Dashboards, Import). Alerts reach a person only
   through an Alertmanager or Grafana alerting, which you set up yourself.

In a split deployment every process has its own metrics, so list each as a target. A
process reports what it does itself: prices where the scheduler runs, syncs where
portfolio is served, provider requests and RPCs wherever they are made. A call between
two processes is counted by the one that serves it. Plan spend is restored from the
database at start and then counts that process alone, exactly as its own quota gate does.

A scrape reads memory. It asks no provider and makes no database query. Price coverage is
one aggregate query at start and after each price sweep.

## Metrics

The worst case is the number of time series one process can reach. A real instance with
one or two keys per provider has a few hundred in all.

| Metric | Labels | Worst case |
|---|---|---|
| `eye_provider_requests_total` | `provider` (18), `key` (11), `outcome` (7) | 1386 |
| `eye_provider_plan_requests` | `provider`, `key` (10), `period` (day, month) | 360 |
| `eye_provider_plan_limit` | the same | 360 |
| `eye_provider_key_blocked` | `provider`, `key` (10), `reason` (paused, rejected) | 360 |
| `eye_account_sync_duration_seconds` | `kind` (3), `outcome` (4); histogram of 12 series | 144 |
| `eye_sync_accounts` | `state` (stale, standing_down) | 2 |
| `eye_price_source_last_success_timestamp_seconds` | `source` | 18 |
| `eye_priced_assets` | `state` (fresh, stale) | 2 |
| `eye_price_sweep_last_run_timestamp_seconds` | none | 1 |
| `eye_rpc_duration_seconds` | `method` (107); histogram of 11 series | 1177 |
| `eye_rpc_errors_total` | `method` (107), `code` (16) | 1712 |

- **`key`** is the fingerprint stored in `provider_usage` (a truncated SHA-256 of the
  key), or `keyless`. The first 10 keys of a provider since the start have their own
  value; the requests of the rest are summed under `other`. Those have no plan and no
  blocked series, so no alert watches them.
- **Request `outcome`**: `ok`; `refused` (429 and its kin); `key_rejected` (401); `error`
  (any other error status); `no_answer`; `not_sent` (given up while waiting for the rate
  budget); `plan_spent` (stopped here because the plan's share is spent). The plan counters
  include every outcome but the last.
- **Sync `outcome`**: `ok`; `partial` (some balances were not read); `no_fresher` (it
  complained and wrote nothing); `failed`. Syncs asked for by a person count too.
- **Coverage** counts assets a configured source has priced at least once, without those
  marked as scam. `fresh` was fetched within 48 hours.
- A request the server cannot decode is refused before it is counted as an RPC.

No label carries an account, an address, an amount or a user.

## Alerts

| Alert | Fires when | What happened before |
|---|---|---|
| `EyeProviderPlanOverspend` | at the last day's rate the month ends above the plan | the CoinGecko month was gone in eight days |
| `EyeProviderKeyBlocked` | a key is paused or rejected for most of three hours | a spent plan was asked again for days; a 401 went unnoticed for three |
| `EyePriceSourceSilent` | a source has returned no price for 6 hours, for 90 minutes on | the sweep ran hourly and priced nothing |
| `EyeAccountsStandingDown` | some account has been held back for a day, retries included | syncs reported success and wrote nothing |
| `EyeAccountSyncNearDeadline` | a sync took over 120 of its 180 seconds | syncs died at their deadline in the middle of a write |

A source that has never returned a price has no series, so `EyePriceSourceSilent` cannot
fire for it; a wrong key shows as `EyeProviderKeyBlocked`.

- The 6 hours assume the default hourly sweep. If `EYE_SCHEDULER_PRICEFETCHCRON` runs less
  often than that, raise them in `EyePriceSourceSilent`, or it never stops firing.
- After a rejected key is replaced, `EyeProviderKeyBlocked` can stay on for up to 6 hours:
  the backend remembers the old key that long, or until a restart.

`make test-alerts` runs the rules against `deploy/monitoring/alerts_test.yaml`; CI does the
same. Change a threshold and its test together.
