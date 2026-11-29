# ADR-051: Envelope encryption with rotatable data keys

**Status:** accepted (approved by the product owner, 2026-11-29)
**Date:** 2026-11-29

## Context

Every stored credential is encrypted with one process-wide key. `crypto.Config`
holds a single `Key []byte` (`crypto/crypto.go`); `Encrypt` emitted
`base64(nonce + ciphertext)` with no key id and no additional authenticated
data (AAD), and `Decrypt` reversed it. The key is loaded once
(`cmd/serve.go`, via `crypto.LoadOrCreateKey`) and the resulting `*crypto.Config`
is threaded as a bare pointer into the encrypt/decrypt call sites (connection
passwords and `extra`, secret-store tokens, agent-trigger signing secrets,
secret-typed variables).

Three consequences, in priority order:

1. **No rotation.** A blob did not record which key produced it, and there was
   no re-encrypt path. Changing `BROKOLI_ENCRYPTION_KEY` silently made every
   stored credential undecryptable — an operational time-bomb, not just hygiene.
2. **One key for everything.** A single key protected all stored secrets, so
   there was no way to scope key material or limit the blast radius of key
   exposure.
3. **No AAD.** A ciphertext was not bound to any context, so a blob could be
   copied between rows and still decrypt.

Two facts in the code made this tractable without a rewrite:

- **One decrypt choke point.** Every stored-field decrypt funnels through
  `EncryptedResolver.Resolve` (`pkg/secrets/encrypted.go`), which already
  branched `encrypted://` versus legacy raw-base64.
- **Scope already reaches it.** `Scope.WorkspaceID` is passed to `Resolve`
  (`pkg/secrets/resolver.go`) and was ignored — the hook for selecting a scoped
  data key at decrypt time with no interface change.

## Decision

Adopt **envelope encryption**: a key-encryption key (KEK) wraps
data-encryption keys (DEKs); fields are encrypted with a DEK, never the KEK
directly. A `KeyProvider` interface custodies the KEK, with a **software KEK**
default that ships in core and needs no new infrastructure; the interface
leaves room for an external KEK custodian (for example an external
key-management service) to be registered later. Blobs become self-describing
and versioned so legacy ciphertext keeps decrypting and a migration can sweep
it forward.

### Key hierarchy

```
KEK  (custodied by KeyProvider; never leaves it)
  └─ wraps → DEK  (32-byte AES key; stored KEK-wrapped in data_keys)
                └─ encrypts → field ciphertext
```

The core server uses a single active DEK. The `data_keys` table is keyed by a
`tenant` identifier (default `default`) so one schema serves both a single-key
deployment and one that partitions keys.

### Blob format

Legacy (unchanged, still decrypts): `base64(nonce + ciphertext)`.

New envelope blob:

```
base64( magic[4]="BRK1" | keyID[4, big-endian] | nonce[12] | ciphertext+tag )
AAD = magic | keyID | bindingContext
```

`keyID` names the DEK in `data_keys` that sealed the blob. The header
(magic | keyID) is authenticated as AAD, so a blob cannot be replayed under a
different key id. `bindingContext` is empty today and is the hook for binding a
blob to a tenant later. `Decrypt` reads the magic to pick the path; a legacy
nonce that happens to start with the magic (p ≈ 2⁻³²) fails the envelope
authentication and is read on the legacy path instead. For `*_ref` columns the
`encrypted://` scheme prefix is retained — the version lives inside the blob,
so no column changes are needed.

### KeyProvider

Mirrors the existing `pkg/secretstore` Provider pattern:

```go
type KeyProvider interface {
    Name() string
    WrapDEK(ctx context.Context, dek []byte) (wrapped []byte, kekID string, err error)
    UnwrapDEK(ctx context.Context, wrapped []byte, kekID string) (dek []byte, err error)
}
```

The **software** provider wraps DEKs with AES-256-GCM under the master key from
`LoadOrCreateKey` (AAD `brokoli-dek-wrap`), `kekID = "software:v1"`. The master
key stops encrypting field data directly and only wraps DEKs, so core gains
rotation and key id with no new dependency.

The active provider is selectable (`cmd` exposes a `KeyProviderFactory`, nil in
core so it stays the software provider; a build can return an external KEK
provider instead). The `DEKManager` holds one active provider that wraps every
new DEK and routes **unwrap** by the scheme of a row's `kekID` (`software`,
`vault`, …), so DEKs wrapped under a previous KEK keep opening while a rotation
re-wraps them — register the old provider with `AddUnwrapProvider`. A `kekID`
whose scheme has no registered provider fails to unwrap, loudly, rather than
silently falling back.

### DEK storage, selection, caching

