-- The storage guard measures guarded writes one after another, and prices a
-- row wider than its table's average by its own size (O143).
--
-- Before, each transaction measured the room left when it first added rows
-- and priced its rows at their table's average (runtime.bytes_per_row). Two
-- transactions at the same moment could each fit and together cross the
-- limit, and a row much wider than the average (a long text) counted for
-- less than it took. The next usage sweep then found the workspace over and
-- made it read-only: the person was told, but after the write.
--
-- Now a transaction's first guarded insert takes a lock held until the
-- transaction ends (pg_advisory_xact_lock; a tenant database is one
-- workspace, so one key serves it), and only then measures the room left.
-- A second writer waits for the first to finish, and measures with the
-- first's rows counted: each guarded insert also asks for its row counts to
-- reach the statistics straight after its commit (pg_stat_force_next_flush),
-- and a writer that had to wait gives them that moment before it reads them.
-- The lock is taken only where a limit applies (storage_limit_bytes is set,
-- an edition with a storage limit in a dedicated database), so a workspace
-- without one pays nothing.
CREATE OR REPLACE FUNCTION runtime.storage_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    added     bigint;
    wider     numeric;
    per_row   numeric;
    room      numeric := NULLIF(current_setting('mvx.storage_left', true), '')::numeric;
    lim       bigint;
    note      text;
BEGIN
    SELECT count(*) INTO added FROM new_rows;
    IF added = 0 THEN
        RETURN NULL;
    END IF;
    IF room IS NULL THEN
        SELECT c.storage_limit_bytes INTO lim FROM core.customer c
        WHERE 'tenant_' || replace(c.id::text, '-', '') = current_database();
        IF lim IS NULL THEN
            RETURN NULL;
        END IF;
        IF NOT pg_try_advisory_xact_lock(hashtext('storage guard')) THEN
            PERFORM pg_advisory_xact_lock(hashtext('storage guard'));
            -- The writer before has committed; its row counts reach the
            -- statistics as its session goes idle, a moment later.
            PERFORM pg_sleep(0.02);
        END IF;
        PERFORM pg_stat_clear_snapshot();
        room := lim - runtime.storage_used();
    END IF;
    per_row := NULLIF(current_setting('mvx.storage_row_' || TG_RELID::text, true), '')::numeric;
    IF per_row IS NULL THEN
        per_row := runtime.bytes_per_row(TG_RELID);
        PERFORM set_config('mvx.storage_row_' || TG_RELID::text, per_row::text, true);
    END IF;
    -- A row is priced at its table's average, or at its own size when it is
    -- wider (its stored size plus a heap tuple's header and line pointer).
    SELECT COALESCE(sum(GREATEST(pg_column_size(r.*) + 28 - per_row, 0)), 0) INTO wider FROM new_rows r;
    room := room - added * per_row - wider;
    PERFORM pg_stat_force_next_flush();
    IF room < 0 THEN
        SELECT c.storage_limit_bytes, c.storage_limit_text INTO lim, note FROM core.customer c
        WHERE 'tenant_' || replace(c.id::text, '-', '') = current_database();
        RAISE EXCEPTION USING
            ERRCODE = 'MV402',
            MESSAGE = format('Not saved: this would take the workspace to about %s MB. %s',
                             ceil((lim - room) / 1048576.0), COALESCE(note, '')),
            DETAIL  = format('limit_bytes=%s', lim);
    END IF;
    PERFORM set_config('mvx.storage_left', room::text, true);
    RETURN NULL;
END $$;
