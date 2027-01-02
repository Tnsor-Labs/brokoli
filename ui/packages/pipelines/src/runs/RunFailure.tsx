import { useState, type ReactNode } from 'react'
import type { Run } from '@brokoli/api'
import { Callout } from '@brokoli/ui'
import { failedStep, splitError } from './model'

/** Why a run failed, in one line with the step it was in; all that came with it on demand. */
export function RunFailure({ run, nodeNames, action }: { run: Run; nodeNames: Record<string, string>; action?: ReactNode }) {
  const [open, setOpen] = useState(false)
  const step = failedStep(run)
  const error = step?.error || run.error
  if (!error || run.status === 'cancelled') return null
  const { says, more } = splitError(error)
  return (
    <Callout tone="danger" title={step ? `${nodeNames[step.node_id] ?? step.node_id} failed` : 'The run failed'} action={action} className="rn-failure">
      <p>
        {says}{' '}
        {more && (
          <button type="button" className="bk-link" onClick={() => setOpen((v) => !v)} aria-expanded={open}>
            {open ? 'Show less' : 'Show all of it'}
          </button>
        )}
      </p>
      {open && <pre>{more}</pre>}
    </Callout>
  )
}
