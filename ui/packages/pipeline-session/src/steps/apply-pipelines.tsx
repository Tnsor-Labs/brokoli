import { Workflow } from 'lucide-react'
import { CheckField, NumberField, Section, SelectField, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'

function ApplyPipelines({ ctx }: TypeFormProps) {
  return (
    <Section
      title="Generated pipelines"
      description="One input row per pipeline: a key that names it from run to run, and its definition in pipeline. It acts with the permissions of whoever last saved this pipeline."
    >
      <SelectField
        ctx={ctx}
        name="apply"
        label="Changes"
        defaultLabel="review each change"
        options={[
          { value: 'review', label: 'Review each change' },
          { value: 'auto', label: 'Apply automatically' },
        ]}
        hint="With review, new pipelines start paused and changes wait as change requests."
      />
      <NumberField
        ctx={ctx}
        name="max_pipelines"
        label="Most pipelines"
        defaultValue={100}
        min={1}
      />
      <NumberField
        ctx={ctx}
        name="max_nodes"
        label="Most nodes per pipeline"
        defaultValue={500}
        min={1}
      />
      <CheckField
        ctx={ctx}
        name="allow_empty"
        label="Allow an empty result"
        description="An empty result retires every pipeline this one made. Without this, the run fails instead."
      />
      <CheckField
        ctx={ctx}
        name="run_on_input_change"
        label="Run when the input changes"
        description="Runs after another pipeline in this workspace writes a file or table that this one reads. Its schedule still applies."
      />
    </Section>
  )
}

export const applyPipelines: StepType = {
  type: 'apply_pipelines',
  label: 'Apply Pipelines',
  glyph: Workflow,
  description: 'Create and update pipelines from the definitions in its input',
  family: 'control',
  input: true,
  output: true,
  maxInputs: 1,
  group: 'Flow control',
  Form: ApplyPipelines,
}
