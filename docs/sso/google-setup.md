# Google Workspace setup

Needs a Workspace administrator and separate approval. Nothing here has been done yet.

## Check first

1. Admin console → Account → Domains: `studio.example` belongs to this organization, and note
   whether it is the **primary** or a **secondary** domain. Google puts the organization's domain in
   the `hd` claim, and Replicant requires an exact match. If staging sign-ins are refused with
   `wrong_domain` in `replicant-server audit`, the claim differs: stop and find out why. Do not
   change `REPLICANT_SSO_DOMAIN` to make it pass.
2. Security → 2-Step Verification is enforced for the three owners. Replicant relies on it
   and cannot check it. If it is not enforced yet, going live needs an explicit decision.
3. The three owners' primary addresses are `@studio.example`, not aliases or addresses in another domain.
   Google reports the primary address, and the allowlist only accepts the approved domain.

## Create the clients

Use one Google Cloud project for production and another for staging or development, both inside the
studio's organization.

1. Google Auth Platform → Branding: app name "Replicant", a studio support address.
2. Audience: **Internal**.
3. Data access: only `openid` and `.../auth/userinfo.email`. No Drive, Gmail or Directory scopes.
4. Clients → Create client → **Web application**:

   | | Production | Staging |
   |---|---|---|
   | Authorized redirect URI | `https://replicant.studio.example/auth/google/callback` | the staging origin + `/auth/google/callback` |
   | JavaScript origins | none | none |

   The redirect URI must match exactly: scheme, host, port, path, no trailing slash. Run
   `replicant-server sso-check` to print it.
5. Put the client ID in the environment and the client secret in a file readable only by the
   container's user. Never in the compose file, a ticket, chat or git. Never reuse a client between
   environments or apps.

Google does not connect to Replicant. The browser follows the redirect, so the hostname can stay
private. The server itself needs outbound HTTPS to `accounts.google.com`, `oauth2.googleapis.com`
and `www.googleapis.com`.

## Rotating the secret

Add a second secret to the client, replace the file, restart Replicant, test a sign-in, then delete
the old secret. Existing sessions are not affected.
