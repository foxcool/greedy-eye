-- Create index "asset_external_ref_one_coin_id" to table: "asset_external_refs"
CREATE UNIQUE INDEX "asset_external_ref_one_coin_id" ON "public"."asset_external_refs" ("asset_id", "source") WHERE (((source)::text = 'coingecko'::text) OR ((source)::text = 'cmc'::text));
