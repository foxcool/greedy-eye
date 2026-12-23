-- Create "unattended_operator" table
CREATE TABLE "public"."unattended_operator" (
  "singleton" boolean NOT NULL DEFAULT true,
  "user_id" uuid NULL,
  "chosen_at" timestamptz NOT NULL,
  PRIMARY KEY ("singleton"),
  CONSTRAINT "unattended_operator_user" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE SET NULL,
  CONSTRAINT "unattended_operator_one_row" CHECK (singleton)
);
-- Unattended work used the only holder of a market data key, found anew on each
-- run. Record that user, so an instance upgraded with one holder keeps its price
-- sweep. In order: the only holder of an enabled key; with none enabled, the only
-- holder of a disabled one; with no key at all, the only user. Several candidates
-- leave no row: such an instance ran on shared accounts alone, and still does.
INSERT INTO "public"."unattended_operator" ("user_id", "chosen_at")
SELECT c."user_id", NOW()
FROM (
  SELECT COALESCE(
    (SELECT min("user_id"::text) FROM "public"."accounts"
      WHERE "capabilities" @> '["market_data"]' AND "disabled_at" IS NULL
      HAVING count(DISTINCT "user_id") = 1),
    (SELECT min("user_id"::text) FROM "public"."accounts"
      WHERE "capabilities" @> '["market_data"]'
      HAVING count(DISTINCT "user_id") = 1),
    (SELECT min("id"::text) FROM "public"."users"
      WHERE NOT EXISTS (SELECT 1 FROM "public"."accounts" WHERE "capabilities" @> '["market_data"]')
      HAVING count(*) = 1)
  )::uuid AS "user_id"
) AS c
WHERE c."user_id" IS NOT NULL;
