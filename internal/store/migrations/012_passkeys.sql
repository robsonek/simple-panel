-- What the authenticators know an account by, random and the same for all its passkeys. It tells
-- nothing about the account. NULL until the first passkey.
ALTER TABLE users ADD COLUMN passkey_handle BLOB;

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

-- The passkey with which a session was opened, NULL if it was a code or if the passkey is removed.
ALTER TABLE sessions ADD COLUMN passkey_id INTEGER REFERENCES passkeys (id) ON DELETE SET NULL;