`data_keys(id, tenant, wrapped_dek, kek_id, state, created_at, rotated_at)` with
a partial unique index enforcing one `active` key per tenant. A `DEKManager`
sits behind `crypto.Config`: `CurrentDEK` returns the active DEK for encryption
(provisioning the tenant's first key on demand), `DEKByID` returns a blob's DEK
for decryption. Unwrapped DEKs are cached in memory so the KEK is touched only
on a cold key; the cache holds keys for the process lifetime, the same exposure
the master key already has (a TTL and zero-on-evict are a later refinement).

### Seam

Everyone keeps holding `*crypto.Config`; it gains an optional DEK manager
(`UseDEKManager`). Decrypt is centralized in `EncryptedResolver`. `Config.Encrypt`
routes through the current DEK, so the existing call sites are untouched and
begin writing the envelope format once a manager is attached (`cmd/serve.go`
attaches one when the store can hold data keys). A store without data-key
support stays in the legacy single-key format.

The per-tenant hook is realized by a scoped API: `EncryptScoped`/`DecryptScoped`
seal and open under a named tenant with a binding context (the envelope's
`bindingContext`, authenticated as AAD), and `EncryptInScope`/`DecryptInScope`
map a scope key (the workspace id the resolver already carries) to a tenant and
binding through an installable `TenantBinder`. With no binder installed the
scope resolves to the default tenant and an empty binding, exactly the
single-key behaviour; a deployment that installs a binder gets one data key per
tenant and a blob cryptographically bound to its tenant, so a ciphertext read
under another tenant fails authentication and fails closed. The credential call
sites and the `encrypted://` resolver carry the workspace scope through this
API, so installing a binder is all it takes to turn on per-tenant keys.

### Rotation

- **DEK rotation:** add a new `active` DEK, flip the old to `retiring`; new
  writes use the new DEK; a re-encrypt pass rewrites `retiring` blobs; when none
  reference it, `revoked`.
- **KEK rotation:** re-wrap only the DEK rows under the new KEK — cheap and
  independent of field count. The `brokoli reencrypt-kek` command does this:
  it re-wraps every data key under the active KEK provider, skipping any already
  under it, so it is idempotent and safe to re-run. In a plain core deployment
  the active KEK is the software provider, so it is a no-op; it earns its keep
  once an external provider is the active KEK.

## Rollout

- **Foundation (this change).** Envelope format + key id, `KeyProvider` +
  software KEK, `DEKManager`, the `data_keys` table and migration, and the
  `cmd/serve` wiring. New writes are envelope format; legacy blobs still read.
- **Re-encrypt sweep.** The `brokoli reencrypt` command rewrites existing
  legacy ciphertext (`connections`, `variables`, `agent_triggers`,
  `secret_stores`) into the envelope format under the active DEK, so the legacy
  read path can eventually be dropped. It is a deliberate, operator-invoked
  command rather than a startup migration, for two reasons: the data rewrite
  should be rehearsed on a copy of the database first, and re-encryption needs
  the crypto layer (decrypt then re-encrypt), which a store migration's bare
  transaction does not have. The sweep is safe to re-run — an already-envelope
  value is skipped, so an interrupted run resumes by being run again, with no
  cursor — and a value that will not decrypt under the current key is counted
  and left untouched, never rewritten. `--dry-run` reports the counts without
  writing.

  The sweep is tenant-aware through the same `TenantBinder`: each row's scope
  resolves to a target tenant, and a value is re-sealed under it — a legacy blob
  directly, a default-tenant blob moved when the target is another tenant — while
  a value already under its target tenant is skipped and one under a third tenant
  is left alone and reported. With no binder the target is always the default
  tenant, so the sweep only moves legacy blobs into the default-tenant envelope.

## Consequences

**Positive**
- Rotation becomes a routine online operation (DEK) and a cheap one (KEK).
- The KEK no longer touches field data; a provider can keep it off-host.
- AAD binds every new blob to its key id (and, later, its context).
- Core benefits immediately (software KEK) with no new dependency.
- Decrypt stays a single, test-covered choke point.

**Costs / risks**
- Until the re-encrypt sweep runs, a database holds both formats; `Decrypt`
  reads both, and the legacy path is removed only once the sweep is done.
- The DEK cache is new in-memory state; its TTL and zeroing are a follow-up.

## Alternatives considered

- **Per-row AAD.** Stronger, but needs row context threaded through every
  encrypt call site. Deferred; the format carries an AAD slot to tighten later
  without a format change.
- **Encrypt directly under a KMS key (no DEK layer).** A network call per field
  on the hot path and no local rotation story. The DEK layer keeps the hot path
  local and makes KEK rotation cheap.
- **Re-encrypt lazily on read.** Read paths should not write; a bulk migration
  is predictable and auditable.
