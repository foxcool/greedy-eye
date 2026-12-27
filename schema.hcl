schema "public" {}

table "users" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "email" {
    type = character_varying
    null = true
  }
  column "name" {
    type = character_varying
    null = false
  }
  column "preferences" {
    type = jsonb
    null = false
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  index "users_email_key" {
    columns = [column.email]
    unique  = true
  }
}

// user_settings is a generic per-user key-value store, not a dashboard table.
// The first consumer is the dashboard layout ("dashboard.v1"), but appearance
// and other cross-device preferences land here too — a table per preference
// would mean a migration per preference. users.preferences already exists and
// is deliberately left alone: it is a single blob rewritten as a whole, which
// makes two independent settings a lost-update race against each other.
table "user_settings" {
  schema = schema.public

  column "user_id" {
    type = uuid
    null = false
  }
  // key names the setting and its schema version ("dashboard.v1"). Versioning
  // in the key rather than inside the value means an incompatible layout is a
  // new row the old client never reads, instead of a value it misparses.
  column "key" {
    type = character_varying
    null = false
  }
  column "value" {
    type = jsonb
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.user_id, column.key]
  }

  foreign_key "user_settings_users" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

// unattended_operator names the user whose own accounts work with no user in
// context (the scheduled price sweep) may use, beside the accounts an admin
// shared through system_scopes. At most one row. No row: nobody was chosen yet.
// A row with user_id NULL: the choice is nobody, also after the chosen user is
// deleted, so the next key holder is not taken in their place.
table "unattended_operator" {
  schema = schema.public

  column "singleton" {
    type    = boolean
    null    = false
    default = true
  }
  column "user_id" {
    type = uuid
    null = true
  }
  column "chosen_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.singleton]
  }

  foreign_key "unattended_operator_user" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = SET_NULL
  }

  check "unattended_operator_one_row" {
    expr = "singleton"
  }
}

table "accounts" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }
  column "name" {
    type = character_varying
    null = false
  }
  column "description" {
    type = character_varying
    null = true
  }
  column "type" {
    type = character_varying
    null = false
  }
  column "data" {
    type = jsonb
    null = false
  }
  # Capabilities the account credentials allow (portfolio_sync, trading,
  # market_data, onchain_lookup); JSON array of strings.
  column "capabilities" {
    type    = jsonb
    null    = false
    default = sql("'[]'")
  }
  # Subset of capabilities shared system-wide (usable for any user's operations);
  # admin-managed, only user-agnostic capabilities allowed.
  column "system_scopes" {
    type    = jsonb
    null    = false
    default = sql("'[]'")
  }
  column "user_id" {
    type = uuid
    null = false
  }
  column "portfolio_id" {
    type = uuid
    null = true
  }
  # When the owner stood the account down; NULL = active. A
  # disabled account keeps its credential and holdings but is used by nothing:
  # not the resolver, not the sweep, not an explicit sync.
  column "disabled_at" {
    type = timestamptz
    null = true
  }
  # When a sync last got an answer from the account's source, including the
  # answer "nothing here". holdings.updated_at cannot say this for an account
  # that never held anything, and the balance sweep reads the later of the two
  # as freshness, so an empty account waits its turn instead of being due on
  # every fire. NULL = never answered.
  column "answered_at" {
    type = timestamptz
    null = true
  }

  primary_key {
    columns = [column.id]
  }
  # Target of the holdings (account_id, user_id) foreign key.
  index "account_owner" {
    unique  = true
    columns = [column.id, column.user_id]
  }

  index "account_system_scopes" {
    columns = [column.system_scopes]
    type    = GIN
  }
  # One account per broker account per owner. Discovery decides
  # what to create by what it failed to find, so two overlapping syncs of one
  # token would otherwise each create the account: the same positions counted
  # twice in every total. Readable only because data keeps identity keys in the
  # open and seals just the secrets (ADR-005, second layout); rows still sealed
  # whole fall outside the predicate until the rekey pass converges them.
  index "account_broker_identity" {
    unique = true
    on {
      column = column.user_id
    }
    on {
      expr = "(data ->> 'provider'::text)"
    }
    on {
      expr = "(data ->> 'broker_account_id'::text)"
    }
    where = "(((type)::text = 'broker'::text) AND (data ? 'broker_account_id'::text))"
  }

  foreign_key "accounts_users_accounts" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }
  # An account stays in its owner's portfolio for every writer, not only the
  # handler. No SET NULL on delete: on two columns it would also null user_id,
  # and the column-list form is not expressible here, so DeletePortfolio
  # detaches the accounts itself before the delete.
  foreign_key "accounts_portfolios_account" {
    columns     = [column.portfolio_id, column.user_id]
    ref_columns = [table.portfolios.column.id, table.portfolios.column.user_id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }
}

table "assets" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }
  column "symbol" {
    type = character_varying
    null = false
  }
  column "name" {
    type = character_varying
    null = false
  }
  column "type" {
    type = character_varying
    null = false
  }
  // Listing market of the instrument (crypto, nasdaq, moex), not the price source.
  // Crypto is a single global market; the default backfills existing rows.
  column "market" {
    type    = character_varying
    null    = false
    default = "crypto"
  }
  // Quote currency/base where applicable (e.g. USD for a NASDAQ listing).
  column "quote" {
    type = character_varying
    null = true
  }
  column "tags" {
    type = jsonb
    null = false
  }
  // Identity axis (scam-filtering): whether the asset is what it claims to be.
  // A permanent property, distinct from a real asset's situational risk
  // (asset_risk_flags) and from a user's per-holding excluded decision.
  // Values: unknown | legit | suspect | scam | impersonation.
  column "identity_verdict" {
    type    = character_varying
    null    = false
    default = "unknown"
  }
  // Last score (0..1) behind an automated verdict; null for user verdicts.
  column "identity_score" {
    type = numeric
    null = true
  }
  // {signal: weight} that fired, for UI explainability. Null until first scored.
  column "identity_signals" {
    type = jsonb
    null = true
  }
  // Provenance of the verdict: 'heuristic' | 'provider:<name>' | 'curated' |
  // 'user:<id>'. Precedence user > provider > the rest: a user verdict is
  // terminal, and rescoring never overwrites a provider's explicit word.
  column "verdict_source" {
    type = character_varying
    null = true
  }
  column "verdict_set_at" {
    type = timestamptz
    null = true
  }
  // The canonical asset this row is the same real thing as (a bridged or
  // pegged token, another listing), set by an admin. A one-level star: the
  // canonical row has no underlying itself. Grouping only; pricing, verdicts
  // and holdings never follow it.
  column "underlying_asset_id" {
    type = uuid
    null = true
  }

  primary_key {
    columns = [column.id]
  }

  foreign_key "assets_underlying_asset" {
    columns     = [column.underlying_asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = SET_NULL
  }

  index "asset_underlying_asset_id" {
    columns = [column.underlying_asset_id]
  }

  index "asset_symbol" {
    columns = [column.symbol]
  }

  index "asset_symbol_market_type" {
    columns = [column.symbol, column.market, column.type]
    unique  = true
  }

  index "asset_tags" {
    columns = [column.tags]
    type    = GIN
  }
}

