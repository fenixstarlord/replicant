-- Individual identities, invitations, revocable web sessions, and the
-- security audit log. Additive only: the previous release ignores all of it,
-- so rolling the binary back keeps working and keeps these rows.

-- A person. The id is Replicant's own and never changes; email is only what
-- the account was called at the last sign-in.
CREATE TABLE users (
    id            TEXT PRIMARY KEY,            -- usr_<random>
    name          TEXT NOT NULL DEFAULT '',
    email         TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    last_login_at TEXT,
    disabled_at   TEXT
);

-- The provider account bound to a person: canonical issuer + subject.
CREATE TABLE user_identities (
    issuer     TEXT NOT NULL,
    subject    TEXT NOT NULL,
    user_id    TEXT NOT NULL UNIQUE REFERENCES users(id),
    created_at TEXT NOT NULL,
    PRIMARY KEY (issuer, subject)
);

-- One-use permission for a verified email to become a new person, or, with
-- user_id set, to become the new provider account of an existing one.
CREATE TABLE invitations (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    email      TEXT NOT NULL,                  -- lower case
    name       TEXT NOT NULL DEFAULT '',
    user_id    TEXT REFERENCES users(id),
    created_at TEXT NOT NULL,
    created_by TEXT NOT NULL DEFAULT '',       -- user id, 'emergency', or 'host'
    expires_at TEXT NOT NULL,
    claimed_at TEXT,
    claimed_by TEXT REFERENCES users(id),
    revoked_at TEXT
);
CREATE UNIQUE INDEX invitations_pending ON invitations(email) WHERE claimed_at IS NULL AND revoked_at IS NULL;

CREATE TABLE web_sessions (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    token_hash   TEXT NOT NULL UNIQUE,         -- sha256; the token itself is only in the cookie
    kind         TEXT NOT NULL CHECK (kind IN ('user', 'emergency')),
    user_id      TEXT REFERENCES users(id),
    created_at   TEXT NOT NULL,
    last_seen_at TEXT NOT NULL,
    expires_at   TEXT NOT NULL,                -- absolute limit
    revoked_at   TEXT,
    CHECK ((kind = 'user') = (user_id IS NOT NULL))
);
CREATE INDEX web_sessions_user ON web_sessions(user_id);

CREATE TABLE audit_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    at          TEXT NOT NULL,
    request_id  TEXT NOT NULL DEFAULT '',      -- also in the server log
    actor_kind  TEXT NOT NULL,                 -- user, emergency, machine, shared_password, host, anonymous
    actor_id    TEXT NOT NULL DEFAULT '',      -- users.id or api_tokens.id
    actor_label TEXT NOT NULL DEFAULT '',      -- API key name, since key ids can be reused
    action      TEXT NOT NULL,
    outcome     TEXT NOT NULL,                 -- success, denied, cancelled, throttled, failed
    target      TEXT NOT NULL DEFAULT '',      -- e.g. drive:12; never a name or path
    detail      TEXT NOT NULL DEFAULT ''       -- short reason code
);
CREATE INDEX audit_log_action ON audit_log(action, at);

-- Who minted a key, so it can be reviewed when that person leaves.
ALTER TABLE api_tokens ADD COLUMN created_by TEXT NOT NULL DEFAULT '';
