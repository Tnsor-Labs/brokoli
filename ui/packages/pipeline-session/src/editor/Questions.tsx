import { GitBranch } from 'lucide-react'
import type { PipelineEdge } from '@brokoli/api'
import { Button, Modal } from '@brokoli/ui'
import { portChoices } from '../document'
import type { Graph } from '../operations'
import { PortsModal } from '../panels/PortsModal'

/** What the editor cannot know about a new connection: which branch, or which of the named ports. */
export function Questions({
  graph,
  ask,
  onAnswer,
  onCancel,
}: {
  graph: Graph
  ask: { from: string; to: string }
  onAnswer: (edge: Omit<PipelineEdge, 'from' | 'to'>) => void
  onCancel: () => void
}) {
  const name = (id: string) => graph.nodes.find((n) => n.id === id)?.name ?? id
  if (graph.nodes.find((n) => n.id === ask.from)?.type !== 'condition')
    return (
      <PortsModal
        from={name(ask.from)}
        to={name(ask.to)}
        choices={portChoices(graph.nodes, graph.edges, ask.from, ask.to)}
        onClose={onCancel}
        onConnect={onAnswer}
      />
    )
  return (
    <Modal
      title="Which branch is this?"
      description={`Rows continue along this connection when the condition of ${name(ask.from)} gives the branch you choose.`}
      size="sm"
      onClose={onCancel}
      footer={
        <Button variant="ghost" onClick={onCancel}>
          Cancel
        </Button>
      }
    >
      <div className="ps-branch-choice">
        <button type="button" className="is-true" data-autofocus onClick={() => onAnswer({ condition: true })}>
          <GitBranch size={16} aria-hidden="true" />
          <strong>True</strong>
          <span>Runs when the condition holds</span>
        </button>
        <button type="button" className="is-false" onClick={() => onAnswer({ condition: false })}>
          <GitBranch size={16} aria-hidden="true" />
          <strong>False</strong>
          <span>Runs when it does not</span>
        </button>
      </div>
    </Modal>
  )
}
