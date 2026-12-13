-- How a model's percentage metrics hold their values (owner decision
-- 2026-12-13, O059): 'units' — 25 is 25%, as every model has held them so
-- far — or 'fractions' — 0.25 is 25%, as in Excel. Every model there is,
-- and every model a package without the setting imports (the shared models
-- on GitHub), keeps percent units, so nothing changes for anyone who has
-- one; a model a developer creates from now on starts in fractions
-- (the create path sets it — the column's default stays 'units' for every
-- other insert). A developer moves an existing model over with the
-- conversion action, never by this column alone.
ALTER TABLE core.model
    ADD COLUMN IF NOT EXISTS percent_mode text NOT NULL DEFAULT 'units';

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'model_percent_mode_check') THEN
        ALTER TABLE core.model
            ADD CONSTRAINT model_percent_mode_check CHECK (percent_mode IN ('units', 'fractions'));
    END IF;
END $$;
