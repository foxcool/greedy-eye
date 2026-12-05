-- Drop index "asset_external_ref_one_coin_id" from table: "asset_external_refs"
DROP INDEX "public"."asset_external_ref_one_coin_id";
-- Drop index "asset_external_ref_source_ref" from table: "asset_external_refs"
DROP INDEX "public"."asset_external_ref_source_ref";
-- Modify "asset_external_refs" table
ALTER TABLE "public"."asset_external_refs" ADD COLUMN "released_at" timestamptz NULL, ADD COLUMN "released_by" character varying NULL;
-- Create index "asset_external_ref_one_coin_id" to table: "asset_external_refs"
CREATE UNIQUE INDEX "asset_external_ref_one_coin_id" ON "public"."asset_external_refs" ("asset_id", "source") WHERE ((((source)::text = 'coingecko'::text) OR ((source)::text = 'cmc'::text)) AND (released_at IS NULL));
-- Create index "asset_external_ref_source_ref" to table: "asset_external_refs"
CREATE UNIQUE INDEX "asset_external_ref_source_ref" ON "public"."asset_external_refs" ("source", "ref") WHERE (released_at IS NULL);
