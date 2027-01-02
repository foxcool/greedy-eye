# Providers and account configuration

What can be connected, what each connection needs, and what the values mean.

An account is the only way a provider reaches the system: the credentials
resolver looks up syncers by the `provider` slug on accounts carrying the right
capability. A provider with no account registered is invisible, **even when it
needs no key** — the account is the registration, not just the secret store.

> The registry lives in `internal/provider`: factories and the description of
> what each needs are written side by side there, and a test fails the build if
> one exists without the other. This document is maintained by hand against it,
> and `TestProvidersAreDocumented` reads the same catalogue — an adapter with no
> row here fails the build rather than becoming a capability nobody can find.
>
> The catalogue is also served: `PortfolioService.ListProviders` returns the
> slugs, chains, plans and extra fields a client needs to build an account form,
> so a UI offering a choice reads the registry instead of carrying a copy of it.
> It describes credentials and never returns one.

## Account types and what they hold

| Type | Purpose | Capabilities it may grant |
|---|---|---|
| `wallet` | An on-chain address whose balances are synced | `portfolio_sync` |
| `exchange` | A centralized exchange account | `portfolio_sync`, `trading`, `market_data` |
| `broker` | A broker account | `portfolio_sync`, `trading`, `market_data` |
| `bank` | A bank account | `portfolio_sync` |
| `service` | Pure API credentials, holds no positions of its own | `market_data`, `onchain_lookup` |
| `manual` | Positions entered by hand or imported | `manual_positions` |

The type restricts the capabilities: a `wallet` cannot grant `onchain_lookup`,
a `service` cannot hold positions. The matrix is enforced in
`entity.ValidateCapabilities`.

### System scopes

`market_data` and `onchain_lookup` are user-agnostic — a token price or a chain
balance does not belong to whoever owns the key — so an admin may mark them
system-wide via `system_scopes`, letting one account serve every user.
`portfolio_sync` and `trading` always stay personal.

Two things regularly trip this up:

- Every `UpdateAccount` carries an `update_mask` naming the fields to write —
  the mask is required, and an update whose mask omits `systemScopes` leaves the
  field untouched without complaining. Changing it needs the mask to name
  `systemScopes` (camelCase in JSON) *and* an admin caller.
- Scheduled work runs for no user. It uses the accounts of one user, the
  unattended operator, and then the accounts other users share. An instance with
  one candidate at the upgrade, or with one user, records that person itself; an
  admin changes it with `SetUnattendedOperator` (`user_id`, or `nobody: true`).
  An account scheduled price updates do not use says so in `GetAccountHealth`
  (`NOT_UNATTENDED`) and otherwise works as before. Only an admin may change the `provider` of a shared account.
  The same keys, and never the syncing user's own, confirm which coin a new
  token contract is, because that decides a catalogue row everyone shares. They
  also bind an asset to its Binance pair or T-Invest instrument: a personal key of
  these sources prices what is already bound, and new assets wait for the
  instance to have one.
- When two accounts share a provider slug, the resolver orders them **by id**,
  and ids are UUIDv7 — so the oldest one comes first (the user's own before
  shared ones). For **market data** every account is a key: when the first
  one's plan is spent — before the sweep or during a fetch — the next one takes
  over, so a second CoinGecko account extends the month instead of sitting
  unused. Accounts holding the same key are one plan and count once. Only a
  spent plan hands over: a key that fails for any other reason (revoked,
  unpaid) keeps being asked first, and so does a keyless one, which has no
  plan to run out of. Disabling it (`update_mask: ["disabled"]`) takes it out
  of the order without deleting the key. Wallet readers have no such order —
  see below.

## On-chain providers (`service` + `onchain_lookup`)

These sync wallet balances. Keyed providers need an account. Keyless ones —
`esplora`, `cosmos`, `tzkt`, `tonapi`, `blockchair` — are registered by
default, so a fresh instance reads their chains with no row created; an account
naming the same slug still wins, which is how one gets a key or a smaller share.

