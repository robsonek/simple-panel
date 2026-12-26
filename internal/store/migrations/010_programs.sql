-- The programs of a site that run all the time are applied by jobs of their own, as its cron jobs are.
-- This is the last of them, or NULL until there was one.
ALTER TABLE sites ADD COLUMN program_job_id INTEGER REFERENCES jobs (id);
CREATE UNIQUE INDEX sites_by_program_job ON sites (program_job_id);

CREATE TABLE programs (
    site_id      INTEGER NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    name         TEXT    NOT NULL, -- see ident.ProgramName
    command      TEXT    NOT NULL,
    stop_minutes INTEGER NOT NULL, -- how long it may finish its work, see api.Program
    enabled      INTEGER NOT NULL,
    PRIMARY KEY (site_id, name)
) STRICT;
