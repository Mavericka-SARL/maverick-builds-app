-- Calculated results keep room on each page for values updated in place
-- (50 people on one model, owner, 2026-12-15).
--
-- A recalculation used to write a changed result by deleting its row and
-- inserting it again, which wrote every one of the result table's four
-- indexes; one cost-line edit on a 1M-cell model changes about 3,800 results,
-- and 50 people saving every 25 s made the database the bottleneck. A pass now
-- updates a changed value in place (internal/calculation/store.go,
-- updateResultRowsTx). An update that finds room on the row's own page leaves
-- the indexes alone (a heap-only update); the tables were filled to the brim
-- (fillfactor 100), so none did.
--
-- Every part of runtime.calc_result keeps a fifth of each page free from now
-- on: the parts there are now, and each part a new revision gets
-- (runtime.add_revision_parts, as in migration 205, plus the setting). The
-- setting holds for pages written from now on; pages already full get their
-- room when the table is rewritten (a whole recalculation, or the weekly
-- repack on the hosted service).

DO $$
DECLARE part regclass;
BEGIN
    FOR part IN SELECT i.inhrelid::regclass FROM pg_inherits i
                WHERE i.inhparent = 'runtime.calc_result'::regclass LOOP
        EXECUTE format('ALTER TABLE %s SET (fillfactor = 80)', part);
    END LOOP;
END $$;

CREATE OR REPLACE FUNCTION runtime.add_revision_parts(rev uuid)
RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    parent regclass;
    ref regclass;
    part text;
    deflt regclass;
    wait text := current_setting('lock_timeout');
    done boolean := true;
    moving boolean;
    arrived boolean;
BEGIN
    -- A revision another transaction is still creating is not visible yet.
    IF NOT EXISTS (SELECT 1 FROM model.revision r WHERE r.id = rev) THEN
        RETURN false;
    END IF;
    FOR parent IN SELECT t FROM runtime.revision_partitioned_tables() t LOOP
        part := runtime.revision_part_name(parent, rev);
        CONTINUE WHEN to_regclass(format('runtime.%I', part)) IS NOT NULL;
        deflt := NULL;
        SELECT i.inhrelid::regclass INTO deflt
        FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
        WHERE i.inhparent = parent AND pg_get_expr(c.relpartbound, c.oid) = 'DEFAULT';
        PERFORM set_config('lock_timeout', '2s', true);
        BEGIN
            -- Locks in the order a delete takes them: the tables the
            -- foreign keys point to (models, metrics), then the table, then
            -- its default part. A model's delete holds the model's row and
            -- then deletes its results from the default part; taking the
            -- default part first (as ATTACH alone does, before the models)
            -- deadlocked with it. The first lock also keeps two of these
            -- calls apart (it conflicts with itself).
            FOR ref IN SELECT DISTINCT c.confrelid::regclass FROM pg_constraint c
                       WHERE c.conrelid = parent AND c.contype = 'f' ORDER BY 1 LOOP
                EXECUTE format('LOCK TABLE %s IN SHARE ROW EXCLUSIVE MODE', ref);
            END LOOP;
            -- Whether rows will move decides the table's lock (see the top).
            moving := false;
            IF deflt IS NOT NULL THEN
                EXECUTE format('SELECT EXISTS (SELECT 1 FROM %s WHERE revision_id = %L)', deflt, rev) INTO moving;
            END IF;
            IF moving THEN
                EXECUTE format('LOCK TABLE %s IN ACCESS EXCLUSIVE MODE', parent);
            ELSE
                EXECUTE format('LOCK TABLE %s IN SHARE UPDATE EXCLUSIVE MODE', parent);
            END IF;
            IF deflt IS NOT NULL THEN
                EXECUTE format('LOCK TABLE %s IN ACCESS EXCLUSIVE MODE', deflt);
            END IF;
            -- Deleted while this waited: nothing to make.
            IF EXISTS (SELECT 1 FROM model.revision r WHERE r.id = rev)
               AND to_regclass(format('runtime.%I', part)) IS NULL THEN
                arrived := false;
                IF deflt IS NOT NULL AND NOT moving THEN
                    EXECUTE format('SELECT EXISTS (SELECT 1 FROM %s WHERE revision_id = %L)', deflt, rev) INTO arrived;
                END IF;
                IF arrived THEN
                    done := false;
                ELSE
                    EXECUTE format('CREATE TABLE runtime.%I (LIKE %s INCLUDING DEFAULTS INCLUDING STORAGE)', part, parent);
                    -- Room on each page for results updated in place (migration 213).
                    IF parent = 'runtime.calc_result'::regclass THEN
                        EXECUTE format('ALTER TABLE runtime.%I SET (fillfactor = 80)', part);
                    END IF;
                    IF moving THEN
                        EXECUTE format('WITH moved AS (DELETE FROM %s WHERE revision_id = %L RETURNING *) INSERT INTO runtime.%I SELECT * FROM moved',
                            deflt, rev, part);
                    END IF;
                    EXECUTE format('ALTER TABLE %s ATTACH PARTITION runtime.%I FOR VALUES IN (%L)', parent, part, rev);
                END IF;
            END IF;
        EXCEPTION
            WHEN lock_not_available OR deadlock_detected THEN
                done := false;
            -- Another session made it meanwhile.
            WHEN duplicate_table OR duplicate_object THEN
                NULL;
        END;
        PERFORM set_config('lock_timeout', wait, true);
    END LOOP;
    RETURN done;
END $$;