The startup log line `provider inventory without a user` names every provider
with where unattended work gets it from: `keyless` (registered default),
`system` (an account shared through `system_scopes`), `operator` (an
account of the unattended operator), `per_account` (exchange and broker syncers, which read
the synced account's own key) or `unresolved`.

| `provider` | Chains | Key | Where to get it |
|---|---|---|---|
| `alchemy` | arbitrum, avalanche, base, bsc, eth, linea, optimism, polygon, scroll, zksync | required | alchemy.com, free tier. One request carries the native coin and every ERC-20 for up to five networks, so a ten-chain wallet costs two calls rather than twenty-two. **No fantom**: Alchemy deprecated it, and an account that needs it has to name another provider — a chain claimed but unread would put its holdings out of the sum with nothing saying why. Reports no spam or contract-verification bits, so those signals are absent rather than false |
| `moralis` | arbitrum, avalanche, base, bsc, eth, fantom, linea, optimism, polygon, scroll, zksync | required, **paid** | moralis.io. The free tier ended 2026-09-01: existing keys keep working only under a paid plan, and an unpaid account answers 401 to everything. Reports `possible_spam` and `verified_contract`, which the identity scorer uses and no other EVM source here provides |
| `subscan` | polkadot, kusama, assethub-polkadot, assethub-kusama, hydration, astar, moonbeam | required | subscan.io — unauthenticated access is disabled entirely. **Hydration is read from the chain's own node** (`rpc.hydradx.cloud`, keyless, budget `substrate-rpc`): Subscan has served no API host for it since 2026-08-27. Native HDX from `System.Account`, other assets from the `Tokens` pallet with symbol and decimals from `AssetRegistry` |
| `tonapi` | ton | optional | tonconsole.com; anonymous calls are rate-limited |
| `helius` | solana | required in practice | dashboard.helius.dev, free tier. Without it the client falls back to the public RPC, which throttles hard and serves no token metadata |
| `esplora` | bitcoin | none | — |
| `cosmos` | cosmos, akash, osmosis | none | — |
| `tzkt` | tezos | none | — |
| `blockchair` | dash, dogecoin | optional, effectively required | blockchair.com/api. The free tier answers `430 IP temporarily blacklisted` from shared networks |

### Two providers for one ecosystem

A wallet account holds an address and never names its reader; the reader comes
from a **credential account** carrying `onchain_lookup`. With both `alchemy` and
`moralis` accounts present, both match an EVM address and **which one serves is
whichever the store returns first** — there is no health check and no
preference, so a provider whose plan has lapsed keeps being chosen and keeps
failing.

Switching therefore means retiring the old account, not just adding the new one:
disable it — the key stays, and enabling it switches back — or delete it, or
take `onchain_lookup` off it. Leaving both active is how "I configured the new
provider" stops meaning "the new provider is used".

### Accepted `data` fields

| Key | Applies to | Meaning |
|---|---|---|
| `provider` | all | The slug from the table above. Nothing resolves without it |
| `api_key` | alchemy, moralis, subscan, tonapi, helius, blockchair | Write-only; responses return it masked as `••••` plus the last four characters. Echoing the mask back preserves the stored value |

Endpoints are not user-configurable. `accounts.data` is user-supplied, and a
client whose base URL came from it would make the server issue requests to
whatever address its caller named — cloud metadata, loopback, anything inside
the trust boundary — with the response leaking back through sync error strings.
The one exception is the optional per-account `base_url` (`tinvest`, `gateio`):
it lives in `accounts.data` but only an admin may set or change it, and a user
may keep the value an admin set or drop it. Pointing an adapter at any other
host is not available.

## Market data providers (`service`, `exchange` or `broker` + `market_data`)

| `provider` | Key | `data` fields | Notes |
|---|---|---|---|
| `coingecko` | optional | `api_key`, `tier`, `pro` | Registered keyless by default, so a fresh instance prices crypto with no account; an account with a key replaces it, and the keyless client is never a spare behind that key. It is paced on its own budget, 24 requests a minute, no quota. The keyless tier accepts exactly one contract address per request and about 30 requests a minute. A free demo key raises this to batches of 30 and allows 10 000 calls a month. Name a paid plan with `tier: pro` — one name picks the API host, the auth header and the allowance, which have to agree. `pro: "true"` is the old spelling of the same thing and still works. Also reads the market ranking once a day, within the same allowance; its values ride the hourly price request (`scheduler.referencepriceperiod`) |
| `binance` | required | `api_key`, `api_secret` | Also serves as an exchange syncer. Prices assets on the global `crypto` market, and only those **bound to a listed pair** in `asset_external_refs` (source `binance`, ref e.g. `BTCUSDT`). The binding is made by discovery during the sweep. Binance is never ambiguous on its own side, so a contest is always between two of *our* assets, and a token minted with a famous ticker would otherwise be handed the real coin's price. When two live assets claim a ticker on the same market, every claimant but the incumbent (the oldest one ever priced) is withheld from every source before any adapter sees it (ADR-006, price binding): it stays unpriced as `AMBIGUOUS_TICKER`, an existing binding is kept but not used, and it is resolved by quarantining the impostor, not by the adapter picking a winner. Each row carries the pair's **24h turnover in the quote asset** (`quoteVolume` from `/api/v3/ticker/24hr`), which is what ADR-009 measures a market by; a pair found trading that reports no turnover is published with an explicit zero, so a book nobody touched stays out of the total while the price stays in the catalogue |
| `moex` | none | `root_ca` | MOEX ISS. **Needs a trust anchor**: the host's certificate chain ends in the Russian Trusted Root CA, so with no account every request fails inside TLS, and `GetAccountHealth` names the source failing and `root_ca` as the repair. Put the root in `root_ca` of a `market_data` account with provider `moex`; see below. Prices assets whose `market` is `moex`: shares and exchange-traded funds from the ISS `shares` market, bonds from `bonds`. Quotes are in roubles, so the RUB/USD rate from `cbr` is what carries them into a USD total. Where a security trades on several boards, the one with the most turnover today wins; outside trading hours the previous close is used and dated to its own session, with no turnover attached. A bond quote is a percentage of nominal and is multiplied out; accrued interest is not included. **Delisted securities get no price at all** — `is_traded=0` means ISS reports no current market, and a last trade from years ago is not a valuation |
| `tinvest` | required | `api_key` | T-Invest broker API, account type `broker`. Prices assets whose `market` is `spbex` or `moex` — the SPB Exchange has no open endpoint of its own, and MOEX arrives as a second opinion alongside `moex` above. **Needs a trust anchor on the account** (`root_ca` in `accounts.data`): the API host's certificate chain terminates in a root no standard trust store carries, and without it every request fails inside TLS. See below. Identity is the FIGI, bound automatically into `asset_external_refs` when a ticker resolves to exactly one instrument on the venue — an ambiguous ticker is left unbound and unpriced rather than guessed. Each row carries the instrument's own currency, so a dollar-quoted foreign share and a rouble-quoted domestic one come out of one response correctly. An instrument that is not trading right now — halted, blocked, delisted — is published with an explicit **zero turnover**, which keeps it out of the total under ADR-009 while the number stays in the catalogue: the API reports no volume at all, and without that a frozen 2022 print would sail into the sum |
| `cbr` | none | — | Bank of Russia daily rates. Also publishes RUONIA for `GetYieldRates`. Registered unconditionally, account or not, because nothing about it is per-user. Quotes every currency in the published set in USD, including the rouble, and prices only assets typed `forex` — a token that copied a currency's ticker gets no rate. Prices carry the set's own business day, not the fetch time: a Friday set read on Sunday is two days old and says so. Also serves the key rate (`cbr_key_rate` in `GetMacroRates`) from the publisher's `DailyInfo` web service, dated by its own day. History before the first sweep is loaded once per instance with the admin-only `MarketDataService.BackfillCbrRates` (`from_date`, `to_date`, inclusive, at most 370 days per call — run it a year at a time): it asks `XML_daily.asp?date_req=` for each day and writes the same rows, dated by the set in force (a weekend is the Saturday set). A row already held for an asset and set date is left alone, so re-running a range creates nothing |
| `fred` | required | `api_key` | FRED (St. Louis Fed), a macro-series publisher rather than a price source: it feeds the `GetMacroRates` RPC (`fed_funds`, the effective federal funds rate, series `DFF`) and prices nothing. A free key from fred.stlouisfed.org goes on a `market_data` account. Without one the series is reported unavailable with a reason; the rest of the call still answers. Reads are cached in memory for three hours; if a re-read fails, the last read is served with `refresh_failed` set |

### DeFi yield rates (`defillama`)

DefiLlama feeds the `GetYieldRates` RPC and the daily record behind it. It needs
no key and no account, and prices nothing. One refresh reads two open answers:

- `yields.llama.fi/pools`, about 12 MB: every pool with its size and rates.
- `api.llama.fi/protocols`, about 10 MB: every protocol with its category.

A pool is listed when it is exposed to a single token and is one of:

- **Stablecoin**: the publisher marks the pool as stable.
- **Liquid staking**: the publisher puts the pool's protocol in the category
  `Liquid Staking` or `Liquid Restaking`. The symbol does not decide: a lending
  market holding wstETH shows the same symbol and pays a lending rate.

The contract of the coin a pool takes comes in the same answer and matches the pool
to an asset. The answer names no contract of the token a pool gives out: those are
listed in `internal/entity/yield_token.go`.

**When a part cannot be read:**

- **The list of protocols** has 15 seconds. When it fails, the last list read since
  the start tells the staking pools. Without one, stablecoin pools are served and
  recorded as usual, and of staking only the pools recorded in the last seven days;
  the answer names the kind in `unread_kinds`. `refresh_failed` is about the age of
  the rates shown and is not set for this. Such an answer is kept for 15 minutes and
  not for three hours.
- **A row with a field of a wrong type or without a size** is passed over and counted
  in the log. Its pool keeps its last record, dated, and is not called gone. More than
  20 rows with a wrong type, or no size in most rows, mean that the format has changed,
  and the read fails.
- **Alerts** compare recorded days only, so a pool that was not read that day raises
  none and ends none.

Liquidity pools are left out. A pool that pays exactly zero is not listed; these
are mostly collateral-only markets. If the two answers name a protocol
differently, its pools keep the kind they were recorded with; a new one is
reported in the log of the daily job, not guessed.

The daily job also reads `coins.llama.fi/prices/current` for the staked coins.
The pools carry dollars only, so the amount of coins is the recorded size divided
by the recorded price of the coin. It is an estimate: the publisher refreshes the
two separately, and a pool's size can lag the price by hours.

**Pools that lend.** The size of such a pool is what depositors left unborrowed,
so new loans shrink it as withdrawals do. The daily job therefore also reads
`yields.llama.fi/lendBorrow`, which states deposits and loans by pool, and outflow
alerts compare the deposits. That list decides which pools lend. The protocol's
category does not: on 2026-12-23, of the large stablecoin pools whose protocol is
in `Lending`, Aave, Spark, JustLend, Compound and Venus stated deposits less loans
as the size, to within 1 percent, while Morpho and Maple stated the deposits.

- With `EYE_YIELDS_LENDINGDEPOSITS=false` the list is never requested. No pool is
  known to lend then, and an outflow is measured by the size, loans included.
- On a day the list cannot be read, a pool known to lend is not judged. After a
  week without it, the pool is judged by its size again.
- Deposits are compared with deposits only. In the first week after they are
  turned on, the seven-day change of these pools is not known.

**Past rates.** A rate alert compares a pool's base rate with the mean of its last
30 days and needs 25 of them. So that a new database does not wait for them, a
background job reads `yields.llama.fi/chart/<pool id>` once for every listed pool
and keeps the base rate of the last month, beside the instance's own record and
never in it.

- **Cost**: one request per pool, once. On 2026-12-23 that was about 144 requests
  and 1.3 MB for the first run, then one request for each new pool. It needs no key
  and spends no CoinGecko or Alchemy quota.
- **Pace**: one request in five seconds, so the first run takes about 12 minutes.
  The publisher refuses bursts: 30 requests in 10 seconds were too many.
- **A pool the publisher does not know** (404 or an empty list) is passed over and
  the job goes on.
- **A refusal** or any other failure stops the job for an hour, and for twice as
  long after each further one, up to a day. It does not stop the other requests to
  DefiLlama. They share one budget of a request per second with this job, so the
  total pace stays what it was; when one of them is refused, this job waits too.
- **Limit**: a pool is asked about at most 3 times, at least a day apart, whatever
  the reason it failed. After that its rate is judged once 25 days are on the
  instance's own record. The count is in the database, so a restart does not begin
  it anew. If every one of 144 pools failed each time, that would be 432 requests.
- **A restart** does not repeat the pools that were read or that failed within a
  day. It forgets the pause: during a refusal each start costs one request, five
  minutes after it.
- **Off**: `EYE_YIELDS_RATEHISTORY=false` makes none of these requests. What was read
  before is still used. Nothing is read either when pools, the daily job or the rate
  rule (`EYE_YIELDS_ALERTRATEPOINTS=0`) is off.

**What it costs.** All of it is open, needs no key and spends nobody's quota.
Measured on 2026-12-23, compressed as transferred:

| Request | Size | Asked by | Turned off by |
|---|---|---|---|
| `yields.llama.fi/pools` | 2.4 MB | job, `GetYieldRates` | `EYE_YIELDS_POOLS=false` |
| `api.llama.fi/protocols` | 2.6 MB | job, `GetYieldRates` | the same |
| `yields.llama.fi/lendBorrow` | 0.17 MB | job | `EYE_YIELDS_LENDINGDEPOSITS=false` |
| `yields.llama.fi/chart/<pool id>` | 9 kB | once per pool | `EYE_YIELDS_RATEHISTORY=false` |
| `coins.llama.fi/prices/current` | under 1 kB | job | `EYE_YIELDS_POOLS=false` |

- **The job**, four runs a day: 16 requests and 21 MB, of which the deposits are 4
  requests and 0.7 MB. One run a day (`EYE_SCHEDULER_YIELDSCRON="10 1 * * *"`)
  takes a quarter of that. A run that failed, or had no list of protocols, is
  repeated after 15 minutes, three times at most; a day on which every attempt failed
  is lost. An empty schedule makes no request.
- **`GetYieldRates`** reads each source once in three hours at most, however often
  it is called: 2 requests and 5 MB for pools, 6 small ones to FRED, 2 to the Bank
  of Russia, and for bonds about 4 to T-Invest and up to 4 to MOEX. Naming `kinds`
  in the request leaves out the sources those kinds do not need.
- **A source that fails** is asked again after `EYE_YIELDS_RETRYPAUSE`, one minute by
  default, and not on every call. Until then, and while that one attempt runs, the
  last known value is served at once, dated and marked `refresh_failed`. The first
  re-read after three hours holds one call as well: the others get the last known
  value with its date, unmarked, since nothing has failed. A minute is
  the pause the request budget makes after a refusal: a longer one would hold back a
  source that answers every other time, as T-Invest has done.
- **A source that is slow** holds a call for 5 seconds, T-Invest for 10: its ordinary
  read of bonds takes 6 to 8. The call then gets what is
  known of it, with its date, and the read goes on for the next call. A source with
  nothing known is named as not read yet in `unavailable_reason`, and `unread_kinds`
  names the kinds still being read, in whole or in part: a client asks again in a
  minute. MOEX is asked after T-Invest and has 5
  seconds of its own, so a call lasts 15 seconds at most with every source hanging; it
  is not asked in the place of a T-Invest that is only slow.
  DefiLlama alone is waited for to the end, 90 seconds at most, when no pools are
  known from memory or from the daily record.
- **`GetYieldAlerts`** makes no request: it reads the record.

Each source of `GetYieldRates` has a switch of its own: `EYE_YIELDS_POOLS`,
`EYE_YIELDS_FRED`, `EYE_YIELDS_CBR`, `EYE_YIELDS_TINVEST` and `EYE_YIELDS_MOEX`. One
that is off is not asked, and the answer names it with `turned_off`, which a failure
never sets. The switches are about this call only: prices, `GetMacroRates` and
account sync go on. To stop those as well, disable the account.

### Bond and money market yields

`GetYieldRates` lists these beside the DeFi pools. None of them prices anything.

| Kind | Source | What is taken |
|---|---|---|
| US Treasuries | `fred` | Constant maturities of 3 months, 1, 2, 5, 10 and 30 years (`DGS3MO` and so on) |
| Rouble money market | `cbr` | RUONIA. Published by the central bank with no key. RUSFAR says the same thing for loans against collateral, but comes from the exchange, which an instance without the root certificate cannot read |
| OFZ | `tinvest`, else `moex` | Rouble issues with a fixed coupon, series 25 and 26 |
| Corporate bonds | `tinvest` | Rated low risk and liquid by T-Invest, fixed coupon, not perpetual. No second source: the exchange does not rate risk. Their premiums also need a `moex` account, see below |

T-Invest's risk level describes the bond, not how reliable its issuer is: one
issuer has bonds at every level, and a bond rated low can pay 15 points over OFZ.
`high_premium` marks those above `EYE_YIELDS_HIGHPREMIUM`.

**What a T-Invest yield is calculated to.** The contract does not say. Checked on
2026-12-22 by recalculating it from price, coupons and accrued interest: for the
17 rouble bonds with an offer to sell back it runs to the day of the offer
(largest difference 0.005 points), and for a bond with no offer to the maturity.
`callDate` is neither: for those 17 it is 2 to 6 days before the offer, and other
bonds have it for other events. So the date comes from the exchange
(`YIELDDATE`), which agreed in every case.

**Corporate premiums need the exchange.** Only the exchange tells that a nominal
follows inflation or gold (such a bond is left out), and T-Invest does not mention
every offer. So a corporate bond has a premium only while the exchange confirms
its terms, which takes a `moex` account with `root_ca`. Without it, or when the
exchange answers and does not settle the bond, the bond is listed with its yield
and `terms_unconfirmed`, and with no yield date, term, premium or `high_premium`.
Terms once read hold for three hours when the exchange stops answering. OFZ need
none of this: their series number says what they are.

**Premium.** Dollars are measured from the 3-month Treasury. Roubles are measured
from the OFZ of the same term, read off the listed OFZ by a straight line between
the two nearest, and overnight money from the key rate. Other currencies have no
premium, and neither do amortising bonds, whose money returns before the maturity:
those that T-Invest flags or the exchange types so.
An absent premium means there was nothing sound to compare, never that it is zero
or low: the bond is `amortizing`, its terms are unconfirmed (`terms_unconfirmed`),
it has no `rate`, or else its currency has no risk-free rate or that was not read.
`high_premium` is absent with it; only `false` means checked and not above.
Treasury and overnight rates are quoted without compounding and pool rates with
it, so small premiums between them are not exact.

### Dividends and coupons to come (`tinvest`)

A daily job reads the schedules of held shares, funds and bonds from T-Invest, and
`GetUpcomingPayouts` serves them from the database. It uses the T-Invest account
of unattended work, the one that prices, and only papers bound to a T-Invest
instrument (`asset_external_refs`, source `tinvest`); the answer names the others.

| Paper | Requests a day | Methods |
|---|---|---|
| share, fund | 1 | `GetDividends` |
| bond | 2 | `GetBondCoupons`, `GetBondEvents` (offers and actual payment days) |

So 30 shares and 10 bonds take 50 requests a day, a request a second at most,
within the budget the token has for everything. A paper that fails is asked about
again at the next of the four daily runs, one T-Invest does not know the next day,
and three failures in a row end a run. When T-Invest refuses the key of every
account, the run ends at once and all papers it was to read say "no account".
Looking at the payouts costs no request.
`EYE_PAYOUTS_TINVEST=false` turns all of it off.

The contract leaves much open. This was checked on live answers of 2026-12-27:

- **Tax is not off the amounts**, though the field is named `dividend_net`. They
  equal what the issuers declared per share, before tax:

  | Paper | T-Invest | Declared |
  |---|---|---|
  | LKOH, record date 2026-01-12 | 397 RUB | [397 RUB](https://lukoil.ru/api/presscenter/exportpressrelease?id=707690), [before tax](https://finance.mail.ru/article/sovet-direktorov-lukoyla-rekomendoval-dividendy-za-devyat-mesyacev-68800191/) |
  | LKOH, record date 2026-12-09 | 535 RUB | [535 RUB](https://expert.ru/news/aktsionery-lukoyla-utverdili-dividendy-po-itogam-devyati-mesyatsev) |
  | MTSS, record date 2026-07-09 | 35 RUB | [35 RUB](https://www.comnews.ru/content/245979/2026-06-24/2026-w26/1008/mts-vyplatit-bolee-69-mlrd-rub-dividendov) |
  | AAPL, paid 2026-05-14 | 0.27 USD | [0.27 USD](https://www.apple.com/lt/newsroom/2026/04/apple-reports-second-quarter-results/) |

  A rouble coupon equals the yearly rate T-Invest states, for the days of the period:
  24.5% of 1000 for 30 days is 20.14, and 19.95% is 16.40. So `tax` is `BEFORE` for
  dividends of shares in roubles and dollars and for coupons in roubles. For funds
  and other currencies nothing was compared, and it is `NOT_STATED`.
- **Forecasts are not marked**, but a dividend may be listed before it is declared,
  with the day it is to be: one of LKOH was entered on 2026-10-13 with the
  declaration date 2026-11-21. So it is `DECLARED` once that date has come and
  `NOT_CONFIRMED` before, or with no date. The date is the broker's own and often
  weeks after the board's or the meeting's.
- **Dates** are midnight UTC. For Apple the record date is a day later than the
  company's, and one payment date was 11 days later: treat those of foreign papers
  as approximate.
- **A coupon not set yet** arrives as zero in no currency, and has no amount here.
- **A coupon that falls on a day off** is paid on the next working day. Only
  `GetBondEvents` gives that day, so it is asked for all events and not for offers alone.
- **Offers** are coded `O` or `C`, passed on as `source_type`. They read as an offer
  to the holder to sell and a call by the issuer, but the contract does not explain
  them. A bond with none answers with an empty list.
- **Blocked foreign papers** are answered like the others, by the ISIN where that is
  the broker's id; the FinEx funds asked about had no dividends. Only an id nobody
  has is refused, with 404.
- **Not seen:** a cancelled dividend. The contract names it `Cancelled` in the type,
  and every type in the answers was empty.

### The trust anchor of T-Invest and MOEX

`*.tinkoff.ru` is signed by the Russian Trusted Root CA, which no operating
system, browser or Go distribution ships. Standard verification therefore fails
with `self signed certificate in certificate chain`, and the API answers
normally the moment that root is trusted.

The certificate is **not vendored in this repository**, and that is deliberate.
Which certificate authorities a service accepts is a decision for whoever runs
it, not one a source tree should make on their behalf — particularly a state
authority in a project meant to be self-hosted anywhere.

So the person who adds a T-Invest account supplies it, as the PEM in the
account's `root_ca` field (`accounts.data[root_ca]`, shown in the account form
as "Root certificate (PEM)"). It sits beside the token it is used with, and
there is no service-level config key for it.

Published at `https://gu-st.ru/content/Other/doc/russian_trusted_root_ca.cer`.
Verify before installing — the same root is presented by the API host itself,
and as measured 2026-08-09 both agree on

```
SHA256 D2:6D:2D:02:31:B7:C3:9F:92:CC:73:85:12:BA:54:10:35:19:E4:40:5D:68:B5:BD:70:3E:97:88:CA:8E:CF:31
```

The anchor is added to a pool for **this client only**: nothing else the service
connects to will accept certificates from that authority.

`iss.moex.com` presents a chain to the same root (measured 2026-12-22). There it
is optional on the account: without it the account is still built, and the
requests fail.

What happens when it is missing:

- **No T-Invest account.** Nothing happens. The service starts and runs exactly
  as it does without this provider, which is the normal state on every instance
  that does not use a Russian broker.
- **An account without `root_ca`.** Building that account's client fails with
  `ErrNoRootCA`; the account produces no prices and is reported rather than
  guessed around. Every other provider prices as usual — one unconfigured
  account is not allowed to cost the portfolio its CoinGecko, MOEX and FX
  prices. The process still starts.
- **An account whose `base_url` is plain `http`.** No anchor is needed: there is
  no certificate to verify. The account's token then travels as cleartext
  (`Authorization: Bearer` on every request), so this is for a local replay
  server with a test token only, never a real broker token. Only an admin can
  set `base_url`.

## Broker accounts (`broker` + `portfolio_sync`)

One account here is ONE account at the broker. A single token reaches several,
and each of them is a separate account in this system: merging them would
collapse two holdings of the same share into one row and make a transfer between
them invisible — the sum does not move, so for anything watching, the event never
happened. `GetAccounts` at the broker is how an operator learns the ids to fill
in; creating the accounts stays a human decision.

| `provider` | `data` fields |
|---|---|
| `tinvest` | `api_key`, `broker_account_id`, plus the trust anchor rules above (`root_ca` on the account, or `base_url` pointing at a plaintext replay host) |

An account naming no `broker_account_id` refuses to sync rather than picking the
first account the token reaches: reading somebody's other portfolio into this one
and reporting success is exactly the silent degradation this field exists to
prevent.

`base_url` is an operator field: only an admin may set or change it, on any
provider that reads it. It sends the account's requests to a host of the
caller's choosing from inside the server's network, and the sync reports back
what answered — open to every user, that is a probe of the internal network. A user may still save an account that carries the value an
admin set, or drop it.

What arrives: shares, funds, bonds and cash, each bound by the broker's own
instrument id (`asset_external_refs`, source `tinvest`) — except cash, which
resolves to the currency and is bound to nothing, because the broker's id for a
currency line names a settlement instrument rather than the money. A bond is
brought in by quantity and is not valued (accrued interest and the bond model are
not built). A position the broker reports as blocked becomes its own
`locked` holding beside the liquid part.

After the positions, each sync reads the account's income operations into the
ledger: coupons, dividends, overnight interest, the taxes on them, and the
taxes that name no income (the annual withholding and its corrections, as
`tax`), the whole history on the first sync. A failure there does not fail the sync; it shows in
`ledger_errors` and in account health.

The sync's own report says what it could not name (`positions_skipped`) and what
it placed on a guessed venue (`assets_defaulted_market`); a non-zero skip count
also holds back the removal of positions the snapshot no longer contains, since
the snapshot cannot speak for what it did not read.

## Exchange accounts (`exchange` + `portfolio_sync`)

| `provider` | `data` fields |
|---|---|
| `binance` | `api_key`, `api_secret` |
| `gateio` | `api_key`, `api_secret`, optional `base_url` (admin only) |

`gateio` reads spot balances only — read-only keys are enough, nothing here
trades — and `base_url` reaches a regional host. Ticking `market_data` does
nothing yet: there is no Gate.io price adapter, and the startup line names the
account as skipped.

A position is `available` + `locked`: Gate.io holds open orders **out** of the
spendable figure, not inside it. Check that first if a total disagrees with the
exchange screen.

## Wallet accounts (`wallet` + `portfolio_sync`)

These hold no credentials — the address is public. They name what to sync; the
provider account above supplies how.

| Key | Meaning |
|---|---|
| `address` | A single address |
| `addresses` | Several addresses, comma- or space-separated. All must belong to the same ecosystem: the syncer is resolved from the first and reused. Intended for UTXO chains, where one wallet spans many addresses |
| `chain` | Which chains to sync, comma-separated. Empty or `auto` means auto-discovery |

### Auto-discovery and when to name the chain

With `chain` empty, the provider is chosen from the address's shape. This is
checked structurally — by checksum or decoded length, never by prefix
character — because four of these ecosystems share the base58 alphabet and a
misroute does not fail loudly: the wrong chain reports an address it has never
seen, which reads as an empty wallet and zeroes the position.

Auto-discovery then behaves differently per ecosystem, which is worth knowing
before deciding whether to name the chain:

- **Substrate** sweeps every network. One SS58 key is the same account
  everywhere, and Subscan resolves any network's form of it.
- **Cosmos** sweeps every zone, re-encoding the address to each chain's prefix
  first — unlike Subscan, an LCD accepts only its own.
- **Blockchair** asks exactly one chain, identified from the address's version
  byte. An address is valid on one of these chains by construction.
- **Solana, TON, Tezos, Bitcoin** are single-chain.

Two cases must name the chain explicitly, because their addresses cannot be
recognized:

- **Moonbeam** uses EVM addresses despite being served by `subscan`.
- **Bitcoin accounts using `addresses`** are fine on shape, but naming
  `bitcoin` costs nothing and documents intent.

## Request budget

Every adapter client goes through a shared token bucket keyed by provider and
API key, so all clients built from one credential — the resolver makes a new
one per account, per sync — draw on a single budget. Without this, a sweep over
three accounts on one key sends three times the rate the provider meters, which
is how the Subscan plan limit was tripped in the first place.

The budget has two dimensions, because providers meter both. **Rate** is
requests per second. **Volume** is how many calls a plan allows per month or
per day — the limit that actually bit us: a price sweep stayed well under
CoinGecko's per-second ceiling and still spent its whole free monthly
allowance in eight days.

Defaults live in `internal/adapter/ratelimit` (`defaultLimits`), deliberately
under each provider's published ceiling, with a separate, tighter entry for the
keyless tier where one exists. They are not repeated here: a table in two
places drifts.

### Naming the plan

Which limit applies comes from the account's `data.tier`, next to the key:

```yaml
data:
  provider: coingecko
  api_key: CG-...
  tier: pro        # omit for the provider's free plan
```

Leaving `tier` empty means the free keyed plan. Moving to a paid plan is
therefore a settings edit, not a release, and the numbers behind each tier stay
in code where they can carry the reasoning that produced them. An edit reaches
the running process with the next sync; spend so far is kept, because the
provider meters the key, not the plan.

A custom request budget lives on the account too, beside the key it belongs to:

```yaml
data:
  provider: coingecko
  api_key: CG-...
  tier: pro        # omit for the provider's free plan
  rps: "1.2"       # fractional values are meaningful: 0.5 is one request per 2s
  burst: "1"       # keep at 1 for per-second meters; bursts are what trip them
  quota: "2000"    # what THIS deployment may spend
  period: month    # or "day"; required whenever quota is set
```

Every field is optional and an omitted one leaves the plan's own value alone, so
naming a burst does not silently zero the rate. A field that cannot be read is
dropped with a warning rather than refusing to start: this arrives from the
database while the process runs, and a mistyped number in a form must not take
the service down.

Without an `api_key`, `tier` and these fields are ignored. Every key-less client
of a provider draws on one per-IP budget for the whole deployment, so only the
operator sets it (`defaultLimits`); a user's account must not.

Several accounts carrying the same key each keep their own `tier` and fields,
and all of them hold at once: the slowest rate paces the key and every `quota`
counts in its own `period`. The smallest share wins.

### Sharing one plan between deployments

`quota` is the field that matters when one key serves more than one instance.

It used to be forbidden to touch a volume allowance at all, on the grounds that
it is the account's plan and the account's money. That reasoning held while one
key meant one deployment. It stopped holding on 2026-08-11: dev and production
ran the same CoinGecko key, each counted spend into its own database, each
divided the remaining allowance as though it owned all 10,000 calls — and the
plan ran dry with both instances still reporting room, then answered 429 for
four days.

So the setting does not raise or lower the plan. It declares **this
deployment's share** of it, and it lives with the key because nothing else
knows which key is being shared. Set it below the plan on every instance that
shares one; leave it unset and the provider's own plan applies whole, which is
right when the key is not shared.

A `quota` with no `period` is ignored, loudly. It would never roll over — the
counters reset on a boundary that does not exist — so the allowance would be
spent once and that provider would stay silent until someone noticed, surfacing
days later as "prices stopped updating".

Repeated refusals are also self-limiting now: each 429 that no successful
response has interrupted doubles the pause, up to a couple of hours. That
asserts nothing about *why* a provider is refusing — rate and exhausted plan
arrive as the same status — it only stops paying for an answer already given.
One good response resets it. The escalation lives in memory: a restart starts
the run over, which costs one pause rather than a burn, because the spend the
quota check reads is persisted.

Providers not named keep their defaults, and a provider with no default at all
gets 1 rps.

### Spending the volume allowance

Requests carry a class. Unattended work — the price sweep, catalogue
refreshes — stops at 80% of the period's allowance; requests a person is
waiting on may spend the rest. A sweep that empties the month must not also
take the Sync button down with it.

Spend is written to `provider_usage` and restored at startup, keyed by provider
and a fingerprint of the API key (never the key itself). An allowance tracked
only in memory is no allowance: a deploy would hand the process a fresh one
while the provider keeps counting. Counters are added to, not set, so two
backend instances sum the way the provider sums them.

The price sweep logs what each run cost and what the period has cost so far —
`coingecko_requests` and `coingecko_period_requests` on the
`scheduler: prices fetched` line. Multiply the first by the runs in a month and
compare with the plan.

When a provider answers `429`, `418` or Blockchair's `430`, its bucket freezes
for the `Retry-After` it asked for (one minute if it did not say, capped at
fifteen) and traffic resumes on its own. The response still reaches the
adapter, so sync errors keep carrying the provider's own message. When the
volume allowance is gone the request is refused outright instead: no amount of
waiting fixes it before the period rolls over.

The rate bucket is in-process; a second backend instance keeps its own and the
provider sees the sum. Volume is shared through the database.

## Checking that a connection works

Sync the account. A provider that resolved returns balances or an empty list; a
provider that did not returns `Unimplemented: wallet sync not configured` —
which is the signal that the `service` account is missing, has the wrong slug,
or lacks `onchain_lookup`.

Credentials come from accounts only; no environment-variable fallback remains.
