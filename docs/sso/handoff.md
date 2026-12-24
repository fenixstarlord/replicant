# Deployment handoff

Status: implemented and tested against a mock provider. **Not** deployed, never connected to Google,
and nothing in Google, DNS, NetBird, the proxy or the server has been changed. Each needs its own
approval.

## You decide or confirm

- [ ] `https://replicant.studio.example` is the right private hostname, resolves over NetBird/LAN
      only, and has a certificate browsers trust. SSO is not a reason to make it public.
- [ ] Who the second administrator for emergency access is.
- [ ] Where emergency alerts go (Slack-compatible webhook).
- [ ] How long the image tag stays pinned; do not use `latest` in production.

## You provide

| What | Where | Notes |
|---|---|---|
| Allowed addresses | `REPLICANT_GOOGLE_ALLOWED_EMAILS` in the settings | [owners.md](owners.md#the-allowlist); exact primary addresses |
| Google OAuth client, one per environment | [google-setup.md](google-setup.md) | Redirect URI exactly `https://replicant.studio.example/auth/google/callback` |
| Client secret | `replicant-secrets/google_client_secret` | one line, owner 568:568, mode 0400 |
| Alert webhook URL | `replicant-secrets/alert_webhook_url` | same; the URL is a secret |
| Current shared password | `replicant-secrets/replicant.env` | keep for rollback |
| Emergency password and authenticator | [emergency.md](emergency.md) | both administrators, at a terminal |

Configuration: `deploy/docker-compose.sso.yml`, all settings in [README.md](README.md). Keep the
secrets dataset out of shared SMB/NFS exports. The container needs no Docker socket, host network,
extra capabilities or writable media mounts, so owners of the app gain nothing on the host. They can
make the server scan any folder it can read: mount only the datasets you mean to.

## Reverse proxy

- Terminates TLS and forwards to port 8080. Replicant does not trust any forwarded identity or
  address header, so none need setting.
- **Must not log query strings** for `/auth/google/callback`; they contain one-time codes.
- No separate login in front of `/api/`: Macs authenticate with API keys.
- Allow large request bodies (up to 4 GB) if Macs upload through it. They can keep using the direct
  NetBird address, which is what existing keys contain.
- Outbound HTTPS from the container to `accounts.google.com`, `oauth2.googleapis.com`,
  `www.googleapis.com` and the webhook. NTP on the host: tokens and codes depend on the clock.

## Order

Follow [migration.md](migration.md): staging first, then production `off` → `optional` → `enforced`.

## Verify in staging, then again in production

Real Google (cannot be tested without it):

- [ ] Each of the three owners signs in and sees their name in the header
- [ ] A studio account that is not on the allowlist is refused, and `owner list` is unchanged
- [ ] A personal Gmail account is refused
- [ ] `replicant-server audit` shows these as `not_allowed` and `wrong_domain`
- [ ] Cookie `__Host-replicant_sso` is Secure and HttpOnly in the browser's developer tools
- [ ] Google asks for 2-step verification on a fresh device

Existing clients:

- [ ] Menu bar app and CLI scan with their current keys
- [ ] A server scan runs
- [ ] `curl -i https://replicant.studio.example/api/drives` returns a JSON 401, not a redirect
- [ ] The host is unreachable from outside NetBird/LAN

Sessions and recovery:

- [ ] Log out; the Back button shows nothing
- [ ] "Sign out everywhere" closes an open page within seconds
- [ ] Take an owner off the allowlist and restart: their open page goes to the login page
- [ ] Disable an owner, confirm session and new sign-in both fail, enable again
- [ ] **Each** administrator completes an emergency login alone, and the alert arrives
- [ ] Emergency login through the SSH tunnel, with outbound internet blocked on staging
- [ ] Roll back to `off` and forward again on staging

Do not go to `enforced` before every box above it is ticked.
