-- Modify "ledger_cursors" table
ALTER TABLE "public"."ledger_cursors" ADD COLUMN "covered_until" timestamptz NULL;
