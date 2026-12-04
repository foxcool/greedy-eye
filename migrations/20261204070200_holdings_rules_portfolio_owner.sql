-- Create index "account_owner" to table: "accounts"
CREATE UNIQUE INDEX "account_owner" ON "public"."accounts" ("id", "user_id");
-- A NOT NULL column cannot be added to a table with rows: add it empty, copy
-- each holding's owner from its account (account_id is NOT NULL), then require it.
ALTER TABLE "public"."holdings" ADD COLUMN "user_id" uuid NULL;
UPDATE "public"."holdings" h SET "user_id" = a."user_id" FROM "public"."accounts" a WHERE a."id" = h."account_id";
ALTER TABLE "public"."holdings" ALTER COLUMN "user_id" SET NOT NULL;
-- Modify "holdings" table
ALTER TABLE "public"."holdings" DROP CONSTRAINT "holdings_accounts_holdings", DROP CONSTRAINT "holdings_portfolios_holdings", ADD CONSTRAINT "holdings_accounts_holdings" FOREIGN KEY ("account_id", "user_id") REFERENCES "public"."accounts" ("id", "user_id") ON UPDATE NO ACTION ON DELETE NO ACTION, ADD CONSTRAINT "holdings_portfolios_holdings" FOREIGN KEY ("portfolio_id", "user_id") REFERENCES "public"."portfolios" ("id", "user_id") ON UPDATE NO ACTION ON DELETE NO ACTION;
-- Modify "rules" table
ALTER TABLE "public"."rules" DROP CONSTRAINT "rules_portfolios_rules", ADD CONSTRAINT "rules_portfolios_rules" FOREIGN KEY ("portfolio_id", "user_id") REFERENCES "public"."portfolios" ("id", "user_id") ON UPDATE NO ACTION ON DELETE NO ACTION;
