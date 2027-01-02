import { Checkbox, Field, Input, Select, Textarea } from '@brokoli/ui'
import type { Problems } from './draft'
import { settingsOf, type Place, type SettingField, type Settings } from './settings'

/** The settings of a type that belong in one part of the form. */
export function SettingFields({
  type,
  place,
  values,
  problems,
  onChange,
}: {
  type: string
  place: Place
  values: Settings
  problems: Problems
  onChange: (values: Settings) => void
}) {
  return settingsOf(type)
    .filter((f) => f.place === place)
    .map((f) => (
      <SettingControl key={f.key} field={f} value={values[f.key] ?? ''} problem={problems[`settings.${f.key}`]} onChange={(v) => onChange({ ...values, [f.key]: v })} />
    ))
}

function SettingControl({ field: f, value, problem, onChange }: { field: SettingField; value: string; problem?: string; onChange: (value: string) => void }) {
  const name = `settings.${f.key}`
  if (f.kind === 'switch')
    return <Checkbox name={name} label={f.label} description={f.hint} checked={value === 'true'} onChange={(e) => onChange(e.target.checked ? 'true' : '')} />
  const props = { name, value, placeholder: f.placeholder, autoComplete: f.kind === 'secret' ? 'new-password' : 'off' }
  return (
    <Field label={f.label} required={f.required} hint={f.hint} error={problem}>
      {f.kind === 'choice' ? (
        <Select name={name} value={value} onChange={(e) => onChange(e.target.value)}>
          <option value="">{f.unset}</option>
          {f.choices!.map((c) => (
            <option key={c.value} value={c.value}>
              {c.label}
            </option>
          ))}
        </Select>
      ) : f.kind === 'lines' ? (
        <Textarea mono rows={4} spellCheck={false} {...props} onChange={(e) => onChange(e.target.value)} />
      ) : (
        <Input mono={f.kind !== 'secret'} type={f.kind === 'secret' ? 'password' : 'text'} {...props} onChange={(e) => onChange(e.target.value)} />
      )}
    </Field>
  )
}
