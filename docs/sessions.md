# Sign-in sessions

What a session is, how to end one, and how to replace the secret that signs
them.

## What a session is

Signing in, with a password or through a provider, gives the browser a
token. It names the person, their role and an expiry 24 hours ahead, and is
signed with the server's signing secret (HS256). The browser holds it in an
`HttpOnly` cookie; other clients send it as `Authorization: Bearer <token>`.

On every request the server checks the signature and expiry, then looks in
the database for whether the session was ended. If that lookup fails the
answer is `503`, not `401`, so a database outage does not sign people out.

Agent tokens ([agents.md](agents.md)) and connected apps
([mcp.md](mcp.md)) are not sessions. They have their own lists and are
revoked there; nothing on this page touches them.

## Ending sessions

| To end | Do this |
|---|---|
| The session you are using | Sign out |
| All of yours except this one | Settings, Your account, **Sign out everywhere else**, or change your password |
| All of someone else's | Settings, Users, **Sign out everywhere**, or reset their password (administrators) |
| Everyone's | Replace the signing secret without accepting the old one (below) |

An ended session is refused at once, by every server that shares the
database. A page that is already open keeps its live-updates connection until
it reconnects.

From a script:

```bash
# Sign out the session this token belongs to.
curl -X POST https://brokoli.example.com/api/auth/logout \
  -H "Authorization: Bearer $TOKEN"

# End every session of one person. On your own account, the answer has a
# "token" that replaces the one you called with.
curl -X POST https://brokoli.example.com/api/auth/users/$USER_ID/end-sessions \
  -H "Authorization: Bearer $TOKEN"
```

An administrator can do this to anyone whose password they may reset: not to
a superadmin, and not to someone who belongs to another organization. Each of
these is in the audit log, as `auth.logout`, `auth.password_change` and
`auth.sessions_ended`.

## The signing secret

`BROKOLI_JWT_SECRET`, at least 32 bytes. Create one with:

```bash
openssl rand -hex 32
```

Without it the server makes a secret on first start and keeps it in
`.brokoli-jwt-secret` in its working directory. That suits a single server.
Several servers must all be given the same `BROKOLI_JWT_SECRET`, or each
refuses the sessions of the others.

Whoever has the secret can make a session for anyone, an administrator
included. No pipeline, plugin or connection can read it, whatever the
allowlists say ([secret-references.md](secret-references.md)).

## Replacing the signing secret

A server signs with `BROKOLI_JWT_SECRET` alone, and also accepts what was
signed with `BROKOLI_JWT_SECRET_ACCEPTED`. With the second one you can
replace the first without signing anyone out, and without failing the runs in
progress: workers hold short-lived grants to their data that depend on the
same secret.

With one server:

1. Set `BROKOLI_JWT_SECRET` to the new secret and
   `BROKOLI_JWT_SECRET_ACCEPTED` to the old one, and restart.
2. After 24 hours, when every session under the old secret has expired,
   unset `BROKOLI_JWT_SECRET_ACCEPTED` and restart.

With several servers restarted one after another, servers with the old and
the new settings run side by side for a while, so they all have to accept the
new secret before any of them signs with it. That takes one more step:

| Step | `BROKOLI_JWT_SECRET` | `BROKOLI_JWT_SECRET_ACCEPTED` |
|---|---|---|
| 1. Accept the new secret | old | new |
| 2. Sign with it | new | old |
| 3. After 24 hours, drop the old one | new | (unset) |

Finish restarting every server, and every worker process that is given these
variables, before you start the next step.

If the server kept its secret in `.brokoli-jwt-secret`, the first step is to
give it a `BROKOLI_JWT_SECRET`. The file holds raw bytes that an environment
variable cannot carry, so there is no old secret to accept: everyone signs in
again, once.

### When the secret has leaked

Do not accept the old secret: for as long as it is accepted, whoever has it
can still make sessions. Set `BROKOLI_JWT_SECRET` to a new one, leave
`BROKOLI_JWT_SECRET_ACCEPTED` unset, and restart every server. Everyone signs
in again, and a run that is moving large data between workers at that moment
may fail and need to be run again.
