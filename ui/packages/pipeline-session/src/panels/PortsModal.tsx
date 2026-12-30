import { useState } from 'react'
import { Button, Field, Modal, Select } from '@brokoli/ui'
import type { EdgePorts } from '../document'

const names = (choices: EdgePorts[], side: keyof EdgePorts) => [
  ...new Set(choices.map((c) => c[side]).filter((name) => name !== undefined)),
]

/** Asks which output goes to which input, when an edge has more than one of them to choose from. */
export function PortsModal({
  from,
  to,
  choices,
  onClose,
  onConnect,
}: {
  from: string
  to: string
  choices: EdgePorts[]
  onClose: () => void
  onConnect: (ports: EdgePorts) => void
}) {
  const [picked, setPicked] = useState(choices[0])
  const outputs = names(choices, 'from_port')
  const inputs = names(choices, 'to_port')
  return (
    <Modal
      title="What does this connection carry?"
      description={`${from} to ${to}`}
      size="sm"
      onClose={onClose}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={() => onConnect(picked)}>
            Connect
          </Button>
        </>
      }
    >
      <div className="ps-form-fields">
        {outputs.length > 0 && (
          <Field label={`Output of ${from}`}>
            <Select
              value={picked.from_port}
              onChange={(e) => setPicked({ ...picked, from_port: e.target.value })}
            >
              {outputs.map((name) => (
                <option key={name}>{name}</option>
              ))}
            </Select>
          </Field>
        )}
        {inputs.length > 0 && (
          <Field label={`Input of ${to}`}>
            <Select
              value={picked.to_port}
              onChange={(e) => setPicked({ ...picked, to_port: e.target.value })}
            >
              {inputs.map((name) => (
                <option key={name}>{name}</option>
              ))}
            </Select>
          </Field>
        )}
      </div>
    </Modal>
  )
}
