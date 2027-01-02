# Greedy Eye - Architecture Documentation

## Overview

Universal portfolio management system based on arc42 + C4 Model

> **Source of truth**: the API contract lives in `api/v1/*.proto`, the schema in
> `schema.hcl`, and the wiring in `cmd/eye/main.go`. This document is
> hand-maintained prose about that code — when they disagree, the code wins.
> Some HTTP routes (e.g. `GET /eye/health`) are wired directly in `main.go`, not
> generated from proto. There is no OpenAPI spec: the service is Connect-RPC,
> which the OpenAPI generator does not cover.

---

## Document Navigation

This architecture document is organized according to the arc42 template and C4 model. Different sections serve
different audiences:

**Business & Product Context** (Sections 1-4)
- Introduction, requirements, constraints, and solution strategy
- Target audience: Product owners, business stakeholders, new team members

**Technical Implementation** (Sections 5-7)
- Building blocks, components, runtime behavior, and deployment
- Target audience: Developers, architects, DevOps engineers

**Operational & Quality Aspects** (Section 8)
- Security, performance, monitoring, and crosscutting concerns
- Target audience: SRE, operations team, security engineers

**Architecture Decisions & Risk Management** (Sections 9-11)
- ADRs, quality requirements, and technical debt tracking
- Target audience: Tech leads, architects, decision makers

**Reference** (Section 12)
- Glossary of domain terms
- Target audience: All stakeholders

**Architecture decisions (§9)**

| ADR | Title | Status |
|---|---|---|
| ADR-001 | Modular Monolith vs Microservices | accepted; amended by ADR-013, which states what the transition capability requires |
| ADR-002 | Connect-RPC over h2c instead of gRPC-Gateway | accepted (supersedes the original gRPC + gRPC-Gateway decision) |
| ADR-003 | 3-service domain API instead of 8 services | accepted; historical, the API now has five services |
| ADR-004 | User management delegated to external service (psina) | accepted |
| ADR-005 | Application-level encryption for accounts.data | accepted |
| ADR-006 | Composite asset identity (symbol, market, type) | accepted |
| ADR-007 | The scam verdict belongs to the asset; exclusion is derived | accepted |
| ADR-008 | A valuation reports what it could not price | accepted |
| ADR-009 | A quote with no market behind it is not a valuation | accepted |
| ADR-010 | The base of a pair and the currency of a total are different things | accepted |
| ADR-011 | Provider spend is split into background and interactive classes, with a reserve for people | accepted |
| ADR-012 | A trade reaches a chain through a Safe the user controls; GE never holds a key that spends | accepted; not implemented yet |
| ADR-013 | Hybrid deployment contract: one process in production, a split checked in CI | accepted (2026-11-28) |
| ADR-014 | A coin id on an asset is chosen by a person, a curated list or the market ranking, never by arrival order | accepted (2026-12-03), amended 2026-12-23 |
| ADR-015 | A portfolio has one owner, who gives other people access to it | accepted (2026-12-24) |

**Related documents**
- [providers.md](providers.md) — which external providers can be connected, what
  each needs, and what the account fields mean
- [development.md](development.md) — local setup and workflow

---

## 1. Introduction and Goals

### 1.1 Requirements and Constraints

**Business Requirements:**
- Universal investment portfolio management (cryptocurrencies, securities, derivatives) platform
- Automated investment strategies (DCA, rebalancing, stop-losses)
- Different interfaces types and easy integration with client apps
- Integration with external APIs (exchanges, brokers, data providers)

**Functional Requirements:**
- Portfolio management with portfolio service
- Automated trading strategies using rule system
- Real-time price tracking from multiple sources
- Notifications and alerts about portfolio changes
- Support for multiple asset types and accounts

**Non-functional Requirements:**
- HTTP API response time < 200ms for simple operations
- Support for 100+ concurrent users
- 99.9% system availability
- Secure storage of API keys and user data

### 1.2 Quality Goals

**Top-3 priority quality goals:**

1. **Scalability** - Modular monolith architecture with microservices transition capability
   - Metrics: support 10x user growth without architectural changes
   - Horizontal scaling through configuration

2. **Security** - Multi-layered protection for financial data
   - Metrics: encryption of all external API keys, audit of all operations
   - Authentication delegated to psina (session cookies or personal access tokens);
     ownership enforced per entity inside this service
3. **Reliability** - Fault tolerance for financial operations
   - Metrics: 99.9% uptime, automatic recovery after failures
   - Graceful degradation when external services are unavailable

### 1.3 Stakeholders

| Role | Contact | Expectations |
| --- | --- | --- |
| Founder | fox@darkfox.info | Fast MVP delivery, universality for all asset types, maintainability |

---

## 2. Constraints

### 2.1 Technical Constraints

**Technology Stack:**
- **Language**: Go 1.25+
- **Database**: PostgreSQL 17+ (ACID compliance for financial data)
- **Protocol**: Connect-RPC over HTTP/2 (h2c) — serves both Connect and gRPC clients
- **Schema Management**: Atlas declarative migrations
- **Containerization**: Docker + Docker Compose

**Performance Constraints:**
- API response time < 200ms for 95% of requests
- Support up to 1000 concurrent connections
- Price fetch batch processing < 5 seconds

**Compatibility and Integrations:**
- Messenger Bot APIs (chat interface)
- Price data providers (cryptocurrency and securities market data)
- Trading platform APIs (exchanges and brokers)
- Blockchain data providers (on-chain analytics and wallet information)

### 2.2 Organizational Constraints

**Development Team:**
- 1 Developer (Go, docker, ansible, protobuf)

**Development Processes:**
- Code generation with proto using buf
- Declarative schema management with Atlas (schema.hcl)
- Integration tests with testcontainers (ephemeral PostgreSQL)
- Continuous Integration through GitHub Actions

### 2.3 External Constraints

**Legal Requirements:**
- GDPR compliance for user data

**Corporate Standards:**
- Open Source approach (MIT License)
- Documentation of architectural decisions (ADR)
- Security: encrypted at rest, encrypted in transit

---

## 3. Context and Scope

### 3.1 C1: Context Diagram

```mermaid
graph TB
    User[👤 Investor User]
    MessengerBot[📱 Messenger Bot]
    APIClient[🖥️ API Client]

    GreedyEye[🏦 Greedy Eye<br/>Portfolio Management Platform]

    Price[💰 Price Data Providers]
    Trading[🔄 Trading Platforms API]
    DataProviders[🔎 Blockchain & Market<br/>Data Providers]

    User -.-> MessengerBot
    User -.-> APIClient
    MessengerBot --> GreedyEye
    APIClient --> GreedyEye

    GreedyEye --> Price
    GreedyEye --> Trading
    GreedyEye --> DataProviders
```

### 3.2 Business Context

**External Systems and Their Roles:**
- **Messenger Bot API**: Chat user interface
- **Price Data Providers**: Cryptocurrency and securities price data and market information
- **Trading Platforms API**: Trading operations for various asset types
- **Blockchain & Market Data Providers**: On-chain data and market analytics
- **Speech APIs**: Voice to text conversion and vice versa

**User Roles:**
- **Individual Investors**: Primary system users
- **API Clients**: Integration with external systems through HTTP API

### 3.3 Technical Context

**Network Protocols:**
- **gRPC**: Internal communication between services
- **HTTP/HTTPS**: External API and webhook integrations
- **WebSocket**: Real-time notifications (planned)

**Data Formats:**
- **Protocol Buffers**: Internal API definitions
- **JSON**: HTTP API requests/responses
- **Encrypted**: Storage of API keys and sensitive data

---

## 4. Solution Strategy

### 4.1 Architectural Decisions

**Selected Architectural Patterns:**
- **Modular Monolith**: Balance between development simplicity and scalability
- **5 Connect services**: four domain services — MarketDataService, PortfolioService,
  AutomationService, AnalyticsService — plus SettingsService, which stores per-user preferences
  and owns no domain of its own
- **Layered architecture**: handler → store interface → postgres implementation
- **CQRS elements**: Separation of read and write operations in critical places

**Technology Stack:**
- **Backend**: Go 1.25+ for performance and type safety
- **Database**: PostgreSQL + pgx (raw SQL) for reliability
- **Schema**: Atlas declarative migrations (schema.hcl)
- **Communication**: Connect-RPC (h2c) — single server serves both Connect and gRPC clients
- **Deployment**: Docker containers for environment consistency

**Responsibility boundaries:**
- **User management / Auth**: delegated to external service (psina)
- **Messenger Bot**: separate future service
- **Greedy Eye core**: market data, portfolios, automation rules

### 4.2 Approach to Quality Goals

**Scalability:**
- Modular architecture with clear service boundaries
- One process is the production mode; running the domains as separate processes is a capability
  CI checks, not a deployment target (ADR-013). Ownership and the checks are in §8.6;
  the split is only partly verified until they all exist (Debt 3)
- Connection pooling and efficient resource usage

**Security:**
- Multi-layer authentication (JWT + API keys)
- Encryption of external API keys in database
- Rate limiting and audit logging of all operations

**Reliability:**
- Health checks for all services
- Graceful degradation when external APIs are unavailable
- Retry mechanisms with exponential backoff

---

## 5. Building Block View

### 5.1 C2: Container Diagram

```mermaid
graph TB
    subgraph "Greedy Eye System"
        App[⚙️ greedy-eye binary<br/>Connect-RPC h2c :8080]
        Database[🗄️ PostgreSQL<br/>:5432]
    end

    subgraph "External Services"
        Psina[👥 psina<br/>User Auth]
        PriceAPI[💰 Price Data API<br/>CoinGecko, Binance,<br/>CBR, MOEX, T-Invest]
        BlockchainAPI[🔎 Blockchain Data API<br/>Alchemy, Moralis]
    end

    APIClient[🖥️ API Client] -->|Connect/gRPC| App
    MCPClient[🤖 MCP Client] -->|stdio| Eyectl[eyectl binary]
    Eyectl -->|Connect/gRPC| App
    App <--> Database
    App -.->|prices| PriceAPI
    App -.->|on-chain data| BlockchainAPI
    App -.->|auth| Psina
```

**Level 1 Containers:**

- **greedy-eye binary**:
  - Purpose: Single Go binary serving five Connect-RPC services
  - Technologies: Go, Connect-RPC, Protocol Buffers, h2c
  - Services: MarketDataService, PortfolioService, AutomationService, AnalyticsService,
    SettingsService
  - Health check: `GET /eye/health` — `{status, service, version}`. The version is stamped
    at link time (`-X main.version`, GoReleaser); an unstamped build reports `dev` rather
    than a tag it is not. It is also the first line the process logs, so which build is
    serving can be established without inferring it from behaviour

