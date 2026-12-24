# Owners: adding and offboarding

Every owner has the same access. A studio Google account by itself gives nothing: its address has to
be on the allowlist.

## The allowlist

In the server's settings, then restart Replicant:

```yaml
REPLICANT_GOOGLE_ALLOWED_EMAILS: "ana@studio.example:Ana,ben@studio.example:Ben"
```

- Primary Google addresses in the approved domain, separated by commas. The name is optional.
- There is no deadline for the first sign-in. It binds the address to that Google account for good.
- An empty list lets nobody in through Google.
- Nobody can add people in the web interface, the emergency account included. The Owners page (click
  your name in the header) shows who is allowed and who has signed in.
- Real addresses belong in the deployment settings, not in this repository.

**Changes in Google**

- **Address renamed:** put the new address on the list in place of the old one. Same person, same ID,
  same history. Until then they are refused.
- **Account deleted and recreated:** it is a new account, so it is refused. Confirm with the person
  directly, then `owner relink <owner-id> <email>`; the address must be on the list too.
- **Address given to somebody new:** refused, because it still belongs to the first owner. Give the
  new person a different address. Do not relink: that would hand over the old identity.

## Offboard

Suspending the Google account blocks new sign-ins **but does not end an open Replicant session**.
Without step 1, a session lasts until it has been unused for 12 hours, and 7 days at most.

1. Owners page → **Disable** (or `owner disable <id>`). Sessions end at once.
   Then take the address off the allowlist and restart. Do both: the list alone is undone when
   someone puts the address back, disabling is not.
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

## Invitations instead of a list

`REPLICANT_GOOGLE_ACCESS_MODE=invitation` replaces the list. Any owner, or `owner invite <email>`, can
then let one more account in, once, within 7 days. The two cannot be combined. Whoever holds the
address while the invitation is open gets the place.
