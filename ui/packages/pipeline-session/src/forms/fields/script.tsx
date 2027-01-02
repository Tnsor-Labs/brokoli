import { useState, type ReactNode } from 'react'
import { Code2 } from 'lucide-react'
import { Button } from '@brokoli/ui'
import { CodeEditorModal, type CodeLanguage } from '../CodeEditorModal'
import { type FormCtx, str } from './form'

export function ScriptField({
  ctx,
  name,
  label,
  language,
  required,
  hint,
}: {
  ctx: FormCtx
  name: string
  label: string
  language: CodeLanguage
  required?: boolean
  hint?: ReactNode
}) {
  const [open, setOpen] = useState(false)
  const value = str(ctx.get(name))
  const lines = value.split('\n')
  return (
    <div className="bk-field">
      <div className="bk-field-label">
        <label>
          {label}
          {required && <span className="bk-field-required">*</span>}
        </label>
        <Button
          size="sm"
          variant="ghost"
          icon={<Code2 size={14} aria-hidden="true" />}
          onClick={() => setOpen(true)}
          disabled={false}
        >
          {ctx.readonly ? 'View' : value ? 'Edit' : 'Write'}
        </Button>
      </div>
      <button
        type="button"
        className="ps-script-preview"
        onClick={() => setOpen(true)}
        aria-label={`Open ${label} in the editor`}
      >
        {value ? (
          <pre>
            {lines.slice(0, 8).join('\n')}
            {lines.length > 8 ? `\n... ${lines.length - 8} more lines` : ''}
          </pre>
        ) : (
          <span>Nothing written yet. Click to open the editor.</span>
        )}
      </button>
      {required && !value.trim() && <small className="bk-field-error">Required</small>}
      {hint && <small className="bk-field-hint">{hint}</small>}
      {open && (
        <CodeEditorModal
          title={`${label}: ${ctx.node.name}`}
          language={language}
          value={value}
          readonly={ctx.readonly}
          onClose={() => setOpen(false)}
          onSave={(text) => {
            ctx.set({ [name]: text })
            setOpen(false)
          }}
        />
      )}
    </div>
  )
}
