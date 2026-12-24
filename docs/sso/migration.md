# Migration and rollback

Each stage is a change of `REPLICANT_SSO` and a restart. Do staging first, on a copy of the data with
its own Google client. Deploying needs separate authorization.

The database changes (`0008_sso`, `0009_owner_addresses`) run at first start of the new release. They only add tables and one
column; drives, scans, profiles and API keys are untouched.

## Stages

1. **New release, `off`.** Take a backup first (`replicant-server backup /data/backups`). Check that
   the password, a CLI scan and the menu bar app work as before.
2. **Prepare.** Install the secrets and settings, still `off`. Run `emergency init`, put
   the owners in `REPLICANT_GOOGLE_ALLOWED_EMAILS`, and set `REPLICANT_SSO=optional` for one `sso-check` run:
   `docker exec -it -e REPLICANT_SSO=optional replicant replicant-server sso-check`.
3. **`optional`.** Google sign-in and the shared password both work. Everyone who was logged
   in with the password logs in once more; those sessions cannot manage owners. Each owner signs in.
   Go through the checklist in [handoff.md](handoff.md).
4. **Review API keys.** Anyone with the shared password could have made one, and keys survive the
   cutover. Revoke what nobody recognizes.
5. **`enforced`.** The password is refused and every shared-password session ends for good. Owners
   stay signed in. If `REPLICANT_SESSION_SECRET` is set, replace its value at this step, so that old
   cookies stay dead even after going back to the previous release.
6. **Later**, once rollback is no longer planned: remove `REPLICANT_PASSWORD`.

## Rollback

Stop and roll back on: unexpected access, duplicate owners, lost data, broken clients, or emergency
access that fails.

- **Configuration (preferred):** `REPLICANT_SSO=off` (or `optional`) and restart. With `off`, the
  shared password works again and all individual sessions end. Owners, Google bindings
  and the audit log stay for the next attempt.
- **Previous image:** also works on the migrated database, with no schema change needed. It ignores
  the new tables. Nothing about SSO is enforced then, and API key creation is no longer attributed.
- **Never** drop the new tables or restore an old database just to roll back: that loses scans.

Then check: password login works, an old cookie does not, a request without credentials gets 401
from `/api/drives`, and a CLI scan arrives.

## Restoring a database backup

Backups leave out web sessions and the cookie key, so everyone signs in again. The allowlist is in the
settings and does not change. Disabled owners and API keys go back to their state at that time: **disable again anyone offboarded since, and revoke keys revoked since.**
