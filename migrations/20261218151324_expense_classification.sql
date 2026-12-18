-- Create "expense_categories" table
CREATE TABLE "public"."expense_categories" (
  "id" uuid NOT NULL,
  "user_id" uuid NULL,
  "parent_id" uuid NULL,
  "name" character varying NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "expense_categories_parent" FOREIGN KEY ("parent_id") REFERENCES "public"."expense_categories" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION,
  CONSTRAINT "expense_categories_users" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE,
  CONSTRAINT "expense_categories_name" CHECK (btrim((name)::text) <> ''::text),
  CONSTRAINT "expense_categories_system_top_level" CHECK ((user_id IS NOT NULL) OR (parent_id IS NULL))
);
-- Create index "expense_categories_owner_child" to table: "expense_categories"
CREATE UNIQUE INDEX "expense_categories_owner_child" ON "public"."expense_categories" ("user_id", "parent_id", "name") WHERE (parent_id IS NOT NULL);
-- Create index "expense_categories_owner_top" to table: "expense_categories"
CREATE UNIQUE INDEX "expense_categories_owner_top" ON "public"."expense_categories" ("user_id", "name") WHERE (parent_id IS NULL);
-- Create index "expense_categories_parent_id" to table: "expense_categories"
CREATE INDEX "expense_categories_parent_id" ON "public"."expense_categories" ("parent_id");
-- Create index "expense_categories_user_id" to table: "expense_categories"
CREATE INDEX "expense_categories_user_id" ON "public"."expense_categories" ("user_id");
-- Modify "ledger_events" table
ALTER TABLE "public"."ledger_events" ADD CONSTRAINT "ledger_events_expense" CHECK (((expense_kind IS NULL) AND (category_id IS NULL)) OR ((expense_kind = ANY (ARRAY['own_transfer'::text, 'duplicate'::text])) AND (category_id IS NULL)) OR ((expense_kind = ANY (ARRAY['spend'::text, 'one_off'::text])) AND (category_id IS NOT NULL))), ADD CONSTRAINT "ledger_events_expense_kind" CHECK ((expense_kind IS NULL) OR (expense_kind = ANY (ARRAY['spend'::text, 'own_transfer'::text, 'one_off'::text, 'duplicate'::text]))), ADD COLUMN "counterparty" text NULL, ADD COLUMN "expense_kind" text NULL, ADD COLUMN "category_id" uuid NULL, ADD CONSTRAINT "ledger_events_category" FOREIGN KEY ("category_id") REFERENCES "public"."expense_categories" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION;
-- Create index "ledger_events_category_id" to table: "ledger_events"
CREATE INDEX "ledger_events_category_id" ON "public"."ledger_events" ("category_id") WHERE (category_id IS NOT NULL);
-- Create index "ledger_events_unclassified" to table: "ledger_events"
CREATE INDEX "ledger_events_unclassified" ON "public"."ledger_events" ("account_id", "executed_at") WHERE (expense_kind IS NULL);

-- The system top level: the rough layer fills only these, and a user adds
-- subcategories beneath them through the API. Seeded here so every instance
-- starts with the same eight. Names are unique per owner by construction.
INSERT INTO "public"."expense_categories" ("id", "user_id", "parent_id", "name", "created_at", "updated_at") VALUES
  ('0192f000-0000-7000-8000-000000000001', NULL, NULL, 'Fiat / cash',   NOW(), NOW()),
  ('0192f000-0000-7000-8000-000000000002', NULL, NULL, 'Housing',       NOW(), NOW()),
  ('0192f000-0000-7000-8000-000000000003', NULL, NULL, 'Food',          NOW(), NOW()),
  ('0192f000-0000-7000-8000-000000000004', NULL, NULL, 'Transport',     NOW(), NOW()),
  ('0192f000-0000-7000-8000-000000000005', NULL, NULL, 'Subscriptions', NOW(), NOW()),
  ('0192f000-0000-7000-8000-000000000006', NULL, NULL, 'Travel',        NOW(), NOW()),
  ('0192f000-0000-7000-8000-000000000007', NULL, NULL, 'Health',        NOW(), NOW()),
  ('0192f000-0000-7000-8000-000000000008', NULL, NULL, 'Other',         NOW(), NOW());
