import { useEffect, useState, type ReactNode } from 'react'
import { Checkbox, Field, Input, Select, Textarea } from '@brokoli/ui'
import { TemplatePreview } from '../TemplatePreview'
import { type FormCtx, str } from './form'

export function TextField({
  ctx,
  name,
  label,
  placeholder,
  hint,
  required,
  mono,
  multiline,
  rows = 4,
  templatable,
}: {
  ctx: FormCtx
  name: string
  label: string
  placeholder?: string
  hint?: ReactNode
  required?: boolean
  mono?: boolean
  multiline?: boolean
  rows?: number
  /** Show a live preview and date-filter validation of the field's ${...} variables. */
  templatable?: boolean
}) {
  const value = str(ctx.get(name))
  const error = required && !value.trim() ? 'Required' : undefined
  const onChange = (v: string) => ctx.set({ [name]: v }, `field:${ctx.node.id}:${name}`)
  const field = (
    <Field label={label} hint={hint} error={error} required={required}>
      {multiline ? (
        <Textarea
          value={value}
          rows={rows}
          mono={mono}
          placeholder={placeholder}
          onChange={(e) => onChange(e.target.value)}
        />
      ) : (
        <Input
          value={value}
          mono={mono}
          placeholder={placeholder}
          onChange={(e) => onChange(e.target.value)}
        />
      )}
    </Field>
  )
  if (!templatable) return field
  return (
    <div className="ps-templatable">
      {field}
      <TemplatePreview value={value} />
    </div>
  )
}

/*
 * Numbers are written as JSON numbers because Go reads them as float64; a
 * numeric string would be silently ignored. An empty field removes the key
 * so the server default applies, and the placeholder says what that is.
 */
export function NumberField({
  ctx,
  name,
  label,
  defaultValue,
  min,
  max,
  step = 1,
  hint,
}: {
  ctx: FormCtx
  name: string
  label: string
  defaultValue?: number | string
  min?: number
  max?: number
  step?: number
  hint?: ReactNode
}) {
  const stored = ctx.get(name)
  const [text, setText] = useState(typeof stored === 'number' ? String(stored) : '')
  useEffect(() => {
    setText(typeof stored === 'number' ? String(stored) : '')
  }, [stored])
  const n = Number(text)
  const error =
    text !== '' && !Number.isFinite(n)
      ? 'Enter a number'
      : min !== undefined && text !== '' && n < min
        ? `At least ${min}`
        : max !== undefined && text !== '' && n > max
          ? `At most ${max}`
          : typeof stored === 'string'
            ? `The saved value "${stored}" is text and is ignored by the server; enter a number.`
            : undefined
  return (
    <Field label={label} hint={hint} error={error}>
      <Input
        type="number"
        inputMode="decimal"
        value={text}
        min={min}
        max={max}
        step={step}
        placeholder={defaultValue !== undefined ? `Default: ${defaultValue}` : undefined}
        onChange={(e) => {
          const raw = e.target.value
          setText(raw)
          if (raw === '') ctx.set({ [name]: undefined }, `field:${ctx.node.id}:${name}`)
          else if (Number.isFinite(Number(raw)))
            ctx.set({ [name]: Number(raw) }, `field:${ctx.node.id}:${name}`)
        }}
      />
    </Field>
  )
}

export function SelectField({
  ctx,
  name,
  label,
  options,
  defaultLabel,
  hint,
  required,
}: {
  ctx: FormCtx
  name: string
  label: string
  options: (string | { value: string; label: string })[]
  /** Shown as the empty choice, naming what the server does when the key is absent. */
  defaultLabel?: string
  hint?: ReactNode
  required?: boolean
}) {
  const value = str(ctx.get(name))
  const opts = options.map((o) => (typeof o === 'string' ? { value: o, label: o } : o))
  const unknown = value && !opts.some((o) => o.value === value)
  return (
    <Field
      label={label}
      hint={hint}
      required={required}
      error={
        unknown
          ? `"${value}" is not a value this editor knows; the server may reject it.`
          : undefined
      }
    >
      <Select value={value} onChange={(e) => ctx.set({ [name]: e.target.value })}>
        <option value="">{defaultLabel ? `Default: ${defaultLabel}` : 'Choose...'}</option>
        {unknown && <option value={value}>{value}</option>}
        {opts.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </Select>
    </Field>
  )
}

export function CheckField({
  ctx,
  name,
  label,
  description,
}: {
  ctx: FormCtx
  name: string
  label: string
  description?: ReactNode
}) {
  return (
    <Checkbox
      label={label}
      description={description}
      checked={Boolean(ctx.get(name))}
      onChange={(e) => ctx.set({ [name]: e.target.checked || undefined })}
    />
  )
}
