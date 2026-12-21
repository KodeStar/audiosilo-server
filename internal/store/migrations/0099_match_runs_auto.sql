-- Keep automatic matches and their reviews apart from the admin's run history.
ALTER TABLE match_runs ADD COLUMN auto INTEGER NOT NULL DEFAULT 0;
