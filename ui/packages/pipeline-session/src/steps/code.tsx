import { Code2 } from 'lucide-react'
import { Callout } from '@brokoli/ui'
import { NumberField, ScriptField, Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'
import { trimmed } from './words'

function Code({ ctx }: TypeFormProps) {
  const language = str(ctx.get('language')) || 'python'
  const bundle = ctx.get('task_bundle') as { digest?: string } | undefined
  return (
    <>
      <Section title="Script">
        <SelectField
          ctx={ctx}
          name="language"
          label="Language"
          defaultLabel="Python"
          options={[
            { value: 'python', label: 'Python' },
            { value: 'typescript', label: 'TypeScript' },
          ]}
        />
        {bundle ? (
          <Callout tone="info" title="Runs a task bundle">
            This node runs the packaged bundle{' '}
            {bundle.digest ? <code>{bundle.digest.slice(0, 19)}</code> : ''} published by an SDK. A
            script cannot be added alongside it.
          </Callout>
        ) : (
          <ScriptField
            ctx={ctx}
            name="script"
            label="Script"
            language={language === 'typescript' ? 'typescript' : 'python'}
            required
          />
        )}
        {language === 'typescript' ? (
          <TextField
            ctx={ctx}
            name="node_path"
            label="Node.js executable"
            mono
            placeholder="Detected automatically (Node 20 or newer)"
          />
        ) : (
          <TextField
            ctx={ctx}
            name="python_path"
            label="Python executable"
            mono
            placeholder="python3, or /path/to/venv/bin/python"
          />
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

export const code: StepType = {
  type: 'code',
  label: 'Code',
  glyph: Code2,
  description: 'Run a Python or TypeScript script over the rows',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: 1,
  group: 'Processing',
  says: (c) =>
    trimmed(c.script) || c.task_bundle
      ? ({ typescript: 'TypeScript', javascript: 'JavaScript' }[trimmed(c.language)] ?? 'Python')
      : '',
  Form: Code,
  ownsTimeout: true,
}
