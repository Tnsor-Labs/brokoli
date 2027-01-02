import { useMemo, useState, type FormEvent } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Plus, X } from 'lucide-react'
import { secretStoreApi, type SecretStore, type SecretStoreAuthMethod, type SecretStoreProvider } from '@brokoli/api'
import { Button, Callout, Field, IconButton, Input, Modal, Select, errorMessage, useToast } from '@brokoli/ui'
import { validStoreName } from './reference'
import { PROVIDER_SETTINGS, authSettingSpecs, credentialLabel, METHOD_LABEL, METHOD_HINT } from './providers'

type Row = { key: string; value: string }

type Draft = {
  name: string
  description: string
  provider: string
  settings: Record<string, string>
  extraSettings: Row[]
  auth_method: SecretStoreAuthMethod | ''
  auth_settings: Record<string, string>
  credential: string
}

function draftFrom(s: SecretStore | undefined, providers: SecretStoreProvider[]): Draft {
  const provider = s?.provider ?? providers[0]?.name ?? ''
  const known = new Set((PROVIDER_SETTINGS[provider] ?? []).map((x) => x.key))
  const settings = { ...(s?.settings ?? {}) }
  const extraSettings = Object.entries(settings)
    .filter(([k]) => !known.has(k))
    .map(([key, value]) => ({ key, value }))
  return {
    name: s?.name ?? '',
    description: s?.description ?? '',
    provider,
    settings,
    extraSettings,
    auth_method:
      s?.auth_method ?? providers.find((p) => p.name === provider)?.auth_methods[0] ?? '',
    auth_settings: { ...(s?.auth_settings ?? {}) },
    credential: '',
  }
}

/** Create or edit a store. The token is write-only: empty keeps the stored one. */
export function StoreForm({
  existing,
  providers,
  onClose,
}: {
  existing?: SecretStore
  providers: SecretStoreProvider[]
  onClose: () => void
}) {
  const toast = useToast()
  const queryClient = useQueryClient()
  const [draft, setDraft] = useState<Draft>(() => draftFrom(existing, providers))
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const provider = providers.find((p) => p.name === draft.provider)
  const specs = PROVIDER_SETTINGS[draft.provider]
  const authSpecs = draft.auth_method ? authSettingSpecs(draft.provider, draft.auth_method) : []
  const set = (patch: Partial<Draft>) => setDraft((d) => ({ ...d, ...patch }))
  // A token stays stored only while the store keeps its method, provider and address; the server drops it otherwise.
  const keepsToken =
    Boolean(existing?.has_credential) &&
    existing?.auth_method === 'token' &&
    existing?.provider === draft.provider &&
    sameSettings(existing?.settings ?? {}, settingsOf(draft))

  const problems = useMemo(() => {
    const p: Record<string, string> = {}
    if (!draft.name) p.name = 'Required'
    else if (!validStoreName(draft.name))
      p.name = "Lowercase letters, digits and '-', not starting or ending with '-'"
    if (!draft.provider) p.provider = 'Choose a provider'
    if (!draft.auth_method) p.auth_method = 'Choose how the store authenticates'
    for (const s of specs ?? [])
      if (s.required && !draft.settings[s.key]?.trim()) p[`settings.${s.key}`] = 'Required'
    for (const s of authSpecs)
      if (s.required && !draft.auth_settings[s.key]?.trim()) p[`auth.${s.key}`] = 'Required'
    if (draft.auth_method === 'token' && !draft.credential && !keepsToken)
      p.credential = 'Required for a stored token'
    return p
  }, [draft, specs, authSpecs, keepsToken])
  const invalid = Object.keys(problems).length > 0

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    if (invalid || busy) return
    setBusy(true)
    setError('')
    const authKeys = new Set(authSpecs.map((s) => s.key))
    const body: Partial<SecretStore> = {
      name: draft.name,
      description: draft.description,
      provider: draft.provider,
      settings: settingsOf(draft),
      auth_method: draft.auth_method as SecretStoreAuthMethod,
      auth_settings: Object.fromEntries(
        Object.entries(draft.auth_settings).filter(([k, v]) => authKeys.has(k) && v.trim()),
      ),
    }
    if (draft.auth_method === 'token' && draft.credential) body.credential = draft.credential
    try {
      const saved = existing
        ? await secretStoreApi.update(existing.id, body)
        : await secretStoreApi.create(body)
      await queryClient.invalidateQueries({ queryKey: ['secret-stores'] })
      toast.success(existing ? `Updated ${saved.name}` : `Created ${saved.name}`)
      onClose()
    } catch (err) {
      setError(errorMessage(err))
      setBusy(false)
    }
  }

  return (
    <Modal
      title={existing ? `Secret store ${existing.name}` : 'New secret store'}
      description={`Connections refer to it as secret://${draft.name || 'name'}/<path>.`}
      size="md"
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <span className="ws-spacer" />
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button
            variant="primary"
            type="submit"
            form="ws-store-form"
            loading={busy}
            disabled={invalid}
          >
            {existing ? 'Save changes' : 'Create store'}
          </Button>
        </>
      }
    >
      <form id="ws-store-form" className="ws-form" onSubmit={submit} noValidate>
        <Field
          label="Name"
          required
          error={problems.name}
          hint="Used in references. Renaming is refused while a connection refers to the store."
        >
          <Input
            mono
            value={draft.name}
            placeholder="vault-prod"
            autoFocus={!existing}
            onChange={(e) => set({ name: e.target.value.trim().toLowerCase() })}
          />
        </Field>
        <Field label="Description">
          <Input
            value={draft.description}
            placeholder="Production Vault"
            onChange={(e) => set({ description: e.target.value })}
          />
        </Field>
        <Field label="Provider" required error={problems.provider}>
          <Select
            value={draft.provider}
            onChange={(e) => {
              const next = providers.find((p) => p.name === e.target.value)
              set({
                provider: e.target.value,
                settings: {},
                extraSettings: [],
                auth_settings: {},
                auth_method: next?.auth_methods[0] ?? '',
              })
            }}
          >
            {providers.map((p) => (
              <option key={p.name} value={p.name}>
                {p.name}
              </option>
            ))}
          </Select>
        </Field>
        {specs?.map((s) => (
          <Field
            key={s.key}
            label={s.label}
            required={s.required}
            error={problems[`settings.${s.key}`]}
            hint={s.hint}
          >
            <Input
              mono
              value={draft.settings[s.key] ?? ''}
              placeholder={s.placeholder}
              onChange={(e) => set({ settings: { ...draft.settings, [s.key]: e.target.value } })}
            />
          </Field>
        ))}
        <RowsEditor
          label={specs ? 'Other settings' : 'Provider settings'}
          rows={draft.extraSettings}
          onChange={(rows) => set({ extraSettings: rows })}
        />
        <Field
          label="Authentication"
          required
          error={problems.auth_method}
          hint={draft.auth_method ? METHOD_HINT[draft.auth_method] : undefined}
        >
          <Select
            value={draft.auth_method}
            onChange={(e) =>
              set({ auth_method: e.target.value as SecretStoreAuthMethod, auth_settings: {} })
            }
          >
            {(provider?.auth_methods ?? []).map((m) => (
              <option key={m} value={m}>
                {METHOD_LABEL[m] ?? m}
              </option>
            ))}
          </Select>
        </Field>
        {authSpecs.map((s) => (
          <Field
            key={s.key}
            label={s.label}
            required={s.required}
            error={problems[`auth.${s.key}`]}
            hint={s.hint}
          >
            <Input
              mono
              value={draft.auth_settings[s.key] ?? ''}
              placeholder={s.placeholder}
              onChange={(e) =>
                set({ auth_settings: { ...draft.auth_settings, [s.key]: e.target.value } })
              }
            />
          </Field>
        ))}
        {draft.auth_method === 'token' && (
          <>
            <Callout tone="warning" title="The least safe method">
              The token is stored encrypted, but a copy of the database together with its key opens
              your secret manager. Prefer the machine identity or OIDC when your secret manager
              supports them.
            </Callout>
            <Field
              label={credentialLabel(draft.provider)}
              required={!keepsToken}
              error={problems.credential}
              hint={
                keepsToken
                  ? 'A token is stored. Leave empty to keep it, or enter a new one to replace it.'
                  : 'Encrypted on the server and never shown again.'
              }
            >
              <Input
                type="password"
                autoComplete="new-password"
                value={draft.credential}
                placeholder={keepsToken ? 'Unchanged' : ''}
                onChange={(e) => set({ credential: e.target.value })}
              />
            </Field>
            {existing?.has_credential && !keepsToken && (
              <p className="ws-warning">
                The stored token is dropped because the provider or its settings changed: enter the
                token for the new target.
              </p>
            )}
          </>
        )}
        {error && (
          <Callout tone="danger" title="Not saved">
            {error}
          </Callout>
        )}
      </form>
    </Modal>
  )
}

