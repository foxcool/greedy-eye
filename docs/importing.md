# Importing an export file (guide for LLM clients)

How to turn a broker / exchange / wallet export — CSV, XLSX, PDF, or a
screenshot — into positions in greedy-eye using the MCP write tools. This is
the prompt contract the tools are designed around; follow it literally.

Requires the server to run with `ENABLE_MUTATIONS=true` (otherwise only
read tools are registered).

## Ground rules

1. **Never write silently.** Every import is two calls: `dry_run=true` →
   show the returned plan to the user → explicit confirmation → the *same*
   call with `dry_run=false`. No confirmation, no commit.
2. **Never invent data.** If a row is unreadable, a symbol is unclear, or an
   amount is cut off — ask the user. A wrong number in a portfolio is worse
   than a question.
3. **Amounts are plain decimal strings** in asset units (`"0.5"` = half a
   BTC), not floats and not raw scaled integers: digits with an optional
   fraction (`1234.5`), no exponent (`1e-7`), no leading `+`, no spaces or
   thousands separators, at most 50 integer and 36 fraction digits. `decimals`
   is at most 36. Keep full precision from the source; rewrite a spreadsheet's
   `1.2E-7` as `0.00000012`, and if a value does not fit the limits, ask the
   user instead of rounding it.
4. **One manual account per real-world source** (a broker, a bank, one cold
   wallet). Check `eye_list_accounts` with `type=manual` before creating a
   new one.
5. **Find assets before creating them.** `eye_find_or_create_asset` is
   find-first; for `stock`, `bond`, `fund` and `commodity` always pass
   `market` (`nasdaq`, `moex`, `spbex`, ...) and the correct `type`.
   Only `cryptocurrency` (`crypto`) and `forex` (`forex`) imply a market;
   everything else is rejected without one, *including when the asset
   already exists* — market is validated before the lookup.

## Workflow

### 1. Identify the source and the account

- Ask the user what the export is from if it is not obvious.
- `eye_list_accounts` (`type=manual`) — reuse an existing account for this
  source if there is one.
- Otherwise `eye_create_manual_account` with a recognizable name
  ("IB broker", "cold BTC"), optionally a `portfolio_id` so imported
  holdings join a portfolio by default. It plans first too; commit with
  `dry_run=false`.

### 2. Parse the export

Normalize each position row to:

| field | notes |
|---|---|
| `symbol` | ticker as listed; do not guess close matches |
| `amount` | plain decimal string in asset units (rule 3), full precision |
| `market` | required for stock, bond, fund, commodity: `nasdaq`, `moex`, `spbex`, ... |
| `asset_type` | `stock`, `bond`, `fund`, `commodity`, `forex`; `etf` is an alias for `fund`; omit for crypto |
| `name` | human name from the export; used only if the asset gets created |

PDF and screenshots parse worse than CSV: when confidence in a row is low,
show the parsed table to the user *before* even the dry run.

### 3. Dry run

`eye_import_positions` with `account_id`, the full `positions` JSON array,
and `dry_run=true` (the default). The response is a per-item plan:

- `IMPORT_ACTION_CREATE` — new holding (and `asset_created` if the asset
  does not exist yet);
- `IMPORT_ACTION_UPDATE` — existing holding, amount will change
  (`previous_amount` → `amount`);
- `IMPORT_ACTION_SKIP` — already matches, nothing to do;
- `error` — per-item problem; the rest of the batch is unaffected.

