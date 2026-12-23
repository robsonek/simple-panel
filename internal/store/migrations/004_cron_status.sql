-- The cron jobs of a site are applied by jobs of their own, apart from last_job_id.
-- This is the last of them, or NULL until there was one.
ALTER TABLE sites ADD COLUMN cron_job_id INTEGER REFERENCES jobs (id);
CREATE UNIQUE INDEX sites_by_cron_job ON sites (cron_job_id);
