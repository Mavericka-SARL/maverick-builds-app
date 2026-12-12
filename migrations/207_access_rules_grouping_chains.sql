-- 207: a rule on a grouping member reaches through a chain of groupings, to
-- any depth. 166 and 188 turn a hidden or read-only rule on a member of a
-- property grouping into the same rule on the members it groups — once: when
-- those members are themselves a grouping of a third dimension (division
-- groups team, team groups output), the members below the second grouping
-- kept no rule. A division manager restricted by *who changes each record*
-- on Divisions, or by a per-person read-only rule on the other divisions,
-- could still write every other division's outputs, and a hidden division's
-- outputs stayed readable in grids and charts (CRU work-planning build,
-- 2026-12-01). The write guard, the grid, chart and connector reads and the
-- workflow all read this view, so the chain now reaches them all.
--
-- The chain is walked by identity.grouping_walk, once per person with such
-- a rule and only from that person's rules; one step is 203's grouping
-- branch.
--
-- The members an allow-list hides (168: "only these members") now follow
-- the same chain: an "only" rule on one region hid the other regions but
-- none of their countries, projects or cost lines, which stayed readable
-- and writable (found checking this change, 2026-12-12).
--
-- And a person's rules read faster, with the same rows: 160-270 ms before,
-- 7-33 ms after, for a CRU division manager and a development-programme
-- project manager (2,385 rules), measured on their kits' databases. The
-- person-field rules (200) worked out the field holding a record's code once
-- per record and member they compared (editor_form below), and the grouping
-- branch matched rules to members on "lineage OR id", which no hash join can
-- take. Every other part of the view is unchanged.

-- 207: the members a person's rules reach through chains of property
-- groupings. Each start is a grouping member's slot (its dimension's id
-- followed by its code) with the access and business role of the rule on
-- it; the walk follows each to the members it groups, then to those they
-- group when their dimension is itself a grouping, to the end of the chain
-- (UNION ends it if groupings ever form a cycle).
--
-- `grouped` is, for each property grouping, each member of the dimension it
-- groups, once per spelling of the grouping's property it holds (matched
-- without case, as 166 matches it), under `slot`: the grouping's id (a uuid's
-- text is always 36 characters) followed by that property's value — the key
-- a member of the grouping finds the members it groups by.
--
-- A function rather than part of the view: the planner cannot see into it
-- (SET keeps it from being inlined), so it counts on ROWS 100 and does not
-- guess the walk at millions of rows — a guess that size turned on JIT
-- compilation, 1.4 s on every read, even for a person with no rules (a
-- closure of every chain inside the view, 2026-12-12). The view calls it once
-- per person with such rules, so a read for one person walks only from that
-- person's rules, and a person with none never calls it.
CREATE OR REPLACE FUNCTION identity.grouping_walk(slots text[], accesses text[], roles uuid[])
RETURNS TABLE (reached_access text, reached_role uuid, reached_id uuid, reached_lineage uuid)
LANGUAGE sql STABLE PARALLEL SAFE ROWS 100
SET jit = off
AS $$
    WITH RECURSIVE grouped AS MATERIALIZED (
        SELECT gd.id::text || p.value AS slot, sm.id, sm.lineage_id, sm.dimension_id, sm.code
        FROM model.dimension_def gd
        JOIN model.dimension_member sm ON sm.dimension_id = gd.source_dimension_id
        CROSS JOIN LATERAL jsonb_each_text(COALESCE(sm.properties, '{}'::jsonb)) p
        WHERE gd.source_dimension_id IS NOT NULL AND COALESCE(gd.source_property, '') <> ''
          AND lower(p.key) = lower(gd.source_property)
    ),
    walk AS (
        SELECT s.access, s.role_id, sm.id, sm.lineage_id, sm.dimension_id, sm.code
        FROM unnest(slots, accesses, roles) AS s (slot, access, role_id)
        JOIN grouped sm ON sm.slot = s.slot
        UNION
        SELECT w.access, w.role_id, sm.id, sm.lineage_id, sm.dimension_id, sm.code
        FROM walk w
        JOIN grouped sm ON sm.slot = w.dimension_id::text || w.code
    )
    SELECT access, role_id, id, lineage_id FROM walk
$$;

