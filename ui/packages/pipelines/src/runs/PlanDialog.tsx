import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { pipelineApi, type PhysicalWorkUnit } from '@brokoli/api'
import { Badge, LoadError, Modal, cx } from '@brokoli/ui'
import { keys } from '../keys'
import { Waiting } from './Waiting'

/** How the server will place the steps of the next run: what goes at the same time, and in how many parts. */
export function PlanDialog({ pipelineId, names, onClose }: { pipelineId: string; names: Record<string, string>; onClose: () => void }) {
  const [unit, setUnit] = useState<PhysicalWorkUnit | null>(null)
  const plan = useQuery({ queryKey: keys.plan(pipelineId), queryFn: () => pipelineApi.plan(pipelineId) })
  const data = plan.data
  return (
    <Modal size="xl" title="Execution plan" description="What runs at the same time, and in how many parts, before the data is known." onClose={onClose}>
      {plan.isPending && <Waiting label="Loading the plan" />}
      {plan.isError && <LoadError what="The plan" error={plan.error} onRetry={plan.refetch} />}
      {data && (
    <div className="bk-plan">
      <div className="bk-plan-stages">
        {data.stages.map((stage) => (
          <div key={stage.index} className="bk-plan-stage">
            <span className="bk-plan-stage-label">Stage {stage.index + 1}</span>
            {stage.work_units.map((u) => (
              <button
                key={u.logical_node_id}
                type="button"
                className={cx('bk-plan-unit', unit?.logical_node_id === u.logical_node_id && 'is-selected')}
                onClick={() => setUnit(unit?.logical_node_id === u.logical_node_id ? null : u)}
              >
                <i className={u.runtime_resolved ? 'is-dynamic' : ''} aria-hidden="true" />
                <strong>{names[u.logical_node_id] ?? u.logical_node_id}</strong>
                <small>
                  {u.runtime_resolved ? 'as many parts as the data needs' : `${u.static_instance_count} part${u.static_instance_count === 1 ? '' : 's'}`}
                </small>
              </button>
            ))}
          </div>
        ))}
      </div>
      {unit && (
        <div className="bk-plan-detail">
          <strong>
            {names[unit.logical_node_id] ?? unit.logical_node_id} <Badge>{unit.node_type}</Badge>
          </strong>
          <p>{unit.explain}</p>
          <dl>
            <dt>Retry scope</dt>
            <dd>{unit.retry_scope}</dd>
            <dt>Instance key</dt>
            <dd className="bk-mono">{unit.instance_key_template || 'single'}</dd>
            {unit.concurrency_group && (
              <>
                <dt>Pool</dt>
                <dd>{unit.concurrency_group}</dd>
              </>
            )}
            {unit.max_concurrency ? (
              <>
                <dt>Max concurrency</dt>
                <dd>{unit.max_concurrency}</dd>
              </>
            ) : null}
          </dl>
        </div>
      )}
    </div>
      )}
    </Modal>
  )
}
