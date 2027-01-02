import { useState, type ReactNode } from 'react'
import { Plus, Trash2 } from 'lucide-react'
import { Button, IconButton, Input } from '@brokoli/ui'
import { type FormCtx, str } from './form'

type Row = { id: number; key: string; value: string }
let rowSeq = 0

/** Editor for a string-to-string map, e.g. HTTP headers. Rows are local so renaming a key never merges rows mid-edit. */
export function MapEditor({
  value,
  onChange,
  keyPlaceholder = 'name',
  valuePlaceholder = 'value',
  addLabel = 'Add',
}: {
  value: Record<string, unknown> | undefined
  onChange: (next: Record<string, string> | undefined) => void
  keyPlaceholder?: string
  valuePlaceholder?: string
  addLabel?: string
}) {
  const [rows, setRows] = useState<Row[]>(() =>
    Object.entries(value ?? {}).map(([key, v]) => ({ id: ++rowSeq, key, value: str(v) })),
  )
  const commit = (next: Row[]) => {
    setRows(next)
    const entries = next.filter((r) => r.key.trim()).map((r) => [r.key.trim(), r.value] as const)
    onChange(entries.length ? Object.fromEntries(entries) : undefined)
  }
  const keys = rows.map((r) => r.key.trim()).filter(Boolean)
  const duplicate = keys.find((k, i) => keys.indexOf(k) !== i)
  return (
    <div className="ps-map">
      {rows.map((r) => (
        <div key={r.id} className="ps-map-row">
          <Input
            mono
            value={r.key}
            placeholder={keyPlaceholder}
            aria-label="Name"
            onChange={(e) =>
              commit(rows.map((x) => (x.id === r.id ? { ...x, key: e.target.value } : x)))
            }
          />
          <Input
            value={r.value}
            placeholder={valuePlaceholder}
            aria-label={`Value for ${r.key || 'entry'}`}
            onChange={(e) =>
              commit(rows.map((x) => (x.id === r.id ? { ...x, value: e.target.value } : x)))
            }
          />
          <IconButton
            size="sm"
            variant="danger"
            label="Remove"
            onClick={() => commit(rows.filter((x) => x.id !== r.id))}
          >
            <Trash2 size={14} aria-hidden="true" />
          </IconButton>
        </div>
      ))}
      <Button
        size="sm"
        variant="ghost"
        icon={<Plus size={14} aria-hidden="true" />}
        onClick={() => setRows([...rows, { id: ++rowSeq, key: '', value: '' }])}
      >
        {addLabel}
      </Button>
      {duplicate && (
        <p className="ps-form-warning">"{duplicate}" appears twice; only the last one is kept.</p>
      )}
    </div>
  )
}

export function MapField({
  ctx,
  name,
  label,
  hint,
  ...rest
}: {
  ctx: FormCtx
  name: string
  label: string
  hint?: ReactNode
  keyPlaceholder?: string
  valuePlaceholder?: string
  addLabel?: string
}) {
  const value = ctx.get(name)
  return (
    <div className="bk-field">
      <div className="bk-field-label">
        <label>{label}</label>
      </div>
      <MapEditor
        key={ctx.node.id}
        value={value && typeof value === 'object' ? (value as Record<string, unknown>) : undefined}
        onChange={(v) => ctx.set({ [name]: v })}
        {...rest}
      />
      {hint && <small className="bk-field-hint">{hint}</small>}
    </div>
  )
}
