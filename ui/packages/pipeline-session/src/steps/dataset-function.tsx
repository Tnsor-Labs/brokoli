import { Field, Input } from '@brokoli/ui'
import { NumberField, ScriptField, Section, type TypeFormProps } from '../forms/fields'

export function DatasetFunction({ ctx }: TypeFormProps) {
  const fn = (ctx.get('function') as { name?: string; script?: string } | undefined) ?? {}
  const setFn = (patch: Record<string, unknown>, key?: string) =>
    ctx.set(
      {
        function: Object.fromEntries(
          Object.entries({ ...fn, ...patch }).filter(([, v]) => v !== undefined && v !== ''),
        ),
      },
      key,
    )
  return (
    <Section title="Function">
      <Field label="Function name" required error={!fn.name ? 'Required' : undefined}>
        <Input
          mono
          value={fn.name ?? ''}
          onChange={(e) => setFn({ name: e.target.value }, `field:${ctx.node.id}:fn`)}
        />
      </Field>
      <ScriptField
        ctx={{
          ...ctx,
          get: (k) => (k === '__fn_script' ? fn.script : ctx.get(k)),
          set: (patch) => setFn({ script: patch.__fn_script }),
        }}
        name="__fn_script"
        label="Function script"
        language="python"
        required
      />
      <NumberField ctx={ctx} name="timeout" label="Timeout (seconds)" defaultValue={30} min={1} />
    </Section>
  )
}
