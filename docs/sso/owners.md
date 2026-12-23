# Owners: inviting and offboarding

Every owner has the same access. A studio Google account by itself gives nothing.

## Invite

Owners page (click your name in the header), or on the server:

```bash
docker exec -it replicant replicant-server owner invite ana@studio.example --name "Ana"
```

Tell the person to open `https://replicant.studio.example` and sign in within 7 days. The
invitation works once. After that the account is recognized by its permanent Google ID, not by the
email address.

Before inviting an address that used to belong to someone else, make sure it now belongs to the
person you mean: whoever holds the address while the invitation is open gets the seat.

- **Email renamed in Google:** nothing to do. Same person, same ID, same history.
- **Google account deleted and recreated:** it is a new account, so sign-in is refused. Confirm with
  the person directly, then `owner relink <owner-id> <email>`. Their Replicant ID and history stay.
- **Address given to somebody new:** they are refused until invited, and become a separate owner.

## Offboard

Suspending the Google account blocks new sign-ins **but does not end an open Replicant session**.
Without step 1, a session lasts until it has been unused for 12 hours, and 7 days at most.

1. Owners page → **Disable** (or `owner disable <id>`). Sessions end at once,
   and invitations they sent that are still open are withdrawn.
2. Revoke the API keys it lists as created by that person, plus keys on their Macs: API keys page.
   Keys do not expire and keep working otherwise. Keys made before SSO have no recorded creator, so
   go by name and last use. If a shared machine used one, issue a new key first.
3. If they knew the emergency password or had its authenticator secret: `emergency init --replace`.
   If they had the shared password and it is still set: change it.
4. Suspend the Google account, and remove NetBird and server access, through the usual process.
5. Verify: their open browser goes to the login page, a new sign-in is refused, and
   `replicant-server audit` shows `owner.disable` and `google.login denied disabled`.

Disabling keeps the identity and its audit history. "Enable" restores the same person.

If a device is lost but the person stays: **Sign out everywhere**, and revoke that Mac's API key.
