-- Times are milliseconds since the Unix epoch, UTC.
-- AUTOINCREMENT marks IDs that must not come back after their row is deleted.

CREATE TABLE users (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    login          TEXT    NOT NULL COLLATE NOCASE UNIQUE,
    password_hash  TEXT    NOT NULL,
    totp_secret    BLOB    NOT NULL,
    totp_last_step INTEGER NOT NULL, -- codes up to this time step are used up
    created_at     INTEGER NOT NULL,
    -- What the authenticators know an account by, random and the same for all its passkeys. It tells
    -- nothing about the account. NULL until the first passkey.
    passkey_handle BLOB,
    -- The tag of the language in which an account has the panel, such as pl, or '' for the one that the browser asks
    -- for. A tag that the panel does not have counts as '' as well, so another version may have other languages.
    language       TEXT    NOT NULL DEFAULT ''
) STRICT;

-- A used code is deleted.
CREATE TABLE recovery_codes (
    user_id   INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code_hash BLOB    NOT NULL,
    PRIMARY KEY (user_id, code_hash)
) STRICT, WITHOUT ROWID;

-- Nothing in here is secret: only the authenticator can sign.
CREATE TABLE passkeys (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id         INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name            TEXT    NOT NULL,                -- that the user has given it
    domain          TEXT    NOT NULL CHECK (domain <> ''), -- of the panel when it was made, the only one where it works
    credential_id   BLOB    NOT NULL UNIQUE,
    public_key      BLOB    NOT NULL,                -- as COSE has it, with the algorithm
    sign_count      INTEGER NOT NULL,                -- of its last signature, 0 if it does not count
    backup_eligible INTEGER NOT NULL CHECK (backup_eligible IN (0, 1)), -- it can be on several devices
    backed_up       INTEGER NOT NULL CHECK (backed_up IN (0, 1)),       -- and is
    transports      TEXT    NOT NULL,                -- how a browser can reach it, separated by spaces
    created_at      INTEGER NOT NULL,
    last_used_at    INTEGER,                         -- NULL if it never was
    copied_at       INTEGER,                         -- when it has not counted up for the last time, so there may be a copy
    UNIQUE (user_id, domain, name)
) STRICT;

CREATE TABLE sessions (
    token_hash   BLOB    PRIMARY KEY,
    user_id      INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    -- The passkey with which it was opened, NULL if it was a code or if the passkey is removed.
    passkey_id   INTEGER REFERENCES passkeys (id) ON DELETE SET NULL
) STRICT, WITHOUT ROWID;
CREATE INDEX sessions_by_user ON sessions (user_id);

CREATE TABLE setup_tokens (
    token_hash  BLOB    PRIMARY KEY,
    user_id     INTEGER REFERENCES users (id) ON DELETE CASCADE, -- NULL creates an account
    totp_secret BLOB    NOT NULL,
    expires_at  INTEGER NOT NULL,
    -- A link for a new account can name it, so that several people can have one at the same time.
    -- NULL: whoever opens it chooses the login. That is only for the first account.
    login       TEXT    COLLATE NOCASE
) STRICT, WITHOUT ROWID;
CREATE INDEX setup_tokens_by_user ON setup_tokens (user_id);

-- The status of a site is that of its last job. Its cron jobs, SSH keys, Redis and programs are applied by jobs of
-- their own: these are the last of them, or NULL until there was one.
CREATE TABLE sites (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    domain         TEXT    NOT NULL COLLATE NOCASE UNIQUE,
    spec           TEXT    NOT NULL CHECK (json_valid(spec)), -- the desired state
    last_job_id    INTEGER NOT NULL UNIQUE REFERENCES jobs (id),
    created_at     INTEGER NOT NULL,
    updated_at     INTEGER NOT NULL,
    cron_job_id    INTEGER REFERENCES jobs (id),
    ssh_job_id     INTEGER REFERENCES jobs (id),
    redis_job_id   INTEGER REFERENCES jobs (id),
    program_job_id INTEGER REFERENCES jobs (id)
) STRICT;
CREATE UNIQUE INDEX sites_by_cron_job ON sites (cron_job_id);
CREATE UNIQUE INDEX sites_by_ssh_job ON sites (ssh_job_id);
CREATE UNIQUE INDEX sites_by_redis_job ON sites (redis_job_id);
CREATE UNIQUE INDEX sites_by_program_job ON sites (program_job_id);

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
    created_at INTEGER NOT NULL,
    overlap    INTEGER NOT NULL DEFAULT 0 -- whether it is started even if its previous run is still going on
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

CREATE TABLE redis_instances (
    site_id   INTEGER NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    name      TEXT    NOT NULL, -- see ident.RedisName
    memory_mb INTEGER NOT NULL,
    refuse    INTEGER NOT NULL, -- what it does with new data when it is full, see api.RedisInstance
    PRIMARY KEY (site_id, name)
) STRICT;

-- The programs of a site that run all the time.
CREATE TABLE programs (
    site_id      INTEGER NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    name         TEXT    NOT NULL, -- see ident.ProgramName
    command      TEXT    NOT NULL,
    stop_minutes INTEGER NOT NULL, -- how long it may finish its work, see api.Program
    enabled      INTEGER NOT NULL,
    -- A program that new code of the site is nothing for goes on over deployments and updates of PHP, see api.Program.
    apart        INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (site_id, name)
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
    finished_at INTEGER,
    -- The login of an account that was deleted after it had asked for the job, or ''.
    deleted_actor TEXT NOT NULL DEFAULT '',
    -- How often in a row the agent has ended soon after it was asked for the job.
    losses        INTEGER NOT NULL DEFAULT 0,
    -- The title as a text of the pages, with its key and its values in JSON, from which each page writes it in its own
    -- language. It is '' for a job that has only the English title.
    title_text    TEXT NOT NULL DEFAULT ''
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

-- For the question whether a deletion of a database that has failed still matters, see dbdeletions.go: the deletions of the
-- databases of a site, those of the site, and what gives a database its user back. Nothing else is in these indexes, so
-- nothing else takes longer to write, and no other query changes its way.
CREATE INDEX database_deletions ON jobs (json_extract(payload, '$.Site'), id) WHERE op = 'db.drop';
CREATE INDEX site_deletions ON jobs (json_extract(payload, '$.Domain'), id) WHERE op = 'site.delete';
CREATE INDEX database_repairs ON audit (target, at) WHERE action IN ('db.reset_password', 'db.create');

-- The advice about settings of the server that somebody does not want to see. It comes back once it
-- is another one than state says.
CREATE TABLE hidden_advice (
    key   TEXT NOT NULL PRIMARY KEY, -- what it is about
    state TEXT NOT NULL              -- what it advised when it was hidden
) STRICT;

-- The problems that somebody has hidden on the dashboard, a row for each name of a warning. They go once the problem is
-- known to be over at any level.
CREATE TABLE hidden_problems (
    key   TEXT NOT NULL, -- one of status.Keys
    site  TEXT NOT NULL, -- its domain, or '' if it is about the server
    name  TEXT NOT NULL, -- or ''
    level TEXT NOT NULL, -- "warning" or "danger", of which none hides the other
    PRIMARY KEY (key, site, name, level)
) STRICT;
