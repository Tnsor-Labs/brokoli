import type { SecretStoreAuthMethod } from '@brokoli/api'

type SettingSpec = {
  key: string
  label: string
  placeholder?: string
  required?: boolean
  hint?: string
}

/** The settings each built-in provider reads, so the form can name them. Unknown providers get a free key/value list. */
export const PROVIDER_SETTINGS: Record<string, SettingSpec[]> = {
  vault: [
    {
      key: 'address',
      label: 'Address',
      placeholder: 'https://vault.internal:8200',
      required: true,
    },
    { key: 'namespace', label: 'Namespace', placeholder: 'Empty unless you use Vault namespaces' },
    {
      key: 'mount',
      label: 'KV mount',
      placeholder: 'secret',
      hint: 'The KV version 2 secrets engine to read from.',
    },
  ],
  aws_secrets_manager: [
    { key: 'region', label: 'Region', placeholder: 'eu-west-1', required: true },
  ],
  aws_ssm: [{ key: 'region', label: 'Region', placeholder: 'eu-west-1', required: true }],
  infisical: [
    {
      key: 'address',
      label: 'Address',
      placeholder: 'https://eu.infisical.com',
      required: true,
    },
    {
      key: 'project_id',
      label: 'Project ID',
      required: true,
      hint: "From the project's settings page, not its name.",
    },
    { key: 'environment', label: 'Environment', placeholder: 'prod', required: true },
  ],
}

/** The auth settings each method reads, per provider family. */
export function authSettingSpecs(provider: string, method: SecretStoreAuthMethod): SettingSpec[] {
  if (provider === 'vault') {
    if (method === 'oidc')
      return [
        { key: 'role', label: 'Vault role', placeholder: 'brokoli-loader', required: true },
        { key: 'auth_mount', label: 'JWT auth mount', placeholder: 'jwt' },
      ]
    if (method === 'ambient')
      return [
        {
          key: 'role',
          label: 'Vault role',
          placeholder: 'brokoli-loader',
          required: true,
          hint: "Logs in with the machine's Kubernetes service account.",
        },
        { key: 'auth_mount', label: 'Kubernetes auth mount', placeholder: 'kubernetes' },
      ]
    return []
  }
  if (provider.startsWith('aws_')) {
    if (method === 'oidc')
      return [
        {
          key: 'role_arn',
          label: 'Role ARN',
          placeholder: 'arn:aws:iam::123456789012:role/brokoli-reader',
          required: true,
        },
        { key: 'audience', label: 'Token audience', placeholder: 'sts.amazonaws.com' },
      ]
    if (method === 'ambient')
      return [
        {
          key: 'role_arn',
          label: 'Role to assume',
          placeholder: 'Empty to use the machine identity as it is',
        },
      ]
    return []
  }
  if (provider === 'infisical') {
    if (method === 'token')
      return [
        {
          key: 'client_id',
          label: 'Client ID',
          required: true,
          hint: "From the machine identity's Universal Auth. Enter its client secret below.",
        },
      ]
    const identity: SettingSpec = {
      key: 'identity_id',
      label: 'Machine identity ID',
      required: true,
    }
    if (method === 'oidc')
      return [identity, { key: 'audience', label: 'Token audience', placeholder: 'infisical' }]
    return [{ ...identity, hint: "Logs in with the machine's Kubernetes service account." }]
  }
  return []
}

/** What the provider calls the credential the token method stores. */
export function credentialLabel(provider: string) {
  return provider === 'infisical' ? 'Client secret' : 'Token'
}

export const METHOD_LABEL: Record<SecretStoreAuthMethod, string> = {
  ambient: "The machine's own identity",
  oidc: 'Short-lived OIDC token',
  token: 'Stored token',
}

export const METHOD_HINT: Record<SecretStoreAuthMethod, string> = {
  ambient:
    'Uses the identity of the machine that runs the node: an AWS role, a Kubernetes service account. Nothing is stored. Some deployments disable this method.',
  oidc: 'Exchanges a short-lived token naming the workspace, this store and the run for the secret manager’s own session. Nothing is stored.',
  token:
    'Stores a static token, encrypted. The least safe method: anyone with the database and its key can use it. Use it only when nothing else works.',
}