// Maps an asset to its identifier in an external namespace: an on-chain
// contract/mint, a provider coin id (coingecko), a broker FIGI. Identity on a
// chain is the contract, not the symbol — this table lets sync resolve a token
// by its contract so a scam clone of a real ticker cannot merge into the real
// asset. source namespaces the ref: "onchain:<chain>"
// for a contract/mint, "coingecko"/"cmc" for a provider id. UNIQUE(source, ref)
// makes the same address on two chains two distinct identities.
table "asset_external_refs" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "asset_id" {
    type = uuid
    null = false
  }
  // Namespace of the ref: "onchain:<chain>" (contract/mint), "coingecko", "cmc",
  // broker id spaces.
  column "source" {
    type = character_varying
    null = false
  }
  // The external identifier within source (contract address, mint, coin id).
  column "ref" {
    type = character_varying
    null = false
  }
  // How the mapping was made: auto | manual | seed. Recorded and displayed only;
  // see entity.RefOriginAuto for what does and does not protect a manual link.
  column "origin" {
    type    = character_varying
    null    = false
    default = "auto"
  }
  // A coin-id binding an admin removed is kept, marked released, as the
  // author's word that the asset is not that coin: the curated seed must not
  // write it back (ADR-014). Every read skips a released row; other
  // namespaces are deleted outright.
  column "released_at" {
    type = timestamptz
    null = true
  }
  // Id of the admin who released the binding.
  column "released_by" {
    type = character_varying
    null = true
  }

  primary_key {
    columns = [column.id]
  }

  // Live rows only: a released row must not stop an admin binding the same id
  // again.
  index "asset_external_ref_source_ref" {
    columns = [column.source, column.ref]
    unique  = true
    where   = "(released_at IS NULL)"
  }

  index "asset_external_ref_asset_id" {
    columns = [column.asset_id]
  }
  // One provider coin id per asset (ADR-014). (source, ref) alone lets an asset
  // carry two coingecko ids when a seed and an admin bind at once; this makes
  // the second insert fail instead of checking first and racing.
  index "asset_external_ref_one_coin_id" {
    columns = [column.asset_id, column.source]
    unique  = true
    where   = "((((source)::text = 'coingecko'::text) OR ((source)::text = 'cmc'::text)) AND (released_at IS NULL))"
  }

  foreign_key "asset_external_refs_assets" {
    columns     = [column.asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

// Situational risk of a real asset (axis 2): exploit, depeg, frozen transfers,
// deprecation, delisting, sanctions freeze. Temporary and about real value, so
// unlike an identity verdict it does NOT exclude the asset from sums — the money
// is real and action may be needed on it. Every flag carries a review_at so a
// hack flag does not hang forever. Venue/account-level risk is not modeled
// here; this table is per-asset.
table "asset_risk_flags" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "asset_id" {
    type = uuid
    null = false
  }
  // Risk kind: exploit | depeg | frozen_transfers | deprecation | delisting |
  // sanctions_freeze.
  column "kind" {
    type = character_varying
    null = false
  }
  column "note" {
    type = character_varying
    null = true
  }
  // Derived action direction (axis 3): none | hold | exit_soon.
  column "action_hint" {
    type = character_varying
    null = true
  }
  // Review or end date; required so a temporary flag is never permanent.
  column "review_at" {
    type = timestamptz
    null = true
  }
  column "set_by" {
    type = character_varying
    null = true
  }

  primary_key {
    columns = [column.id]
  }

  index "asset_risk_flag_asset_id" {
    columns = [column.asset_id]
  }

  foreign_key "asset_risk_flags_assets" {
    columns     = [column.asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

table "portfolios" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }
  column "name" {
    type = character_varying
    null = false
  }
  column "description" {
    type = character_varying
    null = true
  }
  column "data" {
    type = jsonb
    null = false
  }
  column "user_id" {
    type = uuid
    null = false
  }
  # Kept out of totals that cross portfolios (a paper model is not money the
  # owner has); valued on its own it still counts in full. Owner-set only.
  column "excluded_from_totals" {
    type    = boolean
    null    = false
    default = false
  }
  # What it is meant to spend in a calendar month, in whole units of the currency.
  # Both are empty when there is no budget.
  column "budget_amount" {
    type = numeric
    null = true
  }
  column "budget_currency_asset_id" {
    type = uuid
    null = true
  }

  primary_key {
    columns = [column.id]
  }
  # Target of the accounts, holdings, rules and rule_executions (portfolio_id, user_id) foreign keys.
  index "portfolio_owner" {
    unique  = true
    columns = [column.id, column.user_id]
  }

  foreign_key "portfolios_users_portfolios" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }
  foreign_key "portfolios_budget_currency" {
    columns     = [column.budget_currency_asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }
  index "portfolios_budget_currency_asset_id" {
    columns = [column.budget_currency_asset_id]
  }
  check "portfolios_budget" {
    expr = "((budget_amount IS NULL) = (budget_currency_asset_id IS NULL)) AND ((budget_amount IS NULL) OR (budget_amount > (0)::numeric))"
  }
}

# Who else may open a portfolio, beside its owner (portfolios.user_id): a person
# with a level, or a code nobody has used yet, which becomes the person's row when
# they do.
table "portfolio_access" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "portfolio_id" {
    type = uuid
    null = false
  }
  # portfolios.user_id, here so that the database can refuse the owner a row:
  # portfolio_access_not_the_owner.
  column "owner_id" {
    type = uuid
    null = false
  }
  # NULL while the code is unused.
  column "user_id" {
    type = uuid
    null = true
  }
  # view reads; edit also changes the budget, target shares and how spending is
  # classified. Neither reaches accounts, keys, access or trading rules.
  column "level" {
    type = character_varying
    null = false
  }
  # SHA-256 of the one-time code: the code itself is never stored. It goes when
  # the code is used.
  column "code_hash" {
    type = bytea
    null = true
  }
  column "expires_at" {
    type = timestamptz
    null = true
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  # When the person took the code up.
  column "accepted_at" {
    type = timestamptz
    null = true
  }

  primary_key {
    columns = [column.id]
  }

  # One level per person.
  index "portfolio_access_person" {
    unique  = true
    columns = [column.portfolio_id, column.user_id]
  }
  # One open code per portfolio: a new one takes its place.
  index "portfolio_access_open_code" {
    unique  = true
    columns = [column.portfolio_id]
    where   = "(user_id IS NULL)"
  }
  index "portfolio_access_code" {
    unique  = true
    columns = [column.code_hash]
  }
  # The portfolios a person was given.
  index "portfolio_access_user_id" {
    columns = [column.user_id]
  }

  check "portfolio_access_level" {
    expr = "((level)::text = ANY (ARRAY['view'::text, 'edit'::text]))"
  }
  # A person or a code, never both and never neither: a row with neither would be
  # access for nobody that still counts as given.
  check "portfolio_access_person_or_code" {
    expr = "(((user_id IS NOT NULL) AND (accepted_at IS NOT NULL) AND (code_hash IS NULL) AND (expires_at IS NULL)) OR ((user_id IS NULL) AND (accepted_at IS NULL) AND (code_hash IS NOT NULL) AND (expires_at IS NOT NULL)))"
  }
  # A row for the owner could give them less than they have.
  check "portfolio_access_not_the_owner" {
    expr = "(user_id <> owner_id)"
  }
  check "portfolio_access_code_hash" {
    expr = "((code_hash IS NULL) OR (octet_length(code_hash) = 32))"
  }

  # On update: a portfolio handed to somebody else by SQL takes its access along,
  # and is refused while that person still has a row of their own here.
  foreign_key "portfolio_access_portfolios" {
    columns     = [column.portfolio_id, column.owner_id]
    ref_columns = [table.portfolios.column.id, table.portfolios.column.user_id]
    on_update   = CASCADE
    on_delete   = CASCADE
  }
  foreign_key "portfolio_access_users" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

table "holdings" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }
  column "amount" {
    # NUMERIC (arbitrary precision) holds raw uint256 token balances that overflow bigint.
    type = numeric
    null = false
  }
  column "decimals" {
    type = bigint
    null = false
  }
  column "account_id" {
    type = uuid
    null = false
  }
  column "asset_id" {
    type = uuid
    null = false
  }
  column "portfolio_id" {
    type = uuid
    null = true
  }
  # The owner, copied from the account so the database can hold both keys
  # below to one user; see holdings_portfolios_holdings.
  column "user_id" {
    type = uuid
    null = false
  }
  column "excluded" {
    type    = boolean
    null    = false
    default = false
  }
  # Who put this holding out of the sums: "" | quarantine | provider | user. It
  # exists so a machine exclusion can be lifted when its reason is gone while a
  # person's stands. quarantine follows the asset's verdict; provider is a
  # provider's flag on the holder's own wallet for the token (tonapi is_scam),
  # lifted by the first sync that no longer reports it. Empty on a row nothing
  # excluded, and on rows excluded before this was recorded — those read as the
  # machine's, since the sync path was the only writer that ever raised the flag
  # on its own.
  column "excluded_source" {
    type    = character_varying
    null    = false
    default = ""
  }
  column "source" {
    # Creation provenance: sync | manual | llm_import. Default backfills pre-provenance rows as sync.
    type    = character_varying
    null    = false
    default = "sync"
  }
  # Network this amount sits on ("eth", "base", "solana"). Empty means the
  # position is not chain-scoped (an exchange balance, a manual entry) or
  # predates the column — not "Ethereum". It belongs on the row and not on the
  # asset: the same USDC on Base and on Arbitrum is one asset in two places,
  # and summing the two into one row is what made "how much on which chain"
  # unanswerable.
  column "chain" {
    type    = character_varying
    null    = false
    default = ""
  }
  # How soon the amount can be spent: liquid | staked | unbonding | locked |
  # vesting. Empty means the source could not partition the balance — it is NOT
  # a synonym for liquid, and a runway figure must not read it as one.
  column "liquidity" {
    type    = character_varying
    null    = false
    default = ""
  }
  column "import_id" {
    type = uuid
    null = true
  }
  # When a sync last wrote this row; NULL means none ever has. Unlike source, it
  # follows a row a sync adopted. No backfill: source = sync covers older rows.
  column "synced_at" {
    type = timestamptz
    null = true
  }

  primary_key {
    columns = [column.id]
  }

  index "holding_import_id" {
    columns = [column.import_id]
    where   = "import_id IS NOT NULL"
  }

  # Sync keys positions by (account, asset, chain, liquidity). No unique constraint is
  # declared: the table has never had one, manual and synced rows for the same
  # asset legitimately coexist, and adding one now would fail an apply on any
  # instance already carrying such a pair.
  index "holding_account_asset_chain_liquidity" {
    columns = [column.account_id, column.asset_id, column.chain, column.liquidity]
  }

  # An author only for an exclusion that exists (entity.Holding.SetExcluded).
  # Held here as well as in code because a stale author on an included row reads
  # as a person's decision the next time something raises the flag.
  check "holding_exclusion_author_requires_exclusion" {
    expr = "excluded OR ((excluded_source)::text = ''::text)"
  }

  foreign_key "holdings_accounts_holdings" {
    columns     = [column.account_id, column.user_id]
    ref_columns = [table.accounts.column.id, table.accounts.column.user_id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  foreign_key "holdings_assets_holdings" {
    columns     = [column.asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  # A holding stays in its account owner's portfolio for every writer: user_id
  # is pinned to the account above and to the portfolio here. No SET NULL on
  # delete, for the reason given on accounts_portfolios_account; DeletePortfolio
  # detaches the holdings itself.
  foreign_key "holdings_portfolios_holdings" {
    columns     = [column.portfolio_id, column.user_id]
    ref_columns = [table.portfolios.column.id, table.portfolios.column.user_id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }
}

table "prices" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "source_id" {
    type = character_varying
    null = false
  }
  column "interval" {
    type = character_varying
    null = false
  }
  column "decimals" {
    type = bigint
    null = false
  }
  column "last" {
    # NUMERIC: raw integer price scaled by decimals; arbitrary precision, no overflow.
    type = numeric
    null = false
  }
  column "open" {
    type = numeric
    null = true
  }
  column "high" {
    type = numeric
    null = true
  }
  column "low" {
    type = numeric
    null = true
  }
  column "close" {
    type = numeric
    null = true
  }
  column "volume" {
    type = numeric
    null = true
  }
  column "market_cap" {
    # Market context of this quote, scaled by decimals like every other amount
    # in the row. NULL means the source reported none — not a cap of zero.
    type = numeric
    null = true
  }
  column "provenance" {
    # What stands behind this number: 'traded' (a trade made it) or 'appraised'
    # (the venue published it without one — a recognised close, a settlement
    # price). NULL means the source made no claim, which is where every row
    # written before this column existed sits, and is NOT the same as 'traded'.
    type = character_varying
    null = true
  }
  column "timestamp" {
    type = timestamptz
    null = false
  }
  column "asset_id" {
    type = uuid
    null = false
  }
  column "base_asset_id" {
    # What this price is quoted AGAINST — the other side of the pair, not the
    # currency a portfolio is displayed in. The display choice lives in the
    # valuation.v1 setting; this column is the pair. See ADR-010.
    type = uuid
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  # A price is a ratio between two different things. A row quoting an asset
  # against itself says "1" in a shape that reads like data, and crossRate would
  # divide by it happily — one such row is enough to make every conversion
  # through that asset return 1.
  #
  # Enforced here rather than in code because the write path is six places: five
  # provider adapters and the manual price endpoint.
  check "price_pair_is_not_self" {
    expr = "asset_id <> base_asset_id"
  }

  // Uniqueness is per (asset, source, instant, pair). The old (asset_id,
  // timestamp) index made two providers pricing the same asset at the same
  // moment a constraint violation, which CreatePrices then counted as a failed
  // fetch. Column order is load-bearing: the (asset_id, source_id, timestamp)
  // prefix is what GetLatestPrice and the staleness lookup scan, so both get an
  // ordered index seek instead of a filter over every price row of the asset.
  index "price_asset_source_timestamp_base" {
    columns = [column.asset_id, column.source_id, column.timestamp, column.base_asset_id]
    unique  = true
  }

  foreign_key "prices_assets_asset" {
    columns     = [column.asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  foreign_key "prices_assets_base_asset" {
    columns     = [column.base_asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = RESTRICT
  }
}

// How much of a provider credential's plan has been spent in the current
// period. A monthly allowance tracked only in memory is no allowance at all: a
// deploy would hand the process a fresh one while the provider keeps counting.
//
// The key is a fingerprint, never the API key: this table is dumped, backed up
// and read by humans, and the secret has no business being in any of those.
// Counters are added to, not set, so two backend instances sum the way the
// provider sums them.
table "provider_usage" {
  schema = schema.public

  column "provider" {
    type = character_varying
    null = false
  }
  // SHA-256 prefix of the API key, or "keyless".
  column "key_fingerprint" {
    type = character_varying
    null = false
  }
  // Start of the plan's billing window, UTC — providers meter on calendar
  // boundaries, not on a rolling window.
  column "period_start" {
    type = timestamptz
    null = false
  }
  // What spent it: the job or RPC that made the requests, nested with the
  // operation inside it ("job:price_sweep/contract_guard"). 'unlabelled' is
  // spend nobody claimed; '' is spend recorded before callers were. The quota
  // gate reads the sum over callers — the provider meters the key.
  column "caller" {
    type    = character_varying
    null    = false
    default = ""
  }
  column "requests" {
    type    = bigint
    null    = false
    default = 0
  }
  // Times the provider answered "slow down" (429/418/430). A rising count is
  // the signal that the rate limit, not the volume limit, needs attention.
  column "backoffs" {
    type    = bigint
    null    = false
    default = 0
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.provider, column.key_fingerprint, column.period_start, column.caller]
  }
}

// Per (asset, source) record of price fetch attempts, which is what an
// unattended sweep selects on. Freshness cannot be read off the prices table
// alone: an asset the provider does not list never gets a price, so an
// oldest-first rotation keyed on price timestamps would put it at the head of
// the queue forever and spend the whole per-sweep budget re-asking for it.
//
// next_attempt_at is a materialized deadline rather than a computed one: the
// exponential push-out is applied on write, so the selection stays an index
// seek. misses drives that exponent and resets on the first success.
# What the balance sweep knows about an account it tried to read.
#
# It exists because the sweep orders by max(holdings.updated_at) — by the last
# SUCCESS — and takes the two stalest accounts an hour. A sync that writes
# nothing does not move that date, so a source that answers but returns nothing
# keeps its place at the head of the queue and is picked again every hour,
# forever. Between 31.08 and 03.09.2026 four EVM accounts on a lapsed Moralis
# key held both slots of every run and every other wallet went two days without
# a turn, while the total showed hourly prices on two-day-old quantities.
#
# Ordering by staleness stays: it serves whoever has gone longest without data.
# What was missing is its pair — a way to stand an account down when it does not
# answer — which the price path has had since price_fetch_attempts. This is that
# table for accounts.
table "account_sync_attempts" {
  schema = schema.public

  column "account_id" {
    type = uuid
    null = false
  }
  column "attempted_at" {
    type = timestamptz
    null = false
  }
  # Last sync that left the account fresher than it found it. NULL means no
  # sync ever has.
  column "succeeded_at" {
    type = timestamptz
    null = true
  }
  # Consecutive syncs that changed nothing and complained while doing it.
  column "misses" {
    type    = integer
    null    = false
    default = 0
  }
  # The sweep skips this account until then. A row is written only when an
  # account misses, so no row means nothing is owed and the account competes on
  # staleness alone.
  column "next_attempt_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.account_id]
  }

  index "account_sync_attempt_due" {
    columns = [column.next_attempt_at]
  }

  foreign_key "account_sync_attempts_accounts" {
    columns     = [column.account_id]
    ref_columns = [table.accounts.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

# The one sync allowed to run on an account right now.
#
# A sync reads the provider and then rewrites the account's holdings in a
# separate transaction, so two overlapping syncs both write, and the one that
# commits last wins whether or not it read last: an older reading lands with a
# fresh updated_at. The claim spans the read AND the write; a second caller is
# refused instead of racing. A lease rather than a lock: it outlives a crashed
# holder by at most claimed_until, and holds no connection or transaction open
# across a provider call.
table "account_sync_claims" {
  schema = schema.public

  column "account_id" {
    type = uuid
    null = false
  }
  # Identifies the holder, so only it can release the claim.
  column "token" {
    type = uuid
    null = false
  }
  column "claimed_until" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.account_id]
  }

  foreign_key "account_sync_claims_accounts" {
    columns     = [column.account_id]
    ref_columns = [table.accounts.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

# Chains of a wallet account that failed whole on consecutive syncs.
#
# account_sync_attempts watches the ACCOUNT, and an account whose other chains
# answer is fresher after every sync, so it never stands down and never
# complains. The unit that goes dark alone is the chain: Hydration answered 404
# for sixteen days inside dot-controller while four other chains kept it
# looking healthy, and every hour logged the same WARN, indistinguishable from
# a one-off hiccup. This table is what makes the hundredth
# refusal read as the hundredth rather than the first.
#
# A row exists only while the chain keeps failing: the first sync in which the
# chain answers deletes it, so no row means the chain answered last time.
table "account_chain_failures" {
  schema = schema.public

  column "account_id" {
    type = uuid
    null = false
  }
  # This build's chain id ("hydration", "base"), not a provider's slug.
  column "chain" {
    type = text
    null = false
  }
  # First failure of the current run of failures.
  column "failing_since" {
    type = timestamptz
    null = false
  }
  column "last_failed_at" {
    type = timestamptz
    null = false
  }
  # Consecutive syncs in which this chain failed whole.
  column "failures" {
    type    = integer
    null    = false
    default = 1
  }
  column "last_error" {
    type = text
    null = false
  }

  primary_key {
    columns = [column.account_id, column.chain]
  }

  foreign_key "account_chain_failures_accounts" {
    columns     = [column.account_id]
    ref_columns = [table.accounts.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

table "price_fetch_attempts" {
  schema = schema.public

  column "asset_id" {
    type = uuid
    null = false
  }
  // Provider slug, matching prices.source_id ("coingecko", "binance").
  column "source_id" {
    type = character_varying
    null = false
  }
  column "attempted_at" {
    type = timestamptz
    null = false
  }
  // Last attempt that actually returned a price. NULL means the provider has
  // never priced this asset.
  column "succeeded_at" {
    type = timestamptz
    null = true
  }
  // Consecutive attempts that returned nothing.
  column "misses" {
    type    = integer
    null    = false
    default = 0
  }
  column "next_attempt_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.asset_id, column.source_id]
  }

  // Serves the due-target lookup: one source, deadline in the past, oldest first.
  index "price_fetch_attempt_due" {
    columns = [column.source_id, column.next_attempt_at]
  }

  foreign_key "price_fetch_attempts_assets" {
    columns     = [column.asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

// The last read of a source's market ranking: one row per source, overwritten in
// place, so it is the current map and never a history. It outlives a restart, so
// a restart costs no request.
//
// Until the first successful read the row holds only when the sweep asked and
// how that ended: ranked_at, read_at and payload are set together.
table "market_ranking_snapshots" {
  schema = schema.public

  // Provider slug, matching prices.source_id ("coingecko").
  column "source" {
    type = character_varying
    null = false
  }
  // When the source chose which coins are in the ranking.
  column "ranked_at" {
    type = timestamptz
    null = true
  }
  // When the values of those coins were read; not older than ranked_at.
  column "read_at" {
    type = timestamptz
    null = true
  }
  // The coins and their values (postgres.marketSnapshotPayload).
  column "payload" {
    type = jsonb
    null = true
  }
  // When a sweep last asked for a first ranking; it asks at most hourly.
  column "asked_at" {
    type = timestamptz
    null = true
  }
  // How that ask failed (entity.RankingFailure); NULL when it has not.
  column "failure" {
    type = character_varying
    null = true
  }

  primary_key {
    columns = [column.source]
  }

  check "market_ranking_snapshots_whole" {
    expr = "((payload IS NULL) = (ranked_at IS NULL)) AND ((payload IS NULL) = (read_at IS NULL))"
  }
}

// Assets a sweep selected for a source and then could not ask about: no ref in
// the source's namespace, or the adapter has no request for them. Kept apart
// from price_fetch_attempts so that table stays a log of requests actually
// made; this one only postpones the next look.
table "price_unasked_deferrals" {
  schema = schema.public

  column "asset_id" {
    type = uuid
    null = false
  }
  // Provider slug, matching price_fetch_attempts.source_id.
  column "source_id" {
    type = character_varying
    null = false
  }
  // The sweep that last selected the asset and did not ask.
  column "considered_at" {
    type = timestamptz
    null = false
  }
  // Until when the selection leaves the asset out for this source.
  column "reconsider_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.asset_id, column.source_id]
  }

  foreign_key "price_unasked_deferrals_assets" {
    columns     = [column.asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

# Two-level expense categories. A top level has no parent; a subcategory names
# the top level it belongs to. A system category (user_id NULL) is seeded by the
# migration and shared by every user; a user category belongs to its owner. A
# parent is always a top level, so the tree is two deep and no deeper.
table "expense_categories" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  # NULL for a system category; the owner of a user category.
  column "user_id" {
    type = uuid
    null = true
  }
  column "parent_id" {
    type = uuid
    null = true
  }
  column "name" {
    type = character_varying
    null = false
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  foreign_key "expense_categories_users" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }

  foreign_key "expense_categories_parent" {
    columns     = [column.parent_id]
    ref_columns = [table.expense_categories.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  check "expense_categories_name" {
    expr = "(btrim(name) <> ''::text)"
  }

  # A system category is a top level: nobody owns a subcategory of it.
  check "expense_categories_system_top_level" {
    expr = "((user_id IS NOT NULL) OR (parent_id IS NULL))"
  }

  index "expense_categories_user_id" {
    columns = [column.user_id]
  }

  index "expense_categories_parent_id" {
    columns = [column.parent_id]
  }

  # One top-level name per owner; system names are unique by the seed alone
  # (user_id NULL is not deduplicated here).
  index "expense_categories_owner_top" {
    unique  = true
    columns = [column.user_id, column.name]
    where   = "(parent_id IS NULL)"
  }

  index "expense_categories_owner_child" {
    unique  = true
    columns = [column.user_id, column.parent_id, column.name]
    where   = "(parent_id IS NOT NULL)"
  }
}

# A one-off expense its owner expects on a date. Nothing links it to the outflow
# that pays it: that one is classified one_off, and the owner deletes the plan.
table "planned_expenses" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "user_id" {
    type = uuid
    null = false
  }
  # A calendar day, UTC.
  column "planned_on" {
    type = date
    null = false
  }
  # In whole units of the currency, not scaled.
  column "amount" {
    type = numeric
    null = false
  }
  column "currency_asset_id" {
    type = uuid
    null = false
  }
  column "category_id" {
    type = uuid
    null = false
  }
  column "note" {
    type    = text
    null    = false
    default = ""
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  foreign_key "planned_expenses_users" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }

  foreign_key "planned_expenses_assets" {
    columns     = [column.currency_asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  foreign_key "planned_expenses_category" {
    columns     = [column.category_id]
    ref_columns = [table.expense_categories.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  check "planned_expenses_amount" {
    expr = "(amount > (0)::numeric)"
  }

  index "planned_expenses_user_id_planned_on" {
    columns = [column.user_id, column.planned_on]
  }
}

# One thing that happened to an account; its asset movements are ledger_legs.
table "ledger_events" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "account_id" {
    type = uuid
    null = false
  }
  column "kind" {
    type = text
    null = false
  }
  # What an income event paid: coupon | dividend | interest | staking_reward |
  # other | tax. Only an income event carries one. The code requires it on every new
  # income event; the column stays nullable so income events written before it
  # existed remain valid, and a report reads them as other.
  column "income_kind" {
    type = text
    null = true
  }
  # The asset that paid an income event (the share of a dividend, the bond of
  # a coupon), resolved through the catalogue. Empty when no paper paid
  # (interest on cash), when the paper is not in the catalogue, and always on
  # a tax that names no income.
  column "payer_asset_id" {
    type = uuid
    null = true
  }
  # When the event happened, not when the row was written.
  column "executed_at" {
    type = timestamptz
    null = false
  }
  column "external_ref" {
    type = text
    null = true
  }
  # manual | llm_import | sync:<provider>
  column "source" {
    type = text
    null = false
  }
  column "import_id" {
    type = uuid
    null = true
  }
  # The source payload as received.
  column "raw" {
    type = jsonb
    null = false
  }
  # The other side's address of a one-way transfer of a wallet account (lower
  # case). Empty when the source named none, on a manual row, and on a trade,
  # which moves between two sides. It is what says whether an outflow went to
  # an address the owner already holds.
  column "counterparty" {
    type = text
    null = true
  }
  # Whom an imported event paid or was paid by, as the statement names them.
  # Never set by a sync. Apart from counterparty, which is an address and is
  # compared with the owner's own.
  column "payee" {
    type = text
    null = true
  }
  # How the event is classified as an expense: spend | own_transfer | one_off |
  # duplicate. NULL means it is not classified yet. The set is mirrored in Go.
  column "expense_kind" {
    type = text
    null = true
  }
  # The spend's category: set exactly when the kind is a spend (see the
  # ledger_events_expense check).
  column "category_id" {
    type = uuid
    null = true
  }
  # The other half of a swap across chains: the event that brought back what this
  # outflow sent, as its owner confirmed. The time is kept apart so that an
  # own transfer whose arrival is gone is told from one marked by hand, which
  # never had any.
  column "arrival_event_id" {
    type = uuid
    null = true
  }
  column "arrival_confirmed_at" {
    type = timestamptz
    null = true
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  # Idempotency: a source names an event once per account, so a repeated
  # import or sync cannot write it twice.
  index "ledger_events_external_ref" {
    unique  = true
    columns = [column.account_id, column.source, column.external_ref]
    where   = "(external_ref IS NOT NULL)"
  }

  index "ledger_events_account_executed_at" {
    columns = [column.account_id, column.executed_at, column.id]
  }

  check "ledger_events_kind" {
    expr = "(kind = ANY (ARRAY['trade'::text, 'transfer_in'::text, 'transfer_out'::text, 'deposit'::text, 'withdrawal'::text, 'income'::text, 'fee'::text, 'opening'::text]))"
  }

  check "ledger_events_income_kind" {
    expr = "((income_kind IS NULL) OR ((kind = 'income'::text) AND (income_kind = ANY (ARRAY['coupon'::text, 'dividend'::text, 'interest'::text, 'staking_reward'::text, 'other'::text, 'tax'::text]))))"
  }

  index "ledger_events_income" {
    columns = [column.account_id, column.executed_at]
    where   = "(kind = 'income'::text)"
  }

  check "ledger_events_payer" {
    expr = "((payer_asset_id IS NULL) OR ((kind = 'income'::text) AND (income_kind IS DISTINCT FROM 'tax'::text)))"
  }

  index "ledger_events_payer_asset_id" {
    columns = [column.payer_asset_id]
    where   = "(payer_asset_id IS NOT NULL)"
  }

  check "ledger_events_expense_kind" {
    expr = "((expense_kind IS NULL) OR (expense_kind = ANY (ARRAY['spend'::text, 'own_transfer'::text, 'one_off'::text, 'duplicate'::text])))"
  }

  # A spend names a category; every other classification names none, and an
  # unclassified event names neither.
  check "ledger_events_expense" {
    expr = "(((expense_kind IS NULL) AND (category_id IS NULL)) OR ((expense_kind = ANY (ARRAY['own_transfer'::text, 'duplicate'::text])) AND (category_id IS NULL)) OR ((expense_kind = ANY (ARRAY['spend'::text, 'one_off'::text])) AND (category_id IS NOT NULL)))"
  }

  # An arrival answers one outflow.
  index "ledger_events_arrival" {
    unique  = true
    columns = [column.arrival_event_id]
    where   = "(arrival_event_id IS NOT NULL)"
  }

  # Only a confirmed own transfer names an arrival, and never itself.
  check "ledger_events_arrival_own_transfer" {
    expr = "((arrival_confirmed_at IS NULL) OR ((expense_kind IS NOT NULL) AND (expense_kind = 'own_transfer'::text)))"
  }
  check "ledger_events_arrival_confirmed" {
    expr = "((arrival_event_id IS NULL) OR ((arrival_confirmed_at IS NOT NULL) AND (arrival_event_id <> id)))"
  }

  foreign_key "ledger_events_arrival_event" {
    columns     = [column.arrival_event_id]
    ref_columns = [column.id]
    on_update   = NO_ACTION
    on_delete   = SET_NULL
  }

  # The unclassified outflow list: an account's events with no classification
  # yet, oldest first.
  index "ledger_events_unclassified" {
    columns = [column.account_id, column.executed_at]
    where   = "(expense_kind IS NULL)"
  }

  index "ledger_events_category_id" {
    columns = [column.category_id]
    where   = "(category_id IS NOT NULL)"
  }

  foreign_key "ledger_events_category" {
    columns     = [column.category_id]
    ref_columns = [table.expense_categories.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  # The ledger is the record of what happened: an account that has one is not
  # deleted out from under it.
  foreign_key "ledger_events_accounts" {
    columns     = [column.account_id]
    ref_columns = [table.accounts.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  foreign_key "ledger_events_payer_assets" {
    columns     = [column.payer_asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }
}

# One asset movement of a ledger event. amount is a raw integer scaled by
# decimals, as on holdings, and never negative: direction carries the sign.
table "ledger_legs" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "event_id" {
    type = uuid
    null = false
  }
  column "asset_id" {
    type = uuid
    null = false
  }
  column "direction" {
    type = text
    null = false
  }
  column "role" {
    type = text
    null = false
  }
  column "amount" {
    type = numeric
    null = false
  }
  column "decimals" {
    type = integer
    null = false
  }
  column "chain" {
    type = text
    null = true
  }

  primary_key {
    columns = [column.id]
  }

  index "ledger_legs_event_id" {
    columns = [column.event_id]
  }

  index "ledger_legs_asset_id" {
    columns = [column.asset_id]
  }

  check "ledger_legs_direction" {
    expr = "(direction = ANY (ARRAY['in'::text, 'out'::text]))"
  }

  check "ledger_legs_role" {
    expr = "(role = ANY (ARRAY['principal'::text, 'counter'::text, 'fee'::text, 'income'::text]))"
  }

  check "ledger_legs_amount_positive" {
    expr = "(amount > (0)::numeric)"
  }

  # A raw amount scaled by decimals: a fraction here means a wrong scale.
  check "ledger_legs_amount_integer" {
    expr = "(amount = trunc(amount))"
  }

  check "ledger_legs_decimals_not_negative" {
    expr = "(decimals >= 0)"
  }

  foreign_key "ledger_legs_events" {
    columns     = [column.event_id]
    ref_columns = [table.ledger_events.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }

  foreign_key "ledger_legs_assets" {
    columns     = [column.asset_id]
    ref_columns = [table.assets.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }
}

# A movement out of an account that its history reader could not write a leg
# for (a token whose scale is unknown, or one the catalogue refuses). A row is
# here for as long as the ledger lacks the movement; recording its transaction
# replaces the rows. Incoming ones are not kept: they cannot make a burn too low.
table "ledger_skipped_outflows" {
  schema = schema.public

  column "account_id" {
    type = uuid
    null = false
  }
  # sync:<provider>, and the ref the transaction's ledger event has or would
  # have: together the key of ledger_events_external_ref.
  column "source" {
    type = text
    null = false
  }
  column "external_ref" {
    type = text
    null = false
  }
  # The source's id of the movement within the transaction.
  column "movement_id" {
    type = text
    null = false
  }
  column "chain" {
    type = text
    null = false
  }
  # Null when the source named no block time.
  column "executed_at" {
    type = timestamptz
    null = true
  }
  # The address it went to, lower case: one to the owner is not spending.
  column "counterparty" {
    type = text
    null = true
  }

  primary_key {
    columns = [column.account_id, column.source, column.external_ref, column.movement_id]
  }

  foreign_key "ledger_skipped_outflows_accounts" {
    columns     = [column.account_id]
    ref_columns = [table.accounts.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

# How far an account's history on one chain has been read into the ledger.
# The row exists once someone asked for that history. A history that is not
# per chain (a broker's income) has chain '' and is read by time: advanced_at
# is the end of its last complete read, and the block columns stay empty.
table "ledger_cursors" {
  schema = schema.public

  column "account_id" {
    type = uuid
    null = false
  }
  # This build's chain id ("eth", "base"); '' for a history not per chain.
  column "chain" {
    type = text
    null = false
  }
  # sync:<provider> whose history this is: refs from another source do not
  # deduplicate against it.
  column "source" {
    type = text
    null = false
  }
  # First block not yet read.
  column "next_block" {
    type = bigint
    null = false
  }
  # Comma-separated, lower-case, sorted: the addresses whose history the
  # cursor speaks for. An address beyond these was never read before it.
  column "addresses" {
    type = text
    null = false
  }
  # When the last block read was mined: every movement before it is in the
  # ledger or was skipped (see ledger_skipped_outflows). Null until a read has said so, and always for a chain-less history.
  # Not advanced_at, which is when the read ran: one cut short ends in the past.
  column "covered_until" {
    type = timestamptz
    null = true
  }
  # What the source cannot read on this chain at all; null when nothing.
  column "incomplete" {
    type = text
    null = true
  }
  # The last run's failure; null after a run that read.
  column "last_error" {
    type = text
    null = true
  }
  column "checked_at" {
    type = timestamptz
    null = false
  }
  column "advanced_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.account_id, column.chain]
  }

  check "ledger_cursors_next_block_not_negative" {
    expr = "(next_block >= 0)"
  }

  foreign_key "ledger_cursors_accounts" {
    columns     = [column.account_id]
    ref_columns = [table.accounts.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

table "rules" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "user_id" {
    type = uuid
    null = false
  }
  column "portfolio_id" {
    type = uuid
    null = false
  }
  column "name" {
    type = character_varying
    null = false
  }
  column "description" {
    type = character_varying
    null = true
  }
  column "rule_type" {
    type = character_varying
    null = false
  }
  column "status" {
    type = character_varying
    null = false
  }
  column "configuration" {
    type = jsonb
    null = false
  }
  column "schedule" {
    type = jsonb
    null = true
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  foreign_key "rules_users_rules" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  # A rule acts only on its owner's portfolio, for every writer.
  foreign_key "rules_portfolios_rules" {
    columns     = [column.portfolio_id, column.user_id]
    ref_columns = [table.portfolios.column.id, table.portfolios.column.user_id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  # Target of the rule_executions (rule_id, user_id) foreign key.
  index "rule_owner" {
    unique  = true
    columns = [column.id, column.user_id]
  }

  index "rules_user_id" {
    columns = [column.user_id]
  }

  index "rules_portfolio_id" {
    columns = [column.portfolio_id]
  }

  index "rules_status" {
    columns = [column.status]
  }
}

table "rule_executions" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "rule_id" {
    type = uuid
    null = false
  }
  column "portfolio_id" {
    type = uuid
    null = true
  }
  # The rule's owner. NOT NULL because a NULL here would switch off both
  # composite keys below (MATCH SIMPLE skips a key with a NULL column).
  column "user_id" {
    type = uuid
    null = false
  }
  column "status" {
    type = character_varying
    null = false
  }
  column "error_message" {
    type = character_varying
    null = true
  }
  column "created_transaction_ids" {
    type = jsonb
    null = false
  }
  column "affected_holding_ids" {
    type = jsonb
    null = false
  }
  column "transactions_created" {
    type    = bigint
    null    = false
    default = 0
  }
  column "execution_summary" {
    type = jsonb
    null = true
  }
  column "started_at" {
    type = timestamptz
    null = false
  }
  column "completed_at" {
    type = timestamptz
    null = true
  }

  primary_key {
    columns = [column.id]
  }

  foreign_key "rule_executions_rules" {
    columns     = [column.rule_id, column.user_id]
    ref_columns = [table.rules.column.id, table.rules.column.user_id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  # NO_ACTION, not SET_NULL: a two-column SET NULL would clear user_id too.
  # DeletePortfolio detaches executions itself before deleting the row.
  foreign_key "rule_executions_portfolios" {
    columns     = [column.portfolio_id, column.user_id]
    ref_columns = [table.portfolios.column.id, table.portfolios.column.user_id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  # A user with rules cannot be deleted (rules_users_rules), so SET_NULL
  # could never fire on a NOT NULL column.
  foreign_key "rule_executions_users" {
    columns     = [column.user_id]
    ref_columns = [table.users.column.id]
    on_update   = NO_ACTION
    on_delete   = NO_ACTION
  }

  index "rule_executions_rule_id" {
    columns = [column.rule_id]
  }

  index "rule_executions_user_id" {
    columns = [column.user_id]
  }

  index "rule_executions_status" {
    columns = [column.status]
  }

  index "rule_executions_started_at" {
    columns = [column.started_at]
  }
}

// --- News ---
//
// sources are the feeds the news job reads; documents are what it found in
// them. A document keeps a headline, a link and a short snippet, never the
// article: the length checks below are what holds that line in the database
// rather than only in the code that writes it.

table "sources" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "kind" {
    type = text
    null = false
  }
  column "url" {
    type = text
    null = false
  }
  // Shown beside each headline as where it came from.
  column "name" {
    type = text
    null = false
  }
  column "enabled" {
    type    = boolean
    null    = false
    default = true
  }
  // When the source is due, checked by the news job on every fire.
  column "cron" {
    type = text
    null = false
  }
  column "weight" {
    type    = integer
    null    = false
    default = 1
  }
  // Last attempt, whatever its outcome: what the cron is measured from.
  column "last_fetched_at" {
    type = timestamptz
    null = true
  }
  column "last_success_at" {
    type = timestamptz
    null = true
  }
  // A failing feed is visible as failing, not as a quiet source. Kept after a
  // later success, so the last failure can still be read beside it.
  column "last_error" {
    type = text
    null = true
  }
  column "last_error_at" {
    type = timestamptz
    null = true
  }
  column "created_at" {
    type = timestamptz
    null = false
  }
  column "updated_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  index "sources_url_key" {
    unique  = true
    columns = [column.url]
  }

  check "sources_kind" {
    expr = "(kind = 'rss'::text)"
  }

  check "sources_weight_not_negative" {
    expr = "(weight >= 0)"
  }
}

table "documents" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "source_id" {
    type = uuid
    null = false
  }
  column "url" {
    type = text
    null = false
  }
  column "title" {
    type = text
    null = false
  }
  column "snippet" {
    type = text
    null = false
  }
  // The time the document is shown with: when the source published it.
  column "published_at" {
    type = timestamptz
    null = false
  }
  // When this instance first read it. Bookkeeping only, never a display time.
  column "fetched_at" {
    type = timestamptz
    null = false
  }
  // sha256 of the canonical URL: the same article reached twice, from one
  // feed or two, is one row.
  column "url_hash" {
    type = text
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  index "documents_url_hash_key" {
    unique  = true
    columns = [column.url_hash]
  }

  index "documents_published_at" {
    columns = [column.published_at, column.id]
  }

  index "documents_source_published_at" {
    columns = [column.source_id, column.published_at, column.id]
  }

  check "documents_title_length" {
    expr = "(char_length(title) <= 300)"
  }

  check "documents_snippet_length" {
    expr = "(char_length(snippet) <= 300)"
  }

  check "documents_url_length" {
    expr = "(char_length(url) <= 2048)"
  }

  foreign_key "documents_sources" {
    columns     = [column.source_id]
    ref_columns = [table.sources.column.id]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }
}

# One DeFi pool as its publisher described it on one UTC day. What pools pay and
# hold is not kept anywhere else: the publisher serves today's list only, so a
# day not recorded here cannot be recovered.
#
# A row per pool, unlike a daily series of market figures, which has a row per
# metric: the columns here belong together, and a pool comes and goes. Pools are
# not assets and nothing here enters a valuation, so nothing is referenced.
table "yield_pool_snapshots" {
  schema = schema.public

  # The publisher's id of the pool, stable across days.
  column "pool_id" {
    type = text
    null = false
  }
  column "day" {
    type = date
    null = false
  }
  # "stablecoin" or "liquid_staking".
  column "kind" {
    type = text
    null = false
  }
  column "chain" {
    type = text
    null = false
  }
  column "protocol" {
    type = text
    null = false
  }
  column "symbol" {
    type = text
    null = false
  }
  # Tells apart pools with the same protocol and symbol.
  column "note" {
    type = text
    null = true
  }
  # The national currency the rate is earned in; null when it is a coin or not
  # known.
  column "currency" {
    type = text
    null = true
  }
  column "size_usd" {
    type = numeric
    null = false
  }
  # Percent per year. Null is a rate the publisher did not state, never zero.
  column "rate" {
    type = numeric
    null = true
  }
  column "base_rate" {
    type = numeric
    null = true
  }
  column "reward_rate" {
    type = numeric
    null = true
  }
  # The publisher's own 30-day mean of rate, rewards included. Kept as a fact;
  # alerts do not use it, since what it is made of is not known.
  column "mean_rate_30d" {
    type = numeric
    null = true
  }
  # The coin the pool takes; null when it is not known. For staking also its dollar
  # price when the size was read: size_usd over the price is the amount of coins,
  # which a fall in price leaves alone. Compare two days only when the coin is the
  # same.
  column "coin" {
    type = text
    null = true
  }
  column "coin_price_usd" {
    type = numeric
    null = true
  }
  column "recorded_at" {
    type = timestamptz
    null = false
  }

  # What a lending market took in and lent out; size_usd of such a market is the
  # difference, so new loans shrink it as withdrawals do. Null when the publisher
  # does not list the pool as one that lends, or its list was not read.
  column "deposits_usd" {
    type = numeric
    null = true
  }
  column "loans_usd" {
    type = numeric
    null = true
  }

  primary_key {
    columns = [column.pool_id, column.day]
  }

  # The newest day, and everything recorded within a few days of it.
  index "yield_pool_snapshots_day" {
    columns = [column.day]
  }

  check "yield_pool_snapshots_size_not_negative" {
    expr = "(size_usd >= (0)::numeric)"
  }
  check "yield_pool_snapshots_loans" {
    expr = "((deposits_usd IS NULL) = (loans_usd IS NULL) AND deposits_usd > (0)::numeric AND loans_usd >= (0)::numeric)"
  }
  check "yield_pool_snapshots_coin_price" {
    expr = "(coin_price_usd IS NULL OR (coin IS NOT NULL AND coin_price_usd > (0)::numeric))"
  }
}

# A pool's base rate on days before this instance recorded the pool, as its
# publisher states it. Read once per pool, for the mean a rate is judged against.
# A table of its own, so that it cannot replace a row of our record: where a day is
# in both, the record is used.
table "yield_rate_history" {
  schema = schema.public

  column "pool_id" {
    type = text
    null = false
  }
  column "day" {
    type = date
    null = false
  }
  # Percent per year, rewards not included. A day the publisher states none for has
  # no row.
  column "base_rate" {
    type = numeric
    null = false
  }
  # Where the row came from: the publisher's endpoint, "yields.llama.fi/chart".
  column "source" {
    type = text
    null = false
  }
  column "read_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.pool_id, column.day]
  }
}

# The reading of each pool's history: that it is done, so that no pool is asked about
# twice, or how often it failed, so that none is asked about forever. A pool may be
# read and have no rate in yield_rate_history, when the publisher states none.
table "yield_history_reads" {
  schema = schema.public

  column "pool_id" {
    type = text
    null = false
  }
  # How many times it was asked for, the last one at tried_at.
  column "attempts" {
    type = integer
    null = false
  }
  column "tried_at" {
    type = timestamptz
    null = false
  }
  # When it was read. Null while every attempt has failed.
  column "read_at" {
    type = timestamptz
    null = true
  }

  primary_key {
    columns = [column.pool_id]
  }
}

# One event at one pool that somebody should look at: a rate far from its mean, or
# money leaving fast. Written by the job that records the pools, from that record.
# The figures are those of the day the event was noticed; what the pool was called
# is in yield_pool_snapshots of that day.
table "yield_alerts" {
  schema = schema.public

  column "id" {
    type = uuid
    null = false
  }
  column "pool_id" {
    type = text
    null = false
  }
  # "rate_jump" or "outflow".
  column "kind" {
    type = text
    null = false
  }
  column "started_on" {
    type = date
    null = false
  }
  # The newest recorded day the event was measured on. Behind the record when the
  # pool could not be measured since.
  column "last_checked_on" {
    type = date
    null = false
  }
  # Null while the event lasts.
  column "ended_on" {
    type = date
    null = true
  }
  # A rate jump: the base rate and its 30-day mean, percent per year.
  column "base_rate" {
    type = numeric
    null = true
  }
  column "mean_rate" {
    type = numeric
    null = true
  }
  # The mean is the publisher's own. Only alerts raised before the record alone was
  # used have it.
  column "mean_from_publisher" {
    type    = boolean
    null    = false
    default = false
  }
  # An outflow: the change in a day and in seven, percent. Null when that period
  # could not be measured.
  column "change_1d" {
    type = numeric
    null = true
  }
  column "change_7d" {
    type = numeric
    null = true
  }
  # The same as measure being "coins". Kept, and still written, for the version
  # before measure.
  column "in_coins" {
    type    = boolean
    null    = false
    default = false
  }
  # What the change of an outflow is of: "size", "coins" or "deposits". Null for a
  # rate jump, and for an outflow raised before the column: in_coins says it then.
  column "measure" {
    type = text
    null = true
  }
  # Why the event is over: "ordinary", "pool_gone", "rule_off" or
  # "measure_changed". Null while it lasts.
  column "end_reason" {
    type = text
    null = true
  }
  column "raised_at" {
    type = timestamptz
    null = false
  }

  primary_key {
    columns = [column.id]
  }

  # One event is one row until it ends, however many runs see it.
  index "yield_alerts_one_open" {
    unique  = true
    columns = [column.pool_id, column.kind]
    where   = "(ended_on IS NULL)"
  }
  # A day raises an event once, even if a later run of it ended the first.
  index "yield_alerts_one_a_day" {
    unique  = true
    columns = [column.pool_id, column.kind, column.started_on]
  }
  index "yield_alerts_raised_at" {
    columns = [column.raised_at]
  }

  check "yield_alerts_kind" {
    expr = "(kind = ANY (ARRAY['rate_jump'::text, 'outflow'::text]))"
  }
  check "yield_alerts_ends_after_start" {
    expr = "(ended_on IS NULL OR ended_on >= started_on)"
  }
}

# When the payout schedule of a paper was read. The paper is named as its source
# names it (asset_external_refs), so merging two assets loses no schedule. Public
# facts: whose paper it is is not here.
table "payout_schedules" {
  schema = schema.public

  column "source" {
    type = text
    null = false
  }
  column "ref" {
    type = text
    null = false
  }
  # The latest complete read; its entries are in payout_events. Null while none was.
  column "read_at" {
    type = timestamptz
    null = true
  }
  column "attempted_at" {
    type = timestamptz
    null = false
  }
  # Why the latest attempt gave no schedule: "unreadable", "unknown_paper" or
  # "no_account". Null when it gave one.
  column "problem" {
    type = text
    null = true
  }

  primary_key {
    columns = [column.source, column.ref]
  }

  check "payout_schedules_problem" {
    expr = "(problem = ANY (ARRAY['unreadable'::text, 'unknown_paper'::text, 'no_account'::text]))"
  }
  check "payout_schedules_read_or_failed" {
    expr = "((read_at IS NOT NULL) OR (problem IS NOT NULL))"
  }
}

# Dividends, coupons and offers of a paper, as its source states them. A read
# replaces all entries of the paper, so an entry has no identity of its own: a
# paper can pay two dividends of one record date. These are plans, not income:
# what was received is in ledger_events.
table "payout_events" {
  schema = schema.public

  column "id" {
    type = bigint
    null = false
    identity {
      generated = ALWAYS
    }
  }
  column "source" {
    type = text
    null = false
  }
  column "ref" {
    type = text
    null = false
  }
  # "dividend", "coupon" or "offer".
  column "kind" {
    type = text
    null = false
  }
  # When the money is paid; for an offer, its day. Null when not stated.
  column "due_on" {
    type = date
    null = true
  }
  column "record_on" {
    type = date
    null = true
  }
  # The last day to buy and still be paid.
  column "last_buy_on" {
    type = date
    null = true
  }
  column "declared_on" {
    type = date
    null = true
  }
  # Per paper. Null when not known, never zero.
  column "amount" {
    type = numeric
    null = true
  }
  column "currency" {
    type = text
    null = true
  }
  # The source's own word for the sort of payout.
  column "source_type" {
    type = text
    null = true
  }
  column "cancelled" {
    type    = boolean
    null    = false
    default = false
  }

  primary_key {
    columns = [column.id]
  }

  index "payout_events_paper" {
    columns = [column.source, column.ref]
  }

  foreign_key "payout_events_schedule" {
    columns     = [column.source, column.ref]
    ref_columns = [table.payout_schedules.column.source, table.payout_schedules.column.ref]
    on_update   = NO_ACTION
    on_delete   = CASCADE
  }

  check "payout_events_kind" {
    expr = "(kind = ANY (ARRAY['dividend'::text, 'coupon'::text, 'offer'::text]))"
  }
  check "payout_events_dated" {
    expr = "((due_on IS NOT NULL) OR (record_on IS NOT NULL))"
  }
  check "payout_events_amount" {
    expr = "((amount IS NULL) OR ((amount > (0)::numeric) AND (currency IS NOT NULL)))"
  }
}
