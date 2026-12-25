-- Whether a cron job is started even if its previous run is still going on.
ALTER TABLE cron_jobs ADD COLUMN overlap INTEGER NOT NULL DEFAULT 0;
