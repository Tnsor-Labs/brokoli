import { Terminal } from 'lucide-react'
import { MapField, ScriptField, Section, TextField, type TypeFormProps } from '../forms/fields'
import type { StepType } from './step'
import { line } from './words'

function Bash({ ctx }: TypeFormProps) {
  return (
    <>
      <Section
        title="Command"
        description="Runs on the worker as a trusted shell command. Do not use this node for untrusted pipeline authors."
      >
        <ScriptField ctx={ctx} name="command" label="Bash command" language="bash" required />
        <TextField
          ctx={ctx}
          name="working_dir"
          label="Working directory"
          mono
          placeholder="A private temporary directory"
          hint="Must be inside the worker's allowed data directories. Without it, the command gets a private directory that is removed afterwards."
        />
      </Section>
      <Section
        title="Environment"
        description="Added to the filtered worker environment. Values may use ${param.*} and ${var.*}; this is how they reach the command."
      >
        <MapField ctx={ctx} name="env" label="Environment variables" addLabel="Add variable" />
      </Section>
    </>
  )
}

export const bash: StepType = {
  type: 'bash',
  label: 'Bash Operator',
  glyph: Terminal,
  description: 'Run a trusted Bash command on the worker',
  family: 'integration',
  input: true,
  output: true,
  maxInputs: 1,
  group: 'Extensions',
  says: (c) => line(c.command),
  Form: Bash,
}
