-- Modify "yield_alerts" table
ALTER TABLE "public"."yield_alerts" ADD COLUMN "measure" text NULL, ADD COLUMN "end_reason" text NULL;
-- Modify "yield_pool_snapshots" table
ALTER TABLE "public"."yield_pool_snapshots" ADD CONSTRAINT "yield_pool_snapshots_loans" CHECK (((deposits_usd IS NULL) = (loans_usd IS NULL)) AND (deposits_usd > (0)::numeric) AND (loans_usd >= (0)::numeric)), ADD COLUMN "deposits_usd" numeric NULL, ADD COLUMN "loans_usd" numeric NULL;
