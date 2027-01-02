# Spending: classifying outflows, the report, the burn, the forecast and the runway (guide for LLM clients)

How to find out, together with the user, what the transfers out of their
accounts were, and how to report what they spend without overstating what is
known. An outflow is a ledger event where assets left an account and
none came back. **Unclassified outflows count towards burn**, so one left
unsorted makes spending look higher than it is.

Reading needs no flag. Writing requires the server to run with
`ENABLE_MUTATIONS=true`.

## Ground rules

1. **Never guess.** An address and an amount do not say what the money was for.
   Show the outflow to the user, ask, and record the answer. Leave out what they
   are unsure of.
2. **Never write silently.** Every write is two calls: `dry_run=true` (the
   default) → show the plan → explicit confirmation → the same call with
   `dry_run=false`.
3. **An outflow in the list is not proof of spending.** Three kinds of own money
   look the same as spending:
   - *Exchange deposits.* The backend does not know the deposit addresses of the
     user's exchange accounts.
   - *Transfers between the user's own accounts.* The backend leaves these out by
     comparing the counterparty with the user's addresses. A transfer recorded
     before the backend kept counterparties has none until
     `BackfillCounterparties` has run on that instance, and until then it is
     listed. That is a backend RPC (v0.35.0) an admin runs once per instance; no
     tool here exposes it. A transfer sent to several addresses never has a
     counterparty. `counterparty_note` counts the rows without one on the page.
     `warnings` says when an account could not be read, which hides its addresses
     too.
   - *Cross-chain swaps.* This is a known flaw: such a swap leaves on one chain
     and comes back on another. The backend (v0.37.0) guesses how much of the
     spending that may be, `possible_swaps`, and goes on counting it. No tool here
     names the pairs. A close time and value do not prove a pair, so ask the user.

   None of these is spending, but the backend cannot tell: each stays in the list
   and **counts as spending** until it is classified. Ask the user, and when they
   confirm that it was their own money, classify it as `own_transfer`.
4. **A page is not the whole list.** There can be well over a thousand outflows,
   mostly from old wallets, and the backend returns no total. Report `page_note`.

## Workflow

### 1. Narrow the list

`eye_list_unclassified_outflows` returns the oldest outflows first. Ask the user
which period and which account matter, and pass `executed_from`, `executed_to`
and `account_id`. For imported rows `payee` narrows it to those whose payee has the
given text in it. There is no filter by asset or counterparty. Page with
`page_token` while `next_page_token` is non-empty; the token stays valid while
rows are being classified. A row takes about 600 bytes, so a full page of 1000
fills a context window: prefer a `page_size` of 100 or fewer.

Each row of `outflows_human` has:

| field | notes |
|---|---|
| `event_id` | what `eye_classify_outflows` takes |
| `executed_at` | when the money left, UTC |
| `account`, `account_id` | the account it left |
| `legs` | asset, amount in asset units, chain; `role` `fee` is a charge, not the payment |
| `counterparty` | the address it went to; absent when unknown |
| `payee` | whom an imported row paid, as its statement names them; absent when it does not |
| `tx_hash` | the transaction, for a synced wallet |
| `external_ref` | the source's own id, when it is not a transaction hash |

### 2. Ask the user

Show the rows as a short table. Rows that share a counterparty are usually one
question, but confirm that instead of assuming it. Offer the categories from
`eye_list_expense_categories`; if none fits and the user wants a new one, use
`eye_create_expense_category`. Its plan lists the names already at that level.

### 3. Classify

`eye_classify_outflows` takes up to 500 items per call:

| `kind` | meaning | `category_id` |
|---|---|---|
| `spend` | ordinary spending | required |
| `one_off` | spending that must not shape the monthly average | required |
| `own_transfer` | moved to another account of the user, an exchange deposit included | refused |
| `duplicate` | the same transfer is already recorded by another event | refused |

The plan names each item by event id only, so show it next to the date, account,
asset and amount from the list. `classify_note` says how many items change, which
failed, and which the backend turned into `own_transfer` because the address is
the user's own. A failed item does not stop the others.

Repeating a committed call changes nothing. Classifying an event again
replaces its classification; it cannot be withdrawn, so an event never becomes
unclassified again. If a cross-chain swap was confirmed elsewhere, replacing its
`own_transfer` undoes that confirmation too.

### 4. Record an outflow no sync can see

