-- One spelling per coin-id namespace before the index: the index and the
-- seed compare the lower-case name, so a "CoinGecko" row written earlier would
-- be invisible to both.
UPDATE "public"."asset_external_refs" SET "source" = lower(btrim("source")) WHERE lower(btrim("source")) IN ('coingecko', 'cmc') AND "source" <> lower(btrim("source"));
-- Create index "asset_external_ref_one_coin_id" to table: "asset_external_refs"
CREATE UNIQUE INDEX "asset_external_ref_one_coin_id" ON "public"."asset_external_refs" ("asset_id", "source") WHERE (((source)::text = 'coingecko'::text) OR ((source)::text = 'cmc'::text));
