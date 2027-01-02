import { useState } from 'react'
import { Button, Field, Input, Textarea } from '@brokoli/ui'
import { EMPTY_REF, SecretRefPicker } from '../secret-stores/SecretRefPicker'
import { composeSecretRef, secretRefProblem, setExtraReference } from '../secret-stores/reference'
import type { useSecretStores } from '../secret-stores/useSecretStores'
import { DRIVER_OPTIONS } from './catalog'
import type { Draft, Problems } from './draft'
import { settingsOf } from './settings'

const PLACEHOLDER: Record<string, string> = {
  http: '{"headers": {"X-Tenant": "..."}}',
  generic: '{"webhook_url": "https://..."}',
}

/** Settings without a field of their own, as JSON. One value can come from a secret store. */
export function OtherSettings({ draft, problems, secretStores, onChange }: { draft: Draft; problems: Problems; secretStores: ReturnType<typeof useSecretStores>; onChange: (patch: Partial<Draft>) => void }) {
  const [open, setOpen] = useState(false)
  const [key, setKey] = useState('')
  const [ref, setRef] = useState(EMPTY_REF)
  const fields = settingsOf(draft.type).map((f) => f.key)
  const others = (DRIVER_OPTIONS[draft.type] ?? []).filter((o) => !fields.includes(o))
  const problem = !key ? 'Name the setting' : secretRefProblem(ref, secretStores.shapeOf(ref.store))
  const close = () => {
    setKey('')
    setRef(EMPTY_REF)
    setOpen(false)
  }
  return (
    <>
      <Field
        label={fields.length ? 'Other settings, as JSON' : 'Settings, as JSON'}
        error={problems.extra}
        hint={others.length ? `The driver also reads ${others.join(', ')}.` : 'They are encrypted and never shown again.'}
      >
        <Textarea name="extra" mono rows={3} spellCheck={false} value={draft.extra} placeholder={PLACEHOLDER[draft.type] ?? (others.length ? `{"${others[0]}": "..."}` : '{}')} onChange={(e) => onChange({ extra: e.target.value })} />
      </Field>
      {secretStores.available && secretStores.stores.length > 0 && !open && (
        <Button size="sm" variant="ghost" className="ws-start" onClick={() => setOpen(true)}>
          Read a setting from a secret store
        </Button>
      )}
      {open && (
        <div className="ws-secret-ref-builder">
          <Field label="Setting" required hint="For example secret_key or private_key.">
            <Input mono value={key} placeholder="secret_key" onChange={(e) => setKey(e.target.value.trim())} />
          </Field>
          <SecretRefPicker idPrefix="ws-extra-ref" stores={secretStores.stores} shapeOf={secretStores.shapeOf} value={ref} onChange={setRef} />
          <div className="ws-inline">
            <Button
              size="sm"
              disabled={Boolean(problem)}
              title={problem || undefined}
              onClick={() => {
                // A field of its own would win over the reference.
                onChange({ extra: setExtraReference(draft.extra, key, composeSecretRef(ref)), settings: { ...draft.settings, [key]: '' } })
                close()
              }}
            >
              Add to the settings
            </Button>
            <Button size="sm" variant="ghost" onClick={close}>
              Cancel
            </Button>
          </div>
        </div>
      )}
    </>
  )
}