CREATE OR REPLACE VIEW identity.effective_access_rule AS
WITH RECURSIVE raw AS NOT MATERIALIZED (
    SELECT r.user_id, r.rule_type, r.ref_id, r.access, r.ref_lineage_id, NULL::uuid AS role_id
    FROM identity.user_access_rule r
    UNION ALL
    SELECT m.user_id, r.rule_type, r.ref_id, r.access, r.ref_lineage_id, r.role_id
    FROM identity.business_role_access_rule r
    JOIN identity.business_role_member m ON m.role_id = r.role_id
),
base AS NOT MATERIALIZED (
    SELECT user_id, rule_type, ref_id,
           CASE access WHEN 'only' THEN 'write' WHEN 'only_read' THEN 'read' ELSE access END AS access,
           ref_lineage_id, role_id
    FROM raw
),
-- 207: each table naming who changes its records, with the field holding a
-- record's code worked out once — not once for every record and member the
-- person-field rules compare, as the planner did when it sat inside them
-- (~105 ms for 128 records, twice per read, in the CRU kit) — and those
-- tables' records read once, as code and person.
editor_form AS MATERIALIZED (
    SELECT f.id, f.model_id, f.keeps_dimension_id, f.editor_field, f.editor_roles, cf.code_field
    FROM model.form_def f
    CROSS JOIN LATERAL (
        SELECT COALESCE(
            (SELECT e->>'name' FROM jsonb_array_elements(f.fields) e WHERE e->>'type' = 'autocode' LIMIT 1),
            (SELECT e->>'name' FROM jsonb_array_elements(f.fields) e WHERE e->>'code' = 'true' LIMIT 1)) AS code_field
    ) cf
    WHERE f.editor_field <> '' AND f.keeps_dimension_id IS NOT NULL AND cf.code_field IS NOT NULL
),
editor_record AS MATERIALIZED (
    SELECT r.form_id, r.data->>f.code_field AS code, r.data->>f.editor_field AS editor
    FROM editor_form f
    JOIN runtime.form_record r ON r.form_id = f.id
),
editors AS NOT MATERIALIZED (
    -- 200: a table naming who changes each of its records (form_def.editor_field,
    -- editor_roles): to a person holding one of those roles, every member of the
    -- table's dimension whose record does not name them in that person field is
    -- read-only — a project manager writes the projects whose record names them
    -- and reads the others, a new project included, without a rule per person
    -- (development-programme build: 1,400 rules for 14 project managers). Only
    -- members with a record: the table's total member (no record) stays as it
    -- is, so it never makes the person's own members read-only from above.
    SELECT DISTINCT rm.user_id, 'dimension_member'::text AS rule_type, m.id::text AS ref_id, 'read'::text AS access,
           m.lineage_id AS ref_lineage_id, rm.role_id
    FROM editor_form f
    JOIN core.model mo ON mo.id = f.model_id
    JOIN core.application ap ON ap.id = mo.application_id
    -- A business role counts in the applications of its workspace and in the
    -- tenant-level applications (workspace_id NULL) of its tenant, as a step's
    -- roles do (internal/workflow/assignee).
    JOIN identity.business_role br ON br.name = ANY (f.editor_roles)
     AND (br.workspace_id = ap.workspace_id
          OR (ap.workspace_id IS NULL
              AND br.workspace_id IN (SELECT w.id FROM core.workspace w WHERE w.customer_id = ap.customer_id)))
    JOIN identity.business_role_member rm ON rm.role_id = br.id
    JOIN model.dimension_member m ON m.dimension_id = f.keeps_dimension_id
    WHERE EXISTS (
          SELECT 1 FROM editor_record r
          WHERE r.form_id = f.id AND r.code = m.code)
      AND NOT EXISTS (
          SELECT 1 FROM editor_record r
          WHERE r.form_id = f.id AND r.code = m.code AND r.editor = rm.user_id::text)
),
-- 200: the rules every later part reads: the stored ones and the person-field ones, so a
-- read-only project makes its activities read-only through the groupings (166, 188) as a
-- stored rule on it did.
ruled AS NOT MATERIALIZED (
    SELECT user_id, rule_type, ref_id, access, ref_lineage_id, role_id FROM base
    UNION ALL
    SELECT user_id, rule_type, ref_id, access, ref_lineage_id, role_id FROM editors
),
-- Each person's allowed members, in every revision (by lineage).
allowed AS (
    SELECT DISTINCT r.user_id, m.id AS member_id, m.dimension_id
    FROM raw r
    JOIN model.dimension_member m
      ON r.rule_type = 'dimension_member' AND r.access IN ('only', 'only_read')
     AND (m.lineage_id = r.ref_lineage_id OR (r.ref_lineage_id IS NULL AND m.id::text = lower(r.ref_id)))
),
below AS (
    SELECT user_id, member_id FROM allowed
    UNION
    SELECT b.user_id, c.id FROM below b JOIN model.dimension_member c ON c.parent_member_id = b.member_id
),
above AS (
    SELECT user_id, member_id FROM allowed
    UNION
    SELECT a.user_id, p.parent_member_id FROM above a
    JOIN model.dimension_member p ON p.id = a.member_id AND p.parent_member_id IS NOT NULL
),
-- 168: every member of an allow-listed dimension that is not allowed, nor
-- above or below an allowed one. 207: named once, as the members it hides
-- are also followed through the groupings below; not materialized, so a
-- read for one person works out that person's members only.
outside AS NOT MATERIALIZED (
    SELECT d.user_id, m.id, m.lineage_id, m.dimension_id, m.code
    FROM (SELECT DISTINCT user_id, dimension_id FROM allowed) d
    JOIN model.dimension_member m ON m.dimension_id = d.dimension_id
    WHERE NOT EXISTS (SELECT 1 FROM below k WHERE k.user_id = d.user_id AND k.member_id = m.id)
      AND NOT EXISTS (SELECT 1 FROM above k WHERE k.user_id = d.user_id AND k.member_id = m.id)
)
SELECT b.user_id, b.rule_type, b.ref_id, b.access, b.ref_lineage_id, b.role_id
FROM ruled b
UNION ALL
-- 166, 188: a hidden or read-only grouping member makes the source members
-- it groups hidden or read-only; 207: and the members those group, through
-- every grouping in the chain.
-- 207: the walk (identity.grouping_walk) once per person, from their
-- hidden and read-only rules on members of property groupings. A rule names
-- its member by lineage, or (older rules) by id: two joins rather than one on
-- "lineage OR id", which no hash join can take.
SELECT DISTINCT s.user_id, 'dimension_member'::text, w.reached_id::text, w.reached_access, w.reached_lineage, w.reached_role
FROM (
    SELECT b.user_id, array_agg(b.slot) AS slots, array_agg(b.access) AS accesses, array_agg(b.role_id) AS roles
    FROM (
        SELECT b.user_id, b.access, b.role_id, gm.dimension_id::text || gm.code AS slot
        FROM ruled b
        JOIN model.dimension_member gm ON gm.lineage_id = b.ref_lineage_id
        JOIN model.dimension_def gd
          ON gd.id = gm.dimension_id AND gd.source_dimension_id IS NOT NULL AND COALESCE(gd.source_property, '') <> ''
        WHERE b.rule_type = 'dimension_member' AND b.access IN ('hidden', 'read')
        UNION ALL
        SELECT b.user_id, b.access, b.role_id, gm.dimension_id::text || gm.code
        FROM ruled b
        JOIN model.dimension_member gm ON gm.id::text = lower(b.ref_id)
        JOIN model.dimension_def gd
          ON gd.id = gm.dimension_id AND gd.source_dimension_id IS NOT NULL AND COALESCE(gd.source_property, '') <> ''
        WHERE b.rule_type = 'dimension_member' AND b.access IN ('hidden', 'read') AND b.ref_lineage_id IS NULL
    ) b
    GROUP BY b.user_id
) s
CROSS JOIN LATERAL identity.grouping_walk(s.slots, s.accesses, s.roles) w
UNION ALL
-- 168: every member of an allow-listed dimension that is not allowed, nor
-- above or below an allowed one, is hidden.
SELECT DISTINCT o.user_id, 'dimension_member'::text, o.id::text, 'hidden'::text, o.lineage_id, NULL::uuid
FROM outside o
UNION ALL
-- 207: and so are the members they group, through every grouping in the
-- chain: a person allowed only one region sees only that region's countries
-- and what those group, not just one region's total.
SELECT DISTINCT s.user_id, 'dimension_member'::text, w.reached_id::text, 'hidden'::text, w.reached_lineage, NULL::uuid
FROM (
    SELECT o.user_id, array_agg(o.dimension_id::text || o.code) AS slots,
           array_agg('hidden'::text) AS accesses, array_agg(NULL::uuid) AS roles
    FROM outside o
    JOIN model.dimension_def gd
      ON gd.id = o.dimension_id AND gd.source_dimension_id IS NOT NULL AND COALESCE(gd.source_property, '') <> ''
    GROUP BY o.user_id
) s
CROSS JOIN LATERAL identity.grouping_walk(s.slots, s.accesses, s.roles) w;
