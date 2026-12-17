-- Modify "assets" table
ALTER TABLE "public"."assets" ADD COLUMN "underlying_asset_id" uuid NULL, ADD CONSTRAINT "assets_underlying_asset" FOREIGN KEY ("underlying_asset_id") REFERENCES "public"."assets" ("id") ON UPDATE NO ACTION ON DELETE SET NULL;
-- Create index "asset_underlying_asset_id" to table: "assets"
CREATE INDEX "asset_underlying_asset_id" ON "public"."assets" ("underlying_asset_id");