`eye_import_outflow` writes one withdrawal to a **manual** account, classified in
the same write. Use it for withdrawals from an exchange or from a chain the
backend does not read. Do not use it for a transfer a synced wallet already has:
that would count the money twice. If a manual row and a synced one do describe the
same transfer, classify the manual one as `duplicate`.

- `amount` is a plain decimal string in asset units: no exponent, leading `+`,
  spaces or thousands separators, at most 50 integer and 36 fraction digits.
  `decimals` defaults to 8 and is at most 36. These are the limits of
  [importing.md](importing.md), rule 3.
- `symbol` finds an existing cryptocurrency; pass `asset_id` for anything else.
- `txid` is the dedup key. **Without it every commit writes a new event**: commit
  once, and after an unclear failure look with `eye_list_ledger` first.
- It changes no holding.

### 5. Verify

`eye_list_ledger` with the `account_id` returns the events with their
classification: `expense_kind`, `category_id` (set for `SPEND` and `ONE_OFF`) and
`counterparty` (the other side's address of a one-way wallet transfer). An event
without `expense_kind` was not classified by anyone, which is also how a transfer
to a known own address looks; `eye_list_unclassified_outflows` is what says which
outflows still need an answer.

## Reporting what was spent

`eye_spending_report` sums a period by month (UTC) and category. Pass `from`
(inclusive) and `to` (exclusive), and optionally the display currency and
`include_excluded_portfolios`. Report `spending_note` with the total. It says:

- how much is **unclassified**. That part is in the total and has its own row;
- how much is **valued at par** (`par_events`, `par_value_human`, only when
  above zero). See below;
- which outflows have **no price** near their date and so are in no value. An
  asset that is priced at other times, and a currency or a known stablecoin always
  (`unvalued.price_gap`), means real money is missing, and all of these are listed; one nothing prices is mostly a spam
  token, so `unvalued.never_priced_count` counts them and `unvalued.never_priced`
  names only the ten with the most outflows;
- how much **may be the user's own money** (`possible_swaps`): something of about
  the same worth came back on another chain within 15 minutes. It is a guess and
  stays in the total. When the field is absent nobody looked, which is not the
  same as none;
- how many outgoing movements the ledger **could not record**
  (`skipped_movements`). They are in no row, so spending may be higher;
- which portfolios are counted: those the user marked for their runway, or every
  one of their own.

A month whose transfer history was not read looks cheap in this report, not
incomplete. `eye_get_burn` says which months are covered. So does a month without a
bank statement, in both: of a manual account that spending is recorded on,
`warnings` names the complete months with nothing recorded. It may also have been a
quiet month, so ask the user. How to import a statement is in
[importing.md](importing.md#bank-statements).

### Stablecoins without a price

A known stablecoin with no price near the date of an outflow counts at par, one
unit of the currency it is pegged to. A stored price always wins, and a
counterfeit token stays unpriced: a coin is recognised by the coin id bound to
its asset, never by its symbol. **If the coin had lost its peg while prices were
missing, spending is overstated.** `rows_human` and `months_human` carry
`par_events` and `par_value_human`; the burn adds `observed_par_events` and
`observed_par_value_human`, the part of the observed average that rests on par.
The notes name them. All are left out when nothing is valued at par.

## Reporting the burn

`eye_get_burn` returns the observed monthly average: that of the **covered**
months among the last six complete ones, without one-off spends. It needs at
least three. What the user means to spend is a budget, below.

- **Never quote a burn alone.** Give with it the covered months, the unclassified
  share, the accounts in `unread` and the `skipped_movements`, whose spending is
  missing, and `possible_swaps`, which may be no spending at all. `burn_note` has
  all of it in words.
- **`UNKNOWN` is an answer**, not an error and not zero. Say that the burn is
  unknown and why. Do not work one out from the months.
- A month that is not covered is left out of the average, and `gaps` says why.
  Its value is incomplete.

## Budgets

A budget is what one portfolio is meant to spend in a calendar month (UTC), in a
currency of its own. It is a guide and stops nothing. `eye_get_budget` says how it
stands in a `month`: the plan, what was spent and what is left. Everybody who sees
the portfolio is given the same figures.

- **Never quote what is left alone.** `budget_note` says what may be missing from
  the spending and what in it may be none, and whether the month is over.
- A past month is set against the budget of today. Earlier budgets are not kept.
- Unclassified outflows count as spent, so classifying a transfer gives the money
  back. One-off spends are shown apart and use up nothing.
- `left_value_human` is negative when the budget is overspent.
- Without `spent_value_human` what was spent is not known, which is not zero: no
  regular spending was seen and some may be missing. `budget_note` says what.
- `has_budget` false means that none is set. It is not a budget of zero.

`eye_set_budget` sets it (`monthly_amount` with `currency`) or removes it
(`remove=true`), on a portfolio of the user's own or one they may edit. The number
has to come from the user. The plan shows the current and the new budget; the
current one is not kept. It needs
`ENABLE_MUTATIONS=true` like the other write tools.

## Planned expenses and the forecast

A plan is a one-off expense the user expects on a day: a date, an amount, a
currency or listed stablecoin, a category and a note. `eye_create_planned_expense`,
`eye_update_planned_expense` and `eye_delete_planned_expense` keep the plans, and
need `ENABLE_MUTATIONS=true`. Do not plan ordinary monthly spending: it is already
in the burn. Every commit of a create writes a new plan; the dry run warns when
one with the same date, amount and currency exists.

`eye_get_expense_forecast` says how much money the next `months` need: the burn
times N plus the plans of that time, at today's rates. Today is counted, the same
day N months ahead is not.

- **Never quote the total alone.** `forecast_note` names what it leaves out.
- **`COMPLETE` does not mean that no plan is overdue.** A plan dated before today
  is in no figure, whatever the status: read `overdue_count` and `overdue`.
- `unvalued` lists the plans of the period whose currency has no rate today. The
  total is short of them, so more is needed than it says.
- `BURN_UNKNOWN` comes with no total. The planned part is still given, and it is
  not the money needed.
- The total inherits the doubts of the burn: report `burn.burn_note` with it.

When a plan happens, classify its outflow as `one_off`, which keeps it out of the
burn, and delete the plan. Nothing links the two. When it was not paid in time,
move its date.

## Reporting the runway

`eye_get_runway` says how many months the money lasts. It gives three lengths:

| field | what it is |
|---|---|
| `months` | liquid money / (burn - income) |
| `months_without_income` | liquid money / burn: if the income stops |
| `stable_months` | liquid currencies and stablecoins / burn: the stable part alone |

- **Only liquid money is divided.** Locked money, and money whose source does not
  say how soon it can be spent (`unflagged_value`), is shown beside it and is in
  no length. A position on a manual account is liquid or locked when its owner says
  so: `liquidity` of `eye_import_positions`. Once the account is turned into a
  synced one, the source says it instead, and a `liquid` mark is not kept. A
  `locked` position stays locked until the source itself reports locked money.
- **Never quote a length alone.** Give with it the burn and its covered months,
  the price coverage (`coverage_note`) and `notes`. `runway_note` has the
  lengths, the money and the burn in words.
- **`within_budgets` has the first of them again**, as it would be if every portfolio
  with a budget kept to it; what has no budget counts by what is spent. It is there
  only when there is a budget: then give both and say which is which. Its `notes`
  say what may make it wrong, or why there is no number.
- **Each length has its own status.** Only `KNOWN` comes with a number. The others
  carry `why` instead, and none of them means zero months: `BURN_UNKNOWN`,
  `INCOME_COVERS` (the money does not run down), `ZERO_BURN` (more often spending
  nobody sees than none), `UNPRICED` and `BEYOND_HORIZON` (over 1200 months). Do
  not work out a number in their place.
- `includes_excluded_portfolios` says whether every portfolio of the user's own is
  counted, and not only those they marked for their runway. It applies to the money, the income and the burn alike, so do not
  compare lengths from the two modes as if one had changed into the other.
- Long lists are cut: `burn.unread` and `coverage.unpriced` are grouped by reason,
  each with its count and at most ten names. The months and every unread account
  are in `eye_get_burn`, the unpriced holdings in `eye_list_unpriced_holdings` with
  `in_my_runway`.

## Failure modes

| symptom | meaning |
|---|---|
| `failed_precondition: ... cannot be read, so the own-address rule cannot be applied` | one of the user's accounts is unreadable; plans still work, commits wait until it is repaired |
| `failed_precondition: ... a manual outflow goes into a manual account` | the target account has a sync that writes its ledger |
| item error `event is not an outflow candidate` | the event has an incoming leg or is income |
| item error `a spend needs a category` | pass `category_id`, after asking the user |
| item error `expense category not found` | the id is wrong or is not the user's |
| item error `event classified twice in one request` | the same event is in the batch twice |
| `invalid amount ...: not a plain decimal of at most 50 integer and 36 fraction digits` | rewrite the amount; never round it without asking |
| `outflow_note` starts with `Skipped` | this account already has an outflow with this `txid` |
