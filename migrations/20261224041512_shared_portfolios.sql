-- Modify "portfolios" table
ALTER TABLE "public"."portfolios" DROP COLUMN "household_id";
-- Create "portfolio_access" table
CREATE TABLE "public"."portfolio_access" (
  "id" uuid NOT NULL,
  "portfolio_id" uuid NOT NULL,
  "owner_id" uuid NOT NULL,
  "user_id" uuid NULL,
  "level" character varying NOT NULL,
  "code_hash" bytea NULL,
  "expires_at" timestamptz NULL,
  "created_at" timestamptz NOT NULL,
  "accepted_at" timestamptz NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "portfolio_access_portfolios" FOREIGN KEY ("portfolio_id", "owner_id") REFERENCES "public"."portfolios" ("id", "user_id") ON UPDATE CASCADE ON DELETE CASCADE,
  CONSTRAINT "portfolio_access_users" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE,
  CONSTRAINT "portfolio_access_code_hash" CHECK ((code_hash IS NULL) OR (octet_length(code_hash) = 32)),
  CONSTRAINT "portfolio_access_level" CHECK ((level)::text = ANY (ARRAY['view'::text, 'edit'::text])),
  CONSTRAINT "portfolio_access_not_the_owner" CHECK (user_id <> owner_id),
  CONSTRAINT "portfolio_access_person_or_code" CHECK (((user_id IS NOT NULL) AND (accepted_at IS NOT NULL) AND (code_hash IS NULL) AND (expires_at IS NULL)) OR ((user_id IS NULL) AND (accepted_at IS NULL) AND (code_hash IS NOT NULL) AND (expires_at IS NOT NULL)))
);
-- Create index "portfolio_access_code" to table: "portfolio_access"
CREATE UNIQUE INDEX "portfolio_access_code" ON "public"."portfolio_access" ("code_hash");
-- Create index "portfolio_access_open_code" to table: "portfolio_access"
CREATE UNIQUE INDEX "portfolio_access_open_code" ON "public"."portfolio_access" ("portfolio_id") WHERE (user_id IS NULL);
-- Create index "portfolio_access_person" to table: "portfolio_access"
CREATE UNIQUE INDEX "portfolio_access_person" ON "public"."portfolio_access" ("portfolio_id", "user_id");
-- Create index "portfolio_access_user_id" to table: "portfolio_access"
CREATE INDEX "portfolio_access_user_id" ON "public"."portfolio_access" ("user_id");
-- Drop "household_members" table
DROP TABLE "public"."household_members";
-- Drop "household_invitations" table
DROP TABLE "public"."household_invitations";
-- Drop "households" table
DROP TABLE "public"."households";
