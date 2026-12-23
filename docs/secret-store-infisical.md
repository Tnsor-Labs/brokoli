# Secret store provider: Infisical

The `infisical` provider reads secrets from Infisical, in its cloud or on a
server of your own. A connection then refers to one secret by its folder and
name:

```
secret://infisical/warehouse/PASSWORD
```

which reads `PASSWORD` in the folder `/warehouse` of the store's project and
environment, on the machine that runs the node, when the node runs.

This page covers what is specific to Infisical. What a secret store is, where
a reference may appear, and what Brokoli keeps and never keeps are in
[Secret stores](secret-stores.md).

- [Settings](#settings)
- [References](#references)
- [Authentication](#authentication)
  - [token](#token-universal-auth)
  - [oidc](#oidc-oidc-auth)
  - [ambient](#ambient-kubernetes-auth)
- [Complete example](#complete-example)
- [Network](#network)
- [Error messages](#error-messages)
- [How it talks to Infisical](#how-it-talks-to-infisical)

## Settings

A store's `settings`:

| Setting | Required | Meaning |
| --- | --- | --- |
| `address` | yes | `https://us.infisical.com`, `https://eu.infisical.com`, or your own server. Plain `http://` is accepted only for a loopback address, because credentials travel in the request. |
| `project_id` | yes | The project's ID, from its settings page. This is not its name or slug. |
| `environment` | yes | The environment's slug: `dev`, `staging`, `prod`. |

A store reads one environment of one project. Create a second store for
another.

A store's `auth_settings`, by method:

| Auth setting | Methods | Meaning |
| --- | --- | --- |
| `client_id` | `token` (required) | The machine identity's client ID. |
| `identity_id` | `oidc`, `ambient` (required) | The machine identity's ID. |
| `audience` | `oidc` | The audience the token must carry, `infisical` by default. The identity's allowed audiences must include it. |

Settings are checked when the store is saved, without contacting Infisical.
Use the store's test to check that it can log in and read.

## References

```
secret://<store>/<folder>/<NAME>[?version=<n>]
```

- The last segment is the secret's name. What comes before it is the folder;
  without one, the secret is at the root.
- A secret is one value, so a `#field` is refused when the connection is
  saved.
- `?version=<n>` reads version `n`. Without it, the current version is read,
  so a rotation reaches the next run with no change in Brokoli.
- Infisical expands its own `${...}` references inside a value, and looks in
  imported folders, before Brokoli receives it. Personal overrides are not
  read, only shared values.

```
secret://infisical/API_KEY
secret://infisical/warehouse/PASSWORD
secret://infisical/warehouse/loader/PASSWORD?version=3
```

## Authentication

Every method uses a **machine identity**. Create one in Infisical, add it to
the project with a role that can read the secrets the store is for, such as
`Viewer`, and give it the auth method you will use.

| `auth_method` | Infisical auth method | What Brokoli stores |
| --- | --- | --- |
| `oidc` | OIDC Auth | the identity's ID |
| `ambient` | Kubernetes Auth | the identity's ID |
| `token` | Universal Auth | the client ID, and the client secret, encrypted |

Brokoli logs in once per store per run, and revokes the access token when the
reads are done.

### token: Universal Auth

Add Universal Auth to the identity and create a client secret. The store's
credential is that client secret, and `client_id` is the identity's client
ID. If you limit the client secret's number of uses, each run and each store
test is one use.

### oidc: OIDC Auth

Nothing secret is stored: Brokoli presents a short-lived token, and Infisical
checks it against its issuer. This needs a deployment with an OIDC token
source. Add OIDC Auth to the identity with:

- the issuer, and its discovery URL, which Infisical must be able to reach;
- `infisical` as an allowed audience, or the value of `audience`;
- a subject or claims that match your deployment, so that a token issued for
  something else cannot log in as this identity.

### ambient: Kubernetes Auth

The machine that runs the node presents its Kubernetes service-account token.
Add Kubernetes Auth to the identity, with the namespace and service account
Brokoli runs as. This is the machine's own identity, not the workspace's: a
server that runs work for several teams should refuse it with
`BROKOLI_SECRET_STORE_AMBIENT=deny`.

## Complete example

Create the store:

```sh
curl -X POST https://brokoli.example.com/api/secret-stores \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name": "infisical", "provider": "infisical",
       "settings": {"address": "https://eu.infisical.com",
                    "project_id": "36388afb-086d-4e00-ad23-5e4313aefd5f",
                    "environment": "prod"},
       "auth_method": "token",
       "auth_settings": {"client_id": "84e3aca5-a7b3-499d-a4da-6318de5a2b3f"},
       "credential": "<the client secret>"}'
```

Then write `secret://infisical/warehouse/PASSWORD` in a connection's password
field, or in any single value of its extra settings.

## Network

Every request goes through the deployment's outbound policy. A server on a
private address has to be allowed there first. A redirect to another host is
refused, so a credential never leaves the address you configured.

## Error messages

| Message | Meaning |
| --- | --- |
| `universal-auth login: permission denied (status 401: Invalid credentials)` | The client ID or client secret is wrong, or the client secret expired. |
| `login: permission denied (status 404: ... auth method not found for identity ...)` | The identity does not have the auth method the store uses. |
| `permission denied on ... You are not a member of this project` | Add the identity to the project. |
| `the identity may see that the secret exists, but not read its value` | The identity's role lists secrets without reading them. |
| `secret not found: ... Folder with path ... not found` | The folder, or the environment's slug, is wrong. |
| `secret not found: ... Secret with name ... not found` | The name or the version is wrong. |

Infisical's own message is included. A secret's value never is.

## How it talks to Infisical

| Request | When |
| --- | --- |
| `POST /api/v1/auth/{universal,oidc,kubernetes}-auth/login` | Once per store per run |
| `GET /api/v4/secrets/{name}` | Once per reference per run |
| `POST /api/v1/auth/token/revoke` | When the run's reads are done |

A self-hosted server must be recent enough to have the `v4` secrets API. The
provider is tested against Infisical v0.167.31.
