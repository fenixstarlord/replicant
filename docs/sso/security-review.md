# Security review of the sign-in change

Scope: every authentication change on this branch. Method: a self-review with tests, then an
adversarial review by a separate AI agent that had not written the code. No human specialist has
reviewed it, and nothing has run against real Google.

## Found and fixed

The independent review found no authentication bypass and no way to take over an owner. It found:

| # | Severity | Problem | Fix |
|---|---|---|---|
| 1 | Medium | While a large scan was being ingested, signed-in owners got errors, and a correct emergency login was reported as wrong | Recording activity never waits. Emergency login says "busy" (503), the same for right and wrong credentials |
| 2 | Medium | Backups held the key that signs shared-password cookies. In `optional`, an API key could download one, forge a login, and create more keys | The key is removed from backups, including leftover bytes. It is replaced whenever the SSO mode changes, because older backups still contain it |
| 3 | Low–medium | Unbounded return address in pending sign-ins could exhaust memory | Limited to 2 KB |
| 4 | Low | Anonymous requests could flood the audit log and hide real events | Each kind of anonymous refusal is stored once per 10 minutes; the server log has all of them. Refused Google accounts and counted emergency failures are always stored |
| 5 | Low | Invitations sent by a disabled owner stayed open | Withdrawn when the owner is disabled |
| 6 | Low | A sign-in in progress while the owner's Google account was being replaced could still get a session | The session is only created if that identity is still bound |
| 7 | Low | A crash inside an emergency login would have blocked later ones until a restart | The lock is always released |

Found earlier in the self-review: polling could extend emergency sessions past their idle limit; going
back to the previous release would have revived old cookies; and the existing `next` parameter of
`/login` allowed a redirect to another site. That last one is fixed with SSO off too.

The fixed allowlist replaced invitations as the default after that review. It has its own tests, but the
independent reviewer has not seen it.

## Checked

- **Google response:** issuer, signature, audience, expiry, nonce, PKCE, exact `hd`, verified email.
  State is single-use and bound to the browser.
- **Who gets in:** the address must be on the allowlist at every sign-in and every request; issuer and
  subject decide who it is. One account per address, also under parallel requests. An address never
  passes to another Google account. Disabling outranks the list.
- **Sessions:** only hashes stored, new token at each login, ended on logout, disable and replacement,
  idle and absolute limits.
- **API keys:** a bad key gets a JSON 401 and never falls back to a cookie. Keys cannot manage owners or
  keys.
- **Browser:** cross-site writes, framing, open redirects, cookie flags, Back after logout.
- **Emergency login:** code replay, parallel guesses, throttle across restarts, Google offline.
- **Secrets:** no codes, state, tokens, cookies, passwords or webhook address in the server log or
  audit log.
- **Rollback:** tried with the actual previous release on the same database.

To check the tests themselves, 35 protections were removed one at a time. A test failed each time.

## Remaining risks

**Accept or decide before `enforced`:**

- **Anyone who can reach the server can block new logins.** Ten bad emergency attempts lock that form
  for 15 minutes, and about 1000 sign-in starts push out the ones in progress. Open sessions and API
  keys keep working. NetBird and LAN limits are the main protection; [emergency.md](emergency.md) says
  what to do.
- **API keys do not expire** and survive both the cutover and offboarding. They can also read the
  catalog's web pages and download backups, as before.
- **The emergency account is shared,** so the audit log cannot say which administrator used it.
- **The first Google account to sign in with a listed address gets that place.** Check each address before
  adding it, and have everyone sign in soon.
- **Google 2-step verification is not checked by Replicant.** Enforce it in Google first.
- **Changing the allowlist needs a restart.** To remove someone at once, disable them.
- **Google suspension does not end an open session.** Disable the owner in Replicant.
- **Owners are equal.** Any owner can disable others.

**Operational:**

- The reverse proxy must not log query strings for the callback.
- Restoring a database brings back the owners and keys of that day. Follow
  [migration.md](migration.md#restoring-a-database-backup).
- Existing backup files still contain the old cookie key. It stops working once SSO is on, but it is
  valid while SSO stays `off`. A backup made by the previous release after a rollback contains the
  key of that time.
- Sign-in, emergency login and changes can fail with "try again" for the seconds a very large scan
  is being saved.
- The audit log is never pruned.

**Not verified here:** real Google, including the `hd` value if the approved domain is a secondary
Workspace domain; the TLS proxy; the Docker image build; `govulncheck` (its database was not
reachable; run it before release); Safari through the SSH tunnel; the macOS app.
