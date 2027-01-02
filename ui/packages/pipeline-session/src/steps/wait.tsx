import { Hourglass } from 'lucide-react'
import { NumberField, Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'

function Wait({ ctx }: TypeFormProps) {
  const condition = str(ctx.get('condition'))
  return (
    <Section
      title="Wait for"
      description="The run is parked, without holding a run slot, until the condition is met or the timeout passes."
    >
      <SelectField
        ctx={ctx}
        name="condition"
        label="Condition"
        required
        options={[
          { value: 'file_exists', label: 'A file exists' },
          { value: 'http', label: 'A URL answers' },
          { value: 'interval_elapsed', label: 'The interval has ended' },
          { value: 'pipeline', label: 'Another pipeline succeeded' },
        ]}
      />
      {condition === 'file_exists' && (
        <TextField ctx={ctx} name="path" label="Path" mono required />
      )}
      {condition === 'http' && (
        <>
          <TextField ctx={ctx} name="url" label="URL" mono required />
          <NumberField ctx={ctx} name="expect_status" label="Expected status" defaultValue={200} />
        </>
      )}
      {condition === 'interval_elapsed' && (
        <TextField ctx={ctx} name="offset" label="Extra delay" mono placeholder="15m" />
      )}
      {condition === 'pipeline' && (
        <TextField ctx={ctx} name="pipeline_id" label="Pipeline" mono required hint="Its pipeline_id, or its internal id." />
      )}
      <TextField
        ctx={ctx}
        name="poll_interval"
        label="Check every"
        mono
        placeholder="30s"
        hint="A duration such as 30s, 5m or 1h."
      />
      <TextField
        ctx={ctx}
        name="timeout"
        label="Give up after"
        mono
        placeholder="6h"
        hint="A duration. This is the wait timeout, not a run attempt timeout."
      />
    </Section>
  )
}

// Authored through the SDKs: it is shown and edited, and not offered for adding.
export const wait: StepType = {
  type: 'wait',
  label: 'Wait',
  glyph: Hourglass,
  description: 'Park the run until a file, URL, interval or pipeline is ready',
  family: 'control',
  input: true,
  output: true,
  maxInputs: -1,
  Form: Wait,
  ownsTimeout: true,
}
