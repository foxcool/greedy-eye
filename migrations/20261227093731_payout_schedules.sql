-- Create "payout_schedules" table
CREATE TABLE "public"."payout_schedules" (
  "source" text NOT NULL,
  "ref" text NOT NULL,
  "read_at" timestamptz NULL,
  "attempted_at" timestamptz NOT NULL,
  "problem" text NULL,
  PRIMARY KEY ("source", "ref"),
  CONSTRAINT "payout_schedules_problem" CHECK (problem = ANY (ARRAY['unreadable'::text, 'unknown_paper'::text, 'no_account'::text])),
  CONSTRAINT "payout_schedules_read_or_failed" CHECK ((read_at IS NOT NULL) OR (problem IS NOT NULL))
);
-- Create "payout_events" table
CREATE TABLE "public"."payout_events" (
  "id" bigint NOT NULL GENERATED ALWAYS AS IDENTITY,
  "source" text NOT NULL,
  "ref" text NOT NULL,
  "kind" text NOT NULL,
  "due_on" date NULL,
  "record_on" date NULL,
  "last_buy_on" date NULL,
  "declared_on" date NULL,
  "amount" numeric NULL,
  "currency" text NULL,
  "source_type" text NULL,
  "cancelled" boolean NOT NULL DEFAULT false,
  PRIMARY KEY ("id"),
  CONSTRAINT "payout_events_schedule" FOREIGN KEY ("source", "ref") REFERENCES "public"."payout_schedules" ("source", "ref") ON UPDATE NO ACTION ON DELETE CASCADE,
  CONSTRAINT "payout_events_amount" CHECK ((amount IS NULL) OR ((amount > (0)::numeric) AND (currency IS NOT NULL))),
  CONSTRAINT "payout_events_dated" CHECK ((due_on IS NOT NULL) OR (record_on IS NOT NULL)),
  CONSTRAINT "payout_events_kind" CHECK (kind = ANY (ARRAY['dividend'::text, 'coupon'::text, 'offer'::text]))
);
-- Create index "payout_events_paper" to table: "payout_events"
CREATE INDEX "payout_events_paper" ON "public"."payout_events" ("source", "ref");
