import { useQuery } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { ChevronRight, Workflow } from 'lucide-react'
import { pipelineApi, type Pipeline } from '@brokoli/api'
import { Badge, formatRelative } from '@brokoli/ui'
import { keys, paths } from '../keys'

/*
 * How a pipeline relates to a generator (ADR-050): the pipelines it makes,
 * when it is one, or the generator it comes from.
 */
export function Generated({ pipeline }: { pipeline: Pipeline }) {
  const isGenerator = (pipeline.nodes ?? []).some((n) => n.type === 'apply_pipelines')
  if (isGenerator) return <GeneratedPipelines id={pipeline.id} />
  if (pipeline.source === 'generated') return <MadeBy id={pipeline.id} />
  return null
}

function GeneratedPipelines({ id }: { id: string }) {
  const made = useQuery({
    queryKey: [...keys.pipeline(id), 'generated'],
    queryFn: () => pipelineApi.generated(id),
    refetchInterval: 15_000,
  })
  if (!made.data?.length) return null
  return (
    <section className="bk-panel-card bk-changes" aria-label="Generated pipelines">
      <header className="bk-changes-head">
        <Workflow size={16} aria-hidden="true" />
        <strong>
          Makes {made.data.length} pipeline{made.data.length === 1 ? '' : 's'}
        </strong>
        <small>Each run of this pipeline brings them up to date.</small>
      </header>
      <div className="bk-generated-list">
        {made.data.map((g) => (
          <Link key={g.id} className="bk-change bk-change-link" to={paths.runs(g.id)}>
            <span className="bk-change-text">
              <strong>{g.name}</strong>
              <small>
                {g.key} · {formatRelative(g.updated_at)}
              </small>
            </span>
            <span className="bk-disclosure-meta">
              {g.change_request_id && <Badge tone="accent">Change to review</Badge>}
              {g.retired_at ? (
                <Badge
                  tone="neutral"
                  title="The generator no longer returns it. Its history is kept."
                >
                  Retired
                </Badge>
              ) : (
                !g.enabled && <Badge tone="queued">Paused</Badge>
              )}
              <ChevronRight size={14} aria-hidden="true" />
            </span>
          </Link>
        ))}
      </div>
    </section>
  )
}

function MadeBy({ id }: { id: string }) {
  const from = useQuery({
    queryKey: [...keys.pipeline(id), 'generator'],
    queryFn: () => pipelineApi.generator(id),
    retry: false,
  })
  if (!from.data) return null
  const { generator, generated } = from.data
  return (
    <section className="bk-panel-card bk-changes" aria-label="Generator">
      <header className="bk-changes-head">
        <Workflow size={16} aria-hidden="true" />
        <strong>
          Made by <Link to={paths.runs(generator.id)}>{generator.name}</Link>
        </strong>
        <small>
          {generated.retired_at
            ? 'Retired: the generator no longer returns this pipeline.'
            : 'Change the generator to change this pipeline.'}
        </small>
      </header>
    </section>
  )
}
