-- A member change logs which properties it changed (50 people on one model,
-- owner, 2026-12-15).
--
-- runtime.member_change (migration 211) logged the dimensions whose members a
-- transaction changed. A members read follows its dimension and the
-- dimensions its members are grouped from (a project groups activities, an
-- activity cost lines): a cost line's quantity edited, every open dashboard
-- read activities, projects, programmes, countries, regions and four more
-- dimensions' members again, though only cost lines' had changed.
--
-- props is the properties a member update changed when it changed nothing but
-- properties; NULL is any other change (a member added, deleted, renamed,
-- moved). A grouping's members read follows its source dimension only for the
-- property it groups by (internal/gateway/grid_change_scope.go,
-- memberDimsOf). note_row_change is as in migration 212, plus props.

ALTER TABLE runtime.member_change ADD COLUMN IF NOT EXISTS props text[];

CREATE OR REPLACE FUNCTION runtime.note_row_change() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    versions jsonb[] := '{}';
    r jsonb;
    m uuid;
    models uuid[] := '{}';
    tbl text := TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME;
    other boolean := NOT runtime.grid_silent(TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME);
    props text[]; -- a member update's changed properties; NULL: anything else
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        PERFORM runtime.note_data_changes(ARRAY[NULL::uuid]);
        PERFORM runtime.note_other_changes(ARRAY[NULL::uuid]);
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' THEN versions := versions || to_jsonb(OLD); END IF;
    IF TG_OP <> 'DELETE' THEN versions := versions || to_jsonb(NEW); END IF;
    IF tbl IN ('runtime.form_record', 'model.dimension_member') THEN
        other := false;
    END IF;
    -- A member update that changed only its properties logs which ones.
    IF tbl = 'model.dimension_member' AND TG_OP = 'UPDATE'
       AND (versions[1] - '{properties,updated_at}'::text[]) = (versions[2] - '{properties,updated_at}'::text[]) THEN
        SELECT coalesce(array_agg(k ORDER BY k), '{}') INTO props
        FROM jsonb_object_keys(coalesce(versions[1] -> 'properties', '{}') || coalesce(versions[2] -> 'properties', '{}')) AS k
        WHERE versions[1] -> 'properties' -> k IS DISTINCT FROM versions[2] -> 'properties' -> k;
    END IF;
    FOREACH r IN ARRAY versions LOOP
        m := NULL;
        CASE TG_ARGV[0]
            WHEN 'model' THEN m := (r ->> 'model_id')::uuid;
            WHEN 'self' THEN m := (r ->> 'id')::uuid;
            WHEN 'revision' THEN
                SELECT rv.model_id INTO m FROM model.revision rv WHERE rv.id = (r ->> 'revision_id')::uuid;
            WHEN 'parent' THEN
                IF r ->> TG_ARGV[1] IS NOT NULL THEN
                    EXECUTE TG_ARGV[2] INTO m USING (r ->> TG_ARGV[1])::uuid;
                END IF;
            ELSE m := NULL; -- 'database'
        END CASE;
        models := models || m;
        IF tbl = 'model.dimension_member' AND m IS NOT NULL AND r ->> 'dimension_id' IS NOT NULL
           AND EXISTS (SELECT 1 FROM core.model WHERE id = m) THEN
            INSERT INTO runtime.member_change (model_id, dimension_id, props) VALUES (m, (r ->> 'dimension_id')::uuid, props)
            ON CONFLICT (txid, dimension_id) DO UPDATE
                SET props = CASE WHEN EXCLUDED.props IS NULL THEN NULL
                                 ELSE ARRAY(SELECT DISTINCT p FROM unnest(runtime.member_change.props || EXCLUDED.props) p ORDER BY p) END
                WHERE runtime.member_change.props IS NOT NULL
                  AND (EXCLUDED.props IS NULL OR NOT EXCLUDED.props <@ runtime.member_change.props);
        END IF;
        IF tbl = 'runtime.form_record' AND m IS NOT NULL AND r ->> 'form_id' IS NOT NULL
           AND EXISTS (SELECT 1 FROM core.model WHERE id = m) THEN
            INSERT INTO runtime.record_change (model_id, form_id) VALUES (m, (r ->> 'form_id')::uuid)
            ON CONFLICT (txid, form_id) DO NOTHING;
        END IF;
        IF tbl = 'runtime.form_record' AND NOT other THEN
            other := EXISTS (SELECT 1 FROM model.form_def f
                             WHERE f.id = (r ->> 'form_id')::uuid AND coalesce(f.editor_field, '') <> '');
        END IF;
    END LOOP;
    PERFORM runtime.note_data_changes(models);
    IF other THEN
        PERFORM runtime.note_other_changes(models);
    END IF;
    RETURN NULL;
END $$;
