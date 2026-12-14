-- Test-schema mirror of migration 190: a dimension's format property, whose
-- value at a member is the number format of its cells. The chart resolver
-- reads it for a calculated member's METRICFORMAT() and a series' format.
ALTER TABLE model.dimension_def ADD COLUMN IF NOT EXISTS format_property text NOT NULL DEFAULT '';
