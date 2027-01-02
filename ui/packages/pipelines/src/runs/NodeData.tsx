import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ApiError, runApi, type NodeRun } from '@brokoli/api'
import { Badge, Callout, EmptyState, LoadError, SegmentedControl, cx, formatNumber } from '@brokoli/ui'
import { keys } from '../keys'
import { Waiting } from './Waiting'

function cell(value: unknown) {
  if (value === null || value === undefined) return <span className="bk-null">null</span>
  if (typeof value === 'object')
    return <span className="bk-mono">{JSON.stringify(value).slice(0, 200)}</span>
  const text = String(value)
  return text.length > 160 ? `${text.slice(0, 160)}...` : text
}

const notFound = (e: unknown) => e instanceof ApiError && e.status === 404

export function schemaErrorDetails(error: string) {
  const missing = error.match(/(?:column|join key)\s+["']([^"']+)["']\s+not found/i)?.[1]
  if (!missing) return undefined
  const availableText = error.match(/available columns?:\s*\[([^\]]*)\]/i)?.[1]
  const available = availableText
    ?.split(',')
    .map((column) => column.trim().replace(/^['"]|['"]$/g, ''))
    .filter(Boolean)
  return { missing, available: available?.length ? available : undefined }
}

/*
 * The data of one step: a sample of what it made, samples of what it read, and its columns. A
 * sample or profile that is missing (404) is normal for a step that makes no dataset, and said so.
 */
export function NodeData({
  runId,
  node,
  name,
  from = [],
}: {
  runId: string
  node: NodeRun
  name: string
  /** The steps it read from. */
  from?: { id: string; name: string }[]
}) {
  const [shown, setShown] = useState('made')
  const schemaError = node.error ? schemaErrorDetails(node.error) : undefined
  const source = from.find((f) => `read:${f.id}` === shown)
  return (
    <div className="rn-node-data">
      {schemaError && (
        <Callout tone="danger" title={`There is no column ${schemaError.missing}`}>
          {schemaError.available && (
            <>
              There are: <code>{schemaError.available.join(', ')}</code>.
            </>
          )}
        </Callout>
      )}
      <SegmentedControl
        label="Which data"
        size="sm"
        value={shown}
        onChange={setShown}
        options={[
          ...from.map((f) => ({ value: `read:${f.id}`, label: from.length > 1 ? `Read: ${f.name}` : 'Read', title: `What ${name} read from ${f.name}` })),
          { value: 'made', label: 'Made', title: `What ${name} made` },
          { value: 'columns', label: 'Columns' },
        ]}
      />
      {shown === 'columns' ? (
        <Columns runId={runId} nodeId={node.node_id} />
      ) : source ? (
        <Sample key={source.id} runId={runId} nodeId={source.id} name={source.name} />
      ) : (
        <Sample runId={runId} nodeId={node.node_id} name={name} rowCount={node.row_count} />
      )}
    </div>
  )
}

/** The rows that were kept of what a step made, for each output of a step that names them. */
function Sample({ runId, nodeId, name, rowCount }: { runId: string; nodeId: string; name: string; rowCount?: number }) {
  const preview = useQuery({ queryKey: keys.nodePreview(runId, nodeId), queryFn: () => runApi.preview(runId, nodeId), retry: false })
  const [chosen, setChosen] = useState<string>()
  if (preview.isPending) return <Waiting rows={8} label="Loading the sample" />
  if (preview.isError)
    return notFound(preview.error) ? (
      <EmptyState title="No sample was kept">{name} made no dataset in this run, or its rows were not kept.</EmptyState>
    ) : (
      <LoadError what="The sample" error={preview.error} onRetry={preview.refetch} />
    )

  const outputs = [preview.data, ...(preview.data.more ?? [])]
  const shown = outputs.find((o) => o.output === chosen) ?? outputs[0]
  const columns = shown.columns ?? []
  const rows = shown.rows ?? []
  // The sample's own total first; the step's row count is the total only of a step with one output.
  const total = shown.total_rows ?? (outputs.length === 1 && rowCount ? rowCount : null)
  return (
    <>
      {outputs.length > 1 && (
        <SegmentedControl
          label="Output"
          size="sm"
          value={shown.output ?? ''}
          onChange={setChosen}
          options={outputs.map((o) => ({ value: o.output ?? '', label: o.output, count: o.total_rows ?? undefined }))}
        />
      )}
      {columns.length ? (
        <>
          <p className="bk-muted">
            {shown.truncated
              ? total != null
                ? `A sample: ${formatNumber(rows.length)} of ${formatNumber(total)} rows.`
                : `A sample: the first ${formatNumber(rows.length)} rows. How many there are is not known.`
              : `All ${formatNumber(rows.length)} rows.`}
          </p>
          <div className="bk-data-table">
            <table>
              <thead>
                <tr>
                  <th>#</th>
                  {columns.map((c) => (
                    <th key={c}>{c}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {rows.map((r, i) => (
                  <tr key={i}>
                    <td className="bk-muted">{i + 1}</td>
                    {columns.map((c) => (
                      <td key={c}>{cell(r[c])}</td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      ) : (
        <EmptyState title="Nothing in it">{outputs.length > 1 ? `The output ${shown.output} has no rows.` : `${name} finished without columns to show.`}</EmptyState>
      )}
    </>
  )
}

/** The columns a step made: their types, and how the values lie when they were profiled. */
function Columns({ runId, nodeId }: { runId: string; nodeId: string }) {
  const profile = useQuery({ queryKey: keys.nodeProfile(runId, nodeId), queryFn: () => runApi.profile(runId, nodeId), retry: false })
  if (profile.isPending) return <Waiting rows={8} label="Loading the columns" />
  if (profile.isError && !notFound(profile.error)) return <LoadError what="The columns" error={profile.error} onRetry={profile.refetch} />
  const profiled = new Map((profile.data?.profile?.columns ?? []).map((c) => [c.name, c]))
  const columns = profile.data?.schema?.columns?.length ? profile.data.schema.columns : [...profiled.values()]
  if (!columns.length) return <EmptyState title="No columns are recorded">This step made no dataset in this run.</EmptyState>
  const drift = profile.data?.drift ?? []
  return (
    <>
      {drift.map((d) => (
        <Callout key={`${d.type}:${d.column}`} tone={d.severity === 'critical' ? 'danger' : 'warning'} title={`${d.column}: ${d.type.replaceAll('_', ' ')}`}>
          It was {d.previous || 'not there'} and is now {d.current || 'not there'}.
        </Callout>
      ))}
      <div className="bk-data-table">
        <table>
          <thead>
            <tr>
              <th>Column</th>
              <th>Type</th>
              <th className="is-num">Empty</th>
              {profiled.size > 0 && (
                <>
                  <th className="is-num">Different</th>
                  <th>Least</th>
                  <th>Most</th>
                  <th className="is-num">Mean</th>
                </>
              )}
            </tr>
          </thead>
          <tbody>
            {columns.map((column) => {
              const p = profiled.get(column.name)
              return (
                <tr key={column.name}>
                  <td>{column.name}</td>
                  <td>
                    <Badge>{column.type}</Badge>
                  </td>
                  <td className={cx('is-num', (column.null_pct ?? 0) > 20 && 'is-warning')}>{typeof column.null_pct === 'number' ? `${column.null_pct.toFixed(1)}%` : ''}</td>
                  {profiled.size > 0 && (
                    <>
                      <td className="is-num">{p ? `${p.unique_pct.toFixed(1)}%` : ''}</td>
                      <td>{p?.min_val ?? ''}</td>
                      <td>{p?.max_val ?? ''}</td>
                      <td className="is-num">{p?.is_numeric && typeof p.mean_val === 'number' ? p.mean_val.toFixed(2) : ''}</td>
                    </>
                  )}
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
    </>
  )
}
