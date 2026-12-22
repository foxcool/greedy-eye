-- Create "yield_pool_snapshots" table
CREATE TABLE "public"."yield_pool_snapshots" (
  "pool_id" text NOT NULL,
  "day" date NOT NULL,
  "kind" text NOT NULL,
  "chain" text NOT NULL,
  "protocol" text NOT NULL,
  "symbol" text NOT NULL,
  "note" text NULL,
  "currency" text NULL,
  "size_usd" numeric NOT NULL,
  "rate" numeric NULL,
  "base_rate" numeric NULL,
  "reward_rate" numeric NULL,
  "mean_rate_30d" numeric NULL,
  "coin" text NULL,
  "coin_price_usd" numeric NULL,
  "recorded_at" timestamptz NOT NULL,
  PRIMARY KEY ("pool_id", "day"),
  CONSTRAINT "yield_pool_snapshots_coin_price" CHECK ((coin_price_usd IS NULL) OR ((coin IS NOT NULL) AND (coin_price_usd > (0)::numeric))),
  CONSTRAINT "yield_pool_snapshots_size_not_negative" CHECK (size_usd >= (0)::numeric)
);
-- Create index "yield_pool_snapshots_day" to table: "yield_pool_snapshots"
CREATE INDEX "yield_pool_snapshots_day" ON "public"."yield_pool_snapshots" ("day");
