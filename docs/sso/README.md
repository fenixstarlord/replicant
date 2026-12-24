# Google Workspace sign-in

| Document | For |
|---|---|
| [handoff.md](handoff.md) | The administrator: everything needed to deploy, in order |
| [google-setup.md](google-setup.md) | Creating the Google OAuth clients |
| [migration.md](migration.md) | Staged cutover and rollback |
| [owners.md](owners.md) | The allowlist, renaming, offboarding |
| [emergency.md](emergency.md) | Getting in without Google |
| [security-review.md](security-review.md) | What was checked, and the remaining risks |

Design: [ADR-005](../decisions/ADR-005-individual-sign-in.md).

## Settings

| Variable | Default | Meaning |
|---|---|---|
| `REPLICANT_SSO` | `off` | `off`: shared password only. `optional`: Google next to the password. `enforced`: Google and emergency access only |
| `REPLICANT_SSO_URL` | required | Browser-facing origin, `https://replicant.studio.example`; no path or trailing slash |
| `REPLICANT_SSO_DOMAIN` | required | Approved Workspace domain; the token's `hd` claim must equal it |
| `REPLICANT_GOOGLE_ALLOWED_EMAILS` | empty: nobody | Who may sign in: `address:Display Name`, separated by commas |
| `REPLICANT_GOOGLE_ACCESS_MODE` | `allowlist` | `invitation` replaces the list with one-use invitations ([owners.md](owners.md#invitations-instead-of-a-list)) |
| `REPLICANT_GOOGLE_CLIENT_ID` | required | OAuth client ID |
| `REPLICANT_GOOGLE_CLIENT_SECRET_FILE` | required | File holding the client secret. The secret is refused as a plain variable |
| `REPLICANT_SESSION_IDLE` | `12h` | Sign-out after this long without use |
| `REPLICANT_SESSION_MAX` | `168h` | Sign-out after this long in any case; at most 720h |
| `REPLICANT_SSO_MAX_OWNERS` | `3` | Most addresses on the list; in invitation mode, active owners plus open invitations |
| `REPLICANT_EMERGENCY_FILE` | `$REPLICANT_DATA_DIR/emergency.json` | Emergency credentials, written by `emergency init` |
| `REPLICANT_ALERT_WEBHOOK_FILE` | | File holding a webhook URL that is told about emergency logins (JSON; [Home Assistant](emergency.md#alerts-in-home-assistant) or Slack-compatible) |

The callback is always `REPLICANT_SSO_URL` + `/auth/google/callback`.

The server refuses to start if any of this is incomplete or invalid, if `REPLICANT_AUTH=open` is also
set, or if SSO is enforced without emergency credentials.

## Server commands

```
replicant-server sso-check                      validate settings, print the callback URL
replicant-server owner list
replicant-server owner invite <email> [--name N] | revoke-invite <id>     invitation mode only
replicant-server owner disable <id> | enable <id> | sign-out <id> | sign-out --all
replicant-server owner relink <id> <email>      new Google account, same Replicant identity
replicant-server emergency init [--replace] | unlock
replicant-server audit [--limit N]
```

With Docker, put `docker exec -it replicant` in front.
