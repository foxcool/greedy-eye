-- Rule configurations were stored as sent, so an id could be in any case,
-- braced, urn:uuid: or without hyphens. Writes are canonical now; this
-- rewrites the rows written before. Only a whole JSON string (value or object
-- key) in one of those spellings is rewritten; anything else is kept as it is,
-- and an object whose keys would collide once canonical keeps its keys.
CREATE FUNCTION "public"."rule_config_canonical_id"(s text) RETURNS text LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE
    WHEN s ~ '^([uU][rR][nN]:[uU][uU][iI][dD]:)?[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
      OR s ~ '^\{[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\}$'
      OR s ~ '^[0-9a-fA-F]{32}$'
    THEN regexp_replace(s, '^[uU][rR][nN]:[uU][uU][iI][dD]:', '')::uuid::text
    ELSE s
  END
$$;
CREATE FUNCTION "public"."rule_config_canonical_ids"(v jsonb) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE jsonb_typeof(v)
    WHEN 'string' THEN to_jsonb("public"."rule_config_canonical_id"(v #>> '{}'))
    WHEN 'array' THEN (
      SELECT coalesce(jsonb_agg("public"."rule_config_canonical_ids"(e) ORDER BY i), '[]'::jsonb)
      FROM jsonb_array_elements(v) WITH ORDINALITY AS a(e, i))
    WHEN 'object' THEN (
      SELECT coalesce(jsonb_object_agg(
          CASE WHEN keys_unique THEN "public"."rule_config_canonical_id"(k) ELSE k END,
          "public"."rule_config_canonical_ids"(e)), '{}'::jsonb)
      FROM jsonb_each(v) AS o(k, e),
        LATERAL (SELECT count(DISTINCT "public"."rule_config_canonical_id"(k2)) = count(*) AS keys_unique
                 FROM jsonb_object_keys(v) AS k2) AS u)
    ELSE v
  END
$$;
UPDATE "public"."rules"
SET "configuration" = "public"."rule_config_canonical_ids"("configuration"), "updated_at" = NOW()
WHERE "configuration" IS DISTINCT FROM "public"."rule_config_canonical_ids"("configuration");
DROP FUNCTION "public"."rule_config_canonical_ids"(jsonb);
DROP FUNCTION "public"."rule_config_canonical_id"(text);
