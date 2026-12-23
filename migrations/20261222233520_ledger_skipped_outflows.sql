-- Create "ledger_skipped_outflows" table
CREATE TABLE "public"."ledger_skipped_outflows" (
  "account_id" uuid NOT NULL,
  "source" text NOT NULL,
  "external_ref" text NOT NULL,
  "movement_id" text NOT NULL,
  "chain" text NOT NULL,
  "executed_at" timestamptz NULL,
  "counterparty" text NULL,
  PRIMARY KEY ("account_id", "source", "external_ref", "movement_id"),
  CONSTRAINT "ledger_skipped_outflows_accounts" FOREIGN KEY ("account_id") REFERENCES "public"."accounts" ("id") ON UPDATE NO ACTION ON DELETE CASCADE
);
