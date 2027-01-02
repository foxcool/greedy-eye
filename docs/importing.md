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
| `liquidity` | `liquid` or `locked`, for money: see [Bank statements](#bank-statements). Leave it out when the user did not say |

PDF and screenshots parse worse than CSV: when confidence in a row is low,
show the parsed table to the user *before* even the dry run.

### 3. Dry run

`eye_import_positions` with `account_id`, the full `positions` JSON array,
and `dry_run=true` (the default). The response is a per-item plan:

- `IMPORT_ACTION_CREATE` — new holding (and `asset_created` if the asset
  does not exist yet);
- `IMPORT_ACTION_UPDATE` — existing holding, the amount or the liquidity will
  change (`previous_amount` → `amount`; `previous_liquidity` → `liquidity`, only
  when that changes);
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
counter, USDT out fee. An optional `payee` keeps whom the event paid or was paid
by, as the export names them; `eye_list_ledger` and
`eye_list_unclassified_outflows` return it and find events by a part of it, in any
letter case. It plays no part in telling duplicates, and a repeated import does not
add it to an event already recorded. Without `external_ref` an event is a duplicate when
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

## Bank statements

The server reads no statement of any bank. You do, from the PDF or the CSV, and
write the rows with the tools above. This works for any bank.

### The account and its balance

One manual account per bank account, per currency. Its balance is one position in
that currency, `asset_type` `forex`, with the closing balance of the statement as
`amount` and `decimals` 2.

Ask the user whether the money can be spent at once, and pass `liquidity`:
`liquid` for a current or savings account, `locked` for a deposit with a term. Only
liquid money is in the runway. Do not tell it from the currency or the name of the
account: without an answer leave the field out, and the money is in the total and
in no runway. A later import without the field keeps the mark. A `liquid` mark is
lost when the account is turned into a synced one: from then on the source says how
soon the money can be spent, or nobody does. A `locked` position stays beside the
source's balance unless the source reports locked money itself. Should several
positions of one asset be left on the account then, `eye_sync_account` and
`eye_get_account_health` name the ones entered by hand: ask the user which of them
the source's balance replaces, and delete those (`eye_delete_holding`). An account
holds one position per asset, so a deposit in the same currency needs an account of
its own.

A credit limit is not money, nor is what a card "has available": record neither. A
debt on a card is not kept, since an amount cannot be negative.

### Check the rows before the dry run

Opening balance + everything in - everything out must equal the closing balance,
to the cent. A statement without balances usually gives totals of money in and out:
check against those. **When they differ, stop**: a row was lost or misread. Find it
or show the user the difference. Never make up a row to close it.

### The rows

Each row is one event of `eye_import_transactions`. A purchase:

```json
{"kind": "withdrawal", "executed_at": "2026-11-03T14:20:00+07:00",
 "external_ref": "mybank-1234:202611030042", "payee": "CORNER SHOP",
 "legs": [{"asset_id": "<id of the currency>", "direction": "out",
           "role": "principal", "amount": "250.00", "decimals": 2}]}
```

- `asset_id`, not `symbol`: a symbol is looked up as a cryptocurrency.
- `amount` is what left the account, in its currency, also when the shop charged in
  another.
- `executed_at` has the offset of the bank's time zone. With a date and no time,
  use noon UTC, so that the row stays in its month: months are counted in UTC.
- `payee` is the shop or the person as the statement writes them, or a number when
  that is all there is. When the bank does not say, leave it out.
- A charge of the bank is a `withdrawal` with a `principal` leg too: a leg with the
  role `fee` is not counted as spending. Money in is a `deposit`.
- Do not record the same row with `eye_import_outflow` as well: the two do not see
  each other's `external_ref`.

**`external_ref` decides whether overlapping statements double.** Take the bank's
own id of the operation when there is one. Otherwise build one from what the next
statement will print the same way: account, date, time, amount, the balance after
the operation. Without a balance, two equal rows of one day need a number: the
first, the second. Never use the page, the line number in the file or the
date of the import. Without any `external_ref` two equal purchases of one day are
taken for one, and the second is lost.

Record every row, the small ones too, each with an `external_ref` of its own. Never
add rows up into one event: an overlapping statement would bring them again one by
one. What is worth asking about is decided when the rows are classified, below.

### Refunds

Money that comes back does not lower the spending: a purchase stays in it whatever
is refunded later. Do this after the check of the sums, which is made on all rows:

- **Refunded in full in the same statement**: record neither the purchase nor the
  refund. If the purchase is already recorded, from an earlier statement, do as in
  the next case.
- **Refunded in part, or in a later statement**: record the refund as a `deposit`
  and tell the user that spending is overstated by its amount.

### Tell spending from own transfers

Rows arrive unclassified, and unclassified outflows count as spending. List them
with `eye_list_unclassified_outflows` (`account_id`, or `payee` to take similar ones
together), ask the user, and record the answers with `eye_classify_outflows`:

| row | `kind` |
|---|---|
| purchase, bill, charge of the bank | `spend` |
| cash from an ATM | `spend`: nobody records what the cash went on |
| transfer to another account of the user | `own_transfer` |
| repayment of a credit card | `own_transfer`; the purchases of the card are the spending, so import its statement too, to a manual account without a position |
| top-up of a prepaid card | `own_transfer`, in the same way |

If the user has no statement of the card, its purchases are recorded nowhere. Say
so, and ask whether to leave the repayment as spending.

The user needs to see where the money goes, not every coffee. Ask about the large
and the regular payments and give each its category. Put all the rest under one
common category that the user picks, without asking about every row.

### Withdrawals of stablecoins that came to the bank

A wallet's transfer to an exchanger, and what was then paid from the bank, are the
same money, and both count until you say otherwise. Match each withdrawal with a
credit in the statement: the credit comes within minutes to hours and is worth
about the same. Show the user the pairs, and on their word classify the withdrawal
as `own_transfer`. The rows of the statement are the spending then.

- **Only for the period an imported statement covers.** With the withdrawal marked
  and no rows in its place, the month looks cheap and the runway too long. So first
  commit the statement, then mark the withdrawals, and leave those outside it.
- A withdrawal sold for cash never came to the bank. It stays spending.

### Check the result

`eye_get_burn` and `eye_spending_report` for the period:

- a warning that nothing is recorded on the account in some month means that a
  statement is missing, or that the month was quiet. The warning takes no month out
  of the average, so ask the user which it is;
- with manual accounts only and no wallet whose transfers are read, there is no
  observed burn, however many statements are imported: every month has the gap "no
  wallet's transfer history is being read". `eye_spending_report` still gives the
  sums by month and category. Tell the user so;
- `price_gap` on the currency means that it has no rate in the display currency near
  the date of a row. Its month is not covered and is left out of the burn. When the
  currency is new to the instance, or the display currency is, an admin loads past
  rates once with the RPC `BackfillCbrRates`.

`eye_get_runway` has the balance in `liquid_value`, and in the stable part as well.

## Reconciling against a fresh export

When the user brings a *new* export for an account that was already imported,
do not just re-import: reconcile. Pass `full_snapshot=true` to
`eye_import_positions` — the batch is then treated as the complete position
list for the account:

- positions in the export behave as usual (create / update / skip);
- holdings **absent** from the export are planned as `IMPORT_ACTION_DELETE`
  with their symbol and previous amount, and closed on commit;
- the commit plans again on what the account holds at that moment, so it also
  closes a position that appeared after the plan was shown. The answer lists it as
  `IMPORT_ACTION_DELETE`: compare its deletions with the plan, and tell the user
  about any that were not in it;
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
| `failed_precondition: batch import requires a manual account` | target account is a wallet/exchange — imports only go to manual accounts. With `its type was changed while the import ran`, it became one before the commit, and nothing was written |
| `symbol X is ambiguous across markets` | pass `market` explicitly |
| `invalid value "equity" for asset_type: expected one of ...` | the error lists every accepted value — pass one of them; short forms (`fund`), full names (`ASSET_TYPE_FUND`) and the `etf` alias all work |
| `invalid_argument: market is required for this asset type` | non-crypto asset without `market`; required even when the asset already exists |
| item error `asset X not found` (transactions) | import positions first or create the asset explicitly |
| item error `duplicate asset in batch` | the export lists one asset twice — merge rows before importing |
| item error `the account has 2 positions in this asset: ...` | nothing was changed. Show the user the rows it names and ask which one to keep; delete the other (`eye_delete_holding`) or keep it on an account of its own, then import again |
| item error about fractional digits | raise the item's `decimals` (default 8, at most 36) to fit the amount's precision |
| item error `invalid amount "1e-7": not a plain decimal of at most 50 integer and 36 fraction digits` | rewrite the amount as in rule 3 (in a transaction the message starts with `leg N:`) |
| item error `liquidity "staked": expected liquid or locked` | pass one of the two, or leave the field out |
| `payee is longer than 512 characters`, `payee has a zero byte in it` | keep the name alone |
| item error `decimals 37 is above the maximum 36` | pass `decimals` of 36 or less (in a transaction the message starts with `leg N:`) |

Batch limit is 500 items per call; split bigger exports.
