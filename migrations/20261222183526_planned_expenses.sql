-- Create "planned_expenses" table
CREATE TABLE "public"."planned_expenses" (
  "id" uuid NOT NULL,
  "user_id" uuid NOT NULL,
  "planned_on" date NOT NULL,
  "amount" numeric NOT NULL,
  "currency_asset_id" uuid NOT NULL,
  "category_id" uuid NOT NULL,
  "note" text NOT NULL DEFAULT '',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "planned_expenses_assets" FOREIGN KEY ("currency_asset_id") REFERENCES "public"."assets" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION,
  CONSTRAINT "planned_expenses_category" FOREIGN KEY ("category_id") REFERENCES "public"."expense_categories" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION,
  CONSTRAINT "planned_expenses_users" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE,
  CONSTRAINT "planned_expenses_amount" CHECK (amount > (0)::numeric)
);
-- Create index "planned_expenses_user_id_planned_on" to table: "planned_expenses"
CREATE INDEX "planned_expenses_user_id_planned_on" ON "public"."planned_expenses" ("user_id", "planned_on");
