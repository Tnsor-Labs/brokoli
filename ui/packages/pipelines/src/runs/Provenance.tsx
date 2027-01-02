import { useQuery } from '@tanstack/react-query'
import { ArrowRight, Database } from 'lucide-react'
import { runApi, shortId, type DatasetFact, type PipelineNode, type Run } from '@brokoli/api'
import { stepLine } from '@brokoli/pipeline-session'
import { EmptyState, LoadError, formatNumber } from '@brokoli/ui'
import { keys } from '../keys'
import { Waiting } from './Waiting'
import { columnChanges, counterpart, sameData, sinceThen, stepFacts, type StepFacts } from './facts'
import { stepsInOrder } from './model'

/*
 * What a run really read and made, step by step, next to the last run before it that succeeded:
 * the answer to "where does this number come from" and "what is different today".
 */
export function Provenance({
  run,
  before,
  step,
  nodes,
  nodeNames,
  changedSince,
}: {
  run: Run
  before: Run | undefined
  step: string | null
  nodes: PipelineNode[]
  nodeNames: Record<string, string>
  /** The pipeline was saved after this run started. */
  changedSince: boolean
}) {
  const now = useQuery({ queryKey: keys.runProvenance(run.id), queryFn: () => runApi.provenance(run.id) })
  // To compare with: without it the page says what there is, and no more.
  const then = useQuery({ queryKey: keys.runProvenance(before?.id ?? ''), queryFn: () => runApi.provenance(before!.id), enabled: Boolean(before) })
  if (now.isPending) return <Waiting label="Loading what the run read and made" />
  if (now.isError) return <LoadError what="What the run read and made" error={now.error} onRetry={now.refetch} />

  const all = new Map(now.data.nodes.map((n) => [n.node_id, stepFacts(n)]))
  const other = new Map((then.data?.nodes ?? []).map((n) => [n.node_id, stepFacts(n)]))
  const shown = stepsInOrder(run, nodes).filter((s) => all.has(s.id) && (!step || s.id === step))
  if (!shown.length)
    return (
      <EmptyState title={now.data.recorded ? 'This step read and made nothing that was recorded' : 'Nothing was recorded for this run'}>
        {now.data.recorded
          ? 'It did not run, or it failed before it had made anything.'
          : 'A run records what each step read and made when the step succeeds.'}
      </EmptyState>
    )
  return (
    <div className="rn-prov">
      <p className="bk-muted">
        What each step read and made in this run
        {then.data?.recorded ? (
          <>
            , compared with run <span className="bk-mono">{shortId(before!.id)}</span>, the last one before it that succeeded
          </>
        ) : null}
        .{changedSince && ' The pipeline was saved again since: names and places are as they are now.'}
      </p>
      <ol>
        {shown.map((s) => (
          <StepProvenance key={s.id} name={s.name} facts={all.get(s.id)!} other={other} settings={nodes.find((n) => n.id === s.id)} nodeNames={nodeNames} />
        ))}
      </ol>
    </div>
  )
}

function StepProvenance({
  name,
  facts,
  other,
  settings,
  nodeNames,
}: {
  name: string
  facts: StepFacts
  other: Map<string, StepFacts>
  settings: PipelineNode | undefined
  nodeNames: Record<string, string>
}) {
  const passedOn = facts.read.length === 1 && facts.made.length === 1 && sameData(facts.read[0], facts.made[0]) === true
  const columns = passedOn ? null : columnChanges(facts)
  return (
    <li>
      <h4>{name}</h4>
      <div className="rn-prov-flow">
        <div>
          {facts.read.length ? (
            facts.read.map((d) => <Dataset key={`${d.node}:${d.port}`} name={nodeNames[d.node ?? ''] ?? d.node ?? ''} port={d.port} data={d} />)
          ) : (
            <Outside settings={settings} />
          )}
        </div>
        <ArrowRight size={16} aria-label="became" />
        <div>
          {facts.made.length ? (
            facts.made.map((d) => <Dataset key={d.port ?? ''} name={name} port={d.port} data={d} since={sinceThen(d, counterpart(other, facts.id, d))} />)
          ) : facts.relations.length ? null : (
            <Outside settings={settings} />
          )}
          {facts.relations.map((r) => (
            <div key={r.model} className="rn-data">
              <strong>
                <Database size={13} aria-hidden="true" /> {r.name}
              </strong>
              <span>built by {r.model}</span>
            </div>
          ))}
        </div>
      </div>
      {passedOn && <p className="bk-muted">It passed the data on and changed nothing.</p>}
      {columns && (columns.added.length > 0 || columns.dropped.length > 0) && (
        <p className="rn-prov-columns">
          {columns.added.map((c) => (
            <code key={c} className="is-added" title="A column this step added">
              + {c}
            </code>
          ))}
          {columns.dropped.map((c) => (
            <code key={c} className="is-dropped" title="A column this step dropped">
              - {c}
            </code>
          ))}
        </p>
      )}
    </li>
  )
}

/** The place outside the pipeline that a step reads from or writes to, as it is set up. */
function Outside({ settings }: { settings: PipelineNode | undefined }) {
  return (
    <div className="rn-data is-outside">
      <strong>{settings ? stepLine(settings) : 'Outside this pipeline'}</strong>
    </div>
  )
}

function Dataset({ name, port, data, since }: { name: string; port?: string; data: DatasetFact; since?: string }) {
  return (
    <div className="rn-data">
      <strong>{port ? `${name}: ${port}` : name}</strong>
      <span>
        {formatNumber(data.row_count)} {data.row_count === 1 ? 'row' : 'rows'}
        {data.columns?.length ? `, ${data.columns.length} columns` : ''}
      </span>
      {since && <span className={since === 'The same data' ? 'rn-since' : 'rn-since is-changed'}>{since}</span>}
      {data.digest && (
        <code title={`${data.digest}, ${data.format}. Two datasets with the same fingerprint are the same bytes.`}>{data.digest.replace('sha256:', '').slice(0, 12)}</code>
      )}
    </div>
  )
}