Present this to the user as a short table plus totals ("create 12, update 3,
skip 5, 2 new assets, 1 error"). Amounts in the plan are raw integers scaled
by `decimals` — convert for display.

### 4. Commit

Only after the user confirms: repeat the exact same call with
`dry_run=false` and pass `import_id` from the dry-run response (or your own
UUID) so the whole import shares one batch id. Committed rows get
`source=llm_import` and that `import_id` — this is what makes a future
"undo this import" possible.

### 5. Transactions (optional)

If the export contains trade/transfer history, `eye_import_transactions`
follows the same two-step contract and writes the account's ledger. Each item
is one event: `kind` (trade, transfer_in, transfer_out, deposit, withdrawal,
income, fee, opening), `executed_at` (RFC 3339), `external_ref` (the source's
own id — the primary dedup key) and `legs`, one per asset that moved. A leg
names an existing asset by `symbol` or `asset_id` (transaction import never
creates assets), its `direction` as seen by this account (`in`/`out`), its
`role` (`principal` — what the event is about, `counter` — what was paid or
received for it, `fee`, `income`) and a positive `amount` (same format as
rule 3). A trade of 6000 USDT
for 0.1 BTC with a 6 USDT fee is three legs: BTC in principal, USDT out
counter, USDT out fee. Without `external_ref` an event is a duplicate when
kind, time and every leg match, so re-importing the same export is safe:
duplicates come back as SKIP.

A single withdrawal that is spending is easier to record with
`eye_import_outflow`, which stores its category in the same write; see
[expenses.md](expenses.md).

### 6. Verify

- `eye_list_holdings` with `account_id` — confirm the positions landed;
- `eye_list_ledger` with `account_id` (optionally `asset_id`,
  `executed_from` / `executed_to`) — if transactions were imported, read the
  events back with their legs and match them to the export: committed ones
  carry `source=llm_import` and the `import_id`. Leg amounts in `events` are
  raw integers scaled by `decimals`; `events_human` gives them in asset
  units. Page with `page_token` while `next_page_token` is non-empty;
- `eye_calculate_portfolio_value` — sanity-check the total against the
  export's own total, if it has one. Assets without a price feed (pension
  funds, structured products) contribute nothing to the total until a price
  point exists — say so instead of hunting for a fake price. The response
  names them: `coverage` counts the priced and unpriced holdings and lists the
  latter with a reason, and `coverage_note` says it in words. A gap between the
  export's total and this one is usually that list, not a lost position.

## Reconciling against a fresh export

When the user brings a *new* export for an account that was already imported,
do not just re-import: reconcile. Pass `full_snapshot=true` to
`eye_import_positions` — the batch is then treated as the complete position
list for the account:

- positions in the export behave as usual (create / update / skip);
- holdings **absent** from the export are planned as `IMPORT_ACTION_DELETE`
  with their symbol and previous amount, and closed on commit;
- holdings the user explicitly excluded are never touched;
- if *any* item fails to parse, deletions are suppressed for the whole call
  (`deletions_suppressed=true`) — fix the batch first, a partial parse must
  not close real positions.

Deletions are destructive: list them separately in the plan you show the
user ("these 3 positions are gone from the export and will be closed") and
get explicit confirmation before the commit call.

## Failure modes

| symptom | meaning |
|---|---|
| `failed_precondition: batch import requires a manual account` | target account is a wallet/exchange — imports only go to manual accounts |
| `symbol X is ambiguous across markets` | pass `market` explicitly |
| `invalid value "equity" for asset_type: expected one of ...` | the error lists every accepted value — pass one of them; short forms (`fund`), full names (`ASSET_TYPE_FUND`) and the `etf` alias all work |
| `invalid_argument: market is required for this asset type` | non-crypto asset without `market`; required even when the asset already exists |
| item error `asset X not found` (transactions) | import positions first or create the asset explicitly |
| item error `duplicate asset in batch` | the export lists one asset twice — merge rows before importing |
| item error about fractional digits | raise the item's `decimals` (default 8, at most 36) to fit the amount's precision |
| item error `invalid amount "1e-7": not a plain decimal of at most 50 integer and 36 fraction digits` | rewrite the amount as in rule 3 (in a transaction the message starts with `leg N:`) |
| item error `decimals 37 is above the maximum 36` | pass `decimals` of 36 or less (in a transaction the message starts with `leg N:`) |

Batch limit is 500 items per call; split bigger exports.
