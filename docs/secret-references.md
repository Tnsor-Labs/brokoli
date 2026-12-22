# Secret references

A connection's password and extra settings can be stored in Brokoli, or
kept in a secret store and referenced. A reference is a URI in the
connection's `password_ref` or `extra_ref` field; the credential is read
from the store each time a run needs it, and never written to Brokoli's
database.

| Scheme | Reads from | Allowed by default |
| --- | --- | --- |
| `encrypted://...` | Brokoli's own database, encrypted with `BROKOLI_ENCRYPTION_KEY` | yes: this is what a password typed into Brokoli becomes |
| `env://NAME` | an environment variable of the Brokoli process | no: `BROKOLI_SECRET_ENV_ALLOW` |
| `vault://path#key` | HashiCorp Vault (KV version 2) | no: `BROKOLI_SECRET_VAULT_ALLOW` |
| `k8s://[namespace/]secret/key` | a Kubernetes Secret | no: `BROKOLI_SECRET_K8S_ALLOW` |
| `secret://<store>/<path>#<field>` | the workspace's own secret store | yes: see [Secret stores](secret-stores.md) |

These operator-level schemes (`env`, `vault`, `k8s`) read with the server's own
credentials and suit a single-team deployment. For a workspace that keeps
credentials in its own secret manager, use a [secret store](secret-stores.md).

## Why the external schemes are denied by default

Brokoli reads each store with its own credentials: its process
environment, its Vault token, its Kubernetes service account. Those
reach far more than any one connection should, usually including
Brokoli's own database URL, signing secret and encryption key. A
connection is something a workspace editor can create and point at a
server of their choosing, so a reference that could name anything would
let an editor send any secret Brokoli can read to a server they control,
simply by testing or running the connection.

So each external scheme resolves only what the operator has listed. A
reference to anything else fails with a message naming the setting, and
the store is never contacted.

## `env://NAME`

```sh
BROKOLI_SECRET_ENV_ALLOW=WAREHOUSE_PASSWORD,PARTNER_API_TOKEN
```

Comma-separated exact variable names. These are never readable, whatever
the list says, because a slip there is unrecoverable:
`BROKOLI_ENCRYPTION_KEY`, `BROKOLI_JWT_SECRET`,
`BROKOLI_JWT_SECRET_ACCEPTED`, `BROKOLI_DB_URL`,
`BROKOLI_LICENSE_SIGNING_SECRET`.

This list is separate from the one that governs `${env.*}` in pipeline
configuration: a variable holding a database password has no business
being interpolated into a node's config, and the reverse.

## `vault://path#key`

```sh
VAULT_ADDR=https://vault.internal:8200
VAULT_TOKEN=...                      # or VAULT_ROLE for Kubernetes auth
BROKOLI_SECRET_VAULT_ALLOW=secret/data/brokoli,kv/data/partners
```

A reference names a KV version 2 path and a key in it:
`vault://secret/data/brokoli/warehouse#password` reads the `password`
key of `secret/data/brokoli/warehouse`.

`BROKOLI_SECRET_VAULT_ALLOW` lists path prefixes, comma-separated,
matched on whole path segments: `secret/data/brokoli` allows
`secret/data/brokoli/warehouse` but not
`secret/data/brokoli-old/warehouse`. Paths containing `..`, `%`, `?` or
a backslash are refused outright, so an encoded `..` cannot walk out of
an allowed prefix after the check.

Give Brokoli's Vault token access only to what pipelines need; the
allowlist is a second line, not a replacement for the token's policy.

## `k8s://[namespace/]secret/key`

```sh
BROKOLI_K8S_NAMESPACE=brokoli        # the default namespace; "default" when unset
BROKOLI_SECRET_K8S_ALLOW=brokoli/warehouse-creds,brokoli/partner-sftp
```

`k8s://warehouse-creds/password` reads the `password` key of the
`warehouse-creds` Secret in `BROKOLI_K8S_NAMESPACE`; the three-part form
names the namespace. Only that one namespace is reachable at all.
`BROKOLI_SECRET_K8S_ALLOW` then lists the Secrets references may read,
as exact `namespace/secret` names.

