import { useEffect, useRef, useState, type FormEvent } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { ArrowLeft, ChevronRight, PlugZap } from 'lucide-react'
import { connectionApi, type Connection, type ConnectionTestResult, type ConnectionTypeMeta } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { Button, Callout, Field, Input, Modal, errorMessage, useToast } from '@brokoli/ui'
import { useSecretStores } from '../secret-stores/useSecretStores'
import { DEFAULT_PORT, HOST_EXAMPLE, SCHEMA_LABEL, USABLE_BY_NODES, externalSecret, formFields } from './catalog'
import { connectionBody, draftFrom, draftProblems, entersSettings, type Draft, type Problems } from './draft'
import { FormSection } from './FormSection'
import { HostKeyFields } from './HostKeyFields'
import { NativeDriverFields } from './NativeDriverFields'
import { OtherSettings } from './OtherSettings'
import { PasswordField } from './PasswordField'
import { SettingFields } from './SettingFields'
import { settingsOf } from './settings'
import { TestResult } from './TestResult'
import { TypeCatalog } from './TypeCatalog'
import { useNativeDrivers } from './useNativeDrivers'
import { VendorIcon } from './VendorIcon'

const FORM = 'ws-connection-form'

/*
 * Create or edit a connection.
 *
 * Secrets are write-only: an empty password keeps the stored one, and stored
 * settings stay unless they are entered again. What a save sends is decided in
 * draft.ts, what each type asks for in settings.ts.
 */
