import { Boxes } from 'lucide-react'
import { ConnectionField, NumberField, Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'
import { dots, line } from './words'

const DBT_TYPES = ['postgres', 'mysql', 'clickhouse']

function Dbt({ ctx }: TypeFormProps) {
  const conn = str(ctx.get('conn_id'))
  return (
    <>
      <Section title="Command">
        <SelectField
          ctx={ctx}
          name="command"
          label="Command"
          options={['run', 'test', 'build', 'seed', 'snapshot', 'compile', 'ls']}
          defaultLabel="run"
        />
        <TextField
          ctx={ctx}
          name="select"
          label="Select models"
          mono
          placeholder="All models"
          hint="dbt selection syntax, passed as --select."
        />
        <TextField ctx={ctx} name="project_dir" label="Project directory" mono placeholder="." />
      </Section>
      <Section title="Warehouse">
        <ConnectionField
          ctx={ctx}
          types={DBT_TYPES}
          noneLabel="Use the project's own profiles.yml"
          hint="With a connection, Brokoli writes the dbt profile for you."
        />
        {conn ? (
          <>
            <TextField ctx={ctx} name="target_schema" label="Schema to build into" mono required />
            <TextField
              ctx={ctx}
              name="output_model"
              label="Output model"
              mono
              placeholder="Optional"
              hint="Hands this model's table to downstream nodes."
            />
          </>
        ) : (
          <TextField
            ctx={ctx}
            name="target"
            label="Profile target"
            mono
            placeholder="The profile's default"
          />
        )}
        {conn && ctx.get('profiles_dir') !== undefined && (
          <p className="ps-form-warning">
            A profiles directory is set; it takes precedence over the connection.
          </p>
        )}
      </Section>
      <Section title="Advanced">
        <TextField ctx={ctx} name="profiles_dir" label="Profiles directory" mono />
        <TextField
          ctx={ctx}
          name="profile"
          label="Profile name"
          mono
          placeholder="From dbt_project.yml"
        />
        <NumberField ctx={ctx} name="threads" label="Threads" defaultValue={4} min={1} />
        <TextField
          ctx={ctx}
          name="vars"
          label="Variables"
          multiline
          mono
          rows={3}
          placeholder="{key: value}"
          hint="YAML or JSON, passed as --vars."
        />
      </Section>
    </>
  )
}

export const dbt: StepType = {
  type: 'dbt',
  label: 'dbt',
  glyph: Boxes,
  description: 'Run a dbt command against a project',
  family: 'integration',
  input: false,
  output: true,
  maxInputs: 0,
  group: 'Extensions',
  says: (c) => dots(line(c.command), line(c.select)),
  Form: Dbt,
}
