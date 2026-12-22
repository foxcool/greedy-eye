-- Create "yield_alerts" table
CREATE TABLE "public"."yield_alerts" (
  "id" uuid NOT NULL,
  "pool_id" text NOT NULL,
  "kind" text NOT NULL,
  "started_on" date NOT NULL,
  "last_checked_on" date NOT NULL,
  "ended_on" date NULL,
  "base_rate" numeric NULL,
  "mean_rate" numeric NULL,
  "mean_from_publisher" boolean NOT NULL DEFAULT false,
  "change_1d" numeric NULL,
  "change_7d" numeric NULL,
  "in_coins" boolean NOT NULL DEFAULT false,
  "raised_at" timestamptz NOT NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "yield_alerts_ends_after_start" CHECK ((ended_on IS NULL) OR (ended_on >= started_on)),
  CONSTRAINT "yield_alerts_kind" CHECK (kind = ANY (ARRAY['rate_jump'::text, 'outflow'::text]))
);
-- Create index "yield_alerts_one_a_day" to table: "yield_alerts"
CREATE UNIQUE INDEX "yield_alerts_one_a_day" ON "public"."yield_alerts" ("pool_id", "kind", "started_on");
-- Create index "yield_alerts_one_open" to table: "yield_alerts"
CREATE UNIQUE INDEX "yield_alerts_one_open" ON "public"."yield_alerts" ("pool_id", "kind") WHERE (ended_on IS NULL);
-- Create index "yield_alerts_raised_at" to table: "yield_alerts"
CREATE INDEX "yield_alerts_raised_at" ON "public"."yield_alerts" ("raised_at");
