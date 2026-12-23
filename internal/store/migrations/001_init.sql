-- Times are milliseconds since the Unix epoch, UTC.
-- AUTOINCREMENT marks IDs that must not come back after their row is deleted.

CREATE TABLE users (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    login          TEXT    NOT NULL COLLATE NOCASE UNIQUE,
    password_hash  TEXT    NOT NULL,
    totp_secret    BLOB    NOT NULL,
    totp_last_step INTEGER NOT NULL, -- codes up to this time step are used up
    created_at     INTEGER NOT NULL
) STRICT;

-- A used code is deleted.
CREATE TABLE recovery_codes (
    user_id   INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code_hash BLOB    NOT NULL,
    PRIMARY KEY (user_id, code_hash)
) STRICT, WITHOUT ROWID;

CREATE TABLE sessions (
    token_hash   BLOB    PRIMARY KEY,
    user_id      INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE INDEX sessions_by_user ON sessions (user_id);

CREATE TABLE setup_tokens (
    token_hash  BLOB    PRIMARY KEY,
    user_id     INTEGER REFERENCES users (id) ON DELETE CASCADE, -- NULL creates an account
    totp_secret BLOB    NOT NULL,
    expires_at  INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE INDEX setup_tokens_by_user ON setup_tokens (user_id);

-- The status of a site is that of its last job. Its cron jobs and its SSH keys are
-- applied by jobs of their own, the last of which are cron_job_id and ssh_job_id.
CREATE TABLE sites (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    domain      TEXT    NOT NULL COLLATE NOCASE UNIQUE,
    spec        TEXT    NOT NULL CHECK (json_valid(spec)), -- the desired state
    last_job_id INTEGER NOT NULL UNIQUE REFERENCES jobs (id),
    cron_job_id INTEGER UNIQUE REFERENCES jobs (id), -- NULL until there was one
    ssh_job_id  INTEGER UNIQUE REFERENCES jobs (id), -- NULL until there was one
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
) STRICT;

-- Every name a site answers to, its domain included.
CREATE TABLE site_names (
    name    TEXT    PRIMARY KEY COLLATE NOCASE,
    site_id INTEGER NOT NULL REFERENCES sites (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX site_names_by_site ON site_names (site_id);

CREATE TABLE cron_jobs (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id    INTEGER NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    schedule   TEXT    NOT NULL,
    command    TEXT    NOT NULL,
    enabled    INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX cron_jobs_by_site ON cron_jobs (site_id);

CREATE TABLE ssh_keys (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id    INTEGER NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    name       TEXT    NOT NULL,
    public_key TEXT    NOT NULL, -- without a comment
    created_at INTEGER NOT NULL,
    UNIQUE (site_id, public_key)
) STRICT;

CREATE TABLE firewall_rules (
    id         INTEGER PRIMARY KEY,
    port       INTEGER NOT NULL CHECK (port BETWEEN 1 AND 65535),
    proto      TEXT    NOT NULL CHECK (proto IN ('tcp', 'udp')),
    source     TEXT    NOT NULL DEFAULT '', -- a CIDR prefix, empty for any
    note       TEXT    NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    UNIQUE (port, proto, source)
) STRICT;

CREATE TABLE jobs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    op          TEXT    NOT NULL,
    title       TEXT    NOT NULL,
    payload     TEXT    NOT NULL CHECK (json_valid(payload)),
    actor_id    INTEGER REFERENCES users (id) ON DELETE SET NULL, -- NULL is the panel itself
    status      TEXT    NOT NULL DEFAULT 'queued'
                CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'interrupted')),
    message     TEXT    NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    started_at  INTEGER,
    finished_at INTEGER
) STRICT;
CREATE INDEX jobs_by_status ON jobs (status, id);
CREATE INDEX jobs_by_actor ON jobs (actor_id);

CREATE TABLE job_log (
    id     INTEGER PRIMARY KEY,
    job_id INTEGER NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    at     INTEGER NOT NULL,
    text   TEXT    NOT NULL
) STRICT;
CREATE INDEX job_log_by_job ON job_log (job_id, id);

-- The actor is stored by name, so that entries never change, not even when an
-- account is deleted.
CREATE TABLE audit (
    id     INTEGER PRIMARY KEY AUTOINCREMENT,
    at     INTEGER NOT NULL,
    actor  TEXT    NOT NULL,
    action TEXT    NOT NULL,
    target TEXT    NOT NULL,
    addr   TEXT    NOT NULL,
    result TEXT    NOT NULL
) STRICT;

CREATE TABLE settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT, WITHOUT ROWID;
