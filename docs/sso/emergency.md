# Emergency access

One local account for when Google, the internet, or every owner's sign-in is unavailable. It has
the same access as an owner. It is not for daily use: sessions end after 30 minutes unused and 4
hours at most, and every attempt is audited and sent to the alert webhook.

## Set up, with both administrators present

```bash
docker exec -it replicant replicant-server emergency init
```

1. Choose a new password of 16 characters or more. **Do not reuse the shared password.**
2. **Both** administrators add the shown secret to their own authenticator. It is shown once.
3. Enter a current code. Only then is the file written (mode 0600).
4. Each administrator stores the password in their own password manager, so either can get in alone.
5. Each one logs in once at `/login/emergency`, checks that the alert arrived, and logs out. A code
   works once, so wait for the next one between the two tests.

`emergency.json` is not in the database backups, on purpose. After restoring only a database, run
`emergency init` again. Repeat the test every six months and when an administrator changes.

## Use

`https://replicant.studio.example/login/emergency` → password and code. Then use the Owners page to
let people back in, and log out.

**DNS, the proxy or the certificate is broken?** The login needs a secure connection, and an SSH
tunnel to the server counts as one:

```bash
ssh -L 8080:127.0.0.1:8080 <server>
# open http://localhost:8080/login/emergency
```

Use Chrome or Firefox for this. Safari may refuse the secure cookie on `http://localhost` and send you
back to the login page.

This needs the `127.0.0.1:8080` port line from `deploy/docker-compose.sso.yml`.

## When it does not work

| Problem | Fix, on the server |
|---|---|
| "Too many attempts" (10 failures in 15 minutes) | wait, or `replicant-server emergency unlock` |
| Locked again right after unlocking | somebody or something keeps trying: block it in NetBird or stop the proxy, unlock, then log in through the tunnel |
| "Replicant is busy" | a large scan is being saved; wait half a minute and use a new code |
| Password or authenticator lost | `replicant-server emergency init --replace`; ends emergency sessions |
| Code always refused | check the clock on the server and the phone |
| Web interface unusable | `replicant-server owner …` commands work without it |
| SSO itself is broken | roll back: [migration.md](migration.md#rollback) |

## Afterwards

Find out from the audit log what was done, tell the other administrator, and if the password was
used on an untrusted device run `emergency init --replace`. An alert nobody can explain is an
incident: end emergency sessions, replace the credentials, review the audit log.
