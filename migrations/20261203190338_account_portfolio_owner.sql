-- Create index "portfolio_owner" to table: "portfolios"
CREATE UNIQUE INDEX "portfolio_owner" ON "public"."portfolios" ("id", "user_id");
-- Modify "accounts" table
ALTER TABLE "public"."accounts" DROP CONSTRAINT "accounts_portfolios_account", ADD CONSTRAINT "accounts_portfolios_account" FOREIGN KEY ("portfolio_id", "user_id") REFERENCES "public"."portfolios" ("id", "user_id") ON UPDATE NO ACTION ON DELETE NO ACTION;
