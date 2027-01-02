import type { Connection, SecretShape } from '@brokoli/api'
import { EMPTY_REF } from '../secret-stores/SecretRefPicker'
import {
  isSecretRef,
  parseSecretRef,
  secretRefProblem,
  type SecretRefParts,
} from '../secret-stores/reference'
import { externalSecret } from './catalog'
import { passwordFields, type PasswordSource } from './passwordSource'
import { s3Extra, s3Problem } from './s3Settings'

/** What the form holds while a connection is made or changed. */
export type Draft = {
  conn_id: string
  type: string
  description: string
  host: string
  port: string
  schema: string
  login: string
  password: string
  /** Where the password comes from: typed and stored by Brokoli, or a reference into a secret store. */
  password_source: PasswordSource
  password_ref: SecretRefParts
  extra: string
  s3_endpoint: string
  s3_use_path_style: boolean
  use_native_driver: boolean
  driver_identity: string
  host_key: string
  skip_host_key_check: boolean
  max_concurrent: string
}

export type DriverIdentity = NonNullable<Connection['driver_identity']>
export type Problems = Partial<Record<keyof Draft, string>>

const CONN_ID = /^[a-z0-9_-]+$/

export function driverIdentityKey(identity?: Connection['driver_identity']) {
  return identity ? `${identity.name}\u0000${identity.version}\u0000${identity.library_sha256}` : ''
}

export function draftFrom(c?: Connection, type = ''): Draft {
  return {
    conn_id: c?.conn_id ?? '',
    type: c?.type ?? type,
    description: c?.description ?? '',
    host: c?.host ?? '',
    port: c?.port ? String(c.port) : '',
    schema: c?.schema ?? '',
    login: c?.login ?? '',
    password: '',
    password_source: isSecretRef(c?.password_ref) ? 'store' : 'stored',
    password_ref: parseSecretRef(c?.password_ref) ?? EMPTY_REF,
    extra: '',
    s3_endpoint: '',
    s3_use_path_style: false,
    use_native_driver:
      c?.type === 'flightsql' || type === 'flightsql' || Boolean(c?.driver_identity),
    driver_identity: driverIdentityKey(c?.driver_identity),
    host_key: c?.host_key ?? '',
    skip_host_key_check: Boolean(c?.insecure_skip_host_key_check),
    max_concurrent: c?.max_concurrent ? String(c.max_concurrent) : '',
  }
}

/** What keeps a draft from being saved, per field. */
export function draftProblems(
  draft: Draft,
  saved: Connection | undefined,
  shapeOf: (store: string) => SecretShape | undefined,
): Problems {
  const p: Problems = {}
  if (!draft.conn_id.trim()) p.conn_id = 'Required'
  else if (!CONN_ID.test(draft.conn_id))
    p.conn_id = 'Lowercase letters, digits, hyphens and underscores only'
  if (
    draft.port &&
    (!/^\d+$/.test(draft.port) || Number(draft.port) < 1 || Number(draft.port) > 65535)
  )
    p.port = 'A port between 1 and 65535'
  if (draft.max_concurrent && !/^\d+$/.test(draft.max_concurrent))
    p.max_concurrent = 'A whole number, 0 or more'
  if (draft.password_source === 'store') {
    const problem = secretRefProblem(draft.password_ref, shapeOf(draft.password_ref.store))
    if (problem) p.password_ref = problem
  } else if (isSecretRef(saved?.password_ref) && !draft.password)
    p.password = 'Enter the password to store it in Brokoli instead of the secret store'
  if (draft.extra.trim()) {
    try {
      const v = JSON.parse(draft.extra)
      if (!v || typeof v !== 'object' || Array.isArray(v)) p.extra = 'Must be a JSON object'
    } catch {
      p.extra = 'Not valid JSON'
    }
  }
  if (draft.type === 's3') {
    const problem = s3Problem(
      draft.extra,
      { endpoint: draft.s3_endpoint, pathStyle: draft.s3_use_path_style },
      Boolean(saved?.extra_ref),
    )
    if (problem) p.s3_endpoint = problem
  }
  return p
}

/**
 * What a save sends. An update replaces everything, so every field the server
 * stores is in it, also those this type does not show. Secrets are never sent
 * back to the form: an empty one means "as it is".
 */
export function connectionBody(
  draft: Draft,
  saved: Connection | undefined,
  driver: DriverIdentity | undefined,
): Partial<Connection> {
  const body: Partial<Connection> = {
    conn_id: draft.conn_id.trim(),
    type: draft.type,
    description: draft.description,
    host: draft.host,
    port: draft.port ? Number(draft.port) : 0,
    schema: draft.schema,
    login: draft.login,
    max_concurrent: draft.max_concurrent ? Number(draft.max_concurrent) : 0,
  }
  if (draft.type === 'sftp') {
    body.host_key = draft.skip_host_key_check ? '' : draft.host_key.trim()
    body.insecure_skip_host_key_check = draft.skip_host_key_check
  }
  if (driver)
    body.driver_identity = {
      name: driver.name,
      version: driver.version,
      library_sha256: driver.library_sha256,
    }
  // Leaving the field out keeps the server's pin; unpinning is explicit.
  else if (saved?.driver_identity) body.driver_identity = null
  const operatorRef =
    !isSecretRef(saved?.password_ref) && Boolean(externalSecret(saved?.password_ref))
  Object.assign(
    body,
    passwordFields(
      draft.password_source,
      draft.password_ref,
      draft.password,
      saved?.password_ref,
      operatorRef,
    ),
  )
  if (!externalSecret(saved?.extra_ref)) {
    const extra =
      draft.type === 's3'
        ? s3Extra(draft.extra, { endpoint: draft.s3_endpoint, pathStyle: draft.s3_use_path_style })
        : draft.extra.trim()
    if (extra) body.extra = extra
  }
  // The server keeps an encrypted secret when its masked ref comes back, and an external ref stays authoritative.
  if (saved?.extra_ref) body.extra_ref = saved.extra_ref
  return body
}
