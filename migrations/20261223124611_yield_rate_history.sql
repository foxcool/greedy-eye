-- Create "yield_history_reads" table
CREATE TABLE "public"."yield_history_reads" (
  "pool_id" text NOT NULL,
  "attempts" integer NOT NULL,
  "tried_at" timestamptz NOT NULL,
  "read_at" timestamptz NULL,
  PRIMARY KEY ("pool_id")
);
-- Create "yield_rate_history" table
CREATE TABLE "public"."yield_rate_history" (
  "pool_id" text NOT NULL,
  "day" date NOT NULL,
  "base_rate" numeric NOT NULL,
  "source" text NOT NULL,
  "read_at" timestamptz NOT NULL,
  PRIMARY KEY ("pool_id", "day")
);
