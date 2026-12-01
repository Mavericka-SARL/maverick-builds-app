-- A read made while a revision's rows move into their own part waits for the
-- move, instead of seeing none of them.
--
-- runtime.add_revision_parts (migration 177) moves a revision's rows out of
-- the default part into the part it makes, and attaches the part, holding the
-- table itself only in SHARE UPDATE EXCLUSIVE mode. That mode lets a read
-- plan meanwhile: it plans with the table's parts as they were (the new one
-- not yet attached), waits on the default part, and after the move commits
-- scans the default part with a new snapshot — the rows have left it, and
-- the new part is not in its plan. It answers nothing: 0 rows of 3 on a
-- throwaway PostgreSQL 16 database with the function's own steps, and a
-- public CI failure of TestDimensionMemberRenameReKeysFactAndCalcRows
-- (2026-12-01). A dashboard showed blanks for the moment; a calculation
-- reading another metric's results then would store a wrong figure.
--
-- Now, when the revision has rows in the default part, the table is locked in
-- ACCESS EXCLUSIVE mode before its default part (the order a read takes
-- them, so the two cannot deadlock): reads wait for the move and then plan
-- with the new part. Every read of that table in the database waits for it,
-- once per revision, under the same two-second lock timeout as before. A
-- part made with nothing to move keeps the lighter lock and holds no read:
-- a part that receives no rows hides none. Rows that reach the default part
-- between the look and the locks are left there: the revision stays without
-- its part, and the next pass or compaction makes it with the stronger lock.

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
