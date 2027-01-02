import { Merge } from 'lucide-react'
import { Callout, Field, Input } from '@brokoli/ui'
import { joinOutputSchema, outputSchemaForNode, type DatasetSchema } from '../schema'
import { Section, SelectField, TextField, str, type FormCtx, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'
import { dots, trimmed } from './words'

function Join({ ctx, nodes, edges }: TypeFormProps) {
  const inputEdges = edges.filter((e) => e.to === ctx.node.id)
  const inputs = inputEdges.map((e) => nodes.find((n) => n.id === e.from)?.name ?? e.from)
  const leftSchema = inputEdges[0]
    ? outputSchemaForNode(inputEdges[0].from, nodes, edges)
    : undefined
  const rightSchema = inputEdges[1]
    ? outputSchemaForNode(inputEdges[1].from, nodes, edges)
    : undefined
  const preview = joinOutputSchema(leftSchema, rightSchema, ctx.node.config ?? {})
  const leftKey = str(ctx.get('left_key'))
  const rightKey = str(ctx.get('right_key')) || leftKey
  const keyError = (schema: DatasetSchema | undefined, key: string, side: string) =>
    schema && key && !schema.columns.some((column) => column.name === key)
      ? `${side} key is not in the declared columns.`
      : undefined
  return (
    <>
      <Section
        title="Join"
        description={
          inputs.length === 2
            ? `Left: ${inputs[0]}. Right: ${inputs[1]}. The first connection made is the left side.`
            : 'Connect exactly two inputs. The first connection made is the left side.'
        }
      >
        <SelectField
          ctx={ctx}
          name="join_type"
          label="Join type"
          defaultLabel="inner"
          options={[
            { value: 'inner', label: 'Inner (matching rows only)' },
            { value: 'left', label: 'Left (all left rows)' },
            { value: 'right', label: 'Right (all right rows)' },
            { value: 'full', label: 'Full (all rows)' },
          ]}
        />
        <SchemaKeyField
          ctx={ctx}
          name="left_key"
          label="Left key column"
          schema={leftSchema}
          error={keyError(leftSchema, leftKey, 'Left')}
          placeholder="customer_id"
          required
        />
        <SchemaKeyField
          ctx={ctx}
          name="right_key"
          label="Right key column"
          schema={rightSchema}
          error={keyError(rightSchema, rightKey, 'Right')}
          placeholder="Same as the left key"
          hint="Right-side columns with a clashing name get a right_ prefix."
        />
        <SelectField
          ctx={ctx}
          name="collision_policy"
          label="Name collisions"
          defaultLabel="prefix right-side columns"
          options={[
            { value: 'error', label: 'Reject collisions' },
            { value: 'prefix', label: 'Prefix with right_' },
            { value: 'alias', label: 'Prefix with an alias' },
          ]}
        />
        {str(ctx.get('collision_policy')) === 'alias' && (
          <TextField
            ctx={ctx}
            name="right_alias"
            label="Right-side alias"
            mono
            required
            placeholder="right_customer"
          />
        )}
      </Section>
      <Section
        title="Output schema"
        description="Derived from declared upstream schemas. Runtime-inferred columns appear after the join runs."
      >
        {preview.error ? (
          <Callout tone="danger" title="Output schema cannot be derived">
            {preview.error}
          </Callout>
        ) : preview.columns ? (
          <SchemaColumns columns={preview.columns} />
        ) : (
          <p className="ps-form-note">
            Declare schemas on both inputs to preview the join output here.
          </p>
        )}
      </Section>
    </>
  )
}

function SchemaKeyField({
  ctx,
  name,
  label,
  schema,
  error,
  placeholder,
  hint,
  required,
}: {
  ctx: FormCtx
  name: string
  label: string
  schema?: DatasetSchema
  error?: string
  placeholder?: string
  hint?: string
  required?: boolean
}) {
  const value = str(ctx.get(name))
  const list = `${ctx.node.id}-${name}-columns`
  return (
    <>
      <Field
        label={label}
        hint={hint}
        error={error || (required && !value.trim() ? 'Required' : undefined)}
        required={required}
      >
        <Input
          value={value}
          mono
          placeholder={placeholder}
          list={schema ? list : undefined}
          onChange={(event) =>
            ctx.set({ [name]: event.target.value }, `field:${ctx.node.id}:${name}`)
          }
        />
      </Field>
      {schema && (
        <datalist id={list}>
          {schema.columns.map((column) => (
            <option key={column.name} value={column.name} />
          ))}
        </datalist>
      )}
    </>
  )
}

function SchemaColumns({ columns }: { columns: { name: string; type?: { kind?: string } }[] }) {
  return (
    <dl className="ps-schema-columns">
      {columns.map((column) => (
        <div key={column.name}>
          <dt>
            <code>{column.name}</code>
          </dt>
          <dd>{column.type?.kind ?? 'unknown'}</dd>
        </div>
      ))}
    </dl>
  )
}

export const join: StepType = {
  type: 'join',
  label: 'Join',
  glyph: Merge,
  description: 'Combine two inputs on a key column',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: 2,
  group: 'Processing',
  says: (c) => {
    const [left, right] = [trimmed(c.left_key), trimmed(c.right_key)]
    if (!left) return ''
    return dots(
      trimmed(c.join_type) || 'inner',
      right && right !== left ? `${left} = ${right}` : `on ${left}`,
    )
  },
  Form: Join,
}
