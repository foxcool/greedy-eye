-- Create "households" table
CREATE TABLE "public"."households" (
  "id" uuid NOT NULL,
  "created_at" timestamptz NOT NULL,
  PRIMARY KEY ("id")
);
-- Create "household_invitations" table
CREATE TABLE "public"."household_invitations" (
  "household_id" uuid NOT NULL,
  "code_hash" bytea NOT NULL,
  "created_at" timestamptz NOT NULL,
  "expires_at" timestamptz NOT NULL,
  PRIMARY KEY ("household_id"),
  CONSTRAINT "household_invitations_households" FOREIGN KEY ("household_id") REFERENCES "public"."households" ("id") ON UPDATE NO ACTION ON DELETE CASCADE,
  CONSTRAINT "household_invitation_code_hash" CHECK (octet_length(code_hash) = 32)
);
-- Create index "household_invitation_code" to table: "household_invitations"
CREATE UNIQUE INDEX "household_invitation_code" ON "public"."household_invitations" ("code_hash");
-- Create "household_members" table
CREATE TABLE "public"."household_members" (
  "user_id" uuid NOT NULL,
  "household_id" uuid NOT NULL,
  "joined_at" timestamptz NOT NULL,
  PRIMARY KEY ("user_id"),
  CONSTRAINT "household_members_households" FOREIGN KEY ("household_id") REFERENCES "public"."households" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION,
  CONSTRAINT "household_members_users" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION
);
-- Create index "household_member" to table: "household_members"
CREATE UNIQUE INDEX "household_member" ON "public"."household_members" ("household_id", "user_id");
-- Modify "portfolios" table
ALTER TABLE "public"."portfolios" ADD COLUMN "household_id" uuid NULL, ADD CONSTRAINT "portfolios_household_members" FOREIGN KEY ("household_id", "user_id") REFERENCES "public"."household_members" ("household_id", "user_id") ON UPDATE NO ACTION ON DELETE NO ACTION;
-- Create index "portfolios_household" to table: "portfolios"
CREATE INDEX "portfolios_household" ON "public"."portfolios" ("household_id", "user_id") WHERE (household_id IS NOT NULL);
