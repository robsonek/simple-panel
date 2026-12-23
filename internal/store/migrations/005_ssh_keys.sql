-- The SSH keys of a site are applied by jobs of their own, as its cron jobs are.
-- This is the last of them, or NULL until there was one.
ALTER TABLE sites ADD COLUMN ssh_job_id INTEGER REFERENCES jobs (id);
CREATE UNIQUE INDEX sites_by_ssh_job ON sites (ssh_job_id);

CREATE TABLE new_ssh_keys (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id    INTEGER NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    name       TEXT    NOT NULL,
    public_key TEXT    NOT NULL, -- without a comment
    created_at INTEGER NOT NULL,
    UNIQUE (site_id, public_key)
) STRICT;

-- A key was "type data comment" or "type data". The comment becomes its name. The
-- same key with another comment is the same key, of which the first one stays.
WITH
    a AS (SELECT *, substr(public_key, 1, instr(public_key, ' ')) AS type,
                 substr(public_key, instr(public_key, ' ') + 1) AS rest FROM ssh_keys),
    b AS (SELECT *, instr(rest, ' ') AS gap FROM a),
    c AS (SELECT *, CASE gap WHEN 0 THEN rest ELSE substr(rest, 1, gap - 1) END AS data,
                 CASE gap WHEN 0 THEN '' ELSE trim(substr(rest, gap + 1)) END AS comment FROM b)
INSERT OR IGNORE INTO new_ssh_keys (id, site_id, name, public_key, created_at)
SELECT id, site_id, CASE comment WHEN '' THEN 'Key ' || id ELSE trim(substr(comment, 1, 64)) END,
       type || data, created_at
FROM c ORDER BY id;

DROP TABLE ssh_keys;
ALTER TABLE new_ssh_keys RENAME TO ssh_keys;
