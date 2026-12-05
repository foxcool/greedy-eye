-- Create index "rule_owner" to table: "rules"
CREATE UNIQUE INDEX "rule_owner" ON "public"."rules" ("id", "user_id");
-- user_id becomes NOT NULL: fill the empty ones with the rule's owner
-- (rule_id is NOT NULL). A row naming another owner is left as it is, so the
-- keys below refuse it instead of rewriting whose execution it was.
UPDATE "public"."rule_executions" re SET "user_id" = r."user_id" FROM "public"."rules" r WHERE r."id" = re."rule_id" AND re."user_id" IS NULL;
-- Modify "rule_executions" table
ALTER TABLE "public"."rule_executions" DROP CONSTRAINT "rule_executions_portfolios", DROP CONSTRAINT "rule_executions_rules", DROP CONSTRAINT "rule_executions_users", ALTER COLUMN "user_id" SET NOT NULL, ADD CONSTRAINT "rule_executions_portfolios" FOREIGN KEY ("portfolio_id", "user_id") REFERENCES "public"."portfolios" ("id", "user_id") ON UPDATE NO ACTION ON DELETE NO ACTION, ADD CONSTRAINT "rule_executions_rules" FOREIGN KEY ("rule_id", "user_id") REFERENCES "public"."rules" ("id", "user_id") ON UPDATE NO ACTION ON DELETE NO ACTION, ADD CONSTRAINT "rule_executions_users" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION;
