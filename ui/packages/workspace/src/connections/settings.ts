/*
 * The settings that the server keeps in a connection's `extra`, as fields a
 * person can fill in. What each type reads is decided by the engine
 * (engine/file_*.go, google_credentials.go) and by the driver options in
 * models/connection.go. Everything else can still be entered as JSON.
 */

/** Where in the form a setting belongs. */
export type Place = 'where' | 'sign-in' | 'advanced'

export type SettingField = {
  key: string
  label: string
  place: Place
  /** text by default. lines is for a key file, secret is never readable while typing. */
  kind?: 'text' | 'secret' | 'lines' | 'switch' | 'choice'
  choices?: { value: string; label: string }[]
  /** What is used when nothing is chosen. */
  unset?: string
  required?: boolean
  hint?: string
  placeholder?: string
}

export type Settings = Record<string, string>

const NOT_SET = 'Not set (the default of this Brokoli server)'
const encryption = (key: string, choices: [string, string][]): SettingField => ({
  key,
  label: 'Encryption',
  place: 'where',
  kind: 'choice',
  unset: NOT_SET,
  choices: choices.map(([value, label]) => ({ value, label })),
})
const postgresEncryption = encryption('sslmode', [
  ['disable', 'Off'],
  ['require', 'Encrypted'],
  ['verify-ca', 'Encrypted, certificate checked'],
  ['verify-full', 'Encrypted, certificate and host name checked'],
])
const googleKey: SettingField = {
  key: 'credentials',
  label: 'Service account key',
  place: 'sign-in',
  kind: 'lines',
  placeholder: '{"type": "service_account", ...}',
  hint: 'The JSON key file that Google Cloud made. Leave it empty to use the identity of the machine, where that is allowed.',
}

export const SETTINGS: Record<string, SettingField[]> = {
  postgres: [postgresEncryption],
  redshift: [postgresEncryption],
  mysql: [
    encryption('tls', [
      ['false', 'Off'],
      ['skip-verify', 'Encrypted'],
      ['true', 'Encrypted, certificate checked'],
    ]),
  ],
  mssql: [
    encryption('encrypt', [
      ['disable', 'Off'],
      ['true', 'Encrypted, certificate checked'],
    ]),
    {
      key: 'TrustServerCertificate',
      label: 'Accept any certificate',
      place: 'advanced',
      kind: 'switch',
      hint: 'For a server whose certificate nobody signed. It is encrypted, but not checked.',
    },
  ],
  clickhouse: [
    encryption('secure', [
      ['false', 'Off'],
      ['true', 'Encrypted, certificate checked'],
    ]),
  ],
  oracle: [
    encryption('ssl', [
      ['false', 'Off'],
      ['true', 'Encrypted'],
    ]),
    {
      key: 'sid',
      label: 'SID',
      place: 'advanced',
      hint: 'Only for a database that has no service name.',
    },
  ],
  snowflake: [
    { key: 'warehouse', label: 'Warehouse', place: 'where', placeholder: 'COMPUTE_WH' },
    { key: 'role', label: 'Role', place: 'sign-in', placeholder: 'ANALYST' },
  ],
  databricks: [
    { key: 'catalog', label: 'Catalog', place: 'where', placeholder: 'main' },
    { key: 'schema', label: 'Schema', place: 'where', placeholder: 'default' },
  ],
  bigquery: [
    { key: 'location', label: 'Location', place: 'where', placeholder: 'EU' },
    googleKey,
    {
      key: 'billing_project',
      label: 'Billing project',
      place: 'advanced',
      hint: 'The project that pays for queries, when it is not the one above.',
    },
  ],
  s3: [
    { key: 'bucket', label: 'Bucket', place: 'where', required: true, placeholder: 'my-bucket' },
    { key: 'region', label: 'Region', place: 'where', required: true, placeholder: 'eu-west-1' },
    {
      key: 'endpoint',
      label: 'Endpoint',
      place: 'where',
      placeholder: 'https://objects.example.com',
      hint: 'Only for MinIO or another service that speaks S3. Empty means AWS.',
    },
    {
      key: 'use_path_style',
      label: 'The bucket is in the path, not in the host name',
      place: 'where',
      kind: 'switch',
      hint: 'MinIO and many other services need this.',
    },
    { key: 'access_key', label: 'Access key ID', place: 'sign-in' },
    {
      key: 'secret_key',
      label: 'Secret access key',
      place: 'sign-in',
      kind: 'secret',
      hint: 'Leave both empty to use the identity of the machine, where that is allowed.',
    },
  ],
  gcs: [
    { key: 'bucket', label: 'Bucket', place: 'where', required: true, placeholder: 'my-bucket' },
    googleKey,
  ],
  azure_blob: [
    {
      key: 'account',
      label: 'Storage account',
      place: 'where',
      required: true,
      placeholder: 'mystorageaccount',
    },
    {
      key: 'container',
      label: 'Container',
      place: 'where',
      required: true,
      placeholder: 'my-container',
    },
    { key: 'key', label: 'Account key', place: 'sign-in', kind: 'secret' },
    {
      key: 'sas_token',
      label: 'SAS token',
      place: 'sign-in',
      kind: 'secret',
      hint: 'Enter the account key or a SAS token, not both.',
    },
    {
      key: 'endpoint',
      label: 'Endpoint',
      place: 'advanced',
      hint: 'Only for a sovereign cloud, a private endpoint or Azurite.',
    },
  ],
  sftp: [
    {
      key: 'private_key',
      label: 'Private key',
      place: 'sign-in',
      kind: 'lines',
      placeholder: '-----BEGIN OPENSSH PRIVATE KEY-----',
      hint: 'Instead of a password.',
    },
    { key: 'passphrase', label: 'Passphrase of the key', place: 'sign-in', kind: 'secret' },
  ],
}

export const settingsOf = (type: string) => SETTINGS[type] ?? []

/** The JSON object that was typed, or null when it is not one. */
export function parseExtra(typed: string): Record<string, unknown> | null {
  if (!typed.trim()) return {}
  try {
    const v = JSON.parse(typed)
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : null
  } catch {
    return null
  }
}

/** What was typed as JSON, with the fields that were filled in on top. */
export function mergedSettings(
  type: string,
  values: Settings,
  typed: string,
): Record<string, unknown> {
  const out = parseExtra(typed) ?? {}
  for (const f of settingsOf(type)) {
    const value = (values[f.key] ?? '').trim()
    if (value) out[f.key] = f.kind === 'switch' ? true : value
  }
  return out
}

/** What is missing or contradicts itself, by setting. What was typed as JSON counts too. */
export function settingProblems(
  type: string,
  values: Settings,
  typed: string,
): Record<string, string> {
  const all = mergedSettings(type, values, typed)
  const p: Record<string, string> = {}
  for (const f of settingsOf(type))
    if (f.required && !all[f.key]) p[f.key] = `Enter the ${f.label.toLowerCase()}`
  if (type === 's3' && Boolean(all.access_key) !== Boolean(all.secret_key))
    p[all.access_key ? 'secret_key' : 'access_key'] = all.access_key
      ? 'Enter the secret access key too'
      : 'Enter the access key ID too'
  if (type === 'azure_blob') {
    if (all.key && all.sas_token) p.sas_token = 'Enter the account key or a SAS token, not both'
    else if (!all.key && !all.sas_token) p.key = 'Enter the account key or a SAS token'
  }
  return p
}
