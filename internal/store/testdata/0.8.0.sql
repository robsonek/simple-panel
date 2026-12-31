-- The database of version 0.8.0 with some rows in each table: schema.sql of that version, and what is below user_version.
-- Servers have such databases, so this never changes. See TestTheDatabaseOfVersion080ComesAlong.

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

CREATE TABLE firewall_ports (
    port       INTEGER NOT NULL CHECK (port BETWEEN 1 AND 65535),
    proto      TEXT    NOT NULL CHECK (proto IN ('tcp', 'udp')),
    sources    TEXT    NOT NULL CHECK (json_type(sources) = 'array'), -- networks, none for everybody
    note       TEXT    NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    PRIMARY KEY (port, proto)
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

PRAGMA user_version = 102;

INSERT INTO users VALUES
    (1, 'admin', '$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA', x'0102030405060708090a0b0c0d0e0f1011121314', 59000000, 1798000000000, x'a1a2a3a4', 'pl'),
    (3, 'Bob', '$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaB', x'1102030405060708090a0b0c0d0e0f1011121314', 59000001, 1798000001000, NULL, '');
INSERT INTO recovery_codes VALUES (1, x'c1'), (1, x'c2'), (3, x'c1');
INSERT INTO passkeys VALUES
    (1, 1, 'laptop', 'panel.example.com', x'd1', x'e1', 7, 1, 1, 'internal hybrid', 1798000002000, 1798000003000, NULL),
    (2, 1, 'key', 'panel.example.com', x'd2', x'e2', 0, 0, 0, 'usb', 1798000002000, NULL, 1798000004000);
INSERT INTO sessions VALUES (x'f1', 1, 1798000005000, 1798000006000, 1), (x'f2', 3, 1798000005000, 1798000006000, NULL);
INSERT INTO setup_tokens VALUES (x'91', NULL, x'21', 1798000007000, 'carol'), (x'92', 3, x'22', 1798000007000, NULL);
INSERT INTO jobs VALUES
    (1, 'site.apply', 'Create shop.example.com', '{"Domain":"shop.example.com","User":"sp_shop_example_com_951623","Kind":"php","Aliases":["www.shop.example.com"],"PublicDir":"current/public","Enabled":true,"PHP":{"Version":"8.5","Preset":"laravel","MemoryMB":256,"UploadMB":64,"MaxExecSec":60,"MaxInputVars":3000,"MaxChildren":10},"Proxy":null,"AnyCertificate":false,"Access":{"Redirects":[{"From":"/old","To":"/new","Code":301}],"MainDomainOnly":true,"HTTP3":true,"CloudflareOnly":true,"BasicAuth":{"User":"bob","Hash":"$6$salt$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"BlockedIPs":["2001:db8::1/128"]},"TLS":{"Mode":"letsencrypt"},"Network":{"Ports":["3000"],"Networks":[{"Network":"10.0.0.0/8"},{"Network":"192.168.1.5/32","Port":"22"}]}}', 1, 'succeeded', '', 1798000010000, 1798000011000, 1798000012000, '', 0, '{"key":"jobs.create"}'),
    (2, 'site.apply', 'Create app.example.com', '{"Domain":"app.example.com","User":"sp_app_example_com_280598","Kind":"proxy","Aliases":null,"PublicDir":"","Enabled":true,"PHP":null,"Proxy":"https://10.0.0.5:8443","AnyCertificate":true,"Access":{"Redirects":null,"MainDomainOnly":false,"HTTP3":false,"CloudflareOnly":false,"BasicAuth":null,"BlockedIPs":null},"TLS":{"Mode":"custom"},"Network":{"NoTarget":true}}', 3, 'failed', 'nginx: no', 1798000010000, 1798000011000, 1798000012000, '', 0, ''),
    (3, 'site.apply', 'Create old.example.com', '{"Domain":"old.example.com","User":"sp_old_example_com_a07839","Kind":"static","Aliases":null,"PublicDir":"","Enabled":false,"PHP":null,"Proxy":null,"AnyCertificate":false,"Access":{"Redirects":null,"MainDomainOnly":false,"HTTP3":false,"CloudflareOnly":false,"BasicAuth":null,"BlockedIPs":null},"TLS":{"Mode":""}}', NULL, 'succeeded', '', 1798000010000, 1798000011000, 1798000012000, 'dave', 0, ''),
    (4, 'cron.apply', 'Change the cron jobs', '{"Site":"shop.example.com"}', 1, 'succeeded', '', 1798000010000, 1798000011000, 1798000012000, '', 0, ''),
    (5, 'sshkeys.apply', 'Change the SSH keys', '{"Site":"shop.example.com"}', 1, 'succeeded', '', 1798000010000, 1798000011000, 1798000012000, '', 0, ''),
    (6, 'redis.apply', 'Change Redis', '{"Site":"shop.example.com"}', 1, 'interrupted', '', 1798000010000, 1798000011000, 1798000012000, '', 2, ''),
    (7, 'programs.apply', 'Change the programs', '{"Site":"shop.example.com"}', 1, 'running', '', 1798000010000, 1798000011000, NULL, '', 0, ''),
    (8, 'db.drop', 'Delete a database', '{"Site":"shop.example.com","Name":"wiki"}', 1, 'queued', '', 1798000010000, NULL, NULL, '', 0, '');
INSERT INTO job_log VALUES (1, 1, 1798000011000, 'Writing the files'), (2, 1, 1798000011500, 'Done');
INSERT INTO sites VALUES
    (1, 'shop.example.com', '{"Domain":"shop.example.com","User":"sp_shop_example_com_951623","Kind":"php","Aliases":["www.shop.example.com"],"PublicDir":"current/public","Enabled":true,"PHP":{"Version":"8.5","Preset":"laravel","MemoryMB":256,"UploadMB":64,"MaxExecSec":60,"MaxInputVars":3000,"MaxChildren":10},"Proxy":null,"AnyCertificate":false,"Access":{"Redirects":[{"From":"/old","To":"/new","Code":301}],"MainDomainOnly":true,"HTTP3":true,"CloudflareOnly":true,"BasicAuth":{"User":"bob","Hash":"$6$salt$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"BlockedIPs":["2001:db8::1/128"]},"TLS":{"Mode":"letsencrypt"},"Network":{"Ports":["3000"],"Networks":[{"Network":"10.0.0.0/8"},{"Network":"192.168.1.5/32","Port":"22"}]}}', 1, 1798000010000, 1798000013000, 4, 5, 6, 7),
    (2, 'app.example.com', '{"Domain":"app.example.com","User":"sp_app_example_com_280598","Kind":"proxy","Aliases":null,"PublicDir":"","Enabled":true,"PHP":null,"Proxy":"https://10.0.0.5:8443","AnyCertificate":true,"Access":{"Redirects":null,"MainDomainOnly":false,"HTTP3":false,"CloudflareOnly":false,"BasicAuth":null,"BlockedIPs":null},"TLS":{"Mode":"custom"},"Network":{"NoTarget":true}}', 2, 1798000010000, 1798000010000, NULL, NULL, NULL, NULL),
    (4, 'old.example.com', '{"Domain":"old.example.com","User":"sp_old_example_com_a07839","Kind":"static","Aliases":null,"PublicDir":"","Enabled":false,"PHP":null,"Proxy":null,"AnyCertificate":false,"Access":{"Redirects":null,"MainDomainOnly":false,"HTTP3":false,"CloudflareOnly":false,"BasicAuth":null,"BlockedIPs":null},"TLS":{"Mode":""}}', 3, 1798000010000, 1798000010000, NULL, NULL, NULL, NULL);
INSERT INTO site_names VALUES ('shop.example.com', 1), ('www.shop.example.com', 1), ('app.example.com', 2), ('old.example.com', 4);
INSERT INTO cron_jobs VALUES (1, 1, '*/5 * * * *', 'php artisan schedule:run', 1, 1798000014000, 1), (3, 1, '@daily', 'echo ''x''', 0, 1798000014000, 0);
INSERT INTO ssh_keys VALUES (1, 1, 'laptop', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUXMSOKz6vfnEt3hYZDPUmHmxsRTTFi+/dt6ffZ6lz', 1798000015000);
INSERT INTO redis_instances VALUES (1, 'cache', 64, 0), (1, 'queue', 128, 1);
INSERT INTO programs VALUES (1, 'worker', 'php artisan queue:work', 10, 1, 0), (1, 'bot', 'node bot.js', 1, 0, 1);
INSERT INTO firewall_ports VALUES (25, 'tcp', '[]', 'mail', 1798000016000), (53, 'udp', '["2001:db8::1/128"]', '', 1798000016000);
INSERT INTO audit VALUES (1, 1798000017000, 'admin', 'site.create', 'shop.example.com', '203.0.113.7', 'ok'), (2, 1798000017000, 'dave', 'db.create', 'wiki', '', 'ok');
INSERT INTO settings VALUES ('example', 'value');
INSERT INTO hidden_advice VALUES ('swap', 'make');
INSERT INTO hidden_problems VALUES ('site-certificate', 'shop.example.com', '', 'warning');

-- The numbers of rows that are gone, which never come back.
UPDATE sqlite_sequence SET seq = seq + 10;
