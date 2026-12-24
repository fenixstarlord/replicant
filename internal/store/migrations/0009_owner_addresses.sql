-- Which owner an address on the sign-in allowlist belongs to. The first
-- sign-in binds it for good, so a new Google account that is later given the
-- same address cannot use that place on the list.
CREATE TABLE owner_addresses (
    email      TEXT PRIMARY KEY,               -- lower case
    user_id    TEXT NOT NULL REFERENCES users(id),
    created_at TEXT NOT NULL
);
INSERT OR IGNORE INTO owner_addresses(email, user_id, created_at)
    SELECT lower(email), id, created_at FROM users ORDER BY disabled_at IS NOT NULL, created_at DESC;
