import type { Connection } from '@brokoli/api'
import { Callout, Field, Input, SegmentedControl } from '@brokoli/ui'
import { SecretRefPicker } from '../secret-stores/SecretRefPicker'
import { isSecretRef } from '../secret-stores/reference'
import type { useSecretStores } from '../secret-stores/useSecretStores'
import { externalSecret } from './catalog'
import type { Draft, Problems } from './draft'

/** The password: typed and stored by Brokoli, read from a secret store, or set by an operator and only shown. */
export function PasswordField({
  draft,
  saved,
  problems,
  label,
  placeholder,
  secretStores,
  onChange,
}: {
  draft: Draft
  saved?: Connection
  problems: Problems
  label: string
  placeholder?: string
  secretStores: ReturnType<typeof useSecretStores>
  onChange: (patch: Partial<Draft>) => void
}) {
  const fromStore = isSecretRef(saved?.password_ref)
  const operators = fromStore ? null : externalSecret(saved?.password_ref)
  if (operators)
    return (
      <Callout tone="info" title="The password is set outside Brokoli">
        It is read from <code>{operators.ref}</code>. Change it there.
      </Callout>
    )
  const stored = Boolean(saved?.password_ref) && !fromStore
  return (
    <>
      {((secretStores.available && secretStores.stores.length > 0) || draft.password_source === 'store') && (
        <SegmentedControl
          label="Where the password comes from"
          size="sm"
          value={draft.password_source}
          onChange={(v) => onChange({ password_source: v })}
          options={[
            { value: 'stored', label: 'Stored in Brokoli' },
            { value: 'store', label: 'From a secret store' },
          ]}
        />
      )}
      {draft.password_source === 'store' ? (
        <>
          <SecretRefPicker idPrefix="ws-password-ref" stores={secretStores.stores} shapeOf={secretStores.shapeOf} value={draft.password_ref} onChange={(password_ref) => onChange({ password_ref })} />
          <p className="ws-muted">Read from your secret manager each time a run needs it, on the machine that runs the step. Brokoli never stores the value.</p>
        </>
      ) : (
        <Field
          label={label}
          error={problems.password}
          hint={
            fromStore
              ? 'It comes from a secret store now. Enter it to store it in Brokoli instead.'
              : stored
                ? 'Leave it empty to keep the stored one. It is encrypted and never shown again.'
                : 'It is encrypted and never shown again.'
          }
        >
          <Input name="password" type="password" autoComplete="new-password" value={draft.password} placeholder={stored ? 'Unchanged' : placeholder} onChange={(e) => onChange({ password: e.target.value })} />
        </Field>
      )}
    </>
  )
}
