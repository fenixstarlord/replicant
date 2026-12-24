# ADR-005: Individual Google Workspace sign-in

Date: 2026-12-23. Status: accepted. Supersedes the "one password, no multi-user auth" rule.

## Context

Replicant had one shared web password and stateless cookies. Nobody could be identified, signed out
or removed individually. It has a few owners with equal access, uses Google Workspace
(studio.example), and wants sign-in for a fixed team with independent emergency access.

## Decision

- **Google authenticates, Replicant authorizes.** `internal/oidcauth` runs the code flow (go-oidc,
  x/oauth2) and returns issuer, subject and email. It has no Replicant imports, so other studio
  apps can copy the pattern. `internal/store` decides who that is; `internal/web` holds sessions.
- **Three modes**, `REPLICANT_SSO=off|optional|enforced`. Off is the default and behaves as before.
- **Identity is issuer + subject**, bound to a random `usr_…` ID. An email never decides who
  someone is.
- **A fixed allowlist in the settings decides who gets in** (changed 2026-12-24; it was one-use
  invitations). It is checked at every sign-in and request. An address is bound to the first account
  that uses it and never moves to another without a host command. No list means nobody. Invitations
  remain as a separate mode, never as an exception to the list. Adding people therefore needs access
  to the server, so a stolen owner session cannot add an owner.
- **No roles.** Active owners are equal. A seat limit (3) stops drift. Neither API keys nor the
  shared password can manage owners.
- **Sessions are rows**, stored as hashes, checked on every request together with the owner's
  status. Background polling does not extend them.
- **CSRF** uses Go's `http.CrossOriginProtection` (Sec-Fetch-Site/Origin) plus SameSite=Lax, which
  needs no token in forms and also covers sibling subdomains.
- **Login attempts live in memory.** One process serves the app, and it keeps verifiers and nonces
  out of the database and its backups. A restart costs one extra click.
- **The emergency account is a file**, not a row: argon2id hash and TOTP secret in
  `emergency.json`. Database backups are downloadable in the UI and must not contain it.
- **`REPLICANT_SSO_URL` is separate from `REPLICANT_PUBLIC_URL`.** Macs may keep using plain HTTP over
  NetBird with an API key; browsers need the HTTPS name Google redirects to.

## Alternatives

- Identity-aware proxy or broker (Authelia, Keycloak): another critical service for three people,
  and Replicant would have to trust forwarded identity headers.
- Allow the whole Workspace domain: lets in colleagues nobody chose.
- WebAuthn for the emergency account: stronger, but bound to one hostname, so it fails exactly when
  DNS or the proxy is broken and an SSH tunnel is the way in.

## Consequences

- Google is needed for new sign-ins only; existing sessions and API keys work without it.
- Suspending a Google account does not end a Replicant session. Offboarding has its own step.
- The migration is additive. The previous release runs on the migrated database.
