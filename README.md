<p align="center"><img src="docs/logo.svg" width="128" alt="Greedy Eye logo"></p>

# Greedy Eye

Personal investment intelligence platform. Aggregate data from multiple sources, track your portfolio, and make informed financial decisions.

**Website:** [foxcool.github.io/greedy-eye](https://foxcool.github.io/greedy-eye/) — screenshots, what runs inside, and how to start your own instance.

![Go Version](https://img.shields.io/badge/go-1.25+-00ADD8?logo=go)
![License](https://img.shields.io/badge/license-MIT-green)
![Status](https://img.shields.io/badge/status-alpha-orange)

---

## What It Does

Aggregates everything you own — on-chain wallets, exchange accounts, broker
positions, manually entered holdings — into one catalog, prices it, and shows
what the total actually consists of.

Built as a personal, self-hosted system, and as a demonstration of production-shaped
Go architecture for financial data.

---

## Core Capabilities

**Data Aggregation**
- On-chain balances across EVM chains, Substrate, TON, Solana, Bitcoin, Cosmos,
  Tezos and more — one `WalletSyncer` per ecosystem, routed by address shape
- Exchange balances (Binance spot) via the account's own signed API key
- Manual and LLM-assisted import of positions and transactions, with provenance
- Prices from external providers on a budgeted schedule

**Portfolio Truth**
- Multi-account position tracking with per-user ownership enforcement
- Portfolio valuation that **reports what it could not price** (`ValuationCoverage`)
  instead of silently dropping those positions
- Scam-filter verdicts on assets; flagged holdings are quarantined out of totals
  in the open, not subtracted quietly
- Composite asset identity `(symbol, market, type)` plus contract-level identity,
  so a fake token cannot inherit a real ticker's price

**Extensible Architecture**
- Adapter pattern for every external API; credentials live in the database,
  encrypted, resolved per account
- Connect-RPC serves browser-friendly JSON and gRPC from one port
- `eyectl`, a client program for the terminal and, as an MCP server, for an AI assistant;
  see [docs/eyectl.md](docs/eyectl.md)
- Modular monolith that can be split into services by configuration

---

## Technology Stack

**Backend:**
- Go 1.25+, Connect-RPC and Protocol Buffers (h2c on :8080)
- PostgreSQL 17+ with pgx (raw SQL, no ORM)
- Atlas declarative schema (`schema.hcl`)

**Infrastructure:**
- Docker & Docker Compose; Traefik with psina forwardAuth in front
- Testcontainers for integration tests
- Structured logging (slog), Sentry

**Integrations:**
- Prices: CoinGecko, Binance, CBR (FX), MOEX ISS, T-Invest
- On-chain: Alchemy and Moralis (EVM), Subscan (Substrate), tonapi, Helius (Solana),
  Esplora (Bitcoin), Cosmos LCD, TzKT (Tezos), Blockchair
- Notifications: Telegram
- See [docs/providers.md](docs/providers.md) for what each one needs

---

## Quick Start

### Run your own instance

The whole stack (backend, frontend, auth, databases) from published images,
on a machine with Docker, amd64 or arm64.

```bash
curl -O https://raw.githubusercontent.com/foxcool/greedy-eye/main/deploy/selfhost/compose.yaml
curl -o .env https://raw.githubusercontent.com/foxcool/greedy-eye/main/deploy/selfhost/env.example
# fill in the three secrets .env asks for, then:
docker compose up -d
# open http://eye.localhost:8080 and register
```

It answers on 127.0.0.1 only. Sign-up cannot be closed yet, so reach the
instance from elsewhere through a VPN, not an open port: set `EYE_BIND` in
`.env` to the host's VPN address (`env.example` lists what else to set). Wallets on TON,
Bitcoin, Cosmos and Tezos sync with no API keys; see
[docs/providers.md](docs/providers.md) for the rest.
[deploy/selfhost/compose.yaml](deploy/selfhost/compose.yaml) explains each
setting.

### Develop

#### Prerequisites
- Go 1.25+
- Docker (for testcontainers and dev environment)
- Atlas CLI (`curl -sSf https://atlasgo.sh | sh`)

#### Run Locally

```bash
# Clone and start
git clone https://github.com/foxcool/greedy-eye.git
cd greedy-eye

# Start dev environment
make up

# Server (Connect-RPC over h2c — REST + gRPC on one port):
# http://localhost:8080
```

#### Health Check

```bash
curl http://localhost:8080/eye/health
```

#### Run Tests

```bash
make test                    # All tests (unit + integration)
make test-unit               # Unit tests only
make test-integration        # Integration tests (uses testcontainers)
```

---

## Project Structure

```
greedy-eye/
├── api/v1/                # Protobuf definitions + generated code
│   ├── marketdata.proto   # Assets, prices, valuation coverage
│   ├── portfolio.proto    # Portfolios, accounts, holdings, ledger, import
│   ├── automation.proto   # Rules + executions
│   ├── analytics.proto    # Heatmaps
│   └── apiv1connect/      # Generated Connect handlers and clients
├── cmd/eye/               # Binary: wiring, config, provider registration
├── cmd/eyectl/            # Client binary: terminal commands and MCP server
├── internal/
│   ├── adapter/           # External API clients, one package per provider
│   │                      # + ratelimit/ (shared rate and quota budget per key)
│   ├── entity/            # Domain entities and provider interfaces
│   ├── eyectl/            # The client's code; talks to the server over the API only
│   ├── middleware/        # User provisioning, ownership enforcement
│   ├── scamfilter/        # Asset identity scoring and verdicts
│   ├── scheduler/         # Cron: rule schedules + price sweep
│   ├── service/           # Connect handlers: marketdata, portfolio,
│   │                      # automation, analytics, credentials
│   └── store/postgres/    # pgx implementation + integration tests
├── schema.hcl             # Database schema (Atlas, declarative)
├── docs/                  # Architecture, development, providers, client
└── deploy/                # Dev compose; selfhost/ runs the whole stack from images
```

---

## Documentation

- **[Architecture Guide](docs/architecture.md)** — System design, C4 diagrams, service structure
- **[Development Guide](docs/development.md)** — Setup, workflow, release policy
- **[Client program](docs/eyectl.md)** — `eyectl`: use your instance from the terminal, connect an MCP client, the list of tools
- **API reference** — the `api/v1/*.proto` files are the source of truth. Connect-RPC serves them as JSON and gRPC; there is no separate OpenAPI spec (Connect is not covered by the OpenAPI generator).

---

## Development Status

**Alpha, running in production by its author.** One instance, one user, a real
portfolio. The label is not modesty: the number the system reports is still being
made trustworthy, and the numbers built on top of it (spending, runway) are only as
good as it is.

The work is ordered in phases. A later phase computes on top of an earlier one, so
it waits until the earlier one stops lying.

| Phase | Question it answers | State |
|---|---|---|
| 0. The number does not lie | "How much do I have?" — correct, or it says what it left out | Closed by code: one valuation, contract-level asset identity, a quote with no market behind it stays out of the sum, a position too large for its market is held out, duplicates merge or link to their canonical asset |
| 1. Coverage | "Is everything I hold in it?" | Mostly done: EVM chains, BTC, Substrate (incl. Asset Hub), Cosmos, Tezos, TON, Solana, Binance and Gate.io spot, a T-Invest broker account, MOEX / SPBEX / CBR prices. Not yet: global equity quotes, DeFi positions beyond receipts, delisted funds priced from their last print |
| 2. Liquidity | "How much can I spend, and for how long?" | Mostly done: positions carry how soon they can be spent (liquid, staked, unbonding, locked, vesting); the ledger records transfers and broker income; outflows are classified into spending under categories, with a transfer to the owner's own account never counted as one; spending is reported by month and category, the monthly burn is observed over the months the ledger covers, and the runway divides the liquid money by it and names what it could not see; expenses planned ahead are recorded and a forecast adds them to the burn of the next months. The dashboard shows the runway. Not yet: spending in a display currency other than the dollar, when the asset is priced only in dollars |
| 3. Automation | "Do it for me within limits" | Started: a rule engine with DCA on a paper venue and a pending-signature lifecycle. Not yet: rebalancing, stop-loss and real venues |
| 4. Income and intelligence | "What does it earn, and what could it?" | Started: what DeFi pools, bonds and the money market pay is shown beside the risk-free rate, and the pools for the coins held apart; the pools are recorded daily, with alerts on rate jumps and outflows; news headlines are read from feeds. Not yet: optimisation |

Calling this beta needs, beyond the phases: end-to-end tests against a live backend
in CI, and shared ownership of a portfolio. The backend can serve metrics, off by
default ([docs/monitoring.md](docs/monitoring.md)). The upgrade path for someone else's instance is in place: the schema has
an ordered migration catalogue. `schema.hcl` is the authoring surface
(`make migrate-diff name=...` turns an edit into a file in `migrations/`),
`make migrate-apply` runs what a database has not run, `make migrate-status` shows
executed vs pending and `make migrate-drift` what a live database has that
`schema.hcl` does not. An instance created before the catalogue must be baselined
once (`make migrate-baseline version=<migration version>`). Known risks and debt:
[docs/architecture.md](docs/architecture.md) §11.

---

## Development

```bash
make up               # Start dev environment (docker compose)
make migrate-apply    # Run pending database migrations
make test             # Run all tests
make test-unit        # Run unit tests only
make test-integration # Run integration tests (testcontainers)
make buf-gen          # Generate protobuf code
make migrate-diff name=x # Turn a schema.hcl edit into a migration
make migrate-status   # What this database has run, what is pending
```

See [Development Guide](docs/development.md) for details.
To send a change, read [CONTRIBUTING.md](CONTRIBUTING.md).

---

## License

MIT License

---

**Docs:** [Architecture](docs/architecture.md) • [Development](docs/development.md) • API: [`api/v1/*.proto`](api/v1/)