/** Equal regardless of key order: the server returns settings with its own ordering. */
export function sameSettings(a: Record<string, string>, b: Record<string, string>) {
  const ka = Object.keys(a)
  return ka.length === Object.keys(b).length && ka.every((k) => a[k] === b[k])
}

function settingsOf(d: Draft): Record<string, string> {
  const out: Record<string, string> = {}
  for (const s of PROVIDER_SETTINGS[d.provider] ?? [])
    if (d.settings[s.key]?.trim()) out[s.key] = d.settings[s.key].trim()
  for (const r of d.extraSettings)
    if (r.key.trim() && r.value.trim()) out[r.key.trim()] = r.value.trim()
  return out
}

function RowsEditor({
  label,
  rows,
  onChange,
}: {
  label: string
  rows: Row[]
  onChange: (rows: Row[]) => void
}) {
  return (
    <div className="ws-rows">
      <span className="ws-rows-label">{label}</span>
      {rows.map((r, i) => (
        <div key={i} className="ws-rows-item">
          <Input
            mono
            aria-label={`${label} key ${i + 1}`}
            value={r.key}
            placeholder="key"
            onChange={(e) =>
              onChange(rows.map((x, j) => (j === i ? { ...x, key: e.target.value } : x)))
            }
          />
          <Input
            mono
            aria-label={`${label} value ${i + 1}`}
            value={r.value}
            placeholder="value"
            onChange={(e) =>
              onChange(rows.map((x, j) => (j === i ? { ...x, value: e.target.value } : x)))
            }
          />
          <IconButton
            size="sm"
            label={`Remove ${r.key || 'setting'}`}
            onClick={() => onChange(rows.filter((_, j) => j !== i))}
          >
            <X size={14} aria-hidden="true" />
          </IconButton>
        </div>
      ))}
      <Button
        size="sm"
        variant="ghost"
        icon={<Plus size={14} aria-hidden="true" />}
        onClick={() => onChange([...rows, { key: '', value: '' }])}
      >
        Add a setting
      </Button>
    </div>
  )
}