The resolver runs `kubectl`, which must be on the Brokoli process's
`PATH`, with the service account's permissions. Never list the Secret
holding Brokoli's own configuration.

## When a reference is saved

Creating or updating a connection checks each new reference's shape,
without resolving it: nothing is read from the store, and no
environment variable's value is looked at. A reference is refused, with
a 400 that names the field and the reason, when:

| Reference | Refused because |
| --- | --- |
| `valt://...`, `secret://...`, any other scheme | The scheme is not one of `env://`, `vault://`, `k8s://` |
| `WAREHOUSE_PASSWORD` (no scheme) | It is not a reference |
| `env://1ST`, `env://MY-VAR` | The name is not a valid environment variable name |
| `env://BROKOLI_ENCRYPTION_KEY` and the other names listed above | No allowlist can ever grant it |
| `vault://secret/data/x` | There is no `#key` |
| `vault://secret/../sys#k`, a path with `%`, `?` or a backslash | Refused outright, as at run time |
| `k8s://only`, `k8s://a/b/c/d`, `k8s://ns/-name/key` | Not `[namespace/]secret/key` with valid names |
| `encrypted://...` | The server creates these when a credential is entered; send the credential itself |

```
password_ref: scheme "valt://" is not supported; use env://, vault://, k8s://
```

The allowlists and the server's Vault and Kubernetes settings are not
checked on save. A reference is resolved on the machine that runs the
node, and a worker has its own environment, allowlists and Vault: a
reference the server would refuse may be exactly what a worker in your
network resolves. Use **Test connection** to check one against the
server, and a run to check it where it will be used; both say by name
when an allowlist refuses it.

A reference identical to the one already stored is not checked again,
so editing a connection whose reference was saved before these rules
does not fail until the reference itself is changed.

## What the API returns

Reading a connection never returns its password or extra settings. Of
its references:

- **`encrypted://...` comes back as `encrypted://********`.** The body is
  the credential itself, encrypted under the server's key. Sending the
  masked value back in an update means "unchanged".
- **`env://`, `vault://` and `k8s://` references come back as stored.**
  They are the location of a credential, not the credential, and you
  need to see them to edit the connection. Reading one requires access
  to the connection; resolving it requires the operator's allowlist on
  the machine that runs the node.

## Where references are resolved

Runs resolve references on the machine that runs the node, so the
allowlists must be set there too (workers included).

The connection test resolves references too, through the same chain and
allowlists a run on the server uses. A reference that cannot be resolved
fails the test with the message a run would fail with. The test runs on
the server, though, so when a connection's credentials come from `env://`,
`vault://` or `k8s://`, the result says they were resolved there: a
worker resolves them with its own environment, and passes only if it has
the same variables, allowlists and access.

## When a reference cannot be resolved

The node fails before it runs, and says which reference failed and why.
The message appears in the node's log and as the run's error:

```
connection "warehouse": password: could not resolve env://WAREHOUSE_PASSWORD:
secrets/env: variable "WAREHOUSE_PASSWORD" not set
```

It names the connection, the field (`password` or `extra settings`), the
reference, and the resolver's reason. It never includes the value. An
`encrypted://` reference is described as "its stored encrypted value"
rather than quoted, since the reference is the ciphertext itself. That
case usually means the encryption key has changed since the credential
was saved.

Common causes, by what the message contains:

| Message contains | Cause |
| --- | --- |
| `is not listed in BROKOLI_SECRET_ENV_ALLOW` | The variable is not on the allowlist on the machine running the node |
| `variable "..." not set` | The variable is allowed, but not set on that machine |
| `is not under a path listed in BROKOLI_SECRET_VAULT_ALLOW` | The Vault path is not under an allowed prefix |
| `is not listed in BROKOLI_SECRET_K8S_ALLOW` | The Kubernetes secret is not on the allowlist |
| `unsupported scheme "vault"` | `VAULT_ADDR` is not set on that machine, so the Vault resolver is not enabled |
| `decrypt failed` | The value was encrypted under a different key than the server has now |

Before this, a run continued with an empty credential and failed, if at
all, with the target's own authentication error. The only mention of the
reference was in the server's log.
