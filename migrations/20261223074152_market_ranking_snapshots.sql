-- Create "market_ranking_snapshots" table
CREATE TABLE "public"."market_ranking_snapshots" (
  "source" character varying NOT NULL,
  "ranked_at" timestamptz NULL,
  "read_at" timestamptz NULL,
  "payload" jsonb NULL,
  "asked_at" timestamptz NULL,
  "failure" character varying NULL,
  PRIMARY KEY ("source"),
  CONSTRAINT "market_ranking_snapshots_whole" CHECK (((payload IS NULL) = (ranked_at IS NULL)) AND ((payload IS NULL) = (read_at IS NULL)))
);