- **eyectl binary** (runs on the user's machine, not in the deployment):
  - Purpose: the instance as one set of actions, offered as terminal commands, as JSON
    calls and as MCP tools. The MCP registration is the only description of an action
  - Technologies: Go, MCP over stdio, the generated Connect clients of `api/v1`
  - Why a program of its own: it needs an address and a token, and none of the server's
    adapters, provider keys or database settings. The linter keeps the server's packages
    out of it (`eyectl-is-a-client` in `.golangci.yml`)
  - Why in this repository: it is built from the API it calls and released by the same tag
  - Details: [eyectl.md](eyectl.md)

- **PostgreSQL Database**:
  - Purpose: Persistent storage with ACID guarantees
  - Technologies: PostgreSQL 17+, pgx driver
  - Schema: Atlas declarative migrations (schema.hcl)
  - Interfaces: SQL, pgxpool connection pooling

### 5.2 C3: Component Diagrams

#### Service Layer - Component Details

```mermaid
graph TB
    subgraph "Connect-RPC Handlers"
        MDS[MarketDataService<br/>assets + prices]
        PS[PortfolioService<br/>portfolios, accounts<br/>holdings, ledger]
        AS[AutomationService<br/>rules + executions]
        ANS[AnalyticsService<br/>heatmaps, runway]
        SET[SettingsService<br/>per-user preferences]
    end

    subgraph "Store Interfaces"
        MDSI[marketdata.Store]
        PSI[portfolio.Store]
        ASI[automation.Store]
        SETI[settings.Store]
    end

    subgraph "Postgres Implementations"
        MDSP[MarketDataStore]
        PSP[PortfolioStore]
        ASP[AutomationStore]
        SETP[SettingsStore<br/>user_settings]
        SSP[UserStore<br/>users]
    end

    subgraph "External Adapters"
        Prices[coingecko, binance, cbr,<br/>moex, tinvest<br/>prices]
        Wallets[alchemy, moralis, subscan, tonapi,<br/>solana, esplora, cosmos, tzkt, blockchair<br/>wallet balances]
        Telegram[telegram<br/>notifications — NOT WIRED]
    end

    subgraph "Domain Logic"
        SF[scamfilter<br/>identity scoring]
        RL[ratelimit<br/>rate + quota budget]
    end

    SET --> SETI --> SETP --> DB[(PostgreSQL)]
    MDS --> MDSI --> MDSP --> DB[(PostgreSQL)]
    PS  --> PSI  --> PSP  --> DB
    AS  --> ASI  --> ASP  --> DB
    ANS --> PSI
    ANS -.->|prices, assets| MDS

    MDS -.->|FetchExternalPrices via resolver| Prices
    PS  -.->|SyncAccount wallet| Wallets
    PS  -.->|SyncAccount exchange, broker| Prices
    PS  -.->|score on intake| SF
    Prices -.->|RoundTripper| RL
    Wallets -.->|RoundTripper| RL
```

### 5.3 Level 3: Service Details

**MarketDataService** (`internal/service/marketdata/`):
- RPCs implemented: CreateAsset, GetAsset, UpdateAsset, DeleteAsset, ListAssets,
  FindOrCreateAsset (by the composite identity, ADR-006), SetAssetVerdict (scam filter, ADR-007),
  AddAssetRiskFlag / DeleteAssetRiskFlag (axis 2 of the risk model — a flag never moves a sum),
  DeleteAssetExternalRef (unbind a wrong contract binding; there is no RPC to bind a ref from the
  admin side yet, the external-ref link ADR-006 leaves open — asset-to-asset linking is separate,
  the LinkAsset / UnlinkAsset below),
  MergeAssets (fold a duplicate catalogue row into the asset it duplicates, in one transaction;
  contract on the RPC), LinkAsset / UnlinkAsset (point a row at the canonical asset it is the
  same real thing as, `assets.underlying_asset_id`, a one-level star; grouping only — no price,
  verdict or holding follows the link, and `internal/quoting` does not read it),
  ListAssetCandidates (admin: same-symbol held pairs, not scam or impersonation, not already
  linked, with each row's coin id and whether one account holds both under the key MergeAssets
  refuses on — it proposes, a human merges or links),
  CreatePrice, CreatePrices, GetLatestPrice, GetPrices (batched GetLatestPrice / the price a
  change over a window is measured from, so a cross-domain valuation reads one set per call
  instead of one hop per holding), ListPriceHistory, ListPricesByInterval, DeletePrice,
  DeletePrices, FetchExternalPrices (via the credentials resolver), GetPricingStatus (batched: what asking an asset's sources has produced, for the
  positions a valuation reports as unpriced; an asset never asked about is absent rather than
  reported empty), GetSweepSchedule (per source: how many assets are due, deferred, never
  attempted and unaskable, how far the queue reaches, and why the sweep would skip the source —
  the facts that tell a frozen schedule from an idle one, which the sweep's own summary cannot)
- Store: `MarketDataStore` (PostgreSQL) — assets, prices, `asset_external_refs`
- Owns `ValuationCoverage` (ADR-008): the message lives here because it describes the price side
  of a valuation, and both the portfolio total and the analytics heatmap embed the same block

**PortfolioService** (`internal/service/portfolio/`):
- RPCs implemented: full CRUD for Portfolio, Account, Holding; DeleteHolding;
  CalculatePortfolioValue (with `ValuationCoverage`; one portfolio or, with none named, the
  caller's total: their marked portfolios and their accounts outside any); GetLiquidity (all the caller owns, split by
  how soon it can be spent; see **Liquidity split** below); GetUpcomingPayouts (dividends and coupons to
  come, see **Payout schedules** in §8.4); SyncAccount (wallet balances across eight
  ecosystems, exchange balances via Binance, broker positions via T-Invest);
  ImportPositions / ImportTransactions (the latter writes ledger events);
  ListLedger (an account's ledger events with their legs; see Ledger below);
  access to a portfolio (ADR-015): ListPortfolioAccess, CreatePortfolioInvitation,
  WithdrawPortfolioInvitation, PreviewPortfolioInvitation, AcceptPortfolioInvitation,
  SetPortfolioAccessLevel, RevokePortfolioAccess, GiveUpPortfolioAccess; SetBudget (the same ADR);
  GetIncomeReport and BackfillIncomePayers (admin; see Ledger below);
  BackfillCounterparties (admin; see **Transfer reader** below);
  RereadWalletHistory (a wallet's recorded history on one chain, read again by hand; see
  **Transfer reader** below);
  ListExpenseCategories / CreateExpenseCategory (the two-level expense tree, the system top
  level seeded by the migration); ListUnclassifiedOutflows / ClassifyOutflows (which candidate
  outflows are not classified yet, and the plan-or-commit classification), ListSwapCandidates /
  ConfirmSwap (outflows that may have come back on another chain) and ImportOutflow (a
  manual outflow written on a manual account and classified in one step; see Ledger below);
  GetSpendingReport / GetBurn (spending by month and category, and what a month costs; see
  **Spending and burn** below);
  CRUD and list of PlannedExpense, and GetExpenseForecast (known one-off expenses ahead, and what
  the next N months cost; see **Planned expenses and the forecast** below);
  ListProviders (the adapter registry's descriptors — see External Adapters below);
  GetAccountSweepSchedule / ResetAccountSweepSchedule (which accounts the balance sweep is
  standing down, why and until when — and forgiving that back-off, so repairing a credential
  does not mean waiting out a wait earned while it was broken. The number waiting is the
  whole queue for an admin and the caller's own accounts for anyone else. The price path has had the pair
  since `GetSweepSchedule`; a deferral nobody can read is the silent degradation a deferral was
  added to replace)
- RPCs stubbed: GetPortfolioPerformance
- Account types (`AccountType`): `wallet`, `exchange`, `bank`, `broker`, `service` (a pure
  data-provider credential with no holdings of its own — Moralis, CoinGecko, T-Invest as a quote
  source), `manual`. The type is what `capabilities` are validated against.
- **Manual accounts and import**: an account of type `manual` carries no credentials and holds
  hand-entered positions (`manual_positions` capability). Import is simulation-first — `dry_run=true`
  returns a per-item plan with no writes, and the same call with `dry_run=false` commits under one
  `import_id`. Every written row is stamped with `source` and `import_id` server-side, so imported
  data is always distinguishable from synced data. `full_snapshot=true` reconciles: positions absent
  from the payload are zeroed rather than left stale
- **Ledger**: what happened to an account is recorded as `ledger_events` with their
  `ledger_legs`. An event has a `kind` (trade, transfer_in, transfer_out, deposit, withdrawal,
  income, fee, opening — checked in Go and by a CHECK), `executed_at` (when it happened, not when
  the row was written), `source` (`manual`, `llm_import` or `sync:<provider>`), `import_id`,
  `external_ref`, `payee` (whom an imported event paid or was paid by, as the statement names
  them) and `raw` (the source payload as received, never returned by the API). Each leg
  is one asset movement: `asset_id`, `direction` (in/out), `role` (principal, counter, fee,
  income), `amount` + `decimals` (a raw integer, as on holdings; never negative — direction
  carries the sign) and an optional `chain`. So a buy of BTC for USDT with a fee in BNB is one
  event with three legs, which the single-asset `transactions` row it replaced could not hold.
  The event and its legs are written in one database transaction, and an event has at least one
  leg. Idempotency: `external_ref` is unique per (account, source), so a repeated import or sync
  cannot record an event twice. ImportTransactions (dry-run plan first) takes every kind into a
  manual account and only income into any other account of the caller, refusing per item the
  income kinds that account's own sync records (the broker's coupons, dividends and interest),
  so one payment is not recorded under two sources; it never writes holdings. It skips an item whose `external_ref` the account already has from an import, and an item without
  one whose kind, `executed_at` and legs all match an imported event; re-importing an export
  writes nothing. ListLedger is scoped to the caller's accounts the way ListHoldings is: a
  foreign account reads as an empty page. An income event carries an `income_kind` (coupon,
  dividend, interest, staking_reward, other, tax); a tax withheld is an income event of the same kind
  with an out leg. A tax that names no income (a broker's annual withholding and its
  corrections) is kind `tax`: an out leg withheld, an in leg refunded. An income event names the
  asset that paid it in `payer_asset_id` (the share of a dividend, the bond of a coupon, and the
  same on the tax withheld on either): a column on the event, not a leg, because the payer moves
  nothing and a leg is an amount that moved. It is empty when no paper paid (interest on cash),
  when the paper is not in the catalogue, and always on kind `tax`, which no paper paid (a CHECK
  holds that). The payer is resolved through MarketDataService (`ListAssets` by the paper's id,
  then `GetAsset` to confirm the binding in the provider's namespace), never by reading the
  catalogue's tables, and never created: an operation says which paper paid, not where it
  trades (ADR-006). A paper the account holds is in the catalogue already, because the balance
  sync wrote it first; one sold before the first sync is not, and stays unresolved. On a `tax` row a refund
  lowers the tax rather than adding to gross (tax goes below zero when refunds outweigh what the
  month withheld), so gross stays what was paid and the period's net matches the broker's. A
  build that reads more operation types finds them in the past through
  `SyncAccount{backfill_ledger: true}` on the broker account, which re-reads its whole income
  history; what is recorded is not written twice. GetIncomeReport sums a portfolio's or an account's income per month (UTC) x
  income kind x paying asset x asset paid in as gross, tax and net (`asset_id` filters to what one
  asset paid; `payer_symbol` is the paper, `symbol` the currency), valued in the display currency at each event's
  date: a currency at the central bank rate in force on that date, anything else at the
  nearest price within three days. What has no such price in the display currency goes through the
  dollar, its dollar price times the dollar's rate in force on the date, since most sources and
  every stored central bank rate quote in dollars. An event with neither is listed as unvalued,
  never valued at zero. Papers the period's events name and the catalogue does not hold are
  listed in `unresolved_payers` with their event counts, so a row without a payer is explained, not
  dropped. Events written before payers existed are given one by the admin-only
  `BackfillIncomePayers`, which reads the paper back from each event's `raw` through the
  provider's own decoder (`IncomePayerRefs` in the provider registry), sets only events that
  name none, and returns what is still unresolved; a second run sets nothing. Run it once per
  instance, and again after a sync brought an unresolved paper in. Income is cash flow and never
  enters a portfolio total. Wallet syncs write
  transfer history (see **Transfer reader** below); broker syncs write income (see **Broker
  income reader** below). An outflow that only moved assets out (a fee leg rides along) is an
  expense candidate; a swap or a protocol deposit comes back with an in leg and is not one, and
  an income event never is. A candidate's expense classification lives on the event: a spend or
  a one-off under a category (two levels: `expense_categories` holds the system top level the
  migration seeds and the caller's own), a transfer to another account of the same owner
  (`counterparty` is one of the owner's addresses; see ADR-015, decision 9, for those of other people), or a duplicate. ListUnclassifiedOutflows
  serves the candidates that are neither classified nor own transfers; ClassifyOutflows plans by
  default and is idempotent, so committing the same plan twice writes nothing. ImportOutflow
  records a manual outflow on a manual account of the caller, classified in the same write and
  stamped `source=manual` — the only path that writes that source — with an optional txid as its
  dedup key; a synced account's ledger is its sync's, and a person's row there would state the
  same movement twice (it answers FailedPrecondition for any other type). Because an unreadable
  account is left out of every account list, its addresses are missing from the own-address set:
  ListUnclassifiedOutflows and a plan (dry_run=true) still answer, with a warnings entry saying
  that own transfers may be mistaken for spending, while a commit of ClassifyOutflows or
  ImportOutflow is refused with FailedPrecondition until the accounts are readable again.
- **Possible swaps** (`swaps.go`, `swaps_handler.go`). A swap across chains leaves an account
  for a service's contract and comes back on another chain under another hash, so the ledger has
  nothing that links the two and the outflow reads as spending. An unclassified outflow is
  offered as a possible swap when an arrival on another chain reached any account of the owner
  within 15 minutes, in assets that are priced and not quarantined, worth within a tenth of what
  was sent; without both values, of at least 0.01 units. Arrivals are suggested by the closest
  value, then in order of time, each for one outflow. It is a guess and is treated as one: the
  money **stays in every sum**, and `possible_swaps` beside it says how much is in doubt, because
  a wrong pair would understate the burn. The owner answers: ConfirmSwap makes the outflow an own
  transfer and records the arrival (`ledger_events.arrival_event_id`, unique, one owner), while
  ClassifyOutflows as spending ends the question. Another classification frees the arrival. If
  the arrival's event is deleted the outflow stays an own transfer and is listed as
  `arrival_lost`; `arrival_confirmed_at` tells it from one marked by hand, which is never listed.
  Classifying it as an own transfer again says it needs no arrival and takes it off the list.
  The search asks no provider. `ledger.swapsearch` (`EYE_LEDGER_SWAPSEARCH=false`) switches it
  off, and `possible_swaps` is then absent rather than zero. It is also absent, with a warning, when the
  search fails: the sums do not depend on it.
- **Spending and burn** (`spending.go` holds the pure functions, `spending_handler.go` gathers
  their inputs). GetSpendingReport sums the caller's outflow candidates per month (UTC) x
  category, valued like income: the same function decides which price stands for a date. An
  unclassified outflow is in the sum, in a row of its own, so a burn is overstated rather than
  understated while the list is worked through. An own transfer, a duplicate and a fee leg are
  not spending, and an own address outranks the stored classification as it does in
  ClassifyOutflows. An outflow with no price near its date adds to no value and is named in
  `unvalued` with a count; `price_gap` tells an asset we price from a token nobody does, and a
  dollar price the display currency has no rate for is a price too. A currency is money whatever
  prices are held, so one with no rate at all is a gap as well.
  The exception is a listed stablecoin (`entity.StablecoinPeg`, by the coin id bound to the
  asset, never by symbol; a quarantined asset never qualifies): with no price near the date it
  is valued **at par**, one unit of the currency it is pegged to, taken into the display
  currency by the rate rule of any currency. `par_events` and `par_value` on both answers, per
  row and per month, say how much rests on that. A stored price always wins, the coin's price
  in its peg currency included when the display currency is another one, and the income report
  does none of this (see ADR-010, amended).
  GetBurn averages the last six complete calendar months without their one-off spends. A month
  counts when it is **covered**: every transfer history being read reaches its end
  (`ledger_cursors.covered_until`, see **Transfer reader** below), it began after the first
  recorded event, and none of its regular spends falls in a price gap. A month that is not
  covered is left out with its reasons, never counted as zero and never replaced by an older
  one; under three covered months there is no observed burn and a reason instead. Accounts
  nothing reads (exchanges, brokers, disabled or unread wallets, a chain without a cursor) hold
  no month back, since one of them would keep the burn unknown for good; they are named in
  `unread`. A chain read in part (`incomplete`) counts as covered with a warning: a plain wallet
  sends the coin in a transaction of its own, so what is hidden is an arrival, and a swap can
  read as spending but not the other way round. An outflow that was read and could not be
  recorded (**Skipped outflows** under **Transfer reader**) leaves its month covered too, but it
  is a doubt in the unsafe direction, so it is counted: `skipped_movements` on the month and on
  the answer (`undated_skipped_movements` for those of no known date), with a warning that the
  burn may be higher than shown. It does not uncover the month because anyone can put a worthless
  token's transfer "from" somebody else's address on a chain, and a stranger must not be able to
  turn a known burn into an unknown one; an outflow in a token nobody prices holds nothing back
  for the same reason. GetRunway embeds the whole answer, so it carries the same doubt. What a
  person means to spend is the budget of a portfolio (ADR-015). GetSpendingReport says the same of its
  own period, `unread` and `gaps`; one that goes on today counts as read when the read is a day old at most.
  Both RPCs are over the portfolios in the caller's runway (**Portfolio marks**
  below), or over one portfolio the caller names and may read; a transfer into a portfolio that is left out is
  an own transfer either way. No reader says how far a manual account goes: one that has an
  outflow on it is kept for spending, and the complete months with no record on it are named in
  `warnings` of both answers, one line per account. They stay covered, since a month may just
  have been quiet. A manual account is not in `unread`, being recorded by hand,
  with one exception: an included one from an excluded portfolio on which nothing was ever
  recorded. `in_excluded_portfolio` marks the entries that are there because of the flag.
- **Planned expenses and the forecast** (`forecast.go` holds the pure function,
  `planned_expense.go` the handlers). An average cannot show a known expense ahead (a visa, a
  yearly rent), so its owner records it: a day, an amount, a currency, an expense category and a
  note, in `planned_expenses`. Every query is scoped by the owner, so another user's plan reads as
  a missing one, an administrator included. GetExpenseForecast answers how much the next N months
  (1 to 120) take: `burn x N + plans of the horizon`, in the display currency.
  - The burn is GetBurn's answer, embedded whole; nothing here computes one. The horizon is whole
    UTC days from today, inclusive, to the same day N months ahead, exclusive; when that month has
    no such day, through its end
  - A plan is valued at today's rate by the price rule of the spending report, except that a
    stablecoin with no stored price is not taken at par (ADR-010): that stands in for a past price
  - The sum never looks smaller than it is in silence. With no burn there is no total, only the
    planned part and a reason. A plan with no usable rate is in `unvalued` and the status says the
    total is short of it. A plan dated before today is in `overdue`, outside the sum, until its
    owner deletes it or moves its date
  - Nothing links a plan to the outflow that pays it. The outflow is classified a one-off, which
    keeps it out of the burn, and the owner deletes the plan; classified an ordinary spend, it
    would raise the burn as well
- **Liquidity split** (`liquidity.go`). GetLiquidity values every holding of the caller through
  `valueCounted`, the same loop CalculatePortfolioValue runs, and adds the results up per
  `Holding.liquidity`, so its parts and the portfolios' totals cannot answer under two rules.
  It is over the portfolios in the caller's runway and the holdings outside any, those of each
  owner valued by that owner's positions. Each state carries its **stable** part: currencies and listed stablecoins
  (`entity.StablecoinPeg`, by coin id), never a ticker. An unpriced holding is in no sum and is
  counted per state.
- **Portfolio marks** (`marks.go`, `internal/marks`). Which portfolios count for a person, in their
  total and in their runway, is two marks per portfolio in the setting `portfolio_marks.v1`, written
  by SetPortfolioMarks. Without a mark a portfolio of one's own counts in both unless it is
  `excluded_from_totals`, and one of somebody else in neither, so an instance needs no migration and
  its figures do not change. Liquidity, spending, burn, income and the runway are read over one set
  (`countedFor`); BALANCE and `ListHoldings.in_my_total` over the other. ListUnpricedHoldings without
  a portfolio is over the total, or over the runway with `in_my_runway`, and says which in `scope`.
  Accounts in no portfolio always count.
  - A mark keeps what it rested on, and holds while that is the same: for one's own portfolio the
    value of `excluded_from_totals`, so a client that knows no marks is obeyed when it changes the
    flag, and changing the flag deletes the mark, so changing it back revives none; for another's
    the moment access was taken up, so access given anew starts unmarked. A server from before the
    marks deletes nothing: a flag it changed twice leaves the mark in force
  - A portfolio that was marked and is no longer open leaves the set, and the answers name it in
    `lost_portfolio_ids` until the person takes the mark off
  - The market-depth gate weighs a position with everything its owner has in portfolios that count
    anywhere for them, in their total or in their runway, and with the rest of its own portfolio
    (`ownerPositions`). So a paper portfolio takes no value from real money, and one its owner counts
    nowhere is still weighed when somebody asks for its value or counts it. It goes by the owner's marks
    whoever asks, so a portfolio has one value for all; a guest's own marks change nobody else's figures
- Ownership: every by-ID and list RPC enforces caller ownership (`middleware.EnsureOwner`);
  `user_id` list overrides are admin-only. See §8.1.
- Accounts carry a capability model (capabilities + admin-managed system_scopes) and encrypted
  `data` credentials (ADR-005). See the Account credential model below and §8.1.
- Store: `PortfolioStore` (PostgreSQL)

**AutomationService** (`internal/service/automation/`):
- RPCs implemented: CRUD for Rule and RuleExecution, EnableRule, DisableRule, PauseRule,
  ResumeRule, ValidateRule, ExecuteRule, CancelRuleExecution, SimulateRule
- Configuration ids: the store writes every string of a configuration (value or object key)
  that is a UUID in any case, braced, `urn:uuid:` or without hyphens in canonical form
  (`entity.CanonicalRuleConfiguration`), so readers and engines see one spelling. A value under
  `asset_id` or a key ending in `_asset_id` must name an existing asset, for every rule type;
  the check runs under the rules table lock `MergeAssets` takes, so a save from a client still
  showing a merged-away asset is refused instead of naming a deleted row.
- Ownership enforced per rule (`ownedRule`). SimulateRule and ExecuteRule dispatch through
  `internal/execution`: an engine per rule type plans trades, a venue per account type places
  them. A rule type without an engine answers Unimplemented and records no execution.
- Reads the rule's account and holdings through a PortfolioClient subset and prices through a
  MarketDataClient subset (`clients.go`), local handlers or remote clients alike.
- Engines: `dca` (buy a base asset for a fixed quote amount at the direct pair's latest price;
  a price missing or more than an hour old fails the plan). Venues: a `manual` account trades
  on paper — the paper venue is the only thing that moves its holdings, writing absolute
  amounts through ImportPositions under `import_id` = execution id. A filled trade on a manual
  account is journaled through ImportTransactions as a trade ledger event — the base as the
  principal leg, the quote as the counter leg moving the other way, side, price and execution id
  in `raw` (`external_ref` = `<execution_id>:<trade index>`, `import_id` = execution id,
  `executed_at` = the fill time the venue stamped on the fill, not the journal's write time); other
  accounts are not journaled here, since
  ImportTransactions takes only income into a synced account and a chain account's holdings
  come from its sync (ADR-012).
- Before a trade reaches its venue the account's trading policy must allow it
  (`execution.ParsePolicy`, `Policy.Check`): `max_trade_amount` (in the trade's quote asset),
  `allowed_assets` and `max_slippage_bps` (default 50, ceiling 300) in the account's data. A
  manual account without these keys has no limits; any other account without them is refused —
  real money starts refused. A refusal rejects the trade with the reason and the venue is not
  called.
- A venue may answer that a trade waits: `pending_signature` (a proposal for a person to sign),
  then `submitted` (a transaction on its way to a block), ending `filled` or `failed` (reverted).
  Rejected means the venue refused before anything reached a chain. An execution with a waiting
  trade is `PENDING` with no completion time; each trade's state and the venue's reference
  (`venue_ref`, `tx_hash`) live in `execution_summary`, which is all a restart needs to pick it
  up again (`execution.ParseSummary`) — no column per field. One waiting proposal per rule: the
  rule's next run expires its unsigned proposals (`CANCELLED`, "not signed before the rule's
  next run") and proposes afresh at a current quote, while a submitted transaction holds the
  next run back, since it cannot be withdrawn. CancelRuleExecution expires proposals the same
  way and refuses an execution with a submitted transaction. A rule's run, cancel and
  confirmation take one lock per rule and re-read the execution under it, so two at once
  cannot both propose or overwrite each other; the lock is per process, so a second
  automation instance needs a Postgres advisory lock. While any trade waits the execution
  stays pending, whatever its other trades did. The scheduler's confirmation pass
  (`scheduler.confirmcron`) asks a `WaitingVenue` where each waiting trade is, on behalf of the
  execution's owner, and records what moved. The first such venue, a Safe-backed wallet account
  in propose mode, is decided in ADR-012; until it lands no venue waits.
- Store: `AutomationStore` (PostgreSQL) — `rules` + `rule_executions` tables

**AnalyticsService** (`internal/service/analytics/`):
- RPCs implemented: GetHeatmap — treemap nodes; tile size = holding value in the quote asset,
  tile color = price change % over a 24h/7d/30d window; `coverage` (the same `ValuationCoverage`
  the portfolio total returns) reports the holdings that drew no tile. On a map the omission is
  invisible in a way it is not in a total — an unpriced position produces no node at all, not a
  small one. A holding-backed leaf is the canonical asset its row points at
  (`assets.underlying_asset_id`), so linked rows share one tile that sums them, colors by their
  change taken together, carries the canonical's price and lists its members; `split_rows` on the
  request keeps one leaf per stored row instead. `breadth` sums the same move up from the same pricing: holdings up out of holdings
  priced (the unpriced count beside it, never under it), the change of all of them together and
  the best and worst leaf; `HeatmapBreadth` documents how stale and no-history holdings count.
  A tile whose change is not known has no `color_value`; an exact zero is a price that stood still.
  A part without a known change is left out of the change of its tile and group, not counted as zero.
  The change is measured from the last quote at or before the start of the window, else from the
  first quote in it when at least half of the window has passed since. How old the former may be is
  `changeWindow`'s to say: a market that shuts keeps its last price for up to 15 days, while the two
  quotes of a cryptocurrency are at most one and a half windows apart, so a gap in our data is not
  shown as a change over 24h. The quote asset itself has a change of zero. Several holdings together
  change by (value now - value then) / value then, never by an average of their percentages
- GetRunway (`runway.go` holds the pure functions, `runway_handler.go` gathers their inputs):
  how many months the liquid money lasts, `liquid / (burn - income)`. It values nothing itself;
  each term is asked of PortfolioService in one currency and one mode
  (`include_excluded_portfolios`), and its footer is theirs, passed through. Which portfolios count is
  PortfolioService's to say too, for all three terms by one rule (`countedFor`):
  - liquid, locked (staked, unbonding, locked, vesting) and unflagged come from GetLiquidity;
  - income is the net of one GetIncomeReport with no portfolio named, over the last twelve
    complete months, always divided by twelve;
  - burn is GetBurn's answer, embedded whole, with its doubt.

  Three lengths are given: with income, without it, and on the stable part of liquid alone.
  Each carries a status, and a number only when there is one: an unknown burn, a zero burn,
  income that covers the burn, positions without a single price and anything over 1200 months
  (a denominator near zero, not a forecast) are named, never divided. Liquid money is taken at
  market price with no discount; the footer says what share of it is stable instead

  `within_budgets` has the first length again as it would be if the budgets were kept
  (`runway_budget.go`; ADR-015, decision 14): the budgets, which come with the portfolios counted, at
  today's rates, and one GetBurn more over what has none (`except_portfolio_ids`). Without budgets it is absent
- Scopes: PORTFOLIO (one portfolio; flat or grouped by account) and BALANCE (all caller's
  holdings across portfolios; flat, by account, or by portfolio — holdings inherit the account's
  portfolio, accounts outside any portfolio land in an "unassigned" group). BALANCE is over
  the portfolios in the caller's total (**Portfolio marks** above), by default without those flagged
  `excluded_from_totals` (a paper model is not money); PORTFOLIO scope and CalculatePortfolioValue still value such a portfolio in full
- Scope MARKET (crypto only): the top 100 coins by capitalisation rank from CoinGecko
  `/coins/markets`; size = capitalisation or 24h volume, color = the source's 24h/7d/30d change,
  quoted in USD only. One page carries every metric and window, so a refresh is one source call.
  The ranking is one stored row per source (`market_ranking_snapshots`), shared by every caller
  who can resolve a ranker of their own (`credentials.Resolver.MarketRankersFor`), and it survives
  a restart. Where this process's sweep keeps it current (§8.5, reference prices) the map only
  reads it, whatever its age; a missing or corrupt row asks nobody, and
  `empty_reason` says why there is nothing to draw.
  Otherwise the map reads the source when the row is older than half an hour, and a failed read
  serves the last one. Nothing is written to `assets`. A tile the caller holds (matched by the
  coin id the price path uses: bound, else curated) carries `held` and `asset_id`;
  `source_read_at` dates the values and `membership_read_at` the choice of coins
- Scope BASKET, PNL/target-drift color metrics and class/sector grouping return
  Unimplemented until their data prerequisites land (asset identity, cost basis)
- Read-only derived views: no store of its own — reads via `portfolio.Store` (holdings) and the
  MarketData client (prices, asset labels); price resolution mirrors `portfolio.Handler.unitPrice`
  (duplicated consciously; extract a shared pricing package on the third consumer)
- Ownership enforced on the scope portfolio (`middleware.EnsureOwner`)
- **News** (`internal/service/analytics/news.go`, store `postgres.NewsStore`, reader
  `internal/adapter/rss`): the one thing analytics stores. `sources` are feeds, each with its own
  `cron`; `documents` are the headlines read from them, deduplicated by the hash of the canonical
  URL. The row rules (what a document may hold, how a failure is kept) are in `schema.hcl`.
  ListDocuments pages newest `published_at` first; an item with no parsable date is skipped
  rather than given the fetch time. Source mutations are admin-only, since a source is read for
  every user; ListNewsSources is not, because whoever reads the headlines needs to see a feed is
  down

**SettingsService** (`internal/service/settings/`):
- RPCs implemented: GetSetting, SetSetting — a key/value store of the caller's own preferences,
  keyed by name and schema version (`dashboard.v1`, `valuation.v1`,
  `portfolio_marks.v1`); the shape of a value is its reader's business, except
  `portfolio_marks.v1`, which decides what a money figure is and is checked at the write.
- The value is **JSON text, not `google.protobuf.Struct`**: Struct types every number as a double,
  so an integer written by a client comes back as a float and nothing in the path notices. What
  round-trips is the JSON document, not the byte string — storage is `jsonb`, which normalises
  whitespace and does not preserve key order, so the field must not be hashed or diffed as text
- The service does not own the shape of a value, only its size and that it parses
- Ownership needs no `EnsureOwner`: the owner comes from the request context and there is no
  `user_id` in the request body to forge, and no admin override to get wrong

**User provisioning** (`internal/middleware/user.go` + `postgres.UserStore`):
- Users are provisioned lazily from `X-User-Id`/`X-User-Email`/`X-User-Roles` headers set by the
  auth proxy (psina). A missing email is stored as NULL (`users.email` is UNIQUE; the entity reads it back as an
  empty string), so users without an email do not collide. A user is found by the id alone: the first
  requests of a new one may race to create the row and all get it, while an email held under another id
  is refused with `failed_precondition` and a text for the person (any other provisioning failure is
  `internal`) and never leads to that user's row. Roles are per-request and never persisted (psina owns them). There is no
  user-management Connect service: this instance stores a reference to a user, not a user.

**External Adapters** (Integration Layer):

The system uses the **Adapter Pattern** to isolate external API dependencies from core business logic.
Adapters are no longer singletons: the credentials resolver (`internal/service/credentials/`) builds
per-account clients from stored credentials. Configuration carries none: a key names a plan, a
plan names money, and both belong to the account rather than to the service.

Which adapters exist is a fact of `internal/provider/`, not of `main.go`. It holds the factory
table and, beside each factory, a `catalog.Descriptor` saying what that provider needs — key,
secret, chains, plans, extra fields such as a trust anchor. Nothing above it imports an adapter:
`cmd/` wires interfaces, and `PortfolioService.ListProviders` serves the descriptors so an account
form reads the registry rather than carrying a second copy of it. `internal/provider/catalog/`
holds the description types alone, with no adapter code, so a handler can describe providers
without linking them.

- **Price Adapters**: CoinGecko (`internal/adapter/coingecko/` — live prices; tier-aware: the tier
  picks the host, the auth header and the plan allowance), Binance (`internal/adapter/binance/` —
  `/ticker/24hr`, for the price and the `quoteVolume` ADR-009 reads; the request is confined to pairs listed TRADING in a cached `exchangeInfo`
  snapshot, because Binance rejects a whole batch when one symbol is not tradable), and three sources for the
  markets crypto feeds do not carry:

  | Package | Covers | Notes |
  |---|---|---|
  | `cbr` | Bank of Russia daily FX rates | keyless; the authoritative RUB cross rate, without which a RUB-quoted instrument has a price and still adds nothing to a USD total. One print per business day — see the freshness policy in §8.3 |
  | `fred` | FRED macro series (not prices) | needs a free key on a `market_data` account. With `cbr`'s key rate it backs `MarketDataService.GetMacroRates`: a read-through proxy with a 3 h in-memory cache and no table, because nothing is valued from a macro series. Concurrent misses for one series share one upstream read; when a re-read fails, the last read is served with its original `read_at` and `refresh_failed` set. A publisher with no usable key reports its series unavailable with a reason instead of failing the call |
  | `defillama` | DeFi pool rates (not prices) | keyless, no account; backs `MarketDataService.GetYieldRates`, see "Yield rates" in §8.4 |
  | `moex` | MOEX ISS: shares, ETFs, bonds | keyless, ~15 min delayed, which is well inside what a valuation needs. The host's chain ends in the same root as T-Invest's, so it is read only with `root_ca` on a `moex` account, trusted for that client alone |
  | `tinvest` | T-Invest: SPB Exchange listings, MOEX as a second opinion | needs a personal broker token on a `broker` account carrying `market_data`, **and** a trust anchor: the host chain is issued by a root no OS or Go distribution ships. The root is not vendored — it travels in `accounts.data["root_ca"]` and is trusted for this client alone, because which anchors a service accepts is an operator's decision. The quote's base currency belongs to the row, not the provider: one response mixes a dollar-quoted foreign share with a rouble-quoted domestic one |
- **Exchange sync** (`internal/adapter/binance/`): Binance spot balances via the SIGNED
  `GET /api/v3/account` (HMAC-SHA256) → `entity.ExchangeSyncer`
- **Blockchain Adapters** (all → `entity.WalletSyncer`), one package per ecosystem:

  | Package | Covers | Notes |
  |---|---|---|
  | `alchemy` | EVM, eleven chains incl. scroll, zksync and fantom | native + ERC-20 for up to five networks in ONE request, so ten chains cost two calls where Moralis needed twenty-two. Asking every supported chain **is** the discovery step. `withPrices` is false and must stay false |
  | `moralis` | EVM: eth, base, arbitrum, optimism, linea, polygon, bsc, avalanche | native + ERC-20; reports `possible_spam`/`verified` as signals, which no other EVM reader here does |
  | `subscan` | Substrate: Polkadot, Kusama, Hydration, Astar, Moonbeam + Asset Hub | native position = `balance` (raw planck, precision from the response), split into liquid/staked/unbonding when the parts reconcile; the `builtin` and `assets` groups are read as positions of their own, keyed by the chain's `unique_id`. Hydration's native balance comes from chain state on its own node (`System.Account`: free + reserved, free − frozen stated liquid, the frozen part stated locked) and its other assets from the `Tokens` pallet, named by `AssetRegistry` and keyed `asset_registry/<id>`, because Subscan stopped serving that chain; a token read that fails fails the chain, so reconciliation never zeroes a token it did not see; it stays under this provider since routing gives an SS58 account one provider |
  | `tonapi` | TON + jettons | |
  | `solana` | Solana via Helius | both token programs, DAS symbols, batched asset lookups |
  | `esplora` | Bitcoin | confirmed balances only |
  | `cosmos` | Cosmos LCD | bank + delegations + unbonding, bech32 re-encode between chains |
  | `tzkt` | Tezos | |
  | `blockchair` | DASH, DOGE | keyless tier is very narrow |

  **Two EVM readers, both first-class.** For a year there was one, and the way that ended is the
  argument for two: a provider's *entitlement* can be withdrawn by a pricing page rather than by
  an outage or a rate limit, and with a single reader that takes eleven chains out of the
  inventory at once — freezing every EVM amount while prices keep refreshing hourly, which is the
  one kind of staleness that cannot be recalculated afterwards. Neither adapter supersedes the
  other: both stay registered, the account names which one it uses, and the registry routes by
  chain. **Which provider an instance reads EVM through is a fact about that instance**, like the
  shape of its USD row in ADR-010 — an operator paying for either keeps working, and one holding
  neither is not stranded on a single vendor's decision.

  A second reader also pays for itself in disagreement rather than only in redundancy: matching
  three chains to the wei across both is what exposed the native-mirror double count below, and
  a spend does not land on exactly half.

  A balance source that also quotes would be a second author of the total, with no date, no
  market-depth gate and no provenance behind the number — hence `withPrices=false`.

  What a balance reader **refuses** is as load-bearing as what it returns, because each refusal
  would otherwise be a wrong number rather than a missing one: a token whose `decimals` the API
  did not report (raw amount read as whole units is how a balance becomes a thousandfold
  overstatement), a row the API itself marked failed (unknown metadata means unknown scale), and
  a quantity that is not a hex number (unparseable is not zero). A **zero** balance is different
  and is dropped silently: zero is a fact the source stated, and a position that went to zero is
  removed by the snapshot's completeness rule below, not by a row saying so.

  A recurring trap, caught three times across these adapters: **never add
  `free + reserved` or `balance + staked`.** In every one of these APIs the headline balance
  already includes what is locked or staked, so summing them doubles the largest position on a
  staking-heavy account.

- **Safe swap** (`internal/adapter/evmswap/`): builds the one transaction shape the propose mode
  of ADR-012 sends for signature — a Safe delegate call to MultiSendCallOnly with an ERC-20
  approve of exactly the input amount and a Uniswap V3 `exactInputSingle` inside the router's
  `multicall(deadline)`, paying out to the Safe — and decodes only that shape back, so the
  summary shown next to a proposal is derived from the bytes that will be signed. Quotes every
  fee tier through QuoterV2 and keeps the best; simulates through the Safe's `simulateAndRevert`
  with SimulateTxAccessor, because a plain call to MultiSend would approve as MultiSend rather
  than as the Safe. A failing batch reverts without a reason (MultiSendCallOnly does not pass
  one on), so a missing input balance is checked first with `balanceOf` and named with both
  amounts. Base and Base Sepolia only. **Wired to nothing yet**: the Safe venue is its consumer.
- **Messenger Adapters** (`internal/adapter/telegram/`): Telegram — **client only, wired to
  nothing.** The package compiles and is tested, but no service imports it and there is no
  notification path in the codebase. It is ahead of its consumer, not left over from one:
  `greedy-eye-68z` (portfolio change notifications) is the ticket that would use it
- **Rate budget** (`internal/adapter/ratelimit/`): a process-wide registry of token buckets keyed by
  provider + digest of the API key, injected into every adapter client as an `http.RoundTripper`.
  Because clients are per-account and short-lived, a limiter inside a client paces one account and
  is blind to the rest — a sweep over three accounts on one key would triple the observed rate.
  `429`/`418`/`430` freeze the bucket for `Retry-After` (default the plan's `Backoff`, 1 min
  unless the plan says otherwise; capped at 15) while the response still reaches the adapter,
  which owns the error handling; each further refusal with no success between them doubles that
  pause, up to 2h, so an instance that has run into a spent plan stops re-asking.
  A request may carry its cost (`ratelimit.WithCost`) and then takes that many tokens: Alchemy
  meters throughput in compute units per second for the whole account (300 CU/s on the free tier,
  10 s window), so its client tags every call with its CU (`alchemy_getAssetTransfers` 120, a
  block read 20 per item) and its plan is 140 CU/s with 10 s of burst, under half the account,
  leaving room for a second deployment on the same account. Its `Backoff` is 1 s, as Alchemy
  advises, and its client sends a call refused with 429 up to three times; the freeze holds each
  retry back. A request whose deadline falls inside the freeze is refused at once
  (`ratelimit.ErrFrozen`) instead of sleeping to its timeout, and the Alchemy client then
  answers with the 429. A cost larger than the burst is taken a full bucket at a time, charged
  in full.
  The streak is in memory and a restart clears it — the spend it protects is not.
  Built-in plans live in `defaultLimits`; the ACCOUNT overrides them field by field through
  `data.rps`/`.burst`/`.quota`/`.period`, because a plan belongs to the key rather than to the
  service. `rps` and `burst` are in the unit the provider's requests are costed in: compute units
  for Alchemy, requests elsewhere. The limit is re-resolved each time a client is built, so an edit applies without a
  restart; accounts sharing a key are all enforced (smallest share wins), and a key-less bucket
  takes only the operator's limit — it is one per-IP budget for every user. Spend is persisted per period (`provider_usage`), so a restart does not hand the process
  a fresh month. Two instances on ONE key remain the sharp edge: they see each other's spend only
  through a shared database, and dev+prod do not have one — hence `quota` as this deployment's
  declared share of the plan.

**Wallet syncer routing (chain-keyed registry)**:

One `WalletSyncer` per ecosystem, selected by the account's `data.chain`. Each provider is
registered as a `credentials.WalletProvider{Factory, Chains}`; the resolver picks the provider
covering *every* requested chain.

- No provider covers the chains → sync fails with `Unimplemented` naming the chain. This is
  deliberate: falling through to an EVM syncer for a Substrate address would report an empty
  wallet and silently zero the position instead of erroring.
- **Auto-discovery** (account names no chain, or `auto`) is routed by `HandlesAddress`: each
  provider claims an address shape (EVM hex, SS58, …) and then sweeps its own chains, keeping
  the ones holding a balance. A provider claiming no shape stays out of discovery rather than
  being tried blindly. `Chains: nil` still marks a catch-all for any named chain.
- **Shape claims must decode, not measure.** SS58 and a Solana address are both base58 of a
  similar length, so a length check routes a Solana key to Substrate and reports an empty wallet.
  `subscan.HandlesAddress` verifies the SS58 blake2b checksum; the Solana claim requires the
  payload to decode to exactly 32 bytes. Both have regression tests fed with the other
  ecosystem's addresses.
- Discovery costs one request per chain swept, so it trades API budget for not having to
  configure chains. Chains named explicitly skip the sweep.
- Adding an ecosystem: implement `entity.WalletSyncer` in `internal/adapter/<name>/`, expose a
  `SupportedChains()`, register it in `internal/provider` — both the factory and the descriptor
  beside it, since a registered adapter with no description fails `TestCatalogueCoversTheRegistry`.
  Test pattern: golden fixtures of provider responses driven through an `httptest` server
  (see `internal/adapter/moralis`, `internal/adapter/subscan`).
- **Substrate balance model** (`internal/adapter/subscan/`): a position is `balance` alone.
  Reserved, bonded and unbonding are each a subset of it — locks and holds restrict the balance
  rather than sitting beside it — so adding any of them double-counts the largest holding on a
  staking-heavy account.

  They are also not disjoint from **each other**, which is what makes the liquidity split
  delicate. Measured on the live accounts 2026-08-02: Kusama Asset Hub reports the same
  5.637369256383 KSM as `reserved`, as `bonded` and as `lock` against a balance of
  6.031593575767 — one staking hold stated three times. Subtracting reserved and bonded both
  would take 11.27 KSM out of 6.03. So the adapter splits only where the parts reconcile —
  `reserved == bonded` (the hold reported twice) or `reserved == 0` (a lock on free balance) —
  and reports one unclassified row otherwise. Guessing between "a deposit disjoint from the
  lock" and "the same planck through another field" would overstate what can be spent, and the
  runway figure is the one consumer that must never be told that lie.

  Where it splits, the frozen floor is stamped `locked`: chain state says how much is frozen,
  not for how long, and a frozen withdrawal has no exit schedule of its own. `locked` is a
  partitioned state with no counterpart, so it is never merged with the liquid row beside it;
  a later snapshot that no longer names the frozen part zeroes it (under the scoped-failure
  removal rule below) instead of reading the old unstamped row as the other stamp of the
  liquid balance. A frozen row synced before that stamp is adopted in place by the locked
  position on the first sync. A reserve that is neither zero nor equal to bonded, or a
  frozen floor above free, is still one unclassified row, because the whole balance cannot
  be partitioned at all.

  The `/api/scan/account/tokens` endpoint carries no `transferable_balance`; the v2 search
  endpoint that does is unusable because it mixes whole tokens and planck in one object with no
  precision field. The subtraction is checked against it instead: for the Asset Hub account
  above, balance minus the hold comes out at exactly the 0.394224319384 that endpoint reports.

  **Non-native assets are positions too**, and reading them is where this adapter stops being
  about one number per chain. The same response carries `builtin` (a chain's own multi-token
  pallet) and `assets` (pallet-assets on the Asset Hubs, where DED sits at id 30 and MYTH
  arrives teleported from parachain 3369). Three rules govern them, and each exists because
  registration on an Asset Hub is **permissionless** — a symbol is a claim by whoever paid the
  deposit, exactly as an ERC-20's is:

  - *Precision is read per entry and refused when absent.* One response carries DED at ten
    decimals and MYTH at eighteen, so a table would have to be wrong about one of them. The
    field is decoded as a pointer because zero is a legitimate precision (whole units) while
    absent means the entry never said how to read its number — and reading MYTH as whole units
    reports 5.7 billion of them. The lock beside it takes the same three states: absent is a
    measured zero (the API omits a component an account does not use), unreadable leaves the
    liquidity unstated rather than claiming the position spendable.
  - *A refusal is per entry, never per chain.* A malformed entry is something a stranger can
    place in this account's response; failing the chain on it would hand that stranger a way to
    stop DOT from syncing. Refused entries are named beside the balances that parsed.
  - *Identity is chain-scoped through `unique_id`*, carried as the contract address and stored
    as an `onchain:<chain>` external ref. An unconfirmed token therefore lands in its own market
    instead of on top of the ticker it claims, and is disclosed as unpriced rather than valued
    by a ticker match — the hole a minted ERC-20 went through when it inherited real Tether's
    price.

  The `erc20` group is **not** read: no captured response has contained the array, so its field
  names would be guessed rather than measured, and an ERC-20 on an EVM-compatible parachain is
  reachable by an EVM balance reader too — two readers of one balance is how the same wei once
  counted twice on Optimism.

  Amounts arrive as raw planck at the precision the response states — no table lookup.
  SS58 re-encodes one public key per network (generic `5…`, Polkadot `1…`,
  Kusama `C…`), so a single account covers the ecosystem: discovery sweeps every Substrate
  network the adapter knows. Moonbeam is the exception — EVM H160 addresses, so it must be
  named explicitly.
- Accounts entered by hand during a manual import become live wallets by updating `type`,
  `capabilities` and `data` in **one** call — a wallet may not keep `manual_positions`, so a
  split update is rejected by the merged capability validation.

**Scam filter** (`internal/scamfilter/`):

A pure scoring function over what is cheaply knowable at sync intake or during a rescoring pass:
the symbol and name text, plus context signals a provider may report. It replaced the interim
per-adapter drops (Moralis `possible_spam`, Solana `isJunk`), which silently deleted positions.

- **The verdict lives on the asset** (`assets.identity_verdict`), not on the holding — identity is
  a property of the thing, and the same fake token seen from two accounts is one fake token.
  Values: `unknown | legit | suspect | scam | impersonation`. `identity_score` and
  `identity_signals` (jsonb, `{signal: weight}`) are kept for UI explainability and weight tuning
- **`holdings.excluded` is derived, not authored**: a `scam` or `impersonation` verdict excludes
  the holding from sums. The position keeps syncing and stays visible in quarantine — dropping it
  would make a real balance disappear with no trace. The stored flag waits for the account's next
  sync, so totals, the unpriced worklist, `ListHoldings`, `GetHolding` and account health derive
  exclusion from the asset's current verdict, in one batched read, and the heatmap takes it from
  `ListHoldings`. A person's exclusion and a provider's flag on the holder's wallet stand whatever the verdict says
- **The flag has a way down, and it is `holdings.excluded_source`** (`"" | quarantine | provider | user`).
  For a year it had only a way up: a sync raised it and could never lower it, because the row did
  not record who set it, and clearing an exclusion a person had made by hand would silently undo
  a human decision. The cost is a residue nobody finds — on prod 2026-08-07 the counterfeit
  contracts bound to the real Aave Token were unbound and everything downstream repaired itself,
  while the genuine 0.6176 AAVE stayed excluded and invisible; on dev, 612 holdings sat excluded
  whose asset carried no quarantine verdict at all. Naming the author settles it: a sync raises
  with `quarantine` and lowers only what it is allowed to, `UpdateHolding` stamps `user`
  server-side whenever the mask carries `excluded` (in both directions, so a client cannot claim
  to be the quarantine), and a person's exclusion is terminal both ways — the same rule a user
  identity verdict has against rescoring. An **empty** author reads as the machine's, which is
  what lets the fix reach the legacy rows: the sync path was the only writer that ever raised the
  flag on its own, so treating them as unknown-and-untouchable would strand the whole population
  this exists to release. A release grows the total by itself, so it is logged with the account
  and the count rather than left to be inferred from a number that moved
- **A user verdict is terminal.** `verdict_source` records provenance (`heuristic`,
  `provider:<name>`, `curated`, `user:<id>`); the rescore job never overwrites a user's judgement
- **A provider's explicit word outranks a guess.** `SetAssetVerdict` in the store lets a write land
  only over a source of its own rank or lower: `user:*` > `provider:*` > the rest. TonAPI's
  `verification: blacklist` used to drop the jetton in the adapter, so a flagged balance left the
  total and quarantine alike and a false positive could not be disputed. Now the balance syncs
  and the blacklist becomes the asset's verdict (`scam`, `provider:tonapi`), so the position sits
  in quarantine; the nightly rescore leaves it, and the first TonAPI sync that reports the jetton
  unflagged retracts it to the scorer's (`RetractAssetVerdict`). The rescore retracts it too, once
  the asset stops being that one contract, since no sync of that provider may be left to do it.
  Bindings that could not be read retract nothing. The word is trusted only for an
  asset that is that one contract: on an asset with more than one live on-chain ref or a coin id,
  one provider's flag on one contract would condemn the coin for every holder, so it weighs as
  `provider_spam` and the log says `provider flag downgraded`. TonAPI's `is_scam` flags the
  holder's own jetton wallet, not the jetton: it excludes that holding with
  `excluded_source = provider` and leaves the verdict alone. Provider flags are not stored, so a
  soft flag (`whitelist`, a downgraded blacklist) cannot survive to the nightly rescore; only the
  explicit flags are used until a second live source of soft flags makes storing them pay
- **Hard signals bypass the score**: invisible Unicode in a ticker (`UNILP.NET` with U+2063),
  mixed-script confusables, and a **ticker collision** are impersonation on sight, not a weighted
  sum.
- **The two text hard signals fall silent on a listed venue** (`entity.IsListedVenue`, carried
  into the scorer as `Input.VenueListed`). They were bought for crypto, where the name is
  attacker-controlled and mixed script has no innocent use, and they keep every bit of that force
  there. On an exchange's own catalogue the rule was out of its domain, not wrong: the venue
  writes the name and the position binds by FIGI, so spelling is not the claim being tested. It
  wrote four real MOEX positions out of the sum on the first live broker sync — two FinEx funds
  whose names put a Latin brand beside Russian words, and two bonds whose series numbers spell a
  Latin `P`/`O` inside a Cyrillic one. The context is defined by **exclusion** (not crypto, not
  forex, not a contract market), so a venue added tomorrow is covered and the six thousand
  contract markets can never pass for one; both scoring paths read it off the stored row, so a
  catalogue the old rule poisoned repairs itself on the next rescore. The **structural** signal
  stays unconditional: a second contract claiming a ticker its chain already binds is not a
  spelling anyone chose.
- The collision is the only signal the text cannot see — a good lookalike spells its symbol
  exactly right, so `USDT` off a foreign contract scored 0.2 (`legit`) and could never have been
  condemned by accumulation: even with `no_listing` it tops out at 0.5, below the 0.8 threshold.
  The catalogue answers it instead (`FindTickerIncumbent`): a chain cannot carry two contracts of
  one asset, so a second contract claiming a ticker an **older, price-listed** asset already binds
  on that chain is not an accident. Seniority is asymmetric on purpose — without the age condition
  a real asset would be condemned by its own impostor at the next rescore, and without the listing
  condition two unlisted duplicates would condemn each other. Known false positive, accepted: LP
  tokens (`UNI-V2`, `SLP`) give every pool the same ticker on one chain by construction
- Weights and thresholds live in `Weights` so they can be tuned from config without a release
- The scheduler runs a periodic rescore (`internal/scheduler/rescore.go`)

**Risk flags are a second axis, and they do not move the total** (`asset_risk_flags`,
`AddAssetRiskFlag` / `DeleteAssetRiskFlag`). Identity answers "is this the thing it claims to be";
a risk flag (`exploit`, `depeg`, `frozen_transfers`, `deprecation`, `delisting`,
`sanctions_freeze`) answers "is holding it about to go badly", which is a forecast. A flag
therefore never derives `holdings.excluded` and never enters `ValuationCoverage` — letting it
subtract would make "this may go badly" read as "this is not real", and the reader of a total
could not tell the two statements apart. `review_at` is required on write: a temporary flag with
no review date hangs forever and devalues every other flag on the axis.

**Asset identity resolution order** (why a counterfeit cannot inherit a real price):

1. **Contract first.** A synced token resolves through
   `asset_external_refs(source="onchain:<chain>", ref=<contract>)`. `UNIQUE(source, ref)` makes
   the same address on two chains two distinct identities
2. **Symbol only after the contract is vouched for.** With no matching ref, the code asks a
   contract-confirming price provider (CoinGecko, as the one with a full-universe contract
   catalog) what coin and ticker that contract actually trades under. The token joins the
   ticker's asset row only when the ticker matches and the row is that coin (`rivalCoin`,
   ADR-014 decision 7); anything else — another coin, a different symbol, not listed, no provider
   configured — sends it to a market of its own (`marketForContract`), so it becomes a visible,
   mergeable duplicate row instead of extra balance on the genuine asset.
   The row is everybody's and the binding is permanent, so the provider is asked with the
   instance's keys, the ones unattended work uses (§5): the chosen operator's, the shared ones, or
   the keyless source where neither serves it. The syncing user's own keys never confirm, so the
   order in which people sync does not change the row. With no operator chosen the shared keys and
   the keyless source remain, and the log says why. Prices still go by the caller's keys
3. **A provider error fails loud.** Treating an unreachable provider as "not listed" would scatter
   genuine multi-chain tokens into per-contract rows permanently. The new position is a sync error
   until the provider is back; a contract already bound resolves by step 1 and asks nobody
4. **Exact identity, then the symbol under any type.** `(symbol, market, type)` is asked first.
   On a miss, the symbol is looked up in the request's namespace whatever its type — the market
   itself when explicit, `crypto` and `forex` together when derived from the type — and the
   oldest row found is taken with its own type (ADR-006). Type is a classification: a creation
   never mints a neighbour that differs only by type; correcting the type is `UpdateAsset`.
   Only when nothing is found is a row created

Name, ticker and amount are all copyable; the contract is not. Matching by ticker alone is exactly
how three different tokens once merged into one "Tether USD" on production and summed their
balances — including 594 956 units of a "USDT" that does not exist.

**A contract balance never adds to the native coin it mirrors.** Some chains expose the native
balance a second time through a predeploy — Optimism's `0xdead…0000` answers `balanceOf` with it
and calls itself `ETH` — so ref discovery bound the mirror to Ethereum and every sync added it to
the coin. Production carried 0.3286 ETH where the chain holds 0.1643 for five weeks: $390 of a
$6915 total, counted twice. A native coin has no contract by definition, so a contract balance
landing on the same `(asset, chain)` as one is never an additional position and the coin wins.
The generalisation that suggests itself — one asset, one chain, one row — is wrong and a test
pins it: two **contract** balances resolving to one asset are still summed, because a bridged
token beside a wrapper is two real positions. The refusal is logged with the chain, asset,
contract and dropped quantity rather than counted as a sync error: the position is not missing
from the snapshot, its value is in it once, and recording a failure would withhold the removal of
positions that really are gone — trading a wrong number for a stale one. The durable repair is to
undo the binding (`DeleteAssetExternalRef`).

**Transfer reader (wallet history into the ledger)**:

`entity.TransferReader` reads an address's transfers on one chain from a block, and states the
range it covered: `TransferBatch.Next` is the first block its answer does not speak for. It is
registered in `internal/provider` (`Registry.TransferReaders`, a factory and the chains it reads)
and resolved like a wallet syncer, from the user's `onchain_lookup` accounts by provider slug
(`credentials.Resolver.TransferReaderFor`). Alchemy (`alchemy_getAssetTransfers`) is the only
implementation.

- **When.** `SyncAccount` on a wallet reads the history after the balance snapshot landed, on
  every chain that has a cursor (`ledger_cursors`: one row per account and chain, holding the
  next block, the source, the addresses it speaks for, what the source cannot read there and
  the last failure). A cursor is opened by `SyncAccount{backfill_ledger: true}` at block 0 on
  each chain the account holds a position on; a long history is finished by the syncs that
  follow, each continuing where the last stopped. The balance sweep therefore continues it too.
  Once an account has any cursor, every sync also opens one on a chain it holds without one,
  so a chain held later is read from its first block as well.
- **Coverage is the reader's statement, not the caller's request.** The reader asks its own
  source for the head and reads up to `confirmations` blocks behind it (64 by default, 128 on
  polygon, `ledger.confirmations.<chain>` overrides), so a reorg does not leave an event behind.
  A head not yet past the cursor covers nothing: `Next == from`, the cursor stays and the chain
  is reported "not reconciled" — an empty list from a source that is behind is not "nothing
  moved". A walk cut short by its page bound (10 pages of 1000 per direction) ends before the
  last block it saw, since that block may continue on the next page; while everything seen is
  still in the first block the walk goes on (40 more pages), because stopping there would never
  pass that block, and past that bound the block is an error naming it. With several addresses
  the cursor moves to the smallest `Next` among them. The same read dates that block:
  `covered_until` is when the last block read was mined, so every movement before it is in the
  ledger or was skipped (see **Skipped outflows**). That is what the burn takes for proof of a month; `advanced_at` is when the read ran,
  and a read cut short today may end years back. A cursor saved before the column existed is
  undated until its next read. An address the account gained after its
  history began has nothing read before the cursor, so the chain is read again from block 0 for
  all addresses; events already written are refused by their ref. A transaction between the old
  and the new address recorded before keeps only the old address's leg; the run names such
  events in `ledger_errors`, and rewriting them is a reclassification.
- **Reading it again.** `RereadWalletHistory` reads one chain again from block 0 to its cursor, by
  hand only: for a token the catalogue accepted later, and for what an address sent in
  transactions recorded before it joined, when no sync will read the chain for it again. It is a
  plan unless `dry_run` is false; the plan asks the provider nothing and sizes the read from the
  movements recorded (`TransferRereader.EstimateReread`). The cursor is neither used up nor
  moved back, so the background syncs do not finish the read and covered months stay covered.
  Recorded events are not rewritten: the legs of each are compared with the movements read, an event
  that has no leg for one is counted, and an outflow among the lacking is kept in `ledger_skipped_outflows`. The times
  of recorded blocks are handed to the reader, which on bsc, avalanche and scroll saves a call per
  block. A read cut short answers `next_block` to go on from.
- **Events.** All transfers of one transaction touching the account are one event,
  `external_ref = <chain>:<txhash>`, source `sync:<provider>`; the per-transfer ids stay in
  `raw`. Kind: in only → `transfer_in`, out only → `transfer_out`, both → `trade` with the
  incoming legs as principal and the outgoing as counter. A transfer between two of the
  account's addresses gives a leg each way. Assets resolve the way sync resolves a balance:
  by contract on the chain (`onchain:<chain>`), or the chain's coin. Spam is recorded like
  anything else: its exclusion belongs to the verdict, not to the history.
- **Counterparty.** A one-way transfer names the other side's address when there is exactly one
  that is not this account's (`transferCounterparty`), which is how a transfer to another account
  of the owner is told from spending. Events recorded before the column existed are given one by
  the admin-only `BackfillCounterparties`: it reads the movements back from each event's `raw`
  through the provider's own decoder (`RecordedTransfers` in the provider registry) and applies
  the same function. It is an RPC and not a migration because the rule needs the account's
  addresses, which only the store can read and vouch for: a row sealed under another key looks
  like any other to SQL. It writes only events that name none, changes nothing else on them, and
  refuses every event of an owner with an unreadable account (`refused`,
  `unreadable_account_ids`). An address the account has gained since is judged as its own, so
  such a transfer stays without a counterparty. Run it once per instance, and again after an
  unreadable account was repaired; a second run sets nothing.
- **Failure.** A failed read, a failed write or an asset lookup the catalogue could not answer
  keeps the cursor; events already written stay and the retry writes nothing twice (the
  `external_ref` index). A movement that no retry can read better — a token whose scale the
  source does not know, or one the catalogue refuses — gets no leg, is counted and named in
  the response, and the cursor moves past it; one out of the account is also remembered (next
  point). A cursor read by one source is not continued by
  another: their refs would not deduplicate. Ledger failures go to
  `SyncAccountResponse.ledger_errors`, apart from `errors`, so the sweep's judgement of the
  balance sync does not change.
- **Skipped outflows.** `ledger_errors` and the cursor's `last_error` name what one run skipped,
  and the next good run clears them. What the burn may be short of is kept in
  `ledger_skipped_outflows`, one row per movement under the ref of its transaction: a transaction
  with no leg at all has no event to derive it from. Kept are movements out of the account's
  addresses with no leg, and every one out of them when the transaction has no block time and so
  no event. Not kept: anything received (spam), a zero amount, a transfer between the account's
  own addresses, and a transaction with a recorded in leg, which is a swap and no spending either
  way. A transfer to another wallet of the owner is kept and left out when counted, as in the
  spending report. The rows of a transaction are written with its event and replaced whole, so
  reading a range again counts nothing twice, and a transaction recorded once the catalogue
  accepts the token clears its rows. One recorded in part keeps them: an event is not rewritten,
  so the leg is still missing. An outflow of an address the account gained after the
  transaction was recorded is added to the rows when the chain is read again for that address:
  the event's `raw` holds every movement read for the addresses of that time, so one that is not
  there has no leg, and one that is there belongs to an address that left and came back. When
  `raw` does not decode, every outflow of the gained address in it is kept: a doubt is said, not
  dropped. A failure to fetch it from the database keeps the cursor, and the next sync asks
  again. GetSpendingReport carries the same counts and warning as GetBurn.
  Only reads by a build that has the table fill it; of movements
  skipped before that nothing is known beyond a `last_error` not yet cleared, and nothing is
  claimed. Reading such a range again records the skips of transactions that have no event.
- **Native coin history.** `internal` transfers (coin moved by a contract call) are served on
  eth, base, polygon, avalanche and bsc; elsewhere the cursor's `incomplete` says the coin's
  history misses them; with several addresses, one read in part marks the chain. Block times come with the transfers on eth, base, polygon, arbitrum and
  optimism; any transfer that arrives without one is read from its block in JSON-RPC
  batches. Gas (`role=fee` from receipts)
  is not read yet. Trusting the source's head assumes its transfer index is not more than
  `confirmations` behind its node; a second, independent reader is what would check that.

**Broker income reader (broker income into the ledger)**:

A broker syncer that also implements `entity.BrokerIncomeReader` reads its account's income
operations. T-Invest is the only one (`OperationsService/GetOperationsByCursor`, executed
operations only).

- **When.** `SyncAccount` on a broker account (each account of a fan-out on its own) reads the
  income after the balance snapshot landed. The cursor is the account's chain-less row in
  `ledger_cursors` (`chain = ''`): its `advanced_at` is the end of the last complete read. The
  first read takes the whole history; each later one starts 14 days before the last ended, so
  an operation booked late under an earlier date is still found, and its ref refuses a second
  write. The API's own cursor only pages one read.
- **What.** Coupons, dividends, the broker's overnight interest, and the taxes on each (and their
  corrections) — the operation-type mapping is `incomeOperationTypes` in
  `internal/adapter/tinvest/operations.go`. Each operation is one `income` event of its income
  kind with one leg in the payment currency at scale 9: in when the payment is positive, out
  (a tax withheld) when negative. `external_ref` is the operation id, source `sync:tinvest`;
  `raw` holds the paper that paid (`instrument`) beside the operation as received. The payer is
  resolved from the operation's FIGI under the `tinvest` namespace, the binding a position gets,
  not from `instrumentUid`; an operation without a FIGI names no payer. The API says
  an operation id may change over time, so before writing, the read compares each operation
  with what this source recorded in the same window: the same income kind, paper, moment (to
  the microsecond), asset, direction and amount is the same payment under a new id, and is not
  written again. The match is counted, not a set: a new id may stand in only for a recorded
  event whose id this read no longer carries, and each such event once. Operations with
  distinct ids in one read are always distinct (two overnight payments of one sum on one day
  name no paper and are two), and two papers paying the same sum at the same moment stay two
  payments. An
  income operation with no payment fails the read; a payment of zero moved nothing and is passed
  over. Taxes that name no income (`OPERATION_TYPE_TAX`, `TAX_CORRECTION`, `BENEFIT_TAX` and
  their `_PROGRESSIVE` forms) are written as kind `tax`. Not read: trades, fees (stamp duty
  among them), deposits and withdrawals, accrued interest paid on buying a bond, amortization
  and redemption (their principal is in the snapshot already).
- **Failure.** Best effort: a failed read writes nothing, keeps `advanced_at`, stores the
  failure on the cursor and in `ledger_errors`; the balance sync is not failed by it.
  `GetAccountHealth` reports the stored failure as `LEDGER_FAILING` (DEGRADED), with `since` the
  last complete read. A disabled account is not synced, so its income is not read.

**Account credential model**:
- Provider credentials live in `accounts.data` (encrypted at rest, ADR-005), keyed by a `provider`
  slug (`moralis`, `coingecko`, `binance`). Secret-looking keys are write-only over the API
  (`••••`+last4 mask; echoing the mask keeps the stored secret).
- `capabilities` (`portfolio_sync`, `trading`, `market_data`, `onchain_lookup`) declare what the
  credentials may do, validated against account type.
- `system_scopes` ⊆ capabilities marks user-agnostic capabilities (market_data, onchain_lookup) an
  admin shares system-wide. The resolver resolves clients user → system; there is no environment
  tier left — a credential lives in an account or nowhere (v0.7.0).
- **Whose keys unattended work spends is a stored choice.** A job with nobody in context uses the
  accounts of one user, the unattended operator (`unattended_operator`, at most one row), then the
  accounts other users share through `system_scopes`. The choice is an admin's
  (`SetUnattendedOperator`, or nobody) and is never derived from who holds a key at the moment, so
  another holder neither stops unattended work nor joins it. Where there is one candidate the
  instance records it itself, whatever that user's role, because the admin role cannot be granted
  here: the migration took the only holder of a market data key (an enabled one first), or the only
  user when nobody held one; on a new instance the first account of its only user does the same.
  Several candidates record nobody, and deleting the operator leaves nobody. The operator's accounts
  come first and the ones other users share stand behind them. A shared account stays its owner's to
  edit, except its `provider`, which only an admin may change.
- **The operator's shared accounts cover per provider, not per capability.** The operator's
  unshared accounts serve the providers none of their shared ones cover; sharing one key of a
  provider and not another says which one the instance spends. A capability-wide rule hid an
  unshared binance account behind three shared ones, and prod 2026-08-11..17 refreshed no crypto
  price for six days while every manual fetch worked because it carried a user id. The startup line
  therefore names the accounts it **skipped** and why — a list of what worked cannot show an
  absence (`Resolver.Skipped`, `internal/service/credentials/resolver.go`). For the same reason
  one line names every registered provider, unresolved ones included, with where unattended work
  gets it: keyless, system, operator, or per-account (`Resolver.Inventory`,
  `internal/service/credentials/inventory.go`). A user's working key that unattended work does not
  use for prices is `NOT_UNATTENDED` in `GetAccountHealth`, on that account only and without saying
  whose key is used. The reason leaves the account's state alone: its balances still sync.
- **Accounts of one price provider are interchangeable keys.** `PriceProvidersFor` hands out an
  ordered list per slug — own accounts, then shared (the operator's, then shared, with no user); copies of one
  `api_key` count once — and the sweep walks it: a key whose credential reports itself unusable is
  passed before anything is selected for it, and a fetch the provider refuses for the key itself
  (`spend.KeyRefused`: `spend.ErrQuotaExhausted`, or `spend.ErrCredentialRejected` for a 401)
  hands the rest to the next key. A 403 is not a dead key: CoinGecko and Binance answer an IP or
  firewall block with it, which every key meets alike. Adapters return a refusal with what earlier
  batches already priced; those prices are stored and recorded as priced, nothing is recorded
  against the rest, and the next key is asked only for the rest. The refusal stays in `errors`,
  naming how many assets it left unpriced, unless a later key of the source completes a fetch.
  Any other failure (a 5xx, a timeout) is the source's answer for the run: an outage refuses every
  key alike, and asking each would spend every allowance on it. Before this the registry was one
  client per slug, so a second CoinGecko account was dropped as "shadowed" while the first ran
  dry; and until the 401 hand-over a revoked first key ended the source every run while health
  read OK. The rate limiter keeps a keyed credential's 401 on its bucket for `rejectedRetry`
  (cleared by any answer that is neither a refusal of the key nor a back-off, which says nothing
  about the key), so `Budget.Unusable` reports `the provider rejected this credential (HTTP 401)`:
  the sweep passes the key over, `idle_sources` reads `unusable: <that reason>` when it was the
  last key, and `GetAccountHealth` names it on the account that holds it. A credential-free source
  stands in only for a slug no account serves: queued behind an account it would bypass that
  account's own limit. `GetAccountHealth` reports a source as one entry, `UNUSABLE` only when
  every key is.
- **A source that is asked and keeps failing is `PROVIDER_FAILING`** (DEGRADED), on the source and
  on the broker account it serves. T-Invest left about half its requests unanswered while both read
  OK, because nothing looked at the answers; the exchange failed every request on its certificate
  and read OK because a client for it existed. Every price source now keeps a record
  (`internal/adapter/requestlog`), shared by the clients of one credential: the last 20 requests,
  none older than a day. Two failures that make a quarter of them are reported. A failure is no
  answer, an answer cut short, a 5xx, or a refusal of the key or of this host (401, 403, 451). Any
  other 4xx proves neither health nor failure and is not counted; nor is a caller that gave up or a
  request the rate limiter held back. Outside T-Invest, which counts those 4xx as answers and
  recovers by its share alone, three answers in a row end an outage: failures that came two or more
  together are forgotten. One answer would not do, since a pass over several endpoints may meet one
  that always works. The price is a source that fails in bursts with three answers between them:
  it reads OK after the third. The limiter's pause after refusals (429, 418) is `PROVIDER_PAUSED`
  for `binance`, `moex` and `cbr` as for `coingecko`, but only health reads theirs
  (`PausedUntil`): the sweep asks them as before. A source is judged by the first usable key
  somebody has asked, so a user's own idle key does not hide the shared one scheduled prices go by.
  One that was asked and has answered nothing is `UNKNOWN` with `NO_RECENT_ANSWER`; one nobody
  asked in a day or since the start is `UNKNOWN` with `NOT_ASKED`, which `sources_state` leaves
  out unless it is true of every source. Reading health sends no request: it reads the record, which is in memory
  and empty after a restart. `sources_state` ranks a known fault above `UNKNOWN`, and `UNKNOWN`
  above OK. T-Invest's gateway also holds the retry allowance
  (`EYE_TINVEST_RETRYPERREQUEST`, `EYE_TINVEST_RETRYPERHOUR`): a request the gateway did not answer
  is asked again once, at most four times an hour for a token, and never when less than a
  minute is left before the caller's deadline. The instrument universe is kept list by list, so a
  stall costs the list it hit and not the ones already read.
- **An account can be stood down without being deleted** (`disabled_at`). Until
  then the only way to stop a provider was `DeleteAccount`, which takes the write-only credential
  with it. A disabled account keeps its key and holdings, but nothing uses it: the resolver drops
  it from every candidate list as it is read (so a disabled scoped account does not claim its slug
  against the operator's other accounts), the balance sweep's `sweepableAccounts` excludes it, and
  `SyncAccount` refuses it. Its holdings stay in the total as their last snapshot and keep dating
  `amounts_as_of` — the total may not claim a freshness it no longer has. `GetAccountHealth` reports
  it `DISABLED`, ranked below OK so an owner's choice does not read as a fault, and adds only positions that may be counted twice. The price source
  it leaves with no enabled account is a different matter: what only it priced goes unpriced, so
  `sources_state` counts a `DISABLED` source as `DEGRADED`. Manual accounts
  refuse the flag: nothing external reads them. The flag is the account's own: broker accounts
  discovered from one token carry it independently, so disabling the token-holding account stops
  discovery and the fan-out skips disabled children, but enabled children keep syncing with their
  copy of the token.
- **Keyless readers are registered by default, not seeded.** Public feeds and explorers
  (`KeylessPriceProviders`, `KeylessWalletSyncers`) need no credential, so a fresh instance reads
  them without anyone creating a row — `accounts.user_id` is NOT NULL and a fresh instance has no
  user to own one. An account naming the same slug still wins, which is how such a feed gets
  throttled or given a smaller share of a plan.

---

## 6. Runtime View

### 6.1 Execution Scenarios

#### Scenario 1: Track a New Asset Price

```text
API Client → MarketDataService → MarketDataStore → PostgreSQL
  1. POST /eye.v1.MarketDataService/CreateAsset (or CreatePrice)
  2. Handler validates request, maps proto → entity
  3. Store persists to PostgreSQL
  4. Response: created Asset or Price proto
```

#### Scenario 2: Fetch Prices from External Provider

```text
API Client → MarketDataService/FetchExternalPrices → resolver → adapter → CreatePrices
  1. POST /eye.v1.MarketDataService/FetchExternalPrices
  2. Handler resolves the price providers for the caller (credentials resolver:
     user account → system account; for unattended work, the accounts of the chosen
     operator, then the ones other users share, see §5)
  3. Each provider (CoinGecko / Binance / CBR / MOEX / T-Invest) fetches prices for the
     assets that are due
  4. Prices are bulk-inserted via CreatePrices
  5. Response: FetchExternalPricesResponse{prices_fetched, prices_stored, errors,
     idle_sources, deferred_assets}
```

#### Scenario 2b: Sync Account Balances

```text
API Client → PortfolioService/SyncAccount → resolver → syncer → upsert holdings
  1. POST /eye.v1.PortfolioService/SyncAccount (owner or admin only)
  2. Branch on account type:
     - wallet   → WalletSyncer for the account's chains (registry, see §5.3)
     - exchange → ExchangeSyncer (Binance) via the account's own API key
     - broker   → BrokerSyncer (T-Invest). An account naming data["broker_account_id"]
       syncs that one; the account holding only the token discovers every broker
       account the token opens, creates one account here per account there, and
       syncs each (see below)
  3. Each balance resolves to an asset by (symbol, market, type), external ref first:
     a token's contract, a broker instrument's FIGI. Type and market come from the
     position — a share is not resolved as a crypto asset with the same ticker
  4. New or unscored assets are scored by scamfilter; the verdict lands on the asset
  5. Holdings upserted in ONE transaction; scam/impersonation verdicts derive holdings.excluded
  6. Sync-written positions the provider no longer reports are zeroed in the same
     transaction — but only when the snapshot came back whole (see below)
  7. Response: SyncAccountResponse{assets_upserted, holdings_upserted, holdings_zeroed,
     positions_skipped, assets_defaulted_market, positions_type_mismatched,
     doubled_positions, errors}
```

**One token opens several accounts, and they stay several.** The account holding
the credential discovers what that token reaches and creates an account here per
account there, because merging them was the shape the design refused: 90 shares
in one account and 310 in another would become a single row of 400, and moving
paper between one's own accounts would move no sum at all — for anything
watching, the event would not have happened. Each broker account keeps its own
holdings and its own answer to "where is this". The credential-holding account
adopts none of them and holds no positions itself: it is the key, and syncing it
means "sync everything it opens" — making one of three special would be a fact no
reader could explain.

Discovery is a side effect of syncing, so it is idempotent by construction,
matched on `(owner, provider, portfolio, broker account id)`. Two guards are
about the answer being reachable input rather than data: a listing that names one
account twice must not create it twice — the existence check is consulted as the
loop creates, not from a snapshot taken before it — and a listing longer than
thirty-two accounts is refused **whole**, because each row carries an encrypted
copy of a credential and half of an unbelievable answer is still unbelievable.
The response names what it created rather than growing an account list quietly.

The copies are why a rotation cannot stop at one row. Changing a secret on a broker
account writes the new value into every broker account of the same owner and
provider that still holds the old one — found by the value itself, not by a parent
link, so it reaches the discovering account and its siblings alike. The copies are
written first and the edited row last: a copy that cannot be updated stops the
save and is named in the error, and the edited row still holding the old value is
what lets a retry find the straggler again. Written the other way round, the retry
saw nothing to change and reported success over a copy still sending the revoked
token — "I rotated the key" is only true once nothing sends the old one.

**A broker position is not an exchange balance.** An exchange reports a ticker and
an amount; a broker line carries three more facts the valuation cannot do without
— the instrument id that is its only honest identity (its ticker field frequently
holds an ISIN), the currency of *that row* (one response mixes roubles, dollars
and euros), and the instrument type that decides whether it can be valued at all.
Cash is the one line identified by its currency code and bound to no ref: the
broker's id for a currency names a settlement instrument, not the money. A
position the broker reports as partly blocked becomes two holdings, `liquid` and
`locked`, over one asset — the pools do not overlap and sum to the reported
quantity, which is what makes `runway` answerable later.

**What the sync could not name is a count, not a silence.** `positions_skipped`
is positions the source returned and this system could not turn into a holding:
an instrument absent from the broker's own catalogue, a venue with no market
here, an unreadable quantity. A non-zero count also withholds removal for that
sync — a position missing from the snapshot may be paper the catalogue dropped
while the shares are still held, and zeroing it would be lying in the minus.
`assets_defaulted_market` counts the opposite case: the position IS written, on a
venue inferred from the board it was reported on or from its currency, because
refusing it would leave `stocks` near-empty. That is the only guess this path
makes, and the count is what keeps it from being silent.
`positions_type_mismatched` counts positions written to an existing asset whose
type differs from the one the source declared: a FIGI or contract bound under an
older classification, or a symbol the catalogue holds under another type. The
asset keeps its type (ADR-006) and the resolution logs both types with its id;
correcting it is an admin `UpdateAsset`.

**Deadline and atomicity.** A sync is a long operation: ~22s measured for a heavy
multi-chain EVM wallet, of which the last ~9s are asset resolution and the write.
It runs on its own server-side bound (`syncTimeout`, 3 min in
`internal/service/portfolio/handler.go`) and is detached from the caller's
cancellation — a client hanging up stops nothing already underway. Before that it
inherited whatever deadline the caller sent, which was the frontend's blanket 10s
fetch timeout, and prod 2026-07-25 logged three syncs dying at exactly 10.005s
mid-write. The holdings write is one transaction (`Store.InHoldingsTx`), so a
failing row aborts the set instead of leaving the account carrying rows from two
different syncs; assets, resolved through MarketData before the transaction
opens, stay outside it — a catalogue entry with no holding is inert, half a
snapshot is not. Callers that are themselves long (the frontend's `syncAccount`)
set a client timeout above the server's and do not auto-retry: a retried sync
would point a second writer at the same rows.

**One sync per account at a time.** The provider is read before the write
transaction opens, so two overlapping syncs of one account both write and the
last to commit wins, whether or not it read last: an older reading lands under a
fresh `updated_at`, and a whole snapshot zeroes a position that arrived between
the two reads. A sync therefore claims the account first (`account_sync_claims`,
a lease with a holder token, taken before the provider read and released after
pricing). A second caller — the hourly sweep, a retry after a hang-up, a repeated
press of Sync — gets Connect `aborted` ("a sync of this account is already
running"; HTTP 409 on the JSON transport) instead of a parallel run. The sweep
skips such an account without counting it as failed or standing it down. A broker
fan-out claims each discovered account it writes, and names one held elsewhere in
`errors`. The lease outlives `syncTimeout`, so a live sync never loses it, and a
crashed holder blocks the account for at most `syncClaimTTL`.

**A snapshot removes, not only adds.** A sync used to write only the positions
the provider returned, so one that stopped being returned — sold, moved out, or
newly rejected by a spam filter — kept its last amount forever and read as a live
holding that had merely stopped moving. Rows absent from a snapshot are therefore
zeroed in the same transaction: the row keeps its id, provenance and history,
drops out of every sum, and a later sync that sees the position again refreshes
it in place. Removal is withheld for whatever the fetch left unread, because a
wallet that answered nothing looks exactly like a wallet that holds nothing. A
wallet's failures are scoped: a chain that failed whole (`ChainError`) withholds
the rows on that chain, and a single position the reader refused on a chain that
answered (`EntryError`: no decimals, an unparsable balance) withholds the asset
bound to that contract on that chain. A row with no chain is withheld by either.
A pool of a named `(asset, chain)` left out by a partial snapshot is inferred
zeroed only when every failure the sync reported was scoped to a failed chain
or a refused contract: no unscoped error, no parse or asset-lookup failure and
no unlocatable refusal. Rows without a chain are never zeroed on a partial
snapshot by this rule; a complete snapshot zeroes them like any other absent
swept row. Everything else withholds the whole account: an error that names no
chain or position, a refusal whose contract cannot be looked up, a returned
balance that did not resolve to an asset, a broker skip, and an empty snapshot
while the account still carries synced rows. Before scoping, one undecodable
airdrop on `darkfox.eth` kept a sold WBTC in the total for weeks. When removal
is withheld the reason goes into `errors`, and `GetAccountHealth` reports
`UNCONFIRMED_POSITIONS` for rows the latest snapshot neither wrote nor zeroed —
a skipped removal that says nothing is the failure this replaces.

A row the listing did not name is also asked about by contract, where the reader
can (`BalanceConfirmer`), and that answer outranks the snapshot. Zero zeroes the
row. Any other balance keeps it, even when the snapshot came back whole, with two
exceptions: a chain the account no longer names, whose positions leave as
before, and a contract that only mirrors the chain's coin (`nativeMirrors`). A
balance equal to the recorded amount also stamps `synced_at`: this sync did read
it. Without the stamp, an airdrop whose listing carries no decimals held the
total's `amounts_as_of` at the last listing that did, months back, while every
sync confirmed its amount. A different balance is logged and not written, because
the listing gave no scale to check the row's decimals against; that row stays
unconfirmed and dates the total honestly.

Only rows a sync answers for are eligible — created by one (`source = sync`) or
written by one since (`synced_at` set, as on an imported row a sync adopted). An
imported or manual position no sync has written is the user's claim about the
account, not the provider's to erase. `source` records who first asserted a row
and never changes; `synced_at` records who refreshes it now.

A manual account turned into a synced one is where the two meet. The first sync
adopts the position entered by hand: the row keeps its id and `source`, and takes
the amount, the chain and the liquidity of the source. A `liquid` mark goes with the
amount it described, also when the source names no state: the money is then unflagged
and in no runway until a source says otherwise. A `locked` row, or one in any other
state that is not liquid, is adopted only by a position the source itself reports in
that state (`mayBecome`). An exchange read on spot says nothing of a term product,
so its balance does not replace the row: both stay and the owner is told, as below.
A marked row is adopted only while it is the asset's one row on the account and no sync has
written it: a state a sync wrote is money of its own, kept when a partial answer
names only another state. Four limits remain:

- **A locked row the source does not name counts beside its balance.** It may be
  other money or the same: only the owner knows. The warning described next names it
  until they delete it or move it to a manual account.
- **Two rows by hand, one of them marked, count twice.** Nothing says which one the
  source reports. Of two marked rows neither is adopted; an unmarked row beside a
  marked one is adopted alone. What is not adopted is counted beside the source's
  balance until the owner deletes it, and the owner is told: `doubled_positions` of
  every `SyncAccount` and the `DOUBLED_POSITIONS` reason of `GetAccountHealth`
  (DEGRADED) name the asset and its rows. Both are read off the rows themselves
  (`doubledRows`): one no sync has written beside one a sync has, on the same network
  or on none, and both in one sum. So doubles left by earlier versions are named too,
  a source that splits a balance itself raises nothing, and the warning goes with the
  extra rows. Health names them on an account turned back to manual and on a disabled
  one as well, since their rows stay in the totals; a disabled one stays `DISABLED`.
  Two doubles the rows do not show: a row an import marked anew after a sync had
  written it (the last limit here), and a pair of linked assets (`LinkAsset`), which
  are two assets to this rule though one to a grouped view.
- **A failed network can lower the sum for a while.** The row does not say which
  networks its amount is on, so the first position reported takes it. When a wallet
  reads two networks and one fails, the amount becomes that of the other alone
  until the failed one answers. An unmarked row behaves the same; a locked one waits
  for a network that reports locked money.
- **A synced row marked anew by an import is not adopted again.** When the account
  is manual for a while and then synced once more, the new state gets a row beside
  it, and the old one is emptied by the first complete sync. Until then both count,
  and nothing warns: a sync has written both. Health reports the old one among
  `UNCONFIRMED_POSITIONS`.

A balance with no symbol is the exception to the second guard. The catalogue is
still asked, because `FindOrCreateAsset` resolves a known contract by its
external ref alone — an address the catalogue knows names the token. When that
lookup also fails, the balance is unidentifiable: nothing can name the position
or key a holding by it, so it is dropped as a filter rather than counted as a
failed observation, and logged at WARN with its chain and contract. Counting it
as a failure is what dev's `hot` wallet showed the cost of: one nameless token
(`eth:0xf08fc026…`) kept the whole account from ever shedding a position sold in
July. The residual risk is narrow and deliberate — a pre-external-ref asset whose
token stops reporting its symbol resolves by neither path, so its row may be
zeroed while still held.

#### Scenario 2c: Value a Portfolio

```text
API Client → PortfolioService/CalculatePortfolioValue
  1. Load holdings, skip excluded ones (they are reported separately)
  1a. Read valuation.v1: the freshness threshold AND the display currency the
      total is expressed in when the request names none (ADR-010)
  2. For each holding, resolve a unit price in the quote asset. A holding OF the
     quote asset — cash — answers one before any lookup, carrying no observed
     row: nothing quoted it, so it dates nothing and the depth gate has nothing
     to read. Latent until a broker sync brought cash in: before that the display
     currency was never a position, and both rows of it left the total as
     NEVER_PRICED — "no source ever answered" said about the very currency the
     total is denominated in. A portfolio half in cash read as half its size
  3. Check the market behind that price: a position worth more than 5% of its 24h
     volume is not valued at it (ADR-009, amended). The position is what the owner has of
     the asset in portfolios that count for them and in this one, so the total, the heatmap and the unpriced list agree. A source
     that reported no volume is not a reason to drop it
  4. Priced holdings sum into total_value; unpriced ones DO NOT contribute zero —
     they are collected into ValuationCoverage{priced, unpriced, unpriced[]}, each
     carrying whether it lacked a quote or lacked a market
  5. Response: value + coverage, so the caller can render "X of Y positions priced"
```

#### Scenario 2d: Import Positions (simulation-first)

```text
LLM / API Client → PortfolioService/ImportPositions
  1. dry_run=true  → per-item plan (create | update | skip), zero writes
  2. Human confirms the plan
  3. dry_run=false → commit under one import_id; every row stamped source+import_id
     full_snapshot=true additionally zeroes positions missing from the payload
     The commit locks the account row, reads its holdings again and plans on them, so
     imports running at once wait for each other instead of each creating the position
```

#### Scenario 3: Execute a DCA Rule on Paper

```text
Cron / API Client → AutomationService/ExecuteRule
  1. Load the owned rule, check rule.status == active, pick the engine by rule_type
     (none → Unimplemented, no execution recorded)
  2. Snapshot: account (GetAccount), its holdings (ListHoldings), the pair's latest price
     (GetLatestPrice); engine.Plan(rule, snapshot) — pure, reads time only from the snapshot
  3. dry_run=true → unpersisted execution, the plan in execution_summary
     (a plan error comes back as an unpersisted failed execution)
     plan error on a real run → execution recorded as failed with the reason
  4. CreateRuleExecution(status=in_progress)
  5. Venue by account type (manual → paper): per trade, under a per-account lock,
     read holdings → paperFill → ImportPositions (absolute amounts, import_id = execution id)
  6. Journal: ImportTransactions, one trade ledger event per filled trade
     (failure here → failed, "holdings applied, journal missing", affected_holding_ids set)
  7. UpdateRuleExecution(status from the trades, completed_at, created_transaction_ids,
     affected_holding_ids, execution_summary)
```

### 6.2 Critical Scenarios

**Error Handling:**
- Graceful degradation when external APIs are unavailable
- Retry with exponential backoff for temporary failures
- Transaction rollback for critical errors

**Load Scenarios:**
- Database connection pooling under high load
- Rate limiting to prevent exceeding external API limits
- Circuit breaker pattern for protection against cascading failures

---

## 7. Deployment View

### 7.1 Infrastructure

```
[Production Environment]
├── Reverse Proxy (Traefik)
│   ├── SSL Termination
│   ├── h2c upstream (HTTP/2 cleartext for Connect-RPC)
│   └── Path routing: Host($EYE_DOMAIN) && PathPrefix(/eye)
├── Application Container
│   ├── Connect-RPC h2c Server (:8080)
│   │   ├── MarketDataService
│   │   ├── PortfolioService
│   │   ├── AutomationService
│   │   ├── AnalyticsService
│   │   └── SettingsService
│   └── Health: GET /eye/health
├── Database Container
│   ├── PostgreSQL 17+
│   ├── Automated Backups
│   └── pgxpool Connection Pooling
└── Monitoring Stack
    ├── Health Checks
    ├── Sentry (error tracking)
    └── Structured JSON logging
```

### 7.2 Component Mapping to Infrastructure

**Production Deployment:**
- **Single Container**: All gRPC services + HTTP Gateway in one Go binary
- **Database**: Separate PostgreSQL container with persistent volumes
- **Configuration**: Environment variables for API keys and settings
- **Scaling**: Horizontal scaling through load balancer + multiple app instances

**Development Environment:**
- **Docker Compose**: Local deployment of entire stack
- **Live Reload**: Air for automatic reloading on changes
- **Debug Mode**: Delve integration for debugging

---

## 8. Crosscutting Concepts

### 8.1 Security

**Authentication and Authorization:**
- **Delegated auth (psina)**: authentication is handled by the external psina service
  behind a Traefik `forwardAuth`. It validates the session/token and injects
  `X-User-Id`, `X-User-Email`, and `X-User-Roles` headers (ADR-004).
- **User provisioning**: `middleware.UserProvisioningInterceptor` reads those headers, lazily
  provisions the user, and binds roles to the request context (roles never persisted).
- **Whom the page shows**: browser tabs share one session, so a tab may still show the person
  before. The frontend sends that person's id as `X-Expected-User-Id`; when it is not the
  `X-User-Id` of the session, the call (a read too) is refused with `unauthenticated` before the
  user is provisioned. The header grants nothing, so the edge passes it as is. Without it (`eyectl`,
  MCP) nothing changes, and it is never forwarded to a sibling service.
- **Service identity (split deployment)**: sibling services call each other with
  `X-Service-Token` (`security.serviceToken`). `middleware.ForwardIdentityInterceptor` copies the
  caller's user, sync authority and spend labels onto the call, deleting any copy already on the
  request first; `ServiceIdentityInterceptor` admits a matching token and honours
  `X-Sync-Authority`, `X-Spend-Class` (traffic class, `internal/spend`) and `X-Spend-Caller`
  (who spends the plan) only alongside it. Without the spend headers the far side would meter a background
  sweep as an interactive `rpc:<method>` and spend the reserve held for people. A forwarded caller
  keeps its name across the hop instead of becoming the RPC it crossed. The edge strips
  `X-Service-Token`, `X-Sync-Authority`, `X-Spend-Class` and `X-Spend-Caller` from outside
  requests (`trust-strip` in `deploy/compose.yaml`). Empty token (the monolith) admits no service
  calls.
- **Cross-service calls**: `remotes: {domain: url}` sends a domain's calls to the process serving
  it (gRPC over h2c) instead of its in-process handler; the start is refused when a domain is both
  served and remote, or remote without a token. A cross-service interface is declared by its
  consumer as a subset of the generated Connect client: proto is the only contract.
  `cmd/eye/ports.go` makes the build fail when a port stops being such a subset.
- **Ownership enforcement**: every by-ID RPC loads the entity and requires the caller to be its
  owner or an admin (`middleware.EnsureOwner`), returning `NotFound` for foreign IDs so their
  existence isn't leaked. Holdings and ledger events inherit ownership through their account.
  `user_id` list overrides are admin-only. `TestRPCIsolation` classifies every RPC as personal,
  shared or administrative and calls it as a second user; an RPC without a class fails it.
- **Access to somebody else's portfolio** (ADR-015): `EnsureOwner` knows nothing of it. An RPC a
  guest may call asks a check of its own: `readablePortfolio` and `SharedAccount` in the portfolio
  service, `readableRule` and `editableRule` in automation, which asks the portfolio service as the
  caller. The answer goes through a `...ForGuest` function that leaves out account data, the
  portfolio's `data`, provider names and what a provider or a venue said. `guestRights` and `guestFields`
  beside `TestRPCIsolation` list what a viewer and an editor may call and which fields they see; an
  RPC that is not listed must refuse them, and a field that is not listed fails the test.
- **Admin-gated mutations**: sharing account credentials system-wide (`system_scopes`) requires the
  admin role and an explicit update mask. Choosing the unattended operator is admin-only. Every write to the asset catalogue is admin-only too —
  `UpdateAsset`, `DeleteAsset`, `MergeAssets`, `LinkAsset`, `UnlinkAsset`, `SetAssetVerdict`, `Add`/`DeleteAssetRiskFlag`,
  `DeleteAssetExternalRef` — because an asset is one row shared by every user who holds it, so an
  edit by one is an edit for all. Every direct price write is admin-only for the same reason
  (`CreatePrice`, `CreatePrices`, `DeletePrice`, `DeletePrices`): a price row values every holder.
  `FetchExternalPrices` also writes prices, but only what a provider reported, and only for the
  sync or an admin — including the sync a non-admin starts on their own account.
  Adding an asset row is gated the same way: `CreateAsset` is admin-only,
  and `FindOrCreateAsset` creates (or, in a dry run, plans to create) only for the in-process sync
  or an admin, so anyone else's manual import resolves existing rows only (rationale at `marketdata.mayCreateAsset`).
  The heuristic verdict on an existing row is re-scored and persisted only by the in-process
  sync (never in a dry run); everyone else, admins included, gets the stored verdict back, and
  the provider flags that feed the score or the verdict (`provider_spam`, `contract_verified`,
  `verdict_provider`, `provider_blacklisted`) are refused from
  any caller but the sync — a caller who heard nothing from a provider would otherwise judge the
  row for every holder (rationale at `marketdata.mayReportProviderFlags`).
  Spending the shared provider plan is gated the same way: `FetchExternalPrices` answers only the
  in-process price sweep, a sync pricing what it touched, and an admin; `ResetSweepSchedule` only
  an admin. A user's own prices come from syncing (rationale at
  `marketdata.mayFetchPrices`).
  The check lives in the handler (`requireAdmin`); the FE hiding a
  control is presentation, not enforcement. Per-asset RBAC is not built (Debt 5, §11.2).

**Data Protection:**
- **Encryption at Rest**: the credentials in `accounts.data` are encrypted with AES-256-GCM +
  per-record HKDF keys in the store layer (ADR-005); the master key
  (`EYE_SECURITY_MASTERKEY`) never reaches the DB or logs. An allowlist of identity keys
  (provider, addresses, chain, broker account id) is stored in the open — a dump shows which
  addresses and accounts an owner has, never what opens them (ADR-005, second layout).
- **Write-only secrets**: the API never returns credential values — only a `••••`+last4 mask.
- **Encryption in Transit**: TLS for all external connections (Traefik terminates public TLS).

### 8.2 Performance

**Caching:**
- **Price Data**: Caching current prices with TTL
- **Portfolio Calculations**: Caching portfolio calculations
- **Session Data**: planned with the Telegram bot (`greedy-eye-68z`); no such cache exists today

**Query Optimization:**
- **Database Indexing**: Indexes on foreign keys and timestamp fields
- **Connection Pooling**: Efficient use of database connections
- **Batch Operations**: Group operations for multiple records

### 8.3 Honesty of a computed number

A total that quietly omits what it could not compute is worse than no total: it looks like an
answer. Two mechanisms make omissions explicit, and both are deliberately *disclosures*, not
corrections:

| Omission | Mechanism | Where it shows |
|---|---|---|
| No price path for a holding | `ValuationCoverage` (ADR-008) | Embedded in the valuation response: counts plus the identified holdings, capped with a truncation flag |
| A quote with no market behind it | `UnpricedReason.THIN_MARKET` in the same block (ADR-009) | Same place as a missing quote, with the reason attached — the position is unknown, not worthless |
| Asset judged a scam or impersonation | `holdings.excluded`, derived from the asset verdict | Reported alongside the total; the position keeps syncing and stays visible in quarantine |
| A quote that outlived its market | `ValuationCoverage.stale_count` and `prices_as_of` | Same block; the position stays **in** the total and is named, because removing it would move the number on every provider outage |
| Every source asked, none ever answered | `UnpricedReason.NEVER_PRICED` + `asked_since`, read from `price_fetch_attempts` | Same block as a missing quote, separated from it: `NO_QUOTE` can still be our pipeline not having looked, this one has exhausted the sources it has |
| Priced, but in a currency we cannot convert from | `UnpricedReason.NO_CROSS_RATE` in the same block (ADR-010) | Same place, separated from a missing quote because it asks for opposite work: one exchange rate, not coverage for the asset. Collapsing the two hid 74 holdings for months |
| Two live assets claim one ticker on one market | `UnpricedReason.AMBIGUOUS_TICKER`, from the same predicate the sweep withholds by (ADR-006) | Same block, ranked above `NEVER_PRICED`: the silence is the symptom, the contest the cause, and quarantining the impostor is the fix |

Rules that follow from this:

- An absent quote and a zero valuation are **different statements**. Nothing may turn the first
  into the second
- A price and an amount go stale **independently**. `ValuationCoverage.amounts_as_of` carries the
  oldest confirmation time among the **synced** holdings counted, so an hourly re-price cannot
  present week-old quantities as a current total. `prices_as_of` is the same statement about the
  other axis: a quote can outlive its market — a delisted security keeps its last print forever
- **An age is only a symptom where something was responsible for refreshing it.** A hand-entered
  or imported amount has no sweep behind it, so it never enters `amounts_as_of`: one forgotten
  manual row would pin that date permanently and the field would stop reporting the sweep it
  exists to watch. Its own age is disclosed per row instead — `Holding.updated_at` beside
  `Holding.source`, where the owner can act on it. The field is unset when every counted holding
  was entered by hand, which `priced_count` tells apart from an empty result
- **Not every disclosure is a removal.** A thin market takes a position out of the total, because
  the price is not realisable; a stale quote leaves it in and labels it, because dropping it would
  take the position out on an outage and put it back on recovery, moving the total for reasons
  that have nothing to do with the market. Which of the two a defect calls for is a judgement
  about *why* the number is doubtful, not a default
- **`liquid` states reachability, not a date.** A wallet syncer reads one number per address and
  stamps the whole on-chain balance `liquid`, so a receipt token with a cooldown or an unbonding
  period — `stkAAVE` is the standing example — is counted liquid even where redeeming it takes
  days. Known limitation, and it applies to the whole-address readers (`alchemy`, `blockchair`,
  `esplora` for wallets; `binance`, `gateio` for exchanges), not to the adapters that partition a
  balance themselves (`subscan`, `cosmos`, `tzkt`, and the `tinvest` broker). A balance a source
  measures per pool is split, and only what the source calls spendable is stamped `liquid`
- **Report evidence, not verdicts.** Silence from every price source is consistent with a
  delisting, a halt, a ticker no provider carries and a chain gone dark. The system says what it
  observed — asked N sources since date D, none answered — and does not name a cause it did not
  witness. `NEVER_PRICED` is therefore a statement about the asking, and the reader draws the
  conclusion
- A new consumer of a valuation (heatmap, MCP, a future report) **embeds the existing coverage
  message** instead of growing its own coverage fields, and must reach the **same** conclusion for
  the same holding — a map reading `NO_QUOTE` beside a total reading `NEVER_PRICED` is the
  divergence sharing one message exists to rule out
- Filtering a position out of a sum without saying so is a bug, whatever the reason for filtering

**Freshness policy** (`internal/pricefresh`): a quote older than the threshold counts as stale.
The default is 48h — coarser than the hourly price sweep on purpose, because not every market
prints continuously: the CBR publishes one rate per business day and MOEX only during a session,
so an hour-scale threshold would report every rouble-denominated position as stale over a weekend.
The threshold is stored per user under the `valuation.v1` setting rather than compiled in, since
it depends on the sweep cadence and the markets an instance actually holds. It is applied to the
asset's **own** quote only, never to the cross rate — for the same reason the market-depth gate
is not: one stale FX row would otherwise date every position converted through it.

**Display currency** (same setting, `display_currency`): what a total is expressed in when the
request names no quote asset. It sits beside the threshold because it is the same kind of
statement — how this instance reports money — and it is *not* the base a pair is quoted against
(ADR-010). The two fields parse independently: a malformed duration must not revert a currency
somebody chose, since that would report one currency's number under another currency's name.

### 8.4 Data Management

**Data Model:**
- **Universal Asset Support**: Unified model for all asset types
- **Flexible Configuration**: JSON fields for rules and settings
- **Audit Trail**: Complete history of all operations

**Schema Management:**
- **Atlas Declarative**: Desired schema defined in `schema.hcl` (HCL format)
- **Versioned Migrations**: `migrations/` holds the ordered files every instance runs
  (`atlas migrate apply`), recorded in `atlas_schema_revisions`; `schema.hcl` is the
  authoring surface and `TestMigrationsMatchSchema` keeps the two in step
- **Backward Compatibility**: Support for backward compatibility
- **Data Integrity**: ACID transactions for critical operations

**Yield rates (`internal/service/marketdata/yields.go`):**
- A rate is not a price and a pool is not an asset: neither `assets`, `prices` nor a valuation
  reads or writes any of this
- `GetYieldRates` serves the publisher's answer from a 3 h in-memory cache, as `GetMacroRates`
  does. When a re-read fails it serves the last one, marked; after a restart the last recorded
  day stands in. A caller waits 5 seconds for a source and not to the end of its read, which goes on
  for the next caller; what is not known by then is named as not read yet. Only pools of which
  nothing is known are waited for to the end. `StopReads` ends such reads at shutdown
  A recorded pool the answer no longer names is shown as `not_found` for 7 days
- The publisher's list of protocols only tells staking pools from others, so its failure does not
  fail the read: the last list stands in, then the kinds on record, and what is still not known is
  named (`entity.YieldAnswer`, `unread_kinds`). So is a pool whose row was malformed
- **Pools and assets** (`yield_assets.go`): a pool names the asset it takes by contract or coin
  id, through `asset_external_refs` and the link the heatmap uses, never by ticker. A pool that
  takes several coins names none. The kind of an asset (plain, yield-bearing) is that of its own
  row and does not follow the link. On a chain where no wallet here has held the coin its contract
  is not bound; the contracts of six large stablecoins are listed in `entity.IssuedStablecoins`, as
  their issuers publish them, and there the asset is found by its coin id. Any other coin's pool
  finds no asset on such a chain. A TON address is compared in its raw form (`0:<hex>`).
  Which tokens already earn a pool's rate the publisher does not say; the large ones are listed
  in `entity.YieldTokens`, and any other asset is "not known", not "earns nothing"
- `yield_pool_snapshots` holds one row per pool and UTC day, because the publisher serves only
  today and a missed day cannot be recovered. The first row of a day stands, except that one
  without a coin price is replaced whole. Recorded are pools at or above `yields.minsizeusd`, and
  for 7 days those that fell below it, so money leaving a pool stays visible
- It has a table of its own rather than sharing one with daily market figures (capitalisation,
  dominance, policy rates). Those are one value per metric and day; a pool's columns belong
  together, and the set of pools changes daily. In a shared narrow table each pool would become
  several metrics with an invented name
- **Alerts** (`yield_alerts.go`, table `yield_alerts`) are made by the same job, right after it
  writes the day, and only then: a source that is down raises nothing. `GetYieldAlerts` serves
  them. Nothing is pushed anywhere; a client asks for what was raised since its last visit
  - An event is one row until it ends, kept so by a unique index on open rows. A pool absent from
    the day's record is not an outflow: its event waits, and after 7 days ends unmeasured
  - A rate jump compares the base rate with the mean of the base rates of the 30 days before, and
    is not judged until 25 of them are known. Both days that raise it must be on our own record,
    18 hours apart or more, since a pool's first row can be an evening one.
    For the mean, days before a pool was on it come from `yield_rate_history`
    The publisher's own 30-day mean is not used. It covers rewards, and those that ended before the
    record began are in it with nothing to tell, so the base rate looks fallen when nothing happened
  - `yield_rate_history` (`yield_history.go`) is what the publisher states of a pool's past days,
    read once per pool. It has a table of its own so that it cannot replace a row of our record;
    where a day is in both, the record is used. Every row names its source, and
    `yield_history_reads` holds the pools that are done and the attempts at the others, three at
    most and a day apart. The job looks for new pools every five minutes and makes one request in
    five seconds. A pool the publisher does not know is passed over; any other failure stops the job
    for an hour, doubling up to a day. The job pauses by itself (`ratelimit.WithOwnBackoff`), so its
    refusals do not freeze the budget it shares with the daily record
  - An outflow is not judged until a pool has 7 days on record. Each kind of pool has its measure:
    coins for staking, deposits for a pool that lends, else the size as stated. Only two days that
    have the same measure are compared; `measured` in the answer names it. A staking size that did
    not change since the day before was not refreshed and is not judged
  - An event that ends says why: back to ordinary, the pool gone, its rule turned off, or the pool
    now measured by something else, when the old event can be neither confirmed nor refuted
  - What could not be measured is reported as such with a reason, never as calm
- Treasuries, RUONIA, OFZ and corporate bonds come from the publishers already connected, each
  read and failing on its own. They are found on the price providers by interface
  (`BondYieldReader`, `BondTermReader`), so the credentials and the request budget are the same.
  They have no daily record: alerts are about pools
- Every signed-in user sees the same rates: the instance's own accounts are read first, the
  caller's only when those cannot answer. What an account holds never leaves
  the adapter
- A read that failed is not repeated for a minute, and while any read is under way the other
  callers get the last known value: a source that hangs holds one call at a time, not all of
  them. With no value known they wait for that read, in `GetYieldRates` 5 seconds at most. A failure counts for the user whose accounts
  were asked, so that one user's refused key does not keep the source from the rest: another user
  who waited beside it asks once in turn, unless it was a timeout (`readcache.go`, shared with
  `GetMacroRates`)
- A premium is measured in one currency only, and is absent rather than guessed when the term,
  the currency's base or the rate is not known. The term of a corporate bond is known only while
  the exchange confirms it: the broker does not mention every offer or an indexed nominal
- A median covers all pools of one kind at or above the size setting, whatever the request
  filters, so a mark describes the pool and not the page. Rates in different currencies are not
  comparable, and a currency the source does not settle is left empty

**Payout schedules (`internal/service/marketdata/payouts.go`, `internal/service/portfolio/payouts.go`):**
- A job of marketdata reads the dividends, coupons and offers of held shares, funds and bonds from
  T-Invest (`PayoutReader`, found on the price provider by interface) into `payout_schedules` and
  `payout_events`; `PortfolioService.GetUpcomingPayouts` reads them and asks no provider
- A schedule is keyed by the broker's id of the paper and not by our asset, so merging assets loses
  none. A read replaces all entries of the paper; a failed one leaves them and notes why. Each paper
  in the answer has the time of its read, and is stale after 7 days
- There is no RPC by asset: a schedule exists only for papers somebody on the instance holds, so one
  open to every user would let anyone find those papers by trying ids. It is not hidden altogether:
  who adds a paper to their own portfolio sees when its schedule was read, and an earlier time says
  that somebody holds or held it, though not who or how much. The access is that of the portfolio
  (`readablePortfolio`), or of the caller's total (`countedFor`)
- It is a plan. No sum reads these tables: not the income, a valuation or the runway. What was paid
  is what the ledger says. Repayments of a bond's nominal are not in the schedule
- What the source does not state is absent: an amount it gives as zero, a payment date. Whether tax
  is off is said only where it was checked (`docs/providers.md`). A dividend with no payment date stands at its record date and stays 50 days after it
- `amount_if_held` is today's quantity times the amount per paper. Who is paid is settled on the
  record date, so the answer says whether that day has passed; settlement is not modelled

**Testing:**
- **Testcontainers**: Ephemeral PostgreSQL for integration tests
- **Schema Apply**: Atlas CLI applies schema to test containers
- **Isolation**: Each test run gets clean database

### 8.5 Operational Concepts

**Monitoring and Alerting:**
- **Health Checks**: /health endpoint for all services
- **Metrics**: `internal/metrics` serves Prometheus metrics on a port of its own, off unless `metrics.listen` is set. A scrape reads memory only; numbers another package already counts are read from it. Dashboard and alert rules are in `deploy/monitoring/`, see `docs/monitoring.md`
- **Provider quota**: spend per credential persisted in `provider_usage`, reported on the sweep's own log line and as metrics
- **What counts as an attempt**: a miss is evidence about an ASSET, so only what a provider actually requested is recorded. The sweep selects per source but cannot know what a source covers, so each provider is handed the whole due list and reports the subset it asks for via `SelectiveProvider.Asked` (implemented by binance, coingecko, moex, tinvest, cbr). A transport-level failure records nothing at all: it is evidence about the source. Before this, MOEX carried 575 miss rows for crypto assets on dev and CBR 533, and 99.8% of the attempt log sat at the week-long back-off ceiling
- **Sweep schedule**: `price_fetch_attempts` holds the per-source back-off. A source that contributed nothing to a run is named with its reason in `FetchExternalPricesResponse.idle_sources` (an unattended sweep also logs it): `nothing_due` (nothing is stale for it), `all_deferred` (everything it could be asked about is backed off or unasked-deferred), `budget_exhausted` (its plan share for this interval is spent), `covered` (every due asset was left to another source's fresh traded quote), `contested` (every asset it could price carries a ticker another live asset also claims), `not_configured` (`source_ids` named it, but the caller has no such provider), `no_assets` (`asset_ids` named assets and none exists, so there was nothing to ask; the unknown ids are listed in `errors`), `unusable: <reason>` (configured, but its credential cannot carry work now, so it was skipped before selection; the reason is the one the source gave: its plan share spent, paused after repeated refusals, or the provider rejected this credential (HTTP 401)); a source one of whose keys priced part of the run before being refused is not idle, `unknown` (the schedule could not be read to explain an empty selection); `GetSweepSchedule` reports the same queue on demand. Before this, `fetched=0` meant both "everything is current" and "the whole catalogue is postponed", and telling them apart took a psql session on the host. The selection and the schedule read one predicate (`stalePricingWhere`): a source's population is what its `PriceBinding` admits by market, and for a source with no per-asset budget (CBR) only the symbols its single request covers; the schedule partitions that population into `due_now`, `deferred`, `never_attempted` and `unaskable`, so `due_now + never_attempted` is what the sweep would select before its budget. An asset the sweep selects and cannot ask about — no ref in the source's namespace (`Bound`), or no request the adapter can make (`Asked`) — is written to `price_unasked_deferrals`, not to `price_fetch_attempts`, and left out of that source's selection for a day; it is counted in `unaskable`. Without that it kept a NULL deadline and held the head of the queue on every sweep, counted as due and taking a budgeted source's limit. `ResetSweepSchedule` ends these deferrals along with the back-off
- **Error Tracking**: Structured logging with correlation IDs
- **SLA Monitoring**: Response time SLA tracking

**Logging:**
- **Structured Logging**: JSON format with logging levels
- **Request Tracing**: Unique IDs for request tracking
- **Security Events**: Logging of all authentication events
- **Configuration**: TEXT format for development, JSON for production
- **Log Levels**: DEBUG, INFO, WARN, ERROR, FATAL

**Configuration Management:**
- **Environment Variables**: All sensitive data via env vars
- **Config Files**: YAML format for non-sensitive settings
- **Money Precision**: Decimal amounts stored as `amount / 10^precision`
- **External APIs**: Encrypted API keys with rotation support

**Background Scheduler (`internal/scheduler`):**
- Single cron scheduler (robfig/cron/v3) inside the `eye` binary, gated by `scheduler.enabled`
- Consumers: periodic automation rules (`RuleSchedule.CronExpression` + `Timezone`), external
  price fetching (`scheduler.pricefetchcron`, hourly), the asset rescore pass that re-applies
  scam-filter verdicts to the catalogue (`scheduler.rescorecron`, daily —
  `internal/scheduler/rescore.go`), the balance sweep (`scheduler.balancesynccron`, offset
  half an hour from the price sweep so the two do not draw on one provider allowance in the same
  minute), the confirmation pass over rule executions waiting on a venue
  (`scheduler.confirmcron`, every five minutes; `internal/scheduler/confirm.go`), news
  ingestion (`scheduler.newscron`, every five minutes; `internal/scheduler/news.go`), wired only
  where analytics is served, the daily record of DeFi pools (`scheduler.yieldscron`, four
  times a day; `internal/scheduler/yields.go`), payout schedules (`scheduler.payoutscron`, four
  times a day, each paper once; `internal/scheduler/payouts.go`), and the reference catalogue
  (`scheduler.referencecron`, daily at 02:45; `internal/scheduler/reference.go`)
- **The reference catalogue** (`marketdata.SyncReferenceCatalogue`) gives each of the top 100
  coins of the market ranking a row on the global `crypto` market bound to its coin id, so the
  real coin holds its ticker before a look-alike token arrives with it. One request per run, and
  the ranking it reads becomes the stored snapshot. It runs with sync authority, so it passes the
  gate every other creation passes (`marketdata.mayCreateAsset`), and reads with the keys
  unattended work may use
  - It writes in two cases only: no row has the ticker (create and bind), or exactly one global
    row has it, carries no coin id, and every contract bound to it is listed as that coin
    (bind). The rest is reported and changes nothing: a ticker
    shared by two ranked coins, several global rows, a row bound to another coin, a row under a
    scam or impersonation verdict, a ticker of a currency row, a ticker the curated list gives
    to another coin, a row an admin removed a coin id from, and the contract reasons below
  - **Contracts are checked before a binding** (`contractCheck`, ADR-014 decision 6), because a
    binding prices the row for every holder and a ticker does not say which coin a token is. The
    contracts are the row's `onchain:<chain>` refs; a holding records its chain and no address.
    Each is looked up in the provider's cached contract catalogue, at most one download per run.
    `contract_of_other_coin`: one is listed as another coin. `contract_unlisted`: one is listed as
    none, or the row was created from a contract whose ref is gone. `contract_unchecked`: the
    catalogue did not answer, and the next run tries again. A row without contracts is adopted
  - A binding that exists is checked too. A contract of another coin on it is reported as
    `bound_with_contract_of_other_coin`, and the binding stays until an admin removes it
  - Each report is one warning (`reference catalogue: coin left to an admin`) with the symbol,
    the coin id, the reason and the asset ids; `merge_candidate` marks the pairs worth trying in
    `MergeAssets`. The run line counts `adopted`, `created`, `held`, `raced`, `conflicts` and
    `merge_candidates`
  - A second run changes nothing, and nothing is removed: a coin that left the top keeps its row
    and binding. The ranking is read before the first write, so a provider that does not answer
    changes nothing and the next run tries again
- **Reference prices** (`marketdata/reference_prices.go`, `scheduler.referencepriceperiod`, 1h):
  the sweep's `/coins/markets` request by id also names the ranking's coins, so one request prices
  the holdings and the reference rows and refreshes the snapshot the market map draws. It never
  sends a request for the ranking alone, nor a page more: past 250 ids the values are left as they
  are, with a warning. The daily job picks the coins; the sweep only refreshes them
  - When no ranking has ever been read, the sweep asks for one after its prices, so the holdings
    come first on a nearly spent plan. The ask is claimed in the row before it is sent: at most one
    an hour, across restarts and whatever the outcome (`readFirstRanking`)
  - A period is counted from fixed instants, so a restart does not start a new one
  - With the refresh off (`0`), or not due yet under a longer period, the sweep leaves out the rows
    only the ranking needs: bound to a ranked coin, not curated, held by nobody and nobody's
    display currency. If either cannot be read, nothing is left out. A rule on a ranked coin nobody holds is not seen here
- **The scheduler keys are lowercase on purpose.** Env vars produce lowercase koanf keys, so a
  camelCase default would shadow the override rather than be replaced by it (`cmd/eye/config.go`)
- **The balance sweep re-reads amounts, not prices.** Without it nothing refreshed quantities on
  a schedule while the hourly price sweep kept re-pricing them, so a total moved every hour and
  stayed wrong — prod 2026-08-02 carried holdings whose `updated_at` was a week old. A number
  that moves is read as a number that is current
  - Selection is staleness-driven, not a flat pass: `ListStaleSyncTargets` returns syncable
    accounts whose newest holding is older than `scheduler.balancemaxage` (12h default), stalest
    first, capped by `scheduler.balanceaccountspersweep` (2). Freshness comes from the holdings
    themselves, so it cannot claim a sync that never landed, and an account with no holdings sorts
    first. The cron interval is not the refresh rate — it is how often the system gets a chance
    to catch up, and what one fire does not reach stays due
  - **Which accounts are eligible is a second gate, and it is not the dispatch.** `SyncAccount`
    syncs wallet, exchange and broker; the sweep selects wallet and exchange always, manual never,
    and broker **only once it holds positions** — the reasoning is on `sweepableAccounts`
    (`internal/store/postgres/portfolio.go`), which is the one place it is acted on. Both sweep
    queries share that constant because admitting a type used to mean editing two predicates that
    have to agree
  - **Staleness-first ordering needs a pair, and that pair is a stand-down.** Selection measures
    staleness by the last *success*, so a sync that writes nothing leaves the account the stalest
    again next hour, and the hour after: four EVM accounts on a lapsed credential held both slots
    of every fire from 31.08 to 03.09 while TON, Solana, Cosmos and the Substrate wallets went two
    days without a turn — each of which then synced in under a second when asked by hand. The
    price path has had this pair since its back-off table; balances now have
    `account_sync_attempts`.
  - **The trigger is "no fresher", not "failed", and the difference is the whole defect.** That
    outage returned `200` with the `401` inside the response body: the sweep counted those runs as
    synced and logged "account synced with errors", so a failure-based rule would have watched the
    starvation for two days without ever calling it failure. An **empty wallet is not a miss** —
    it writes nothing either, and that is a true answer about an account holding nothing, so
    silence only counts against an account that also complained. A **partial** sync is not a miss:
    some chains answered, the account *is* fresher, and the per-item errors are disclosure rather
    than failure. An any-error rule would instead punish a healthy wallet for one token whose
    decimals a provider did not report, and every EVM address has some.
  - The wait doubles per consecutive miss to a **24h** cap, and the number is not the price path's
    week on purpose: an amount cannot be recalculated afterwards the way a price can, so a broken
    account has to be re-offered often enough that a repair is noticed without anyone watching. At
    the cap a permanently dead account costs one of 48 daily slots — 2%, the price of finding out
    it came back. The first successful sync clears the deferral outright.
  - The cap is the provider budget: one heavy multi-chain sync costs far more than one price call,
    and both sweeps draw on the same per-credential allowance (ADR-011). The job runs
    in the background rate-limit class, so it yields the tail of a metered plan to whoever presses
    Sync
  - Each account syncs **under its own owner's identity**. Ownership is attributed, not bypassed:
    `SyncAccount` resolves wallet syncers and exchange credentials per user, so a user-agnostic
    sweep would reach only what an admin shared system-wide
  - Every run reports itself — accounts **stale**, **picked** and **deferred** as three separate
    numbers, plus synced, failed, skipped, partial, holdings written and zeroed. Every picked
    account is in exactly one of synced, failed and skipped (partial is a subset of synced);
    skipped is an account picked and then not synced because another sync held its claim or its
    owner disabled it in between. Nobody reads a scheduled
    job's return value, so a silent failure would be indistinguishable from an account that was
    not due. Stale and picked were one number called "due" that reported the *limit*: "due 2" with
    twelve accounts stale is what let the starvation above read like a healthy sweep with little
    to do. Deferred joined them later for the mirror-image reason: an account standing down is
    excluded from both the selection and the stale count, so a queue made entirely of broken
    accounts reported itself as "stale 0, picked 0"
  - **The unit of the run line is the account, and the reason names the part.** The sweep queues,
    budgets and stands down accounts, so an account is the only thing the line can promise
    anything about — but the thing that goes dark alone is a *chain*: Hydration answered 404 for
    sixteen days inside an account whose other four chains kept it looking fresh. So a chain is never a second unit; it is named in the reason, and a
    partial note carries **every** complaint rather than the first, because one dead chain out of five and
    two dead chains out of five must not read alike. One vocabulary for every named account —
    `state` (`failed` / `no_fresher` / `partial` / `not_reached` / `standing_down`), `reasons`, and
    `until` where there is a deadline — emitted from `LogSweepReport` alone, so the two halves of a
    run cannot describe themselves two different ways
  - **A chain keeps a run, not a schedule.** The complaint says what a chain answered this hour;
    only its history says whether that is a hiccup or the three-hundredth hour of the same refusal.
    A syncer that loses a whole chain returns `entity.ChainError`, and every wallet sync writes its
    verdict to `account_chain_failures`: a chain that failed extends its run (count, `failing_since`,
    last error), and a chain with positive evidence of answering — named in the account's chain list,
    returning a balance, or reported as answered by a syncer whose sweep is a fixed list
    (`entity.AnsweringWalletSyncer`: Subscan, Cosmos) — has its run ended. The third is the only
    evidence an address holding nothing on the chain can give; without it, Hydration's 404 run stayed
    on two prod accounts after the chain recovered empty. A chain the sync did not ask about keeps its
    run: EVM auto-discovery can quietly fall back to one chain, so those syncers do not report, and
    silence from a chain nobody asked is not an answer. A partial or no-fresher note leads with "hydration has failed 384 syncs in a row
    since …" for a run past its first failure that this very sync extended, at most two named and
    the rest counted, so a run that froze does not repeat forever and runs cannot crowd out the
    complaints.
    Deliberately not a failure of one *item* on a live chain — a token with no decimals would
    otherwise make every junk airdrop read as an outage — and deliberately not a schedule: nothing
    stands a chain down, because the account is what the sweep queues
- The price sweep is budgeted, not exhaustive: it asks each source only for assets whose next attempt is due (`price_fetch_attempts`), oldest first, capped by the share of the credential's remaining plan allowance that one interval affords. Assets that share one request are outside that cap (`BudgetExemptSet`): CoinGecko's curated symbols and every `crypto` row bound to a coin id. They are priced even when the share is zero, up to the 250 ids one request carries; past that held coins go first, then curated ones, then the rest, and what is left waits for the next sweep (`firstInLine`). Naming `asset_ids` on the RPC makes it a deliberate reconciliation and bypasses both the freshness check and the per-sweep share — when a person is waiting. Background work that names assets is not that: the balance sweep pricing what each sync touched only **narrows** the sweep's own selection to those assets (due only, within the share, never from a provider that reports itself unusable), and what it leaves is counted per source in `FetchExternalPricesResponse.deferred_assets` for the next sweep. Before this the post-sync path spent 77% of prod's CoinGecko plan in October 2026, outside the planner and out of the very remainder the planned sweep is sized from. Which of the two a call is — and who is spending — travels in the context through `internal/spend`, read by the services and by the rate limiter alike; it lives outside `internal/adapter` because service code imports no adapter
- Active rule schedules are fully reloaded every minute — rule CRUD needs no hooks, mutations take effect within a minute
- Missed fires during downtime are **skipped, never caught up**: executing a stale trade plan is worse than skipping it
- Rule jobs call `ExecuteRule` in-process on behalf of the rule owner, so executions are recorded identically to the RPC path
- Single-instance only: on multi-instance deployments enable the scheduler on exactly one node via config; `pg_try_advisory_lock`-based leader election is a future option if needed

### 8.6 Service boundaries

Reference for ADR-013: who owns each table and each job, and where the wiring still
shares state inside one process. The decision lives in the ADR; this section is the map and is
edited without editing the ADR. Measured on 2026-12-23.

**Table ownership.** `schema.hcl` declares 34 tables, all in `public` (`schema.hcl:1`):
`grep -c '^table' schema.hcl` prints 34. Each but the four yield tables of marketdata, not mapped
yet, is placed below under the schema its domain would
get. "Store" is the type in `internal/store/postgres` whose SQL reads or writes the table,
found by grepping each store file for `FROM`/`JOIN`/`INSERT INTO`/`UPDATE`/`DELETE FROM` on the
table name.

| Schema (domain) | Table | Store that writes it | Store that also reads or writes it |
| --- | --- | --- | --- |
| `md` (marketdata) | `assets` | `MarketDataStore` | **`AutomationStore` reads it** on a rule write (`lockRulesAndCheckAssets`); **`PortfolioStore` reads it** for payouts (`payouts.go`) and for `ListHoldings` by canonical asset |
| `md` | `asset_external_refs` | `MarketDataStore` | **`PortfolioStore` reads it** to find the schedule of an asset (`payouts.go`) |
| `md` | `payout_schedules`, `payout_events` | `MarketDataStore` (`payouts.go`) | **`PortfolioStore` reads them** for `GetUpcomingPayouts` |
| `md` | `asset_risk_flags` | `MarketDataStore` | — |
| `md` | `prices` | `MarketDataStore` | — |
| `md` | `price_fetch_attempts` | `MarketDataStore` | — |
| `md` | `price_unasked_deferrals` | `MarketDataStore` | — |
| `md` | `market_ranking_snapshots` | `MarketDataStore` (`market_snapshot.go`) | **analytics reads and writes it** through the same store (`WithMarketSnapshots`) |
| `pf` (portfolio) | `accounts` | `PortfolioStore` | in-process readers of `accounts.data`, see edges below |
| `pf` | `portfolios` | `PortfolioStore` | — |
| `pf` | `holdings` | `PortfolioStore` | **`MarketDataStore.MergeAssets` writes it** (`asset_merge.go:270`); `MarketDataStore` reads it for the papers whose payouts are due (`payouts.go`) and for merge candidates (`asset_candidates.go`) |
| `pf` | `ledger_events` | `PortfolioStore` (`ledger.go`) | **`MarketDataStore.MergeAssets` writes it** (`asset_merge.go:272`, `payer_asset_id`); its expense classification (`counterparty`, `expense_kind`, `category_id`) is `PortfolioStore`'s alone |
| `pf` | `ledger_legs` | `PortfolioStore` (`ledger.go`) | **`MarketDataStore.MergeAssets` writes it** (`asset_merge.go:271`) |
| `pf` | `ledger_cursors` | `PortfolioStore` (`ledger.go`) | — |
| `pf` | `ledger_skipped_outflows` | `PortfolioStore` (`ledger.go`) | — |
| `pf` | `expense_categories` | `PortfolioStore` (`expense.go`) | — |
| `pf` | `planned_expenses` | `PortfolioStore` (`planned_expense.go`) | **`MarketDataStore.MergeAssets` writes it** (`currency_asset_id`) |
| `pf` | `portfolio_access` | `PortfolioStore` | — |
| `pf` | `account_sync_attempts` | `PortfolioStore` | — |
| `pf` | `account_sync_claims` | `PortfolioStore` | — |
| `pf` | `account_chain_failures` | `PortfolioStore` | — |
| `pf` | `unattended_operator` | `PortfolioStore` | read by the credentials resolver of every process |
| `pf` | `provider_usage` (interim) | `ProviderUsageStore`, through `ratelimit.Registry` | every process that builds a registry (`main.go:119`) |
| `auto` (automation) | `rules` | `AutomationStore` | **`MarketDataStore.MergeAssets` rewrites it** (`asset_merge.go:302`) |
| `auto` | `rule_executions` | `AutomationStore` | — |
| `usr` (settings) | `users` | `UserStore` | written from every service by `UserProvisioningInterceptor` (`main.go:183`) |
| `usr` | `user_settings` | `SettingsStore` | marketdata reads display currencies through the same store |
| `an` (analytics) | `sources` | `NewsStore` | — |
| `an` | `documents` | `NewsStore` | — |

9 + 15 + 2 + 2 + 2 = 30. The SQL of a store touches its own domain's tables, except where the last
column names it (`ledger.go` reads `accounts`, which is portfolio's too). `provider_usage` sits
with portfolio only until the credentials boundary is decided (ADR-013, decision 3).

**Foreign keys across schemas.** `schema.hcl` has 39 foreign keys. Under the map above, 14 cross a
schema: `accounts → users`, `unattended_operator → users`, `portfolios → users`, `portfolio_access → users`, `holdings → assets`, `ledger_legs → assets`,
`ledger_events → assets` (the paying asset of an income event),
`expense_categories → users`, `planned_expenses → users`, `planned_expenses → assets`, `rules → users`, `rules → portfolios`, `rule_executions → users`,
`rule_executions → portfolios`.
`user_settings → users` stays inside `usr`; `ledger_events → expense_categories` and
`planned_expenses → expense_categories` stay inside `pf`.

**Background work.** The scheduler registers its jobs in `internal/scheduler/scheduler.go`
(`Start`), and `cmd/eye/main.go:281-291` hands it handlers directly.

| Job | Caller label | Calls | Owner | Registered today |
| --- | --- | --- | --- | --- |
| Price sweep | `job:price_sweep` | marketdata handler | marketdata | in every process with `scheduler.enabled` |
| Catalogue rescore | `job:rescore` | marketdata handler | marketdata | in every process with `scheduler.enabled` |
| Reference catalogue | `job:reference` | marketdata handler | marketdata | in every process with `scheduler.enabled` |
| Payout schedules | `job:payouts` | marketdata handler | marketdata | in every process with `scheduler.enabled` |
| Rule reload and rule runs | — | automation store and handler | automation | in every process with `scheduler.enabled` |
| Confirm waiting executions | — | automation handler | automation | in every process with `scheduler.enabled` |
| Balance sweep | `job:balance_sync` | portfolio handler | portfolio | only where portfolio is served (`main.go:255`) |
| News ingest | `job:news` | analytics handler | analytics | only where analytics is served (`main.go:265`) |
| Rekey of `accounts.data` | — | portfolio store (`rekey.go:84`) | portfolio | in every process with a master key (`main.go:145`); an advisory lock keeps one pass at a time |

**Where the wiring shares in-process state.** Each edge below works in one process and has no
remote form; `remotes:` does not change it (`cmd/eye/remotes.go:68-70` lists the first three).

| Edge | Where | What breaks when the domains run apart |
| --- | --- | --- |
| One pool, one DSN for every store | `main.go:79` | no per-domain role can be applied |
| Credentials resolver reads `accounts.data` through the portfolio store | `main.go:152`; read outside portfolio by marketdata (`main.go:192-193`) and analytics (`main.go:263`) | marketdata and analytics need SELECT on `pf.accounts` to reach provider keys |
| Users written by every service | `main.go:183` | every role needs INSERT on `usr.users` |
| Scheduler holds marketdata and automation handlers | `main.go:281-291` | jobs run once per process |
| Reference prices read users' display currencies from the settings store | `main.go`, `WithReferencePrices` | marketdata needs SELECT on `usr.user_settings` |
| Market map draws marketdata's ranking snapshot from the store | `main.go`, `WithMarketSnapshots` | analytics needs SELECT, INSERT and UPDATE on `md.market_ranking_snapshots`; a process without the scheduler reads the source itself when the row is over 30 minutes old |
| One rate-limit registry per process | `main.go:119` | N processes on one key keep N budgets |
| Portfolio reports price-source health from its own registry | `main.go:229` | health shows portfolio's spend, not marketdata's |
| Asset merge writes three domains in one transaction | `asset_merge.go:241-264` | `eye_md` cannot update `holdings`, `ledger_legs`, `ledger_events`, `planned_expenses`, `rules` |
| Payout schedules are read across domains in SQL, a known exception | `payouts.go` in `internal/store/postgres` | portfolio needs SELECT on `md.assets`, `md.asset_external_refs`, `md.payout_schedules` and `md.payout_events`, marketdata on `pf.holdings`; or a marketdata RPC closed to users serves them |
| Rekey runs wherever the master key is | `main.go:145` | any process may rewrite `pf.accounts` |

The edge `marketdata → portfolio` for holding provenance has a remote form
(`holdingProvenance`, `remotes.go`) and is not in this list.

**What a call carries over a hop.** Identity, sync authority and spend labels, as §8.1 and
ADR-011 describe. The trust boundary is the network: sibling ports are not published past the
edge, and the edge strips the trusted headers from outside requests (`trust-strip`).

**Reading another domain's data.** Through the consumer's port over the generated client
(§8.1, `cmd/eye/ports.go`), gathered before the decision, one request per set: a loop of RPCs
per item is not a read path (`GetPrices` replaced the per-holding `GetLatestPrice` loop).

---

## 9. Architecture Decisions

### ADR-001: Modular Monolith vs Microservices
- **Status**: accepted. It never said what the "transition capability" requires or what checks
  it; ADR-013 (accepted 2026-11-28) does
- **Context**: Choice between microservice architecture and monolith for MVP
- **Decision**: Modular monolith with microservices transition capability
- **Consequences**:
  - ➕ Fast MVP development, deployment simplicity
  - ➕ Clear service boundaries through gRPC interfaces
  - ➖ Need for caution when changing shared components

### ADR-002: Connect-RPC over h2c instead of gRPC-Gateway
- **Status**: accepted (supersedes original gRPC + gRPC-Gateway decision)
- **Context**: Original plan used gRPC internally + gRPC-Gateway for HTTP. Connect-RPC handles both natively.
- **Decision**: Connect-RPC with h2c transport. Single server accepts both Connect (JSON/protobuf) and gRPC clients.
- **Consequences**:
  - ➕ No separate gateway process, single port, simpler deployment
  - ➕ Browser-friendly Connect protocol without grpc-web proxy
  - ➕ Type safety via generated code, same proto definitions
  - ➖ Requires h2c-aware reverse proxy (Traefik `server.scheme=h2c`)

### ADR-003: 3-service domain API instead of 8 services
- **Status**: accepted; the three-service decision is historical, the API now has five services (see Decision)
- **Context**: Initial design had 8 gRPC services (Storage, User, Asset, Portfolio, Price, Rule,
  Auth, Messenger). This caused excessive indirection and coupling.
- **Decision**: Consolidate into 3 domain services: MarketDataService (assets + prices),
  PortfolioService (portfolios, accounts, holdings, ledger), AutomationService (rules + executions).
  A fourth, AnalyticsService, was added later (2026-07) for derived read-only views; it owned no
  store, which is what kept it a separate service rather than a fourth data owner. News
  (2026-11) gave it one — `sources` and `documents` — and it stays in analytics until a second
  RPC family on documents appears, at which point it moves to its own service. A fifth,
  SettingsService (2026-08), stores per-user preferences; it is not a domain service — it exists
  because a dashboard layout must follow the user across devices, and putting that in one of the
  three would give a domain a table that has nothing to do with it.
- **Consequences**:
  - ➕ Simpler handler structure, fewer inter-service calls
  - ➕ Each service owns its store directly (no StorageService middleman)
  - ➖ Larger individual service surface area
  - ➖ Cross-domain operations (e.g. calculate portfolio value using prices) require service-to-service calls in the future

### ADR-004: User management delegated to external service (psina)
- **Status**: accepted
- **Context**: Managing users, auth, and sessions is significant scope separate from portfolio domain.
- **Decision**: Delegate user management and authentication to external `psina` service.
  Greedy Eye stores user references (user_id) but does not manage user lifecycle.
- **Consequences**:
  - ➕ Greedy Eye stays focused on financial domain
  - ➕ Auth reused across multiple services
  - ➖ Dependency on external service availability

### ADR-005: Application-level encryption for accounts.data
- **Status**: accepted
- **Context**: Provider credentials (API keys/secrets) move from env config into `accounts.data`
  (jsonb). A database dump must not leak them. Nothing queries `data` content via SQL — the store
  reads/writes the map only as a whole.
- **Decision**: AES-256-GCM in the Go store layer (not pgcrypto). The whole JSON-serialized map is
  encrypted as one blob and stored as `{"enc": "v1:<base64(nonce || ciphertext)>"}` — the column
  stays jsonb, no migration. Per-record keys via HKDF-SHA256 from a 32-byte master key
  (`EYE_SECURITY_MASTERKEY`, base64), `info` = account ID, so ciphertext is bound to its row.
  Read path: a map with the single `enc` key is decrypted; any other shape is a legacy plaintext
  row, returned as is and re-encrypted on its next update. Empty key = plaintext mode with a
  startup warning (dev); production must set the key.

  **Rotation** (added later; the original decision left it as a follow-up).
  `EYE_SECURITY_MASTERKEY` is a comma-separated **list**: the first key is current and the only
  one written with, the rest are accepted on read. Rotating is prepending a key; without that,
  changing the key makes every row unreadable at once, and because the store fails the entire
  account row on a decryption error, that takes wallet addresses down with the credentials.

  With more than one key configured, startup launches a background **rekey job** that re-seals
  every row under the current key (the same pass that converges the legacy plaintext rows), then
  re-reads every row with the current key **alone** and only then reports that the tail can be
  dropped. The verification is not decoration: an earlier version of the pass skipped rows whose
  data was empty as "nothing to seal" and left an encrypted `{}` under the retired key while
  reporting success. A Postgres advisory lock keeps the pass to one instance. Procedure in
  `docs/development.md`.

  A row that cannot be read fails a read **by id**, and only that. Every list (the owner's
  account list, the sweep's selection, the capability listings the credential resolver runs)
  leaves it out with one log line naming the account id and the failure class (`no_key`,
  `undecryptable`, `key_conflict`, `corrupt`), never its content, and `GetAccountHealth` reports
  it to its owner as `UNREADABLE`. One such row used to fail those queries whole: the sweep
  stopped for every user and no price provider resolved for anyone. Broker discovery and secret
  rotation are the exception: they decide by what the list shows, so an unreadable broker account
  stops them for its owner rather than read as absent (a duplicate account, a copy left on the
  revoked secret). An outflow classification or manual-import commit also refuses while any of
  the owner's accounts cannot be read, because the missing addresses would let a transfer to
  that account be recorded as spending; the list and dry-run plans return warnings instead.

  **Rejected**: re-encrypting lazily when a row is read under a stale key. It never converges —
  a row nobody reads is a row nobody rewrites — so it could not answer the only question an
  operator has ("is the old key still load bearing?"), and it turns every list into a burst of
  writes that a read-only replica cannot serve.
- **Consequences**:
  - ➕ Key never reaches the DB process, SQL statements, or server logs; unit-testable
  - ➕ No schema migration; legacy rows stay readable; format versioned (`v1:`) for rotation
  - ➕ Encrypted values can't be swapped between rows (fails GCM authentication)
  - ➕ A key is retired without downtime and without an operator remembering a command; the pass
    is idempotent and resumable, and it verifies its own completion
  - ➖ Wallet addresses no longer visible in raw SQL
  - ➖ Losing the master key still loses all encrypted `accounts.data`: the list covers a planned
    rotation, not a lost key
  - ➖ Every deploy during a rotation rewrites every credential row, and the outcome lives in
    logs and Sentry rather than in a command's exit code
  - ➖ Dropping the tail stays a manual step nothing enforces — an operator who never removes it
    keeps the retired key load bearing forever
  - ➖ Rolling back to a binary without the new key after a partial pass fails to read the rows
    already re-sealed
- **Rejected**: pgcrypto (key surfaces in `pg_stat_statements`/server logs, PG-coupled);
  per-field encryption (needs a secret-field classification, mixed-plaintext states);
  single static key without HKDF (swappable ciphertexts, shared nonce space)


  **Second layout: identity in the open, secrets sealed.**
  The whole-map seal made `accounts.data` opaque to SQL, and that turned out to cost more than
  raw-SQL convenience: no index could hold an invariant over what an account IS. Broker discovery
  decides what to create by what it failed to find, so two overlapping syncs of one token each
  created an account for the same broker account — the same positions twice in every total —
  and the only guard was an in-memory snapshot.

  Rows are now written as `{"provider": …, "broker_account_id": …, "sealed": "v1:<secrets>"}`:
  an explicit **allowlist** of identity keys (`openDataKeys` in
  `internal/store/postgres/portfolio.go`) sits in plain jsonb, everything else is sealed under
  `sealed`. The `v1:` inside is the cipher envelope's version; the layout is told by the key.
  `sealed` is written even when there is nothing to seal, so a row's layout is one predicate
  (`data ? 'sealed'` holding an envelope — a legacy row whose owner once used the name is not
  converged). The unique index `account_broker_identity` over
  `(user_id, provider, broker_account_id)` then holds what the snapshot could not, for every
  write path; the sync that loses the race syncs the winner's row.

  - Allowlist, not the name-based `isSecretKey` the API masks with: for display a misclassified
    key costs a visible value, for storage it costs a credential in every dump. An unknown key —
    a new provider's `passphrase` — lands sealed. `base_url` is sealed too: an endpoint is not
    identity, and a URL can carry userinfo.
  - AAD stays the account ID only. Binding the open keys would make a hand edit of `base_url` in
    SQL fail the whole row; someone who can write the table can create accounts anyway.
  - `enc` and `sealed` are reserved: a user-supplied value under either would be taken for
    ciphertext on the next read and fail the row.
  - The rekey job converges the layout as well as the key: it runs whenever a row is not in the
    second layout, not only when stale keys are configured, and its write is conditional on the
    row still holding what it read — an account updated mid-pass (a token rotation reaching its
    copies) keeps the update. A row it can open but not write back — a key now reserved, or a
    duplicate broker account from before the index — is left in place and named by id at ERROR;
    the rest of the table still converges, and the completion line is withheld.
  - ➖ A database dump now shows every wallet address and broker account number an owner has.
    The credentials stay sealed; the map of holdings does not.
  - ➖ **No rollback** to a binary before this layout: it reads a second-layout row as legacy
    plaintext and silently loses every secret in it. Restore from backup instead.
  - ➖ Rows still sealed whole are outside the index until the pass reaches them. Not a gap:
    they are visible to discovery through decryption; the race is between two new inserts.

### ADR-006: Composite asset identity (symbol, market, type)
- **Status**: accepted
- **Context**: `assets` had `UNIQUE(symbol)`, which physically blocks multi-market coverage:
  AAPL on NASDAQ vs an AAPL token, SBER on MOEX, same ticker with different semantics per venue.
  Manual/broker import and non-crypto assets are blocked on this.
- **Decision**: Identity is the composite `UNIQUE(symbol, market, type)`. `market` is the
  listing market/venue — `crypto` is a single global market for all crypto assets — **not** the
  price source: mapping to provider-native identifiers lives in
  `asset_external_refs(asset_id, source, ref)` — one asset has refs in many sources, so it is not
  an asset column. `source` namespaces the ref (`onchain:<chain>` for a contract or mint,
  `coingecko`/`cmc` for a provider id, broker id spaces later) and `UNIQUE(source, ref)` makes the
  same address on two chains two distinct identities. `quote` holds
  the quote currency where applicable. On create, `market` defaults by type
  (cryptocurrency → `crypto`, forex → `forex`) and is required for exchange-listed types.
  Symbol-only lookups (`GetAssetBySymbol`) return the unique match or fail with
  InvalidArgument when the symbol exists on several markets — no silent picking.

  **Type is a classification, not identity**, although it sits in the key. It is corrected as
  understanding improves, and with the type in the key every correction minted a neighbour
  instead of updating the row — Binance's USDT, forex then cryptocurrency, became two rows on
  dev and dropped that source's batches for two months. So a creation path
  (`FindOrCreateAsset`, `GetOrCreateAssetBySymbol`) that misses the exact identity looks the
  symbol up under any type before it mints, and takes the row it finds **with its own type**:
  - on an explicit venue (`moex`, `nasdaq`, a contract market) it compares `(symbol, market)`,
    so `X@moex` and `X@spbex` stay two assets;
  - when the market is the type's own global venue (`crypto` for cryptocurrency, `forex` for
    forex) it searches `crypto` and `forex` together (`entity.SymbolNamespace`): a quote
    currency declared under the other type would otherwise land on the other market and miss;
  - several candidates resolve to the oldest, never to an error, because one failed base drops
    a provider's whole batch; a warning with both types and every candidate id is logged on any
    mismatch;
  - a request carrying a contract does not adopt a forex row: binding an address to a fiat
    currency would price the token as that currency.

  Correcting a type is `UpdateAsset` (admin), which changes the row in place and refuses a
  collision. The row's type is never changed by a creation path, and `type` stays in
  `UNIQUE` — the guard needs no migration.
- **Consequences**:
  - ➕ Multi-market catalog possible (stocks, bonds, funds) without symbol collisions
  - ➕ One asset row per crypto asset regardless of price provider (no BTC duplication)
  - ➕ Existing rows backfilled via column default `'crypto'`; no data migration needed
  - ➖ Symbol-only lookups become ambiguous once a ticker exists on two markets; callers
    must then resolve by ID or market
  - ➖ That backfill put USD on `crypto` and kept `market` out of quote-currency resolution
    for the six weeks this ADR stood (ADR-010). Resolution now asks the full composite first;
    the twin itself came from the type, which the creation guard above covers
  - ➖ The guard treats one symbol in `crypto` and `forex` as one asset. An instance that
    already holds a symbol on both markets has the older row answer for both, so check before
    deploying it (expect 0 rows):

    ```sql
    SELECT symbol, array_agg(market || '/' || type ORDER BY created_at) FROM assets
    WHERE market IN ('crypto', 'forex') GROUP BY symbol HAVING count(DISTINCT market) > 1;
    ```
- **Rejected**: market = price source (duplicates every asset per provider, fragments
  holdings); an `external_ref` column on `assets` (one asset maps to many provider IDs —
  1:N belongs in a mapping table, and a 1:1 column would die on the second source);
  prefixing symbol with venue in one field (loses clean symbol for search/display)
- **Status of the ref table**: landed, one rung of the ladder. Sync binds
  `("onchain:<chain>", address)` automatically with `origin=auto`, and a wrong binding can be
  removed (`DeleteAssetExternalRef`) — a contract bound before the identity rule existed still
  routes every sync to whatever it was bound to, so the binding has to be visible and removable.
  An admin naming a ref through `FindOrCreateAsset` (without sync authority) writes
  `origin=manual`; the daily catalogue pass and the reference job write CoinGecko ids with
  `origin=seed` (ADR-014). What is **not** built: there is no RPC to bind a ref, and nothing reads `origin` beyond
  showing it. A manual binding survives auto-discovery only because binding is
  insert-only (an existing `(source, ref)` is never replaced, whatever its origin);
  deleting a ref and merging assets treat every origin alike. The source that was expected to
  force the ladder has meanwhile landed without it (T-Invest, 2026-08-10), so the gap is now
  carried by a live provider rather than anticipated
- **Price binding**: a price lands only on an asset bound to an instrument the
  source lists, and the handler enforces it rather than each adapter. `PriceProvider.Binding()`
  is required, so an adapter that has not declared one does not compile. Two kinds: where the
  market is the listing (`moex`, `forex`, CoinGecko's coin ids on `crypto`, contract
  markets) the market admits the asset; where a ticker is only a claim (Binance and T-Invest),
  the asset is priced only once discovery has bound it in the source's ref namespace. The row is
  everybody's, so discovery asks with the instance's keys, as a contract is confirmed (§5), while
  prices go by the caller's: a source only a user's own key serves binds nothing new, and the
  fetch's `errors` say so, as they do when every key of the instance is refused. When two
  live assets claim one ticker on one market, every claimant except the **incumbent** — the
  oldest one ever priced — is **contested** and withheld from every source, bound or not. The
  incumbent keeps its price because the catalogue is shared: a
  newcomer must not be able to silence a price other holders depend on, and a contested asset is
  never asked, so it cannot grow into an incumbent. The contest is judged against the catalogue,
  not the sweep's batch, because a batch lets arrival order decide who owns a listing. A
  contested claimant is disclosed as `AMBIGUOUS_TICKER`; quarantining the impostor settles it.
  Because incumbency rests on price rows, writing or deleting a price over RPC is admin-only.
  Known limits: a twin minted between the contest check and discovery in one sweep can still be
  bound in that sweep. A row is a claimant, and a ticker nobody has priced has no incumbent, so a
  row minted ahead of the real one would keep it contested; only the in-process sync or an admin
  may add a row over RPC — the price fetch adds a source's base currency from the adapter's own
  constant, never the caller's (rationale at `marketdata.mayCreateAsset`).
  A ref is identity for every holder and `Bound` prices by it, so `FindOrCreateAsset` binds one only for the in-process
  sync or an admin (rationale at `marketdata.mayBindRef`). A split deployment
  will need a service identity in place of the in-process mark

### ADR-007: The scam verdict belongs to the asset; exclusion is derived
- **Status**: accepted
- **Context**: A synced catalogue fills with phishing tokens (`VISIT [AAVE-SR.XYZ] AND CLAIM…`,
  `UNILP.NET` with an invisible U+2063 in the ticker) and with lookalikes of real tickers. The
  interim behaviour was per-adapter dropping: Moralis `possible_spam` and Solana `isJunk` made
  positions vanish during sync. A vanished balance is indistinguishable from a balance that was
  never there, and the rule was unexplainable and unfixable by the user.
- **Decision**: One scorer (`internal/scamfilter`) produces a verdict stored **on the asset**
  (`identity_verdict` + `identity_score` + `identity_signals`), and `holdings.excluded` is
  **derived** from it. A `scam`/`impersonation` verdict keeps the position syncing and visible,
  but out of the sums. `verdict_source` records provenance and a user verdict is terminal — the
  periodic rescore never overwrites it. Hard signals (invisible Unicode, mixed-script confusables)
  bypass the weighted score.
- **Consequences**:
  - ➕ Judging identity once per asset instead of once per holding; two accounts holding the same
    fake token get one judgement
  - ➕ Every exclusion is explainable: the signals that fired are stored with their weights
  - ➕ Weights and thresholds are config, tunable without a release
  - ➖ A user's terminal verdict is global on a shared catalogue — with more than one user, whose
    judgement applies to whose sums becomes an open question
  - ➖ **A derived flag needs an author, which this decision did not give it.** Deriving exclusion
    from the verdict says how it goes up and nothing about how it comes down, and for a year it
    did not: a row a person excluded and a row a verdict excluded were the same row. Added later
    as `holdings.excluded_source` (see §5.3) — the general shape is that a field written by two
    parties has to record which one wrote it, or the cautious party can only ever add
  - ➖ **A signal is bought in a domain and does not leave it.** The text hard signals were bought
    against attacker-controlled token names and fired on an exchange's own catalogue, where
    identity is established by something stronger; scoping them cost four real positions first
    (§5.3). Nothing in a weighted scorer makes the domain of a rule visible, so this is a review
    question for every new signal rather than a thing the design prevents
- **Rejected**: dropping at the adapter (unexplainable, loses a real balance silently); a status
  column mixing identity with a user's accounting decision (they answer different questions and
  change for different reasons); marking holdings directly (repeats the same judgement per row and
  desynchronises)

### ADR-008: A valuation reports what it could not price
- **Status**: accepted
- **Context**: `CalculatePortfolioValue` skipped any holding without a price path. The `stocks`
  portfolio on production therefore reported $0.00 with live positions in it — a number
  indistinguishable from an empty portfolio.
- **Decision**: The valuation response carries a `ValuationCoverage` block: how many holdings were
  priced, how many were not, and which ones (capped, with a truncation flag). Unpriced holdings
  still do not enter the total — an unknown price must not be spent as zero — but the response
  no longer hides them. The message lives in `marketdata.proto` because it describes the price
  side of a valuation, so every consumer (portfolio total, heatmap, MCP) embeds the same block
  instead of growing its own fields.
- **Consequences**:
  - ➕ A partial answer is visibly partial; clients can render "X of Y positions priced"
  - ➕ One message, one shape, across every surface
  - ➖ Every valuation consumer must be updated to render it, or the disclosure stops at the API
    boundary — currently the case for the frontend and MCP
- **Rejected**: valuing unpriced holdings at zero (silently wrong in the safe-looking direction);
  failing the whole request (one obscure asset would deny the user their portfolio value);
  per-service coverage fields (three shapes drifting apart)

### ADR-009: A quote with no market behind it is not a valuation
- **Status**: accepted
- **Context**: ADR-008 answered "was there a quote", not "was the quote meaningful". MNEP
  (Minereum Polygon) stood second in the dev portfolio at $4,175 — 300,000 airdropped units
  times a genuine CoinGecko price — while the token's entire market turned over $40,655 a day.
  Nothing was wrong by the system's own rules: identity was correct, the price was real, the
  arithmetic was right. Selling the position at that price was not possible.
- **Decision**: a price whose reported 24h volume falls below **$100,000**, converted to the
  quote asset, does not value a holding. The holding routes into the existing
  `ValuationCoverage` bucket with `UNPRICED_REASON_THIN_MARKET` — no parallel disclosure
  mechanism, and no writing the position down to zero (zero is an assertion about the market;
  this is a refusal to assert). The predicate lives in `internal/marketdepth` and is applied by
  both valuation consumers, the portfolio total and the heatmap.

  The threshold was measured, not guessed. A sweep of the 66 held assets on dev (2026-08-02)
  gives a bimodal distribution with an empty bucket between the modes:

  | 24h volume | assets |
  |---|---|
  | not reported | 11 |
  | < $1k | 7 |
  | $1k – 10k | 2 |
  | $10k – 100k | 5 |
  | **$100k – 1M** | **0** |
  | $1M – 100M | 27 |
  | > $100M | 14 |

  Any threshold inside the empty bucket separates the same 14 assets; $100k is its lower edge
  and so excludes the fewest. MNEP sits at $40,655, in the low mode.
- **Consequences**:
  - ➕ A price that cannot be realised stops inflating the total, without anyone marking
    `holdings.excluded` by hand
  - ➕ `UnpricedReason` distinguishes "nobody quoted this" from "we do not trust this quote";
    a stale-price state is planned for the same enum rather than a third, separate one
  - ➖ The gate is only as good as the volume the provider reports — an asset whose source
    reports none is not gated at all
  - ➕ The heatmap discloses what it dropped: `GetHeatmapResponse.coverage` carries the same
    `ValuationCoverage`, so a thin quote is reported as `THIN_MARKET` rather than vanishing
  - ➖ One global threshold for every asset class; a thinly-traded bond will need its own rule
  - ➖ A provider that reports no turnover at all can only reach this gate by SYNTHESISING a
    volume, and then the gate carries whatever claim that provider wanted to make. T-Invest
    reports no turnover, so its adapter wrote `volume = 0` for anything not trading at the
    moment of asking — which included every instrument whose exchange had shut for the night.
    An equity portfolio lost a fifth of itself every evening and recovered every morning, with
    nothing bought or sold, and the rows contradicted themselves while it lasted:
    `provenance = traded` beside a turnover of zero. A synthesised volume
    must therefore answer the question this gate asks — *is there a market behind this print* —
    and not a neighbouring one such as *is the session open* or *can this position be exited*;
    the latter is a liquidity claim and belongs on its own axis
- **Amended 2026-12-04**: the valuation gate is now position-relative: a
  quote does not value a holding when the owner's whole position in the asset is worth more
  than **5%** of the quote's 24h volume. The $100k floor still answers "is there a market at
  all" for the price sweep's coverage check, where no position exists.

  The floor cut by the size of the market and could not see the position. It took TSTON
  ($196 against $95.9k a day, 0.20%) and HDX ($295 against $48.7k, 0.6%) out of the prod
  total, though either market absorbs them in minutes, and it let through a wrong binding over
  a deep pair (GAS on dev, $4.07M of tokens against $1.69M a day). Measured over every held
  asset with a reported volume (96 on prod, 109 on dev), the share of a day's turnover is:

  | position / 24h volume | what sits there |
  |---|---|
  | < 0.01% | almost every real position |
  | 0.01% – 1.5% | TSTON 0.20% (prod $196), ACT 1.50% (dev $9,053) — the highest real one |
  | **1.5% – 1.7%** | **nothing** |
  | 1.7% – 10% | CHI, POLK, YFIB, ANY, RADAR — junk worth cents |
  | > 10% | MNEP 20.5% ($8,351), RADAR 42% on dev, GAS 241%, ANY 961% |

  5% sits above every real position and below every material piece of junk; what it lets
  through is bounded by construction to 5% of a day's turnover. The position is owner-wide —
  every holding a total counts (a person's exclusion stays out, a lifted quarantine counts) in the
  portfolios that count somewhere for the owner, and in the one being valued (ADR-015, decision 11) —
  so a stake split across wallets is judged whole.
  The heatmap weighs the same rows, because `ListHoldings` answers exclusion as the total
  does (§5.3). The ratio was first rejected for two
  reasons: no distribution had been measured, and it makes a property of the price into a
  property of the position. The measurement above answers the first; the second stands, and
  it is the question the owner actually has.
- **Rejected**: a `volume > 0` floor (does not catch MNEP, which reports real volume);
  gating on a missing market cap (the 11 no-volume assets on dev are mostly Aave receipt
  tokens — aUSDC, aETHUSDC, aWETH — real money with no market of its own, and a naive gate
  would report them as unknown); a configuration knob
  for the threshold (one documented number whose change is a code change with a test beats a
  setting nobody can re-derive)

### ADR-010: The base of a pair and the currency of a total are different things
- **Status**: accepted
- **Context**: `prices.base_asset_id` is what a quote is denominated in — the other side of a
  traded pair (USDT on Binance, RUB on MOEX). It was also, by omission, the currency a
  portfolio total was rendered in: valuation asked for prices against a hardcoded `"USD"`. To
  make that resolvable, USD was minted as a row in `assets` at `(symbol=USD, market=crypto,
  type=forex)` — a fake tradeable crypto asset, standing in the catalogue where anyone might
  sum it, and colliding with counterfeit "US Dollar" tokens minted by whoever pays the gas.

  Conflating the two cost real money and two months of silence **on dev**. Correcting
  Binance's quote currency from forex to cryptocurrency (`0f5c100`, 2026-06-04) minted a USDT
  twin rather than updating the row, because `market` was deliberately excluded from the
  identity key — excluded precisely because USD sat on the wrong market and matching on it
  would have missed the row every stored price points at. The twin split the identity: Binance
  quoted into one row while CoinGecko wrote the USDT/USD rate against the other. 74 holdings
  across 8 assets left the total, reporting `NO_QUOTE` — indistinguishable from assets nobody
  had ever priced, which is what kept anyone from looking. The rate existed the whole time.

  **Which shape an instance is in is a question about that instance, not about the software.**
  Measured 2026-08-28:

  | | dev | prod |
  |---|---|---|
  | USD row | `(USD, crypto, forex)` — needs moving | `(USD, forex, forex)` — already right |
  | USDT forex twin | present, 1,354 price rows | absent |
  | prices on the USD row | 67,536 | not counted; nothing points at a wrong row |
  | holdings reporting `NO_QUOTE` | 74 across 8 assets | 0 |

  Prod was built after the backfill and never carried the defect. Every number in the dev
  column is a dev number; none of them describes the software.
- **Decision**: they are two questions and get two homes.

  The **quote side of a pair is any asset**, and stays `prices.base_asset_id`. A row in
  `prices` *is* the pair; USDT/USD is a real market on Kraken and Coinbase, not a display
  convention. A base must be quotable: not on a contract market, not of a non-currency type —
  enforced in `resolveBase` before a provider is asked for anything, since one base
  denominates that source's whole batch.

  The **display currency is a setting**, `display_currency` in `valuation.v1`, beside the
  freshness threshold. It is the same kind of statement: how this instance reports money,
  chosen by whoever owns the numbers rather than per request.

  USD stays in `assets` but moves to `market='forex'`, where it is an ordinary forex asset
  like RUB and the 53 currencies CBR already quotes. The premise "USD is not an asset" is half
  right: it is not a *crypto* asset. With that settled, `market` enters the identity key of
  `GetOrCreateAssetBySymbol`. That did not close the hole the twin came through — the twin
  differed by type, which was still in the lookup; the creation guard in ADR-006 closes it.

  A `CHECK (asset_id <> base_asset_id)` guards the pair itself: a row quoting an asset against
  itself says "1" in a shape that reads like data, and `crossRate` would divide by it happily.
- **Consequences**:
  - ➕ The 74 holdings price again, and `UNPRICED_REASON_NO_CROSS_RATE` makes the failure mode
    that hid them legible: "priced, in a currency we cannot convert from" is a missing rate,
    not a coverage gap
  - ➕ An owner can read their portfolio in roubles without any pair changing
  - ➕ Pair identity becomes reliable, which is what arbitrage will need
  - ➖ **Conditional on the instance**: one whose USD does not already sit on
    `market='forex'` must have that row moved by hand in psql **before** the code ships.
    Afterwards `resolveBase` looks up `(USD, forex, forex)`, finds nothing, and mints a second
    USD while every stored price still points at the old one. Atlas applies unattended here
    with no revisions table, so the data move cannot travel inside it. Check before deploying,
    do not assume — dev needed the move, prod did not:

    ```sql
    SELECT symbol, market, type, count(*) FROM assets
    WHERE symbol IN ('USD','USDT') AND market NOT LIKE 'onchain:%'
    GROUP BY 1,2,3 ORDER BY 1,2;
    ```

    One `(USD, forex, forex)` row and one `(USDT, crypto, cryptocurrency)` row means the
    instance is already in the target shape and there is nothing to move. Since the creation
    guard (ADR-006) an unmoved `(USD, crypto, forex)` row is adopted instead of shadowed, so
    the move fixes the market label rather than preventing a second USD
  - ➖ A display currency the catalogue does not hold fails the valuation rather than falling
    back to dollars — deliberate, since the quiet fallback would report one currency's number
    under another currency's name
- **Rejected**: a separate `fx_rates` table (splits the single FX path — `crossRate` is written
  over `prices` and CBR already writes RUB/USD as ordinary price rows — and puts the very pair
  arbitrage asks about into a table with no volume, provenance or source); an `is_display_only`
  flag on `assets` (USD stays a catalogue row, still resolvable, still a sweep target, still
  able to hold holdings — one more flag every reader must remember, which is the disease
  `market` was excluded from the key to treat); hardcoding USDT = 1 USD (a stablecoin depeg is
  exactly the event a portfolio tool exists for, and a nailed-down constant has no author: it
  passes `pricefresh` never stale and `marketdepth` with no volume)
- **Amended (2026-12-22): par for a past spend, and only there.** The spending report and the
  burn value a listed stablecoin at one unit of its peg currency when no price lies near the
  spend's date. What is rejected above is a constant standing in for a price; this one never
  does: a stored price within the window wins, nothing is written to `prices`, valuations and
  the income report do not use it, and the answer names the count and the sum that rest on it.
  Without it a hole in the price history of the coin people cash out through left whole months
  out of the burn. The list is `internal/entity/stablecoin.go`, keyed by coin id (ADR-014), so
  a counterfeit ticker does not qualify and neither does a row nobody has bound to a coin.
  - ⚖️ If a coin loses its peg while the instance holds no price for it, its spends are
    overstated. That shortens a runway instead of lengthening it, which is the safe side
  - ➖ The list says which coin ids qualify; it binds none. The system jobs bind ids only for the
    symbols in `nativeCoinID` and the top 100 of the ranking (ADR-014), so a coin that is listed
    here and is in neither is not at par until an admin binds its id
- **Amended (2027-01-02): a valuation in another currency converts through the dollar.** One step
  from the base of the last price to the display currency is enough in dollars, which every stored
  currency rate and the USDT row are in, and is not in roubles or euros: whatever traded last in
  USDT left the total there as `NO_CROSS_RATE`, and dollars in hand as `NO_QUOTE`. So
  `quoting.Candidates` takes the base's rate to the dollar times the dollar's to the display
  currency when the two have none of their own, counts the asset's price in dollars among the
  candidates, and values the dollar by the inverse of the display currency's row. The total, the
  liquidity split, the runway, the unpriced list and the heatmap all read it.
  - The path is two steps by construction, so there is nothing to search and no cycle
  - A stablecoin goes by its own stored rate and never by par, which stays where the paragraph
    above leaves it; a missing step is `NO_CROSS_RATE`, as before
  - Nothing of this runs when the display currency is the dollar
  - ➖ GetPortfolioPerformance does not read this package and still sees direct pairs only

---

### ADR-011: Provider spend is split into background and interactive classes, with a reserve for people
- **Status**: accepted
- **Context**: A provider plan is a fixed allowance per period (usually a month), and one credential
  is shared by everything that asks. Unattended work — the hourly price sweep, balance sync,
  rescoring — spends it far faster than a person does: a sweep runs every hour, the Sync button is
  pressed a few times a week. Without a split, the sweep empties the allowance on the 20th and the
  request someone is actually waiting on is refused for the rest of the month. A request that
  crosses a service boundary (split deployment) must not lose that label on the hop, or the far
  side meters the sweep as an ordinary RPC.
- **Decision**: every provider request is made under a context that carries two labels, defined in
  `internal/spend`.

  **Class** (`spend.Class`). `ClassInteractive` is the default: unmarked work is work someone is
  waiting on. `ClassBackground` is set explicitly by the scheduler jobs (`job:price_sweep`,
  `job:balance_sync`, `job:rescore`).

  **Reserve.** The rate limiter (`internal/adapter/ratelimit`) holds `backgroundReserve = 0.8`
  of each quota entry's volume for background work. `ceiling` gives a background request 80% of
  `Quota` and an interactive one 100%. The background ceiling is `Quota * 0.8` truncated to an
  integer, so for small quotas the protected share is a little more than 20%. `reserve` runs before the request is sent, checks every
  quota entry of the credential (day and month), and refuses with `spend.ErrQuotaExhausted` when
  any entry has reached the ceiling for the request's class; otherwise it counts the request.
  The last 20% of a period is therefore reachable only by interactive requests. Only volume is
  split this way: the steady rate (RPS) is shared by both classes. Budgeting for the sweep
  (`remaining`) and the "cannot carry background work" answer (`Unusable`) both use the
  background ceiling, so a sweep plans against, and reports, the share it may actually spend.
  A refusal by quota is not retried against the same key; another credential may take the work
  (`spend.KeyRefused`).

  **Caller.** A second label, `spend.WithCaller`, names what spends (`job:<name>` from jobs,
  `rpc:<Method>` from `callerInterceptor` in `cmd/eye/main.go` for calls that arrive unnamed).
  Labels nest as `outer/inner`, and a request with none is recorded as `unlabelled`. The caller
  does not change what is allowed; it is the split of the usage counter, stored per caller so an
  operator can see why the plan was spent. It is cut to valid UTF-8 and 200 bytes
  (`cleanCaller`) because it becomes part of a usage row's key and can arrive over the wire.

  **Wire form.** Between sibling services the labels travel as two headers, set by
  `ForwardIdentityInterceptor` and read by `ServiceIdentityInterceptor` (`internal/middleware`):

  | Header | Sent when | Value | Effect on the far side |
  |---|---|---|---|
  | `X-Spend-Class` | ctx class is background | `background` | ctx gets `ClassBackground` |
  | `X-Spend-Caller` | ctx has a caller | the label | ctx gets that caller |

  An interactive class is never sent: an absent header means interactive, matching the default in
  `spend.ClassFromContext`. An unlabelled caller is not sent either, so the far side names the
  call itself instead of recording the hop as unlabelled. Any other class value is ignored and
  treated as interactive. A forwarded caller keeps its name; `callerInterceptor` does not
  rename a call that already arrived named.

  **Trust.** `X-Spend-Class` decides which ceiling a request is held to, so a caller who could
  set it could spend the reserve held for people. `X-Spend-Caller` changes no ceiling; it only
  picks the label the usage is recorded under, which a forger could use to hide or misplace
  spend. Both are honoured only on a call with a valid
  `X-Service-Token`, the forwarding interceptor deletes any copy already on the request before
  writing from ctx, and the edge strips them from outside requests (`trust-strip`).
- **Consequences**:
  - ➕ A month whose sweep has used its share still answers interactive requests
  - ➕ Usage is attributable per caller, including across a hop
  - ➖ The reserve is one constant for every provider and plan; it is not configurable per
    credential
  - ➖ Reserve protects only quota volume, not the request rate
  - ➖ Only the two shipped classes exist; a third needs a new wire value, since unknown values
    degrade to interactive
- **Rejected**: a separate credential for background work (most plans issue one key, and the plan
  belongs to the key); a per-job quota (spend would be fragmented across jobs while the question
  — is anything left for a person — is about the credential as a whole); inferring the class on
  the far side from the method (the far side cannot tell a sweep calling `FetchExternalPrices`
  from a person pressing the button).

### ADR-012: A trade reaches a chain through a Safe the user controls; GE never holds a key that spends

- **Status**: accepted; partly implemented. The execution core holds waiting trades, the account
  policy and the confirmation pass, and `internal/adapter/evmswap` builds the swap; the Safe
  venue itself is not built yet, so only the paper venue trades (§5.3, AutomationService).
- **Context**: Rules plan trades, and the paper venue fills them on a manual account. Moving real
  money on a chain needs a signature, and the obvious way to get one — a seed or private key next
  to the provider keys in `accounts.data` — is the wrong one. A seed has no scope: it is every
  address on every network, and its loss is irreversible. Encryption at rest (ADR-005) protects
  against a database dump, not against a captured process or host, because the master key lives
  in the same process. And once a model writes trade plans, attacker-controlled text (token
  names, memos, contract metadata) reaches the planner; a planner that could also sign would
  turn a prompt injection into a transfer.
- **Decision**:

  **The execution path is a property of the account, not of the rule.** The venue registry stays
  keyed by account, as for paper (`execution.Venues`): a `manual` account trades on paper; a
  `wallet` account whose data names a Safe and `execution = propose` trades through that Safe.
  A rule does not choose a mode, so the same rule moves from paper to a real account by pointing
  its config at another account, and one account never executes the same plan two ways.
  `execution = live` is reserved for the autonomous mode below and is another value of the same
  field.

  **propose.** GE builds the unsigned Safe transaction, simulates it, and proposes it to the Safe
  Transaction Service with a delegate key that can propose and cannot execute. A person confirms
  in the Safe App on a hardware wallet, whose screen is the last check that what is signed is
  what GE described. GE generates the delegate key per account and stores it sealed in
  `accounts.data`; the API returns only its address, which the owner adds as a delegate. Because
  that key moves no funds, propose is allowed on a public instance. The trade waits in
  `pending_signature`; one waiting proposal per rule, and the rule's next run expires it and
  proposes again with a fresh quote. Calls are limited to known contracts and operations (an
  ERC-20 approve for the exact amount and a Uniswap V3 swap with a minimum output and a
  deadline, batched through MultiSend), never calldata from an external API.

  **live** (not built). Only in self-hosted builds; a separate signer process holds a dedicated
  operational key, never the user's main seed, sealed at rest and unlocked by hand at start. The
  key spends only through the Safe Allowance Module, so an on-chain daily cap bounds the loss
  even if the host is taken. The allowance is refilled only through propose: automation spends a
  budget and cannot raise it. A public instance ships no signing code at all — holding users'
  spending keys would be custody.

  **Policy** (per-trade maximum, token allowlist, slippage ceiling) is set on the account and
  checked by a pure function in the execution core between Plan and Submit, for every venue.
  In propose the person and the hardware wallet are the final gate; live adds a second,
  independent copy of the policy inside the signer, because there no person looks.

  **Holdings** of a Safe account change only through wallet sync. The execution keeps the
  `safeTxHash`, the transaction hash and what the receipt says was swapped; no trade ledger event
  is journaled for it, because a non-manual account's ledger is its sync's to write, so a
  confirmed trade and the next sync cannot count the same delta twice.
- **Consequences**:
  - ➕ No key in GE can move funds in propose; a compromised instance can at worst propose a
    transaction the owner refuses
  - ➕ Paper, propose and live share the planner, the policy and the trade lifecycle; a new mode
    is a venue, not a copy of the core
  - ➕ The same rule moves from paper to real money by changing its account
  - ➖ Every propose trade needs a person; a missed signature skips that period's purchase
  - ➖ EVM chains with a Safe deployment only; other networks need their own signing path
  - ➖ A real trade has no ledger event until a wallet sync writes them
- **Rejected**: an `execution_mode` flag on the rule (one account could run the same plan two
  ways, and paper would become a flag rather than a property of the portfolio); a seed or private
  key stored in `accounts.data` (unscoped and irreversible, see Context); a key the user pastes as
  the delegate (one paste away from handing over the Safe owner's key); a DEX aggregator API
  (arbitrary calldata from a third party, which neither GE nor the hardware wallet can decode
  into a known operation); policy only in Safe guard contracts (a contract deployment for a mode
  where a person already signs every transaction).

### ADR-013: Hybrid deployment contract: one process in production, a split checked in CI

- **Status**: accepted (2026-11-28), all 14 decisions as proposed on 2026-11-27. Decisions 1-2
  and 4-10 restate a design the owner approved on 2026-10-26, checked against main at v0.28.0+.
  Decisions 11-14 cover code that landed after that design (ledger tables, news tables,
  `account_sync_claims`, the asset merge, price-source health). This ADR amends ADR-001 and §4.2
  ("Deployment capability as monolith or separate microservices"). The map it relies on is §8.6.
- **Context**: ADR-001 says "modular monolith with microservices transition capability" and
  nothing says what that capability requires or what checks it. Since then the cross-domain
  reads go through ports that the generated clients satisfy (`cmd/eye/ports.go`), `remotes:`
  sends a domain's calls over the wire, a loopback stand runs every PR with all cross-domain
  calls going over HTTP, and depguard forbids cross-domain imports. The rest is unchecked, and
  §8.6 lists where it fails today. All 23 tables sit in `public` under one role, so no service is
  stopped from reading another's tables. Every process with `scheduler.enabled` registers the
  marketdata and automation jobs. Every service writes `users`. Marketdata reads provider keys
  through the portfolio store. The asset merge writes three domains in one transaction. The
  child tasks that will fix these (per-domain schemas and roles, per-service DSN, single writer
  for users, credentials boundary, per-service budgets and jobs, the N-container stand) each
  need the same answers first: whose table, whose job, which check.
- **Decision**:

  1. **Modes.** One process serving every domain is the production mode. Running the domains as
     separate processes is a capability that CI verifies, not a deployment target. One user gets
     nothing from a split production deployment; the value is that the boundary becomes a
     property a build can fail on.
  2. **Cut line: by domain.** Tables and jobs belong to a domain (marketdata, portfolio,
     automation, analytics, settings), and a process serves any set of domains. A separate
     "worker" is the same config: a process that serves a domain, runs the scheduler, and has no
     route on the edge. *Alternative*: an API/worker split. *Rejected*: the worker would read
     every table, and the boundary would stop being checked in background code, which is where
     the sweeps and most of the bugs live.
  3. **Provider keys and `provider_usage`.** Stay with portfolio for now (`pf`), and the
     credentials-boundary task settles who owns them, in its own ADR. *Alternatives*: a `cred`
     domain now (splits `accounts` between two owners before that decision is made); price
     keys moved to marketdata now (a service account would be split into layers, and one T-Invest
     key serves both domains).
  4. **`users` and `user_settings`.** Schema `usr`, owned by the settings domain. Every other
     role gets INSERT and SELECT on `usr.users` and nothing else, for the provisioning upsert
     (`INSERT … ON CONFLICT DO NOTHING` followed by a read, `UserStore.GetOrCreate`). This is
     the one documented exception to "a role touches only its own schema". `users` mirrors the
     identity psina issued, and a narrow insert does not couple one domain to another.
     *Alternative*: a single writer behind an `EnsureUser` RPC with a cache. *Rejected*: a new
     RPC and a hop per first request, for a table that holds no logic. The approved design
     granted INSERT only; the code reads the row back, so SELECT is needed too.
  5. **Foreign keys across schemas stay real.** The 10 cross-schema FKs (§8.6) are kept.
     Postgres checks a foreign key internally, without the referencing role's grants, so
     integrity holds while a direct read of the parent is denied. A split into separate
     databases must first turn them into soft references that are validated over RPC. That
     split is out of scope here. *Alternative*: soft references now. *Rejected*: it gives up
     integrity for a mode that does not go to production.
  6. **Which check runs when.**

     | Check | Catches | Runs | State |
     | --- | --- | --- | --- |
     | depguard rules in `.golangci.yml` | a service importing a store or a sibling service | every PR (`make lint`) | in place |
     | `cmd/eye/ports.go` | a port the generated client stops satisfying | every PR (build) | in place |
     | Loopback smoke (`make test-smoke-loopback`) | a local handler passed where a client belongs, identity or spend labels lost on a hop | every PR (`smoke-loopback` in `ci.yml`) | in place |
     | Monolith smoke (`make test-smoke`) | the production shape | every PR (`smoke-tests`) | in place |
     | Grant integration tests | a domain's SQL reaching a neighbour's schema; a table left in `public` | every PR (`make test-integration`) | missing: per-domain schemas and roles task |
     | N-container stand | distributed startup, config, a job registered twice, a provider key in two registries | push to main and PRs with a label | missing: distributed stand task |

     The stand catches startup, config and job duplication. Those breaks are rare and come
     from wiring changes, so they should not slow every PR. *Alternatives*: every PR (costly);
     nightly (a red run comes detached from the PR that caused it).
  7. **Identity over a hop**, as built: `X-User-*` is forwarded, `X-Service-Token` admits a
     service call, and `X-Sync-Authority`, `X-Spend-Class` and `X-Spend-Caller` are honoured
     only with that token (§8.1, ADR-011). The trust boundary is the network: sibling ports are
     not published past the edge, and the edge strips the trusted headers. Revisit it when a
     public instance or a second operator appears. A signed token with an impersonation claim
     buys a single operator nothing.
  8. **Spend labels over a hop** are part of the contract, not an option (ADR-011, wire form).
     Without them a background sweep that crosses a hop spends the reserve kept for people.
  9. **Reading another domain's data**: gathered before the decision, one request per set,
     through the consumer's port. An RPC per item in a loop is not a read path.
  10. **Where contracts live**: at the consumer, as a subset of the generated Connect client;
      proto is the source of truth (§8.1).
  11. **News tables.** `sources` and `documents` go to schema `an`, owned by analytics, the
      domain that serves news today (ADR-003). *Alternative*: a schema named `news`, so the move
      to its own service that ADR-003 foresees renames no schema. *Reason for `an`*: one schema
      per serving domain keeps the role-to-schema rule with no exception, and the move would
      re-grant anyway.
  12. **Ledger and sync tables.** `ledger_events`, `ledger_legs`, `ledger_cursors` (which
      replaced `transactions`) and `account_sync_claims` go to `pf`. Only `PortfolioStore` reads
      or writes them, apart from the merge (decision 13).
  13. **Asset merge.** The merge, an admin operation, runs only in a process that serves
      marketdata, portfolio and automation together. When any of the three is remote, it is
      refused with `FailedPrecondition` instead of failing on a grant halfway through. Debt 7
      stays open until a split becomes a deployment target. *Alternative*: a cross-service
      protocol where each owner repoints its own rows over RPC and the catalogue deletes last.
      *Rejected for now*: two new RPCs and a lost single transaction, for a rare admin operation
      in a mode that does not go to production. A second grant exception (`eye_md` updating
      `asset_id` in `pf` and `auto`) is rejected too: it reopens the boundary for a write.
  14. **Job owners.** Every job runs only where its owning domain is served, as the balance
      sweep and news ingest already do:

      - price sweep and rescore belong to marketdata
      - rule reload, rule runs and confirm belong to automation
      - balance sweep belongs to portfolio
      - news belongs to analytics
      - rekey of `accounts.data` belongs to portfolio

      A provider's rate budget lives in the process of the domain that calls it. Portfolio's
      report of price-source health (`main.go:229`) follows that budget, so it is read from
      marketdata rather than from portfolio's own registry.
- **Consequences**:
  - ➕ Each open child task of the split executes a numbered decision here, so whose table and
    whose job are not re-argued per task or in review comments
  - ➕ The ownership map has one home (§8.6) and becomes a check once tables leave `public`
  - ➖ Until the grant tests and the N-container stand land, decisions 4-5 and 13-14 are
    written down, not enforced (Debt 3)
  - ➖ `usr.users` stays writable by every role (narrowly), and the asset merge stays a
    one-process operation
  - ➖ A trust model that rests on the network has to be revisited before a public instance
- **Rejected**: rewriting ADR-001 in place (its history, and why it could not be checked, would
  be lost); a separate `docs/adr/` directory (every ADR lives in §9); a distributed production
  deployment (cost with no user-facing benefit).

### ADR-014: A coin id on an asset is chosen by a person, a curated list or the market ranking, never by arrival order

- **Status**: accepted (2026-12-03), amended 2026-12-23 (decision 5). Written before anything stored a `coingecko` ref (none on
  dev on that date), because `UNIQUE(source, ref)` on `asset_external_refs` lets the first writer
  of an id hold it until an admin deletes that ref (`DeleteAssetExternalRef`); nothing else can
  replace it.
- **Context**: CoinGecko lists a bridged or wrapped deployment as a coin of its own. The first
  design stamped an asset with the coin id of its first confirmed contract. Measured on dev
  (2026-09-06), it isolated real Tether: the USDT asset had been stamped
  `l2-standard-bridged-usdt-base` because Base happened to resolve first, and Tether's Ethereum
  contract was then refused the shared identity and minted an asset of its own. "First" was only
  the order in which a sync arrived. The contract guard shipped without a stored id: it compares
  the coin ids of two contracts on the same chain, both read from the cached catalogue. Two
  consumers still want an id stored on the asset: a reference link on the asset page, and a
  re-check of bindings made before the guard existed.
- **Decision**:
  1. A `coingecko` ref on an asset is written from the curated `nativeCoinID` map
     (`internal/adapter/coingecko/provider.go`), which the price path already trusts for majors,
     or by an admin binding it by hand. The map is keyed by symbol, not by asset, so its entry
     goes onto the one row of that symbol in the global `crypto` market, the only market the
     price path applies the map to (`assetCoinID`). Per-contract rows carrying the same ticker
     never get it. When more than one global row matches (the same symbol under two types),
     or the map gives one id to two symbols (it prices stkAAVE as AAVE), nothing is written
     and an admin chooses. Nor is it written on a row under a scam or impersonation verdict, or
     against the row's contracts (decision 6).
     The pass runs with the daily catalogue rescore (`SeedCuratedCoinIDs`).
  2. Sync never writes one: not from a confirmed contract, not from the chain an asset was first
     priced on, not from any order in which contracts arrive.
  3. The id a contract is listed under is never copied onto the asset the contract resolved to:
     a bridged deployment of USDT does not lend its id to USDT. The contract comparison (decision 7)
     keeps reading ids from the cached catalogue and stores nothing. This is about whose id, not
     about wrapped coins: WETH, WBTC or stETH as assets of their own carry their own curated ids.
  4. An asset with no id authored this way has none. A consumer shows no link rather than a
     guess; a map derived from symbols is a guess.
  5. **Amended (2026-12-23): the ranking is a third author, and the binding is what prices.**
     The reference job (§8.5) binds the ids of the top 100 coins by capitalisation. The ranking
     is no arrival order: it names one coin per ticker or, when it names two, the job binds
     neither. The curated map now has two smaller roles:
     - *It outranks the ranking.* Where the two give a ticker to different coins, the job
       reports it and binds nothing.
     - *It is the fallback of the price path.* A row on `crypto` is priced by the id bound to it
       and, when it has none, by the map's id for its symbol (`assetCoinID`). So a coin the map
       covers keeps its price when the job has not run, the provider is down, or the job left
       the ticker to an admin. The map can go once every `crypto` row whose symbol it lists
       carries a live `coingecko` ref. Until then it also covers what the job never binds: coins
       below the top 100, and receipts priced as their underlying (stkAAVE).

     A binding on a contract-market row prices nothing: `assetCoinID` reads the global market
     only.
  6. **Amended (2026-12-23): a system job binds by ticker only what the contracts do not deny.**
     Before the reference job or the curated seed binds a row, every on-chain ref of the row is
     looked up in the cached catalogue and must be listed as the same coin id. One listed as
     another coin, or as none, or a catalogue that does not answer, leaves the row unbound and
     reported. The ids are compared and dropped, never stored, so decision 3 stands.
     - A deployment on another chain that the catalogue lists under the coin's own id passes. A
       bridged deployment listed as a coin of its own does not, although it may well belong to
       the row: its id alone does not tell a bridge from a small coin with the same ticker. An
       admin who recognises the bridge binds the id by hand.
     - A row with no contract is bound. It is a native coin, or a position a venue reports by
       ticker, and there is nothing to compare. A token from a wallet always brings its contract,
       and one no provider confirms never reaches the global market (`marketForContract`).
     - A binding that exists is never removed. A contract of another coin on it is reported on
       every run, whoever made the binding.
  7. **Amended (2026-12-23): a contract joins the global row only when it is the row's coin.**
     Decided by the owner. The row's coin is the id bound to it, else the id the curated map gives
     its ticker, which is the order the price path uses. A contract the catalogue lists as another
     coin gets a row of its own (`entity.ContractMarket`), priced by its own contract. This
     replaces the per-chain comparison, which let a small coin join a large one's row on any chain
     where the row had no contract yet.
     - It covers bridged deployments listed under their own id: USDT and USDC, and equally WETH,
       WBTC or DAI on a chain where the bridge is a coin of its own. `LinkAsset` groups them.
     - The first design (Context) failed because the id came from whichever contract arrived
       first. Here it comes from an author, so the bridge steps aside for Tether in either order.
     - A row that names no coin (not bound, not in the curated map) is judged by its listed
       contracts: another coin's contract on the same chain refuses the newcomer, and on other
       chains one contract of the newcomer's coin is needed when any other coin is there. An
       unlisted contract asserts nothing.
     - Contracts bound before the rule stay where they are, with their positions: a known
       contract resolves by its ref and never reaches the comparison. The reference job keeps
       reporting such a row. Moving it is an admin's act (`DeleteAssetExternalRef`).
     - A contract nobody lists gets its own row, as before. When the catalogue does not answer, no
       row is made: the new position is a sync error, retried by the next sync, and known
       contracts are unaffected.
- **Consequences**:
  - ➕ An id on an asset says which coin the asset is, because someone chose it; a later sync
    cannot take it over
  - ➖ The long tail of tokens has no id, so no link and no path to `/coins/markets` (volume and
    market cap) through an id; contract pricing is unaffected
  - ➖ The curated map is keyed by symbol and covers majors only; adding a coin is a code change.
    A top-100 coin no longer needs one (decision 5)
  - ⚖️ A row with no contracts is adopted on the ticker alone, so a venue that lists a smaller
    coin under a top-100 ticker gets the large one's price until an admin removes the id
    (`DeleteAssetExternalRef`); neither job writes it back
  - ⚖️ A stablecoin row that took in a bridged deployment before decision 7 and has no id yet is
    not bound, so the coin is not counted at par (ADR-010) until an admin binds it. Its price
    still comes from the curated map
  - ➖ One token on several chains can be several rows, and a bridged stablecoin on its own row is
    not counted at par: the par list names the original's id
  - ⚖️ When the shared row already has a contract on the same chain, the new row is scored as a
    ticker collision and quarantined (§5.3, `FindTickerIncumbent`): out of the total, disclosed as
    excluded, and refused by `LinkAsset`. Understating is the accepted side. If the separate row
    is the older one, the same signal can fall on the shared row
  - ➖ For a ticker neither the curated map nor a binding names, the first listed coin to arrive
    holds the global row. If that is the small one, the job reports `contract_of_other_coin`, and a
    venue balance, which has only a ticker, lands on the small coin's row until an admin sorts it
  - ➕ Binding by hand needs no new RPC: an admin calls `FindOrCreateAsset` with source
    `coingecko`, and a non-chain ref skips contract resolution (`marketForContract`). When the
    asset already carries another id, the call fails with `FAILED_PRECONDITION` naming it; the
    admin removes it with `DeleteAssetExternalRef` first (`coinIDRefusal`)
  - ➕ Decision 2 is a check: `mayBindRef` refuses a coin-id namespace (`coingecko`, `cmc`) to a
    caller holding only sync authority; the namespace is lower-cased before any lookup or write
  - ➕ One id per asset per coin-id namespace is held by the database
    (`asset_external_ref_one_coin_id`), so a seed and an admin binding at once cannot both land
  - ➕ A removal is the author's word too (amended 2026-12-05). `DeleteAssetExternalRef` on a
    coin id sets `released_at`/`released_by` instead of deleting the row; every read skips a
    released row, and the seed writes no id onto an asset that has any row of the namespace,
    released or not. The unique indexes cover live rows only, so binding the same or another id
    again inserts a new row and the released one stays as the record. Other namespaces are still
    deleted: discovery re-binding a contract is the intended repair there
  - ⚖️ A release is about the asset, not the id. The seed's "is this id bound anywhere" check
    reads live rows only, so an id an admin released from one asset can still be seeded onto
    another global row of the curated symbol: removing a wrong id and letting the seed place it
    is the repair path. A merge moves the source's live refs, so it can put back an id the target
    had released; a merge is itself an admin decision and wins
- **Rejected**: the first confirmed contract sets the id (measured wrong, above); the id of the
  contract on the chain the asset was first priced from (the same arrival order, one step
  removed); the id most of an asset's contracts resolve to (a bridge deployed on more chains than
  the original wins).

### ADR-015: A portfolio has one owner, who gives other people access to it

- **Status**: accepted (2026-12-24). It takes the place of the
  decision of 2026-12-23, a household whose members share portfolios. That one never left `main`;
  its tables are removed by the migration that adds this one's.
- **Context**: Every row belongs to one user, and nobody but that user and an admin reads it (§8.1).
  People who keep some of their money together need to see it as one, spend it against one budget and
  know how long it lasts, while the rest stays apart. The database ties an account, its holdings and
  its rules to a portfolio of the same owner by composite foreign keys, and provider keys live in
  accounts, so whoever may edit an account decides what its key is used for.
- **Decision**:
  1. A portfolio keeps its one owner, and all its accounts are the owner's. `portfolios.user_id` and
     the composite keys stay as they are.
  2. The owner gives other people access to a portfolio, at one of two levels, **view** or **edit**:

     | What, in the portfolio | Owner | Edit | View | Anyone else |
     |---|---|---|---|---|
     | Name, description, total, positions, income, spending, ledger, analytics | read | read | read | — |
     | The owner's name; of an email address its first letter and domain | — | read | read | — |
     | Name and type of its accounts | read, change | read | read | — |
     | How spending is classified | read, change | read, change | read | — |
     | The payee of an imported event, and the search by it | read | — | — | — |
     | Target shares, the budget | read, change | read, change | read | — |
     | Every other rule, and the runs of rules | read, change, run | read | read | — |
     | Name, description, `data`, `excluded_from_totals`; positions; deleting it | change | — | — | — |
     | `data` of the portfolio | read | — | — | — |
     | Account data, masked or not; account health; sync; import | read, change, run | — | — | — |
     | Who has access, and the codes | read, change | — | — | — |
     | A guest's name; the whole email address of a guest without one | read | — | — | — |
     | One's own access | — | give up | give up | — |

     To anyone else the answer is `NotFound`, as about a portfolio that does not exist. A guest who
     reads a thing and may not change it gets `PermissionDenied` where the level is all that is
     missing, on the third and fourth rows, and `NotFound` elsewhere; `ClassifyOutflows` answers per
     item, so there the refusal is the item's. An admin keeps the access they
     have to every portfolio and account by id, and gives nobody access to a portfolio of another
     user.
  3. An editor changes rules of the types on a list, and the list is `target_allocation`. A
     type nobody put on it is closed, so a new trading rule is the owner's
     from its first day. An editor cannot change the type of a rule, and only the owner runs, enables
     or schedules one. A listed type that an engine comes to run is closed to editors again until
     somebody decides otherwise.
  4. Access is one row of `portfolio_access`: a portfolio, a person and a level. It is not in
     `portfolios.data`, which an ordinary edit rewrites whole: an old client could wipe the access
     and an editor could grant it. The owner has no row for their own portfolio: the database refuses
     one, and a check of rights looks at ownership first.
  5. Rights are given apart from ownership. `EnsureOwner` and the checks built on it do not learn
     about access; the RPCs a guest may call have checks of their own, and an RPC nobody thought of
     stays closed. Nothing is remembered between requests, so access ends with the next one after it
     is withdrawn.
  6. A person comes in by a one-time code that the owner creates with a level and hands over; it
     expires in 48 hours, and until it is used it is a row of the same table, holding its hash. An
     email address does not invite: a local sign-up proves nothing about the address it names. A code
     is for somebody new: the owner and a person who has access already are refused, and the code
     stays unused. The owner changes a level by a call of its own, without a code.
  7. Before the code is taken, the person is told that an admin of the instance sees their portfolios
     and accounts. The request is refused until it states that this was read, so no client can leave
     it out. The web client tells them there as well that the owner will see their whole email
     address, which is so for a person without a name (the owner's decision of 2026-12-26). It is not
     shortened, as the owner's is for a guest, because the owner has to know who took the code. The
     server does not ask for a statement that this one was read.
  8. The ledger follows the account, and a position may name another portfolio than its account does;
     a guest of one portfolio would then see the moves of a position in the other. So access is
     refused while an account is split that touches the portfolio being opened: it is in the
     portfolio, or has a position there. A position that names no portfolio is in its account's, and
     one with a zero amount does not count. This is checked when the code is created, with the account
     named in the refusal, and again when it is taken, up to 48 hours later. While access is given, a
     position may not be moved so either, and one that a sync or an import fills again where it was goes
     to its account's portfolio, left out of the sums if the portfolio it was in counts nowhere for
     its owner, or if that cannot be told because their marks cannot be read. That holds also for one a
     verdict kept out already, and stays when the verdict is lifted. The other way round the money leaves
     the owner's sums: a position that goes to a portfolio that does not count where its own did, in the
     total, in the runway or in both, is gone from that sum and in no count of what was left out of it.
     Only the server's log says so, naming which of the two it left; of a position that was excluded, and
     so in neither, it says nothing.
  9. A portfolio is valued and its spending judged with the eyes of its owner, so everyone who may see
     it is given one number. An outflow to an account of the owner's own is a transfer to self. So is
     one to an account of another person, when the two have access to a portfolio of each other's, the
     account is in one the owner has access to, and nobody classified the outflow: money sent between
     two people who opened their portfolios to each other is spending of neither. What accounts lie
     there is the other person's to say, so access one way counts for nothing, the owner's own
     classification stands, and the spending report and the burn say how many outflows were left out so
     and what they are worth. An editor classifies under the owner's categories, not under their own,
     and not an outflow whose arrival the owner confirmed: only the owner can confirm it again.
  10. A guest learns nothing of what is outside the portfolio: not that another account of the owner
      cannot be read, nor its id, nor the other end of a swap that lies elsewhere. Where that makes an
      answer incomplete, it says that it is incomplete and not why. From the configuration of a rule the id
      of an account outside is cut where it is a whole value, an item of a list or a key, and so is a
      field called after an account that names one not in the portfolio; an id inside a longer string is
      not looked for and stays. An editor does not save the configuration of a rule something was cut
      from, as the owner would lose it: they are told that it holds what they are not shown, and not
      what. A viewer is shown of the owner's
      categories those the portfolio uses. One number for all has a price in this: a transfer to an
      account of the owner's elsewhere is in the ledger and not among the spending, so a guest can tell
      which addresses are the owner's; an address can be guessed and confirmed the same way by planning
      an outflow to it; a transfer left out because its receiver and the owner opened portfolios to
      each other tells the guest that the two did; and a market called too thin for a small position says that the owner holds
      more of the asset elsewhere.
  11. Which portfolios count in a person's total and in their runway is that person's choice and lives
      in their settings; access alone puts nobody's money into anybody's sums. Two people who count the
      same portfolios are given the same figures: each portfolio is valued and its spending judged by
      its own owner, whoever adds them up. One thing the owner's marks do change for the others: a
      market is weighed against the position with all the owner has of the asset in portfolios that count
      somewhere for them, and in the position's own. Taking another portfolio out of both figures can
      give a position its price back, and marking one to count can take it away, so a guest who sees a
      small position gain or lose its price can tell that the owner changed what they count, and a guest
      of two portfolios with one asset can sometimes tell which of them the owner counts. The price of
      a position does not depend on what it is asked for with: a portfolio, the total and the runway have
      one. That has a price too: two portfolios that count nowhere for their owner are each weighed
      without the other, and somebody who counts both may be given more of an asset than its market takes.
  12. A budget is what a portfolio is meant to spend in a calendar month (UTC): an amount and a currency,
      two fields of the portfolio (the owner's decision of 2026-12-24). It is a guide and stops nothing.
      It comes with the portfolio, so whoever may read that reads it, and SetBudget alone writes it, for
      the owner and an editor: an ordinary edit of the portfolio, an old client's too, leaves it as it
      is. Who changed it and what it was before is not kept.
  13. What was spent of a budget is the spending report of the portfolio over the month, in the budget's
      currency, so nothing in it is the reader's and there is no answer of its own for it. What nobody
      has classified counts as spent, and one-off spends stand apart.
  14. The runway has two lengths: by what is spent, and as it would be if every budget were kept. In the
      second a budget stands for all the regular spending of its portfolio, and the rest counts by what
      is spent there. A figure known in part is given with a note, in either: what is not read may cost
      more. There is no number only where too few months are read for an average and spending was seen there,
      or no budget could be valued: it is there whenever the first is. A
      budget whose currency has no rate counts for nothing, and its portfolio by what is spent.
  15. The monthly figure a person once set by hand (the setting `burn.v1`) is gone: two ways to say what
      is meant to be spent would disagree.
  16. The payee of an imported event is the owner's alone, whatever the level (2026-12-26): it is a
      line of their bank statement, a person's name among them, where a `counterparty` is an address,
      which a guest sees. A guest who searches by payee is refused with `PermissionDenied`, as the
      number of answers would tell what the answer leaves out. An editor therefore classifies such an
      outflow by its date and amount.
- **Rejected**:
  - *A household: a group of people, and a mark on a portfolio that shares it with the group.* One
    more notion for the same result, one group per person, and no way to let somebody look without
    letting them in on everything shared.
  - *Accounts of several people in one portfolio.* It changes three composite keys, and the accounts
    of whoever leaves drop out of the portfolio's history.
  - *Everyone with access is equal.* A portfolio could not be shown without the right to change it.
  - *Inviting by email.* On an instance with open sign-up it lets in whoever took the address first.
  - *One length by the budget.* It deceives as soon as the budget is overspent.
  - *A budget as a rule of the portfolio, or in a table of its own, with a history of changes.* Nothing
    runs it and it needs no status, schedule or type; of a rule it would use only the portfolio, and
    every write of a rule would have to make an exception for it. Nobody asked for the history.
  - *Checking access in an interceptor.* A request names a holding, an event or an account; which
    portfolio it is in is known only after the row is read.
- **Consequences**:
  - ➕ Ownership, provider keys, unattended sync and the database constraints do not change.
  - ➕ Deleting a portfolio or a person takes the access with it, whichever version runs: the
    database does it.
  - ➖ A ledger names addresses, so giving access shows where the portfolio's money went.
  - ➖ A person who spends from an account of their own spends outside the shared portfolio, and its
    budget does not see it.
  - The table of rights is held by `TestRPCIsolation`, which gives every RPC a class and calls it as
    somebody it does not belong to; a viewer and an editor become two more callers there.

---

## 10. Quality Requirements

### 10.1 Quality Tree

```
System Quality
├── Performance
│   ├── HTTP API response time < 200ms (95th percentile)
│   ├── gRPC response time < 50ms (95th percentile)
│   ├── Throughput > 1000 RPS
│   └── Voice processing < 3s
├── Availability
│   ├── 99.9% uptime
│   ├── Graceful degradation on external API failures
│   └── Health checks for monitoring
├── Security
│   ├── Authentication (psina: cookies or PAT)
│   ├── Authorization (user-scoped operations)
│   ├── Encryption (TLS + database encryption)
│   └── Audit logging
├── Scalability
│   ├── Horizontal scaling readiness
│   ├── Database connection pooling
│   └── Stateless services design
└── Usability
    ├── Intuitive Telegram commands
    ├── Voice control
    └── Automatic notifications
```

### 10.2 Quality Scenarios

**Performance:**
- **Scenario**: Peak load of 100 concurrent Telegram Bot users
- **Metric**: 95th percentile response time < 500ms for portfolio commands
- **Current State**: Architecture ready, load testing required

**Security:**
- **Scenario**: Unauthorized portfolio access attempt
- **Metric**: 100% blocking of unauthorized requests
- **Current State**: JWT + API key mechanisms implemented

**Reliability:**
- **Scenario**: External price data API unavailable for 30 minutes
- **Metric**: System continues working with cached data
- **Current State**: Graceful degradation implementation required

---

## 11. Risks and Technical Debt

### 11.1 Identified Risks

| Risk | Probability | Impact | Mitigation |
| --- | --- | --- | --- |
| External API rate limit exceeded | High | Medium | Circuit breaker + caching + multiple providers |
| Data inaccuracy from price providers | Medium | High | Data validation + multiple sources + alerts |
| Monolith scaling issues | Low | High | Ready architecture for microservice split |
| API key security breach | Medium | Critical | Encryption + rotation + audit + least privilege |

### 11.2 Technical Debt

#### Debt 1: No automation engines

- Description: CRUD, valuation, price fetch, account sync and the cron scheduler are implemented.
  Remaining stubs: GetPortfolioPerformance. The execution
  mechanism (`internal/execution`) runs DCA on paper; rebalancing, stop-loss and withdrawal have
  no engine (Unimplemented), and no venue places real orders.
- Impact: Automated strategies run only as paper trading on manual accounts.
- Resolution Plan: the remaining engines; real venues (exchange orders, multisig proposals) as
  further modules of the same mechanism, bringing waiting execution states with them.

> **Closed since 2026-08-01**, kept out of the list so it does not read as open:
> a quote with no market behind it no longer values a holding (ADR-009,
> `internal/marketdepth`), and a quote older than the freshness policy is named in the
> coverage block instead of passing as current (§8.3, `internal/pricefresh`).

#### Debt 2: Lack of comprehensive monitoring

- Description: The backend can serve metrics, and a dashboard and alert rules ship with it
  (`docs/monitoring.md`). They are off by default, and the production instance keeps them off.
  Database, host and auth service metrics are not covered.
- Impact: Where metrics are off, problems are found by reading logs.
- Resolution Plan: none for now; the support in the code is what was wanted.

#### Debt 3: No end-to-end test of the deployed shape

- Description: The production shape is checked: the monolith smoke suite runs on every PR. The
  split is checked only in part. On every PR, depguard forbids cross-domain imports,
  `cmd/eye/ports.go` keeps each port a subset of its generated client, and the loopback stand
  sends every cross-domain call over the wire. Nothing checks table ownership (all 23 tables
  share `public` and one role), and nothing runs the domains as separate processes.
- Impact: The edges §8.6 lists (credentials, users, scheduler, rate budgets, asset merge) break
  only in a split deployment, and no test would see them.
- Resolution Plan: the two missing checks in ADR-013 decision 6. Grant integration tests on
  per-domain schemas and roles run on every PR; the N-container stand runs on push to main and on
  labelled PRs. Done when both are green and revoking one grant turns them red.

#### Debt 4: Volume-weighted provider budgets

- Description: The quota accounting understands "one request = one unit". Rate pacing can weigh
  a request (`WithCost`, used by Alchemy), but volume quotas still count requests: Moralis bills
  in compute units, Alchemy's monthly allowance is in compute units and Binance meters request
  weight, so their budgets carry no `Quota` at all and are effectively untracked.
- Impact: Those two providers can be exhausted without the system noticing in advance.
- Resolution Plan: weighted cost per call, and reading the provider's own remaining-budget headers
  where they exist (`X-MBX-USED-WEIGHT-*`).

#### Debt 5: No per-asset RBAC on the shared catalogue

- Description: Every write to `assets` and `prices` is role-gated (§8.1): admin-only, with the
  in-process sync additionally admitted where it reports what a provider said. What is missing is
  anything finer than the admin role — there is no per-asset ownership or delegation, so a user
  cannot be allowed to edit one asset (for instance one only they hold) without being admin.
- Impact: With more than one user, fixing a catalogue row for a non-admin means asking an admin.
  Not a security hole: a non-admin cannot edit the catalogue directly; prices reach it only
  through the sync, as a provider reported them.
- Resolution Plan: per-asset RBAC; user-scoped assets stay private. Done when a non-admin can
  edit an asset they are granted, and still cannot edit one they are not.

#### Debt 6: No upgrade path for an instance that already has data

> **Closed 2026-09-02** — deploys run `atlas migrate apply` against the
> ordered files in `migrations/`, baked into the release image beside the binary and
> recorded in `atlas_schema_revisions` (kept in its own `atlas` schema). An instance can
> say which schema it is on, a deploy runs only what that instance has not run, and no
> deploy can drop a column because a migration contains only what somebody wrote into it.
> `schema.hcl` remains the authoring surface; `TestMigrationsMatchSchema` fails the build
> when a schema change arrives without its migration.
>
> **Not closed by it:** a database created before this has no revision history, so it must
> be baselined once, by hand, to the version it already matches — the deploy playbook
> refuses and prints the procedure rather than guessing. And a backfill still has nowhere
> to live except a migration file: there is no place for one that must run *between* two
> schema states with application logic in between.

- Description: `atlas schema apply` ran on deploy against the declarative `schema.hcl` and
  computed its diff against whatever that instance currently held. There was no revision table,
  no versioned migration catalogue and no place for a backfill to live, so an instance could not say
  which schema it was on and a declarative apply would drop a column the target schema stopped
  describing.
- Impact: Blocked anyone else running this — and blocked beta gate 4. Every deploy whose
  `git diff <last-tag>..main -- schema.hcl` was non-empty was read by hand, once, by the only person
  who knew what the plan should say.
- Resolution Plan: a versioned migration catalogue plus a revisions table,
  baselined from the current declarative schema.

> **Closed 2026-08-21** — a valuation no longer reads one page of holdings.
> `allHoldings` follows the store's cursor to exhaustion, so a portfolio larger than one
> page is valued over all of it (`internal/service/portfolio/handler.go`). The same read
> backed two other paths that were quietly bounded the same way: portfolio performance,
> and the existing-rows map in `upsertSyncedBalances` — where a missed row is not a
> position left out of a total but a position **created twice**, because adoption never
> saw the row it should have adopted.

#### Debt 7: Asset merge writes across domains in one transaction

- Description: `MergeAssets` (MarketDataService) repoints holdings, ledger legs, income payers and planned expenses (portfolio)
  and rule configurations (automation) in the same transaction that deletes the duplicate
  catalogue row, through the marketdata store. Its counterpart: a rule write checks the assets
  its configuration names against `assets` under the same rules table lock, through the
  automation store. That store also reads `accounts` and `portfolios` for the account ids a guest is
  not shown in a rule.
- Impact: valid only while every domain shares one database; per-domain schemas (Debt 3) would
  forbid it, and a split deployment would have no way to run the merge.
- Resolution Plan: a cross-service merge protocol (each owner repoints its own rows, then the
  catalogue deletes) when per-domain schemas land.

---

## 12. Glossary

| Term | Definition |
| --- | --- |
| **Asset** | Financial instrument: cryptocurrency, stock, bond, derivatives |
| **Holding** | Current position of a specific asset within an Account |
| **Account** | User's connection to an exchange, wallet, or broker |
| **Budget** | What a portfolio is meant to spend in a calendar month (UTC): a guide, two fields of the portfolio (ADR-015) |
| **Portfolio access** | A right to view or edit somebody else's portfolio, given by its owner (ADR-015) |
| **Rule** | Portfolio automation rule (DCA, rebalancing, stop-loss, withdrawal) |
| **RuleExecution** | Single run of a Rule, with status and the ledger events it journaled |
| **Ledger event** | One thing that happened to an account (trade, transfer, deposit, income, ...) at `executed_at`, with one leg per asset it moved |
| **ValuationCoverage** | Block on a valuation response naming the holdings it could not price |
| **Identity verdict** | The scam filter's judgement of an asset: `unknown`, `legit`, `suspect`, `scam`, `impersonation` |
| **Quarantine** | Holdings excluded from sums by a scam/impersonation verdict; still synced and visible |
| **External ref** | An asset's identifier in another namespace: a contract, a provider coin id, a FIGI |
| **Provenance** | `source` + `import_id` stamped on imported rows, distinguishing them from synced data |
| **Connect-RPC** | Protocol from Buf that serves gRPC and browser-compatible HTTP API from one server |
| **h2c** | HTTP/2 cleartext — HTTP/2 without TLS, used for Connect-RPC behind a TLS-terminating proxy |
| **psina** | External service responsible for user management and authentication |
| **Price Provider** | External service providing price data (CoinGecko, Binance, etc.) |
| **Graceful Degradation** | Continued operation with limited functionality during failures |
| **Circuit Breaker** | Pattern protecting against cascading failures when external services are unavailable |

---

**Document Version**: 1.14
**Last Updated**: 2026-11-15
**Owner**: foxcool
**Status**: Active
