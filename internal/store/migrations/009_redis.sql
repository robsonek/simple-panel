-- The instances of Redis of a site are applied by jobs of their own, as its cron jobs are.
-- This is the last of them, or NULL until there was one.
ALTER TABLE sites ADD COLUMN redis_job_id INTEGER REFERENCES jobs (id);
CREATE UNIQUE INDEX sites_by_redis_job ON sites (redis_job_id);

CREATE TABLE redis_instances (
    site_id   INTEGER NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    name      TEXT    NOT NULL, -- see ident.RedisName
    memory_mb INTEGER NOT NULL,
    refuse    INTEGER NOT NULL, -- what it does with new data when it is full, see api.RedisInstance
    PRIMARY KEY (site_id, name)
) STRICT;
