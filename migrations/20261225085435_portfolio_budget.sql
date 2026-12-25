-- Modify "portfolios" table
ALTER TABLE "public"."portfolios" ADD CONSTRAINT "portfolios_budget" CHECK (((budget_amount IS NULL) = (budget_currency_asset_id IS NULL)) AND ((budget_amount IS NULL) OR (budget_amount > (0)::numeric))), ADD COLUMN "budget_amount" numeric NULL, ADD COLUMN "budget_currency_asset_id" uuid NULL, ADD CONSTRAINT "portfolios_budget_currency" FOREIGN KEY ("budget_currency_asset_id") REFERENCES "public"."assets" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION;
-- Create index "portfolios_budget_currency_asset_id" to table: "portfolios"
CREATE INDEX "portfolios_budget_currency_asset_id" ON "public"."portfolios" ("budget_currency_asset_id");
