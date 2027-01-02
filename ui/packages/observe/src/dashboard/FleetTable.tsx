import { useState } from 'react'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { PencilLine, Play } from 'lucide-react'
import { pipelineApi, summaryDays } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { ScheduleWords, keys, paths } from '@brokoli/pipelines'
import { Badge, IconButton, Pagination, SearchInput, StatusBadge, cx, errorMessage, formatDateTime, formatRelative, toDate, useSettled } from '@brokoli/ui'
import { rateTone } from '../Stat'
import { useRunActions } from './actions'
import { finishedRate } from './model'

const PAGE_SIZE = 10

export function nextLabel(next: string, now: number) {
  const t = toDate(next)?.getTime()
  if (t === undefined) return '-'
  return t <= now ? 'Due now' : formatRelative(next, now)
}

/** The pipelines with their latest outcome, failing first, then running, enabled and paused, a page at a time. */
export function FleetTable({ count, now }: { count: number; now: number }) {
  const session = useSession()
  const actions = useRunActions()
  const [search, setSearch] = useState('')
  const [page, setPage] = useState(1)
  const query = { page, page_size: PAGE_SIZE, q: useSettled(search.trim()), sort: 'attention' as const }
  const list = useQuery({
    queryKey: keys.summaryPage(query),
    queryFn: ({ signal }) => pipelineApi.summaryPage(query, signal),
    placeholderData: keepPreviousData,
  })
  const lastPage = list.data && !list.isPlaceholderData ? Math.max(1, list.data.pages) : page
  if (page > lastPage) setPage(lastPage)

  return (
    <div className="ob-fleet">
      {count > PAGE_SIZE && (
        <SearchInput
          value={search}
          onChange={(v) => {
            setSearch(v)
            setPage(1)
          }}
          placeholder="Find a pipeline by name, description or tag"
          className="ob-fleet-search"
        />
      )}
      <div className="bk-table-wrap">
        <table className="bk-table ob-fleet-table">
          <thead>
            <tr>
              <th scope="col">Pipeline</th>
              <th scope="col">Schedule</th>
              <th scope="col">Last run</th>
              <th scope="col">Last 24 hours</th>
              <th scope="col">Health</th>
              <th scope="col">Next run</th>
              <th scope="col">
                <span className="ob-sr-only">Actions</span>
              </th>
            </tr>
          </thead>
          <tbody>
            {list.data?.items.map((p) => {
              const { last_day: day, next_run: next } = p
              const health = finishedRate(p.runs_success, p.runs_failed)
              return (
                <tr key={p.id}>
                  <td>
                    <Link className="ob-link-strong" to={paths.runs(p.id)}>
                      {p.name}
                    </Link>
                  </td>
                  <td>
                    {p.draft ? (
                      <Badge tone="queued">Draft</Badge>
                    ) : !p.enabled ? (
                      <Badge tone="cancelled">Paused</Badge>
                    ) : p.schedule ? (
                      <ScheduleWords cron={p.schedule} />
                    ) : (
                      <span className="ob-quiet">Manual</span>
                    )}
                  </td>
                  <td>
                    {p.last_run_status ? (
                      <span className="ob-inline">
                        <StatusBadge status={p.last_run_status} />
                        <span className="ob-small ob-quiet" title={formatDateTime(p.last_run_at)}>
                          {formatRelative(p.last_run_at, now)}
                        </span>
                      </span>
                    ) : (
                      <span className="ob-quiet">Never run</span>
                    )}
                  </td>
                  <td className="ob-small">
                    {day.total ? (
                      <>
                        {day.success} ok
                        {day.failed > 0 && <span className="ob-danger">, {day.failed} failed</span>}
                        {day.running > 0 && `, ${day.running} running`}
                      </>
                    ) : (
                      <span className="ob-quiet">No runs</span>
                    )}
                  </td>
                  <td>
                    {health === null ? (
                      <span className="ob-quiet">-</span>
                    ) : (
                      <span
                        className={cx('ob-health', `is-${rateTone(health)}`)}
                        title={`${p.runs_success} of ${p.runs_success + p.runs_failed} finished runs in the last ${summaryDays} days succeeded`}
                      >
                        <i>
                          <b style={{ width: `${health}%` }} />
                        </i>
                        {health}%
                      </span>
                    )}
                  </td>
                  <td className="ob-small">{next ? <span title={formatDateTime(next)}>{nextLabel(next, now)}</span> : <span className="ob-quiet">-</span>}</td>
                  <td>
                    <span className="ob-row-actions is-visible">
                      {actions.canRun && (
                        <IconButton
                          size="sm"
                          label={p.draft ? `${p.name} is a draft and cannot run` : `Run ${p.name}`}
                          disabled={p.draft || actions.busy === `run:${p.id}`}
                          onClick={() => void actions.start(p.id, p.name)}
                        >
                          <Play size={14} aria-hidden="true" />
                        </IconButton>
                      )}
                      {session.can('pipelines.edit') && (
                        <Link className="bk-icon-button bk-icon-button-sm bk-icon-button-ghost" to={paths.editor(p.id)} aria-label={`Edit ${p.name}`} title={`Edit ${p.name}`}>
                          <PencilLine size={14} aria-hidden="true" />
                        </Link>
                      )}
                    </span>
                  </td>
                </tr>
              )
            })}
            {!list.data?.items.length && (
              <tr>
                <td colSpan={7} className="ob-quiet">
                  {list.isError ? `The pipelines could not be loaded: ${errorMessage(list.error)}` : list.isPending ? 'Loading' : 'No pipeline matches.'}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
      {!!list.data && list.data.total > PAGE_SIZE && <Pagination page={page} pageSize={PAGE_SIZE} total={list.data.total} onPage={setPage} label="pipelines" />}
    </div>
  )
}
