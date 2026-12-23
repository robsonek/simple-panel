-- The status of a site is that of its last job, instead of a text of its own.
CREATE TABLE new_sites (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    domain      TEXT    NOT NULL COLLATE NOCASE UNIQUE,
    spec        TEXT    NOT NULL CHECK (json_valid(spec)), -- the desired state
    last_job_id INTEGER NOT NULL UNIQUE REFERENCES jobs (id),
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
) STRICT;

-- Every present site gets a finished job that says what was known about it. The IDs
-- of these jobs follow all that were ever used, in the order of the sites.
INSERT INTO jobs (id, op, title, payload, status, message, created_at, started_at, finished_at)
SELECT (SELECT coalesce(max(seq), 0) FROM sqlite_sequence WHERE name = 'jobs') + row_number() OVER (ORDER BY id),
       'site.apply', 'Take over ' || domain, spec,
       CASE attention WHEN '' THEN 'succeeded' ELSE 'failed' END, attention,
       updated_at, updated_at, updated_at
FROM sites;

-- IDs of deleted sites must not come back.
INSERT INTO sqlite_sequence (name, seq) SELECT 'new_sites', seq FROM sqlite_sequence WHERE name = 'sites';
INSERT INTO new_sites (id, domain, spec, last_job_id, created_at, updated_at)
SELECT id, domain, spec,
       (SELECT max(id) FROM jobs) - (SELECT count(*) FROM sites) + row_number() OVER (ORDER BY id),
       created_at, updated_at
FROM sites;

-- Tables that refer to sites keep their rows: foreign keys are off, see migrate.go.
DROP TABLE sites;
ALTER TABLE new_sites RENAME TO sites;
