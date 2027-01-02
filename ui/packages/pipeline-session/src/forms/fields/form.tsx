import type { ReactNode } from 'react'
import type { PipelineEdge, PipelineNode } from '@brokoli/api'

export type FormCtx = {
  node: PipelineNode
  readonly: boolean
  get: (key: string) => unknown
  /** One merged patch per user action; a string key coalesces keystrokes into one undo step. */
  set: (patch: Record<string, unknown>, historyKey?: string | boolean) => void
}

export type TypeFormProps = { ctx: FormCtx; nodes: PipelineNode[]; edges: PipelineEdge[] }

export const str = (v: unknown) =>
  typeof v === 'string' ? v : v === undefined || v === null ? '' : String(v)

export function Section({
  title,
  description,
  children,
}: {
  title: string
  description?: ReactNode
  children: ReactNode
}) {
  return (
    <section className="ps-form-section">
      <header>
        <h4>{title}</h4>
        {description && <p>{description}</p>}
      </header>
      <div className="ps-form-fields">{children}</div>
    </section>
  )
}