export function ConnectionForm({ existing, types, onClose }: { existing?: Connection; types: ConnectionTypeMeta[]; onClose: () => void }) {
  const session = useSession()
  const toast = useToast()
  const queryClient = useQueryClient()
  const secretStores = useSecretStores()
  const [saved, setSaved] = useState(existing)
  const [draft, setDraft] = useState(() => draftFrom(existing))
  const [pristine, setPristine] = useState(draft)
  const [busy, setBusy] = useState<'save' | 'test' | null>(null)
  const [error, setError] = useState('')
  const [test, setTest] = useState<ConnectionTestResult | null>(null)
  // A problem is shown once its field was left, and every problem once a save was asked for.
  const [left, setLeft] = useState<Set<string>>(new Set())
  const [asked, setAsked] = useState(false)
  const [advanced, setAdvanced] = useState(Boolean(existing?.driver_identity || existing?.max_concurrent))
  const native = useNativeDrivers(draft, saved)
  const outcome = useRef<HTMLDivElement>(null)

  useEffect(() => {
    if (test || error) outcome.current?.scrollIntoView?.({ block: 'nearest', behavior: 'smooth' })
  }, [test, error])

  const set = (patch: Partial<Draft>) => {
    setDraft((d) => ({ ...d, ...patch }))
    setTest(null)
    setError('')
  }

  const pick = (type: string) => {
    setDraft({ ...draftFrom(undefined, type), conn_id: draft.conn_id, description: draft.description })
    setLeft(new Set())
    setAsked(false)
    setError('')
  }

  if (!draft.type)
    return <TypeCatalog types={types} onClose={onClose} onPick={pick} />

  const meta = types.find((t) => t.type === draft.type)
  const label = meta?.label ?? draft.type
  const fields = formFields(draft.type, meta)
  const has = (f: string) => fields.includes(f)
  const dirty = JSON.stringify(draft) !== JSON.stringify(pristine)
  const canEdit = session.can(saved ? 'connections.edit' : 'connections.create')
  const canTest = session.can('connections.test')
  const entering = has('extra') && entersSettings(draft, saved)
  const outside = externalSecret(saved?.extra_ref)

  const all: Problems = draftProblems(draft, saved, secretStores.shapeOf)
  if (native.wanted && !native.loading && !native.selected) all.driver_identity = 'Choose a driver'
  const invalid = Object.keys(all).length > 0
  const problems: Problems = Object.fromEntries(Object.entries(all).filter(([name]) => asked || left.has(name)))

  const save = async (): Promise<Connection | null> => {
    setBusy('save')
    setError('')
    try {
      const body = connectionBody(draft, saved, native.selected)
      const result = saved ? await connectionApi.update(saved.conn_id, body) : await connectionApi.create(body)
      await queryClient.invalidateQueries({ queryKey: ['connections'] })
      toast.success(saved ? `Saved ${result.conn_id}` : `Created ${result.conn_id}`)
      setSaved(result)
      const next = draftFrom(result)
      setDraft(next)
      setPristine(next)
      setLeft(new Set())
      setAsked(false)
      return result
    } catch (e) {
      setError(errorMessage(e))
      return null
    } finally {
      setBusy(null)
    }
  }

  const runTest = async (target: Connection) => {
    setBusy('test')
    setTest(null)
    try {
      setTest(await connectionApi.test(target.conn_id))
    } catch (e) {
      setTest({ success: false, error: errorMessage(e) })
    } finally {
      setBusy(null)
    }
  }

  /** Saves what changed. Shows what is wrong instead, when something is. */
  const ready = async () => {
    if (saved && !dirty) return saved
    if (invalid) {
      setAsked(true)
      if (Object.keys(all).some(isAdvanced)) setAdvanced(true)
      requestAnimationFrame(() => document.querySelector<HTMLElement>(`#${FORM} [aria-invalid=true]`)?.focus())
      return null
    }
    return native.saveBlocked ? null : save()
  }
  const isAdvanced = (name: string) =>
    name === 'max_concurrent' || name === 'extra' || (name === 'driver_identity' && !native.required) || settingsOf(draft.type).some((f) => f.place === 'advanced' && name === `settings.${f.key}`)

  const saveAndTest = async () => {
    const target = await ready()
    if (target) await runTest(target)
  }
  const submit = async (e: FormEvent) => {
    e.preventDefault()
    if (busy) return
    if (!saved && canTest && !native.testBlocked) return saveAndTest()
    if ((await ready()) && existing) onClose()
  }

  const settingFields = (place: 'where' | 'sign-in' | 'advanced') =>
    entering && <SettingFields type={draft.type} place={place} values={draft.settings} problems={problems} onChange={(settings) => set({ settings })} />
  const signsIn = has('login') || has('password') || (entering && settingsOf(draft.type).some((f) => f.place === 'sign-in'))
  const created = Boolean(saved) && !existing

  return (
    <Modal
      title={
        <span className="ws-connection-title">
          <span className="ws-type-icon is-brand">
            <VendorIcon type={draft.type} category={meta?.category ?? 'other'} size={18} />
          </span>
          {saved ? saved.conn_id : `New ${label} connection`}
        </span>
      }
      description={saved ? `${label} connection` : meta?.description}
      size="lg"
      className="ws-connection"
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          {saved && canTest ? (
            <Button
              icon={<PlugZap size={15} aria-hidden="true" />}
              loading={busy === 'test'}
              disabled={Boolean(busy) || native.testBlocked || (dirty && !canEdit)}
              title={native.testBlocked ? 'This server cannot load ADBC drivers, so it cannot test the connection. A worker that can will use it.' : undefined}
              onClick={saveAndTest}
            >
              {dirty ? 'Save and test' : 'Test'}
            </Button>
          ) : (
            !saved && (
              <Button variant="ghost" icon={<ArrowLeft size={14} aria-hidden="true" />} className="ws-other-systems" onClick={() => setDraft({ ...draft, type: '' })}>
                <span>Other systems</span>
              </Button>
            )
          )}
          <span className="ws-spacer" />
          <Button variant={created && !dirty ? 'primary' : 'ghost'} onClick={onClose} disabled={Boolean(busy)}>
            {created && !dirty ? 'Done' : saved && !dirty ? 'Close' : 'Cancel'}
          </Button>
          {canEdit && !(created && !dirty) && (
            <Button variant="primary" type="submit" form={FORM} loading={busy === 'save' || (!saved && busy === 'test')} disabled={saved && !dirty}>
              {saved ? 'Save changes' : canTest && !native.testBlocked ? 'Create and test' : 'Create connection'}
            </Button>
          )}
        </>
      }
    >
      <form
        id={FORM}
        className="ws-form"
        onSubmit={submit}
        noValidate
        onBlur={(e) => {
          const { name, value } = e.target as unknown as HTMLInputElement
          // Leaving an empty field on the way to another one is no mistake yet.
          if (name && value) setLeft((was) => new Set(was).add(name))
        }}
      >
        <fieldset disabled={!canEdit} className="ws-fieldset">
          {!USABLE_BY_NODES.has(draft.type) && (
            <Callout tone="warning" title="Steps cannot use this connection yet">
              You can store its settings here, and test whether the address answers. No step reads from it or writes to it.
            </Callout>
          )}
          <FormSection title="Name" about="Steps refer to the connection by its ID.">
            <Field label="Connection ID" required error={problems.conn_id} hint={saved ? 'It cannot change, because pipelines use it.' : 'Lowercase letters, digits, hyphens and underscores.'}>
              <Input name="conn_id" mono value={draft.conn_id} disabled={Boolean(saved)} placeholder={`my_${draft.type}`} onChange={(e) => set({ conn_id: e.target.value.toLowerCase() })} autoFocus={!saved} data-autofocus={saved ? undefined : true} />
            </Field>
            <Field label="Description">
              <Input name="description" value={draft.description} placeholder="What it is for" onChange={(e) => set({ description: e.target.value })} />
            </Field>
          </FormSection>

          {has('extra') && saved?.extra_ref && !entering && (
            <FormSection title="Settings">
              {outside ? (
                <Callout tone="info" title="The settings are set outside Brokoli">
                  They are read from <code>{outside.ref}</code>. Change them there.
                </Callout>
              ) : (
                <div className="ws-stored">
                  <div>
                    <strong>Stored and encrypted</strong>
                    <p>{storedSettings(draft.type)} Nobody can read them back, also not here. They stay as they are when you save.</p>
                  </div>
                  <Button size="sm" onClick={() => set({ replace_settings: true })}>
                    Enter them again
                  </Button>
                </div>
              )}
            </FormSection>
          )}
          {entering && draft.replace_settings && (
            <Callout tone="warning" title="What you enter replaces all stored settings">
              <p>Fill in everything the connection needs, secrets too.</p>
              <Button size="sm" onClick={() => set({ replace_settings: false, settings: {}, extra: '' })}>
                Keep the stored ones
              </Button>
            </Callout>
          )}

          {(has('host') || has('schema') || entering) && (
            <FormSection title="Where it is">
              {has('host') && (
                <div className={has('port') ? 'ws-row' : undefined}>
                  <Field label={draft.type === 'sqlite' ? 'Database file' : 'Host'} hint={draft.type === 'http' && draft.host.includes('://') ? 'Enter the host alone, without http:// or https://. The port decides which one it is.' : undefined}>
                    <Input name="host" mono value={draft.host} placeholder={draft.type === 'sqlite' ? '/data/app.db' : HOST_EXAMPLE[draft.type] ?? 'db.internal.example.com'} onChange={(e) => set({ host: e.target.value })} />
                  </Field>
                  {has('port') && (
                    <Field label="Port" error={problems.port}>
                      <Input name="port" mono inputMode="numeric" value={draft.port} placeholder={DEFAULT_PORT[draft.type] ?? ''} onChange={(e) => set({ port: e.target.value.trim() })} />
                    </Field>
                  )}
                </div>
              )}
              {has('schema') && (
                <Field label={SCHEMA_LABEL[draft.type]?.label ?? 'Database'}>
                  <Input name="schema" mono value={draft.schema} placeholder={SCHEMA_LABEL[draft.type]?.example ?? 'analytics'} onChange={(e) => set({ schema: e.target.value })} />
                </Field>
              )}
              {settingFields('where')}
              {has('host_key') && <HostKeyFields draft={draft} saved={saved} onChange={set} />}
              {native.required && <NativeDriverFields draft={draft} label={label} native={native} problems={problems} onChange={set} />}
            </FormSection>
          )}

          {signsIn && (
            <FormSection title="Sign in">
              {has('login') && (
                <Field label="Username">
                  <Input name="login" value={draft.login} autoComplete="off" onChange={(e) => set({ login: e.target.value })} />
                </Field>
              )}
              {has('password') && (
                <PasswordField draft={draft} saved={saved} problems={problems} label={draft.type === 'databricks' ? 'Access token' : 'Password'} placeholder={draft.type === 'databricks' ? 'dapi...' : undefined} secretStores={secretStores} onChange={set} />
              )}
              {settingFields('sign-in')}
            </FormSection>
          )}

          <details className="ws-advanced" open={advanced} onToggle={(e) => setAdvanced(e.currentTarget.open)}>
            <summary>
              <ChevronRight size={15} aria-hidden="true" /> Advanced
            </summary>
            <FormSection title="Limits and options" about="Most connections need none of these.">
              <Field label="Steps at the same time" error={problems.max_concurrent} hint="How many steps may use this connection at once, over all servers. The others wait.">
                <Input name="max_concurrent" inputMode="numeric" value={draft.max_concurrent} placeholder="No limit" onChange={(e) => set({ max_concurrent: e.target.value.trim() })} />
              </Field>
              {settingFields('advanced')}
              {native.offered && !native.required && <NativeDriverFields draft={draft} label={label} native={native} problems={problems} onChange={set} />}
              {entering && <OtherSettings draft={draft} problems={problems} secretStores={secretStores} onChange={set} />}
            </FormSection>
          </details>
        </fieldset>

        <div ref={outcome} className="ws-outcome" aria-live="polite">
          {error && (
            <Callout tone="danger" title="Not saved">
              {error}
            </Callout>
          )}
          {test && <TestResult result={test} />}
          {test?.host_key && !test.success && canEdit && !draft.skip_host_key_check && test.host_key !== draft.host_key.trim() && (
            <Callout tone="warning" title="Is this the right server?">
              <p>
                It presented <code>{test.host_key}</code>. Confirm this key with whoever runs the server, by phone or in their documentation, before you use it.
              </p>
              <Button size="sm" onClick={() => set({ host_key: test.host_key })}>
                Use this key
              </Button>
            </Callout>
          )}
        </div>
      </form>
    </Modal>
  )
}

/** What the stored settings of a type are, for a person who cannot see them. */
function storedSettings(type: string) {
  const names = settingsOf(type).filter((f) => f.kind !== 'switch' && f.place !== 'advanced')
  return names.length > 1 ? `They can hold: ${names.map((f) => f.label).join(', ')}.` : ''
}
