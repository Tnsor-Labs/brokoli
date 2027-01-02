import { Package } from 'lucide-react'
import { Callout } from '@brokoli/ui'
import { NumberField, Section, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'

function Task({ ctx }: TypeFormProps) {
  const bundle = ctx.get('task_bundle') as { digest?: string; format?: string } | undefined
  return (
    <>
      <Section
        title="Task bundle"
        description="Task nodes are authored and published with the Python or TypeScript SDK."
      >
        {bundle?.digest ? (
          <dl className="ps-facts">
            <dt>Digest</dt>
            <dd className="bk-mono">{bundle.digest}</dd>
            <dt>Format</dt>
            <dd className="bk-mono">{bundle.format ?? 'unknown'}</dd>
          </dl>
        ) : (
          <Callout tone="danger">This task node has no bundle and cannot run.</Callout>
        )}
        {ctx.node.interface && (
          <pre className="ps-json-preview">{JSON.stringify(ctx.node.interface, null, 2)}</pre>
        )}
      </Section>
      <Section title="Limits">
        <NumberField ctx={ctx} name="timeout" label="Timeout (seconds)" defaultValue={30} min={1} />
        <NumberField
          ctx={ctx}
          name="max_memory_mb"
          label="Memory limit (MB)"
          defaultValue="server limit"
          min={1}
        />
        <NumberField
          ctx={ctx}
          name="max_cpu_seconds"
          label="CPU limit (seconds)"
          defaultValue="server limit"
          min={1}
        />
      </Section>
    </>
  )
}

// Authored through the SDKs: it is shown and edited, and not offered for adding.
export const task: StepType = {
  type: 'task',
  label: 'Task',
  glyph: Package,
  description: 'Run a packaged task bundle (Python, Node, JVM and more)',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: -1,
  Form: Task,
  ownsTimeout: true,
}
