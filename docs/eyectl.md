# eyectl: the client program

`eyectl` gives access to a greedy-eye instance: portfolios, prices, spending,
imports. One set of actions is offered three ways: as commands in the terminal, as
an MCP server for an AI assistant, and as calls with JSON arguments for any other
program. It is a separate program from the server `eye` and knows
nothing of its database, provider keys or adapters. Every action is a Connect-RPC
call to the backend, so `eyectl` holds no state of its own.

The tools used to live in the repository `greedy-eye-mcp`, whose last release is
v0.18.0. See [Moving from greedy-eye-mcp](#moving-from-greedy-eye-mcp).

## Install

Every release of this repository carries archives `eyectl_<os>_<arch>.tar.gz` for
linux and darwin, amd64 and arm64, next to the server image of the same tag:
[releases](https://github.com/foxcool/greedy-eye/releases). To build it from a
checkout:

```bash
make eyectl           # -> bin/eyectl
```

## In the terminal

```bash
export GREEDY_EYE_BACKEND_URL=https://your-eye-host GREEDY_EYE_AUTH_TOKEN=psn_...

eyectl help                                  # every command
eyectl get-burn --help                       # what one does, and its flags
eyectl get-burn --quote-asset-id EUR
eyectl list-assets --tags defi --tags l2     # a list is a repeated flag
eyectl delete-holding --holding-id <uuid>          # shows the plan
eyectl delete-holding --holding-id <uuid> --write  # does it
```

A command is an MCP tool: `eye_get_burn` is `get-burn`, its argument
`quote_asset_id` is `--quote-asset-id`. Both are read from the tool's schema, so a
new tool is a command at once. Where a tool's text says `dry_run=false`, the
terminal says `--write`.

The answer goes to stdout, what went wrong to stderr. The exit code says which:

| Code | Meaning | stdout | stderr |
|---|---|---|---|
| 0 | Done, or the plan is shown | the answer | empty, or a `note:` or `warning:` |
| 1 | Failed: nothing of what was asked is done | empty, or the answer that says so | the reason |
| 2 | The command line is wrong; the backend was not asked | empty | the mistake |
| 3 | Done in part (only with `--write`) | the answer | what is not done, a line each |
| 4 | Outcome unknown (only with `--write`): the write was sent and no answer came | empty | `OUTCOME UNKNOWN` and why |

**Do not repeat a write after code 4 before looking.** The time ran out, the
connection broke or a proxy gave up, and the backend does not stop when its caller
hangs up: the account may exist already, the sync may still be running. Read the
current state first. A write that found no backend to connect to ends with 1, and a
read or a plan never ends with 4. Over MCP the error text says the same.

Some writes report failures inside an answer that is otherwise a success: a sync
that could not read a chain, an import with a refused row, a price source that was
not asked. With `--write` these end with 3, or with 1 when nothing at all was
written. A row that was already as asked counts as done. So does a price source
with nothing due. A source whose assets are all deferred (`all_deferred`: it had no
price for them lately, and they wait for their next turn) is named in a note and is
not a failure. A plan ends with 0 even when it lists rows that would fail.

## For other programs and agents

```bash
eyectl tools                                 # all tools with their JSON schemas
eyectl tools eye_get_burn                    # one of them
eyectl call eye_get_burn '{"quote_asset_id":"EUR"}'
eyectl call --write eye_import_positions - < positions.json
```

`eyectl tools` prints what `tools/list` of the MCP server answers. `call` takes the
same arguments an MCP client would send, and the exit codes are those of the
commands. Two things differ from MCP: an argument the tool does not have is an
error, and only `--write` commits. `dry_run=false` in the JSON
without the flag is refused.

`--write` guards against a mistake, not against the caller: whoever holds a token
can write with it.

## Connecting an MCP client

The client starts the program itself and talks to it over stdin/stdout; logs go
to stderr.

```json
{
  "mcpServers": {
    "greedy-eye": {
      "command": "/absolute/path/to/eyectl",
      "args": ["mcp"],
      "env": {
        "GREEDY_EYE_BACKEND_URL": "https://your-eye-host",
        "GREEDY_EYE_AUTH_TOKEN": "psn_..."
      }
    }
  }
}
```

### Moving from greedy-eye-mcp

Change `command` to the path of `eyectl` and add `"args": ["mcp"]`. The
environment variables, the tool names and the answers are the same.

## Which build is running

`eyectl` and the backend are released by one tag, so the version of `eyectl` names
the backend it was built with. It is stated in four places:

- `eyectl version`;
- the `build` field of the `starting MCP stdio server` line on stderr;
- the `version` of the MCP server info, returned on connect;
- the tool `eye_get_server_version`.

The string looks like `0.38.0 (commit 0123456789ab, built 2026-03-04T05:06:07Z)`. A
plain `go build` is not stamped: it reports `dev` and the revision Go embeds, with
`-dirty` for a modified tree. The version of the backend that answers is a
different question; `GET /eye/health` says it.

An `eyectl` older than the backend does not see fields added since; one newer than
the backend gets `unimplemented` from an RPC the backend does not have.

## Configuration

All configuration is via environment variables:

| Variable                  | Default                  | Description                                            |
| ------------------------- | ------------------------ | ------------------------------------------------------ |
| `GREEDY_EYE_BACKEND_URL`  | `http://localhost:8080`  | Base URL of the backend. With a token: `https://`, or plain `http://` to this machine only, see [Where the token goes](#where-the-token-goes). |
| `GREEDY_EYE_ALLOW_HTTP`   | `false`                  | `true` lets the token go over plain `http://` to another machine, see [Where the token goes](#where-the-token-goes). Anything but `true` and `false` is an error. |
| `GREEDY_EYE_AUTH_TOKEN`   | _(empty)_                | psina personal access token, sent as `Authorization: Bearer`. Required behind psina ForwardAuth; empty for direct-to-eye dev. |
| `BACKEND_PROTOCOL`        | `connect`                | `connect` or `grpc`.                                   |
| `REQUEST_TIMEOUT`         | `30s`                    | Per-call timeout to the backend, for every call but an account sync. |
| `SYNC_TIMEOUT`            | `4m`                     | Timeout of `eye_sync_account`, which can read a wallet's whole transfer history. The backend stops a sync by itself after 3 minutes. The MCP client may have a shorter tool timeout of its own. |
| `ENABLE_MUTATIONS`        | `false`                  | `eyectl mcp` only: also offer the write tools (manual accounts, batch import, asset triage, spending). In the terminal every action is available and `--write` commits. |

### Where the token goes

To `GREEDY_EYE_BACKEND_URL`, and not in clear text over a network unless you allow it:

- With a token set, an `http://` address is refused unless its host is `localhost`
  or a loopback address (`127.0.0.1`, `[::1]`). Other names are refused even when
  they lead to this machine. For the
  [self-hosted stack](../deploy/selfhost/compose.yaml) on the same machine that
  means `http://localhost:8080` and not `http://eye.localhost:8080`.
- `GREEDY_EYE_ALLOW_HTTP=true` allows any `http://` address. It is meant for an
  instance reached over a VPN that already encrypts the traffic, or in a trusted
  network of your own. Elsewhere anyone on the way can read the token and use it. No
  address is allowed by its look: private ranges and `.local` names are the same in
  a stranger's Wi-Fi. Each start then says on stderr where the token goes in clear
  text.
- With that and `HTTP_PROXY` set, `BACKEND_PROTOCOL=connect` sends plain `http://`
  requests through the proxy, which sees the token too, and the way to it may be
  outside the VPN. Name the host in `NO_PROXY` to go past it.
- Without it, use `https://` or a tunnel:
  `ssh -L 8080:<address it listens on>:8080 <host>` and then `http://localhost:8080`.
- A redirect is never followed, `GREEDY_EYE_ALLOW_HTTP=true` or not. The error names
  where it leads; set the address of the backend itself. A write answered with a
  redirect was not carried out.

### Minting an auth token

The backend sits behind Traefik with a psina ForwardAuth middleware. Mint a
long-lived **personal access token** and put the returned `psn_...` secret in
`GREEDY_EYE_AUTH_TOKEN`. Two ways:

- **Frontend** — the `/settings` page (Access tokens) creates, lists, and revokes
  tokens; the secret is shown once.
- **API** — `auth.v1.AuthService/CreatePersonalAccessToken` (authenticated with a
  normal access token); revoke via `RevokePersonalAccessToken`.

## Tools

Read-only by default. Names are namespaced with `eye_`.

- `eye_list_assets` (filter by `identity_verdict` to review the scam-filter quarantine), `eye_get_asset`
  (names the canonical asset of a linked row and the members of a canonical one in
  `underlying`, `members` and `link_note`)
- `eye_list_asset_candidates` (pairs of same-symbol assets that may be the same
  real thing, with the signals for choosing between a merge and a link; paged,
  admin-only, recommends nothing)
- `eye_get_latest_price` (adds a human-readable price), `eye_list_price_history`
- `eye_get_yield_rates` (what DeFi pools, US Treasuries, RUONIA, OFZ and
  corporate bonds pay per year, each with its premium over the risk-free rate of
  its own currency or the reason it has none; the first 10 of each kind unless
  `limit` says otherwise. A high rate is shown as a sign of risk, and the tool
  gives no investment advice)
- `eye_get_yield_alerts` (rate jumps and money leaving a DeFi pool; open events,
  or everything raised since a given time, with a count of the pools that could
  not be measured)
- `eye_list_portfolios`, `eye_get_portfolio`, `eye_list_accounts`, `eye_list_holdings` (without a
  portfolio, `eye_list_holdings` is what the user counts in their total, by their own
  marks, and `holdings_note` says what that leaves out)
- `eye_calculate_portfolio_value` (adds a human-readable total and a `coverage_note`; without a
  portfolio it is the user's total: the portfolios they marked for it and their accounts in none,
  as `scope_note` says)
- `eye_income_report` (income by month, kind and asset with the tax withheld; of a portfolio, of an
  account or, with neither, of what the user counts in their runway)
- `eye_list_rules`, `eye_get_rule`, `eye_simulate_rule` (dry-run only)
- `eye_get_heatmap` (portfolio treemap: value-sized, change-%-colored nodes;
  a node without `color_value` has no known change, `0` is a price that stood still;
  linked assets share one leaf that lists them in `members`, `split_rows=true`
  draws them apart)
- `eye_get_account_health` (per account and price source: whether it produces
  anything and if not, why; restated in a `health_note`)
- `eye_list_ledger` (an account's ledger events with their legs, oldest first;
  filter by asset, payee and `executed_at` range; adds leg amounts in asset units; an
  outflow carries its `expense_kind`, `category_id` and `counterparty`, an imported
  event its `payee`)
- `eye_list_unclassified_outflows` (transfers out nobody has classified yet, with
  account, asset, amount, counterparty, payee and transaction hash; filter by
  account, payee and `executed_at` range)
- `eye_list_expense_categories` (the two-level category tree)
- `eye_spending_report` (spending by month and category, with the unclassified
  part and the outflows no price covers named)
- `eye_get_burn` (what a month costs: the observed average, with the covered
  months, the unclassified share and the accounts whose spending is not seen;
  `UNKNOWN` when too few months are covered)
- `eye_get_budget` (how the monthly budget of one portfolio stands in a month: the
  plan, what was spent and what is left)
- `eye_list_planned_expenses` (the one-off expenses the user expects, with the
  overdue ones marked)
- `eye_get_expense_forecast` (money needed for the next N months: burn times N
  plus the planned expenses; names the overdue plans and the plans with no rate,
  which no total includes, and gives no total when the burn is unknown)
- `eye_get_runway` (how many months the liquid money lasts: with the income,
  without it, and on the stable part alone, and as it would be if the budgets were
  kept; a length that cannot be stated has a status and a reason and no number)

Both valuation tools cover **priced holdings only**: a position with no usable
quote stays out of the total and draws no tile. They report what is missing in
`coverage` (counts plus a capped list, with a reason per holding) and restate it
in plain words in `coverage_note`, so an assistant summarising the result
qualifies the number instead of presenting a partial total as the whole
portfolio.

With `ENABLE_MUTATIONS=true`, write tools for manual portfolio import are added:

- `eye_create_manual_account` — account without a connector; positions enter by hand or import.
  `dry_run` defaults to **true** and warns when the name is taken
- `eye_find_or_create_asset` — find-first asset resolution by (symbol, market, type); `dry_run` defaults to **true**, commit with `dry_run=false`
- `eye_fetch_external_prices` — refresh prices from external sources (spends provider quota)
- `eye_sync_account` — re-read one account from its source (calls the provider, upserts holdings).
  This one and `eye_fetch_external_prices` move no funds but spend provider quota, so `dry_run`
  defaults to **true** here too and asks no provider. The backend has no dry run for either: the
  plan says what would be asked, and `cannot_say` names what it cannot foretell
- `eye_import_positions`, `eye_import_transactions` — batch import with a
  simulation-first contract: `dry_run` defaults to **true** and returns a
  per-item plan (create/update/skip); commit only after the user confirms,
  by repeating the call with `dry_run=false`. Re-importing the same export
  is safe (dedup by `external_id` / `external_ref` or a heuristic). Committed
  positions carry `source=llm_import` and every committed row a shared
  `import_id`. Transactions land in the account's ledger as events with legs.

The full workflow for LLM clients — parsing an export, the dry-run/confirm
contract, verification, failure modes — is in
[importing.md](importing.md).

The same gate adds the **asset triage** tools, for acting on an identity error
rather than only reading one. All four plan under `dry_run=true` by default:

- `eye_unbind_asset_ref` — detach a contract bound to an asset it is not. The
  repair for a counterfeit that merged into a real ticker and inherited its
  price. Frees the contract; the total only changes after `eye_sync_account`.
  A coin id (`coingecko`, `cmc`) is marked released instead of erased, and the
  backend's seed does not assign that asset an id from that source again.
- `eye_set_asset_verdict` — set the identity verdict by hand. Terminal against
  rescoring; `scam` and `impersonation` take every holding of the asset out of
  every total, and `legit` or `suspect` returns them at once.
- `eye_delete_holding` — drop one row. Says so when the row came from sync and
  the next sync will write it back.
- `eye_merge_assets` — fold a duplicate catalogue row into the asset it
  duplicates: holdings, ledger legs, prices, refs, flags, rules and asset links
  move (`members_repointed`, `links_dropped`), the duplicate is deleted.
  Irreversible once committed; the backend refuses when the two are different
  instruments, their positions collide, or the merge would chain asset links or
  put linked assets under a scam or impersonation verdict.

Unbinding and a verdict are deliberately separate actions. A verdict subtracts
the whole asset everywhere; unbinding says one contract is not that asset and
leaves the genuine one alone. Offering them as one control would either hide
real money or leave counterfeit money counted.

Two more tools relate rows without folding them, also under `dry_run=true` by
default:

- `eye_link_asset` — say that an asset is the same real thing as a canonical
  asset, 1:1: a bridged or pegged copy, a listing on another venue. The backend
  refuses a chain of links and a row under a scam or impersonation verdict.
- `eye_unlink_asset` — remove that link.

A link never moves holdings, prices or verdicts and can be undone; a merge
deletes the source row. Derivatives with their own rate or risk (staked or
wrapped coins, LP tokens) must not be linked.

The gate also adds the **spending** tools, which record what the owner says a
transfer out of their accounts was, what they spend and what they expect to
spend. All of them plan under `dry_run=true` by default; the flow is in
[expenses.md](expenses.md):

- `eye_classify_outflows` — mark outflows as spending under a category, a
  one-off spend, a transfer to an own account, or a duplicate.
- `eye_create_expense_category` — add a category or a subcategory.
- `eye_import_outflow` — record by hand, on a manual account, a withdrawal no
  sync can see.
- `eye_set_budget` — set, change or remove the monthly budget of a portfolio.
- `eye_create_planned_expense`, `eye_update_planned_expense`,
  `eye_delete_planned_expense` — keep the one-off expenses the forecast counts.

Money-moving operations (`ExecuteRule`, trading, withdrawals) are intentionally
not exposed, whatever the flag says.

## Decimals

greedy-eye stores balances and prices as raw integers scaled by a `decimals`
field (uint256 on-chain values overflow int64). Tools return the raw value and,
where useful, a `*_human` field with the decimal point applied.

## Recorded calls

`cmd/eyectl/testdata/tool-calls.jsonl` holds calls of every tool: the request, what
the tool asked the backend, what it was told and what it answered. The backend
answers are made up. `go test ./cmd/eyectl` repeats the calls through `eyectl mcp`
and through `eyectl call` and compares the bytes. Three things are normalized, and
`normalize` in `cmd/eyectl/replay_test.go` says why: the build string, the spacing
protojson varies from build to build, and "N days ago".

The records began as calls to `greedy-eye-mcp` v0.18.0. When an answer changes on
purpose, rewrite it and read the diff:

```bash
go test ./cmd/eyectl -run TestReplaysRecordedCalls -update
```

A new tool, or one that asks the backend something else, needs new records. This
makes the whole file anew:

```bash
make eyectl
go test ./cmd/eyectl -run TestReplaysRecordedCalls -record-from="$PWD/bin/eyectl mcp"
```
